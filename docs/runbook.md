# `arcxp-video` Operator Runbook

This runbook covers archiving Arc XP Video Center videos with `arcxp-video`: workspace
setup, the initial bulk run, delta runs, verification and healing, the SQLite schema, and
the contract a downstream uploader can rely on.

## 1. Pipeline Overview

```
seed  ->  [probe]  ->  download  ->  verify  ->  export
```

| Step       | Reads                          | Writes                                  | Lock            |
|------------|--------------------------------|-----------------------------------------|-----------------|
| `seed`     | manifest or MySQL map table    | `videos`, `companions`, `video_refs`    | `seed`          |
| `probe`    | `videos` (HEAD requests)       | only with `--mark-dead`                 | `download`*     |
| `download` | pending rows                   | `pool/`, hashes, statuses               | `download`      |
| `verify`   | completed rows + `pool/`       | only with `--requeue`                   | `download`*     |
| `export`   | `videos.db`                    | manifest file or stdout                 | none            |

\* Taken only when the command writes (`--mark-dead`, `--requeue`), so a read-only
`verify` can run while a download is in progress.

Locks are `flock(2)` files next to the database (`videos.db.<op>.lock`). They are released
automatically when a process exits, including on crashes.

### Video statuses

| Status        | Meaning |
|---------------|---------|
| `pending`     | Has a stream URL and is waiting to download |
| `in_progress` | Claimed by a running `download` (restored to `pending` on Ctrl-C or the next run) |
| `completed`   | MP4 on disk (downloaded, or remuxed from HLS), size verified, SHA-256 + MD5 recorded |
| `failed`      | `permanent=1` for 403/404/410, encrypted HLS, or no rendition matching `--rendition` ("no matching stream in streams[]", "no progressive MP4 rendition in streams[]", "no HLS (.m3u8) rendition in streams[]"); otherwise transient |
| `unresolved`  | Known only from a bare story reference; becomes `pending` once its Video Center document is seeded |

Re-seeding never resets a `completed` video. A `failed` video whose stream URL changes is
reset to `pending` automatically, so re-seeding with a different `--rendition` requeues
videos that had no matching rendition before.

## 2. Workspace Setup

```bash
mkdir -p ~/arcxp-video && cd ~/arcxp-video
curl -fsSL https://raw.githubusercontent.com/JDeepD/arcxp-video/main/install.sh | sh
cp /path/to/arcxp-video/.env.example .env
```

Edit `.env`:

- `ARCXP_VIDEO_MYSQL_DSN`, `ARCXP_VIDEO_SSH_*` for `--from-mysql --tunnel`. Host keys
  are verified against `ARCXP_VIDEO_SSH_KNOWN_HOSTS` (default `~/.ssh/known_hosts`).
  Add the bastion first: `ssh-keyscan -H bastion.example.com >> ~/.ssh/known_hosts`.
- `ARCXP_VIDEO_POOL_DIR` on a volume with enough space. Run `probe` first to size it.
- `ARCXP_VIDEO_SITES_FILE=examples/sites.mwn.json` for the Metro World News multisite.

Every setting can also be passed as a flag; flags override the environment.

HLS downloads need `ffmpeg` (`apt-get install ffmpeg`, `apk add ffmpeg`, or
`brew install ffmpeg`), or `--ffmpeg /path/to/ffmpeg` / `ARCXP_VIDEO_FFMPEG`. `download`
checks this before claiming any work and stops with an explanation if HLS videos are
queued and ffmpeg is missing.

### Docker alternative

The release image bundles the binary and ffmpeg (`linux/amd64`, `linux/arm64`). Keep the
workspace on the host and mount it at `/work` (the image's working directory, so `.env`,
`videos.db`, `pool/`, `logs/`, `backups/` resolve there):

```bash
docker pull ghcr.io/jdeepd/arcxp-video:v0.2.0

docker run --rm -v /root/workspaces/metroworldnews:/work ghcr.io/jdeepd/arcxp-video:v0.2.0 status

docker run --rm -v /root/workspaces/metroworldnews:/work \
  -e ARCXP_VIDEO_SITES_FILE=examples/sites.mwn.json \
  ghcr.io/jdeepd/arcxp-video:v0.2.0 seed --manifest videos.ndjson.gz --rendition best

# Long runs: detach, then follow the logs (Ctrl-C equivalent: docker stop, which sends SIGTERM)
docker run -d --name arcxp-video-dl -v /root/workspaces/metroworldnews:/work \
  ghcr.io/jdeepd/arcxp-video:v0.2.0 download --concurrency 8
docker logs -f arcxp-video-dl

# --from-mysql --tunnel: mount SSH keys/known_hosts read-only; paths in .env must be
# valid inside the container (e.g. ARCXP_VIDEO_SSH_KEY=/root/.ssh/id_ed25519)
docker run --rm -v /root/workspaces/metroworldnews:/work -v /root/.ssh:/root/.ssh:ro \
  ghcr.io/jdeepd/arcxp-video:v0.2.0 seed --from-mysql --tunnel --source-mode all
```

Paths in `.env` that are relative (the defaults) work unchanged. The sites file must live
inside the mounted workspace (copy `examples/sites.mwn.json` there first).

## 3. Sites

Without a sites file, the registry is single-site: every Arc website maps to `blog_id=1`
but keeps its own slug in `video_refs.site_slug`, so `--site <arc-website>` still works.

With a multisite sites file, Arc websites map to blog IDs by slug (Metro World News is
blog 14, Publimetro México blog 2, ...), and `--batch pilot|batch1|batch2|all` scopes
every command to a rollout batch. Videos referenced from sites not in the file get
`blog_id=0`.

```bash
arcxp-video sites
```

## 4. Initial Bulk Run

### Step 1: Seed

From the migration map table (`wp_arcxp_migration_map_post`):

```bash
# Video Center documents only (posttype=video). Default.
arcxp-video seed --from-mysql --tunnel --source-mode map

# Also scan stories (posttype=post) for embedded videos and record story references.
arcxp-video seed --from-mysql --tunnel --source-mode all

# Scope and window
arcxp-video seed --from-mysql --tunnel --source-mode all --batch pilot --from 2025-01-01 --to 2025-12-31
```

Rows are read with keyset pagination (`id > ?`), so the scan is stable on a live table.
`--source-mode stories` uses a `remote_data LIKE '%"video"%'` prefilter, so it reads
every story row on the server; schedule it off-peak.

From a manifest (one JSON document per line; `.gz` and `-` for stdin):

```bash
arcxp-video seed --manifest videos.ndjson.gz
```

Each line may be an Arc Video ANS document, a story ANS document (videos are extracted),
or a flat row:

```json
{"remote_id":"<26-char id>","stream_url":"https://.../file.mp4","thumbnail_url":"https://...","site_slug":"mwn","rmt_modified":"2026-01-15T10:00:00Z"}
```

Rendition choice (`--rendition`, `ARCXP_VIDEO_RENDITION`, default `best`):

| Mode   | Candidates from `streams[]` |
|--------|-----------------------------|
| `best` | progressive MP4 (`stream_type=mp4`, or a `.mp4/.m4v/.mov` URL) and HLS (`stream_type` `ts`/`hls`/`m3u8`, or a `.m3u8` URL) |
| `mp4`  | progressive MP4 only (v0.1.0 behavior) |
| `hls`  | HLS only |

Candidates are ordered by bitrate, then width × height, then (on an exact bitrate and
resolution tie) progressive MP4 before HLS, then file size. `--max-bitrate` /
`--max-height` cap the choice (falling back to the smallest rendition when none fits).
Real Metro World News ANS typically lists four HLS renditions up to 1280x720 @ 3000 kbps
(`hlsv4_master.m3u8`) and a single 960x540 @ 1600 kbps MP4, so `best` archives 720p.
The selected type is stored in `videos.stream_type` (`mp4` or `hls`); `seed` prints
`streams_mp4=` / `streams_hls=` counts and `status` breaks progress down by type. Flat
manifest rows may carry an optional `stream_type`; otherwise the URL extension decides.

`seed` snapshots `videos.db` into `backups/` with `VACUUM INTO` first (skip with
`--no-backup`; retention via `--keep-backups`, default 5).

### Step 2: Probe (optional)

```bash
arcxp-video probe --report probe.csv           # live count + bytes, dead, transient
arcxp-video probe --mark-dead                  # record 403/404/410 as permanent failures
```

For HLS videos the HEAD request only proves the playlist is live (200 vs 403/404/410):
its `Content-Length` is a few hundred bytes of playlist text. Their bytes therefore come
from `declared_size` (`streams[].filesize`) and are reported as `hls_live` /
`hls_live_bytes` (already included in `live_bytes`); HLS rows without a declared size are
counted in `hls_live_unknown_size`. The CSV report adds `stream_type` and `size_source`
(`content_length`, `declared`, or `unknown`) columns.

### Step 3: Download

```bash
arcxp-video download                           # 8 workers by default
arcxp-video download --batch pilot --rps 20 --max-mbps 400
```

- Partial files are kept as `<file>.part` + `<file>.part.json` and resumed with
  `Range` + `If-Range` on the next run. A changed origin (validator mismatch) restarts
  from byte 0; a weak or missing validator never resumes.
- HLS videos: the stream URL is fetched; for a master playlist the variant with the
  highest `RESOLUTION` (then `BANDWIDTH`) among `#EXT-X-STREAM-INF` entries is chosen
  (`#EXT-X-IMAGE-STREAM-INF` thumbnail sprites and I-frame playlists are ignored). The
  optional `#EXT-X-MAP` init segment and every `#EXTINF` segment are appended in order
  to a single `<file>.ts.part`; after each segment `<file>.hls.json` records
  `variant_url`, `total_segments`, `next_index`, and `bytes_written`. A failed segment is
  truncated away and retried; Ctrl-C or a dropped connection resumes at `next_index`
  when the checkpoint and the `.ts.part` size agree (otherwise from segment 0).
  Then `ffmpeg -c copy -bsf:a aac_adtstoasc -movflags +faststart` remuxes it to MP4
  without re-encoding, the result is hashed and atomically renamed to `<file>`, and the
  temporary files are removed. Encrypted (`#EXT-X-KEY` other than `METHOD=NONE`) and
  byte-range playlists are permanent failures. A failed remux discards the `.ts.part`
  so the next attempt downloads cleanly. Remuxed files have no origin ETag
  (`etag` is empty; `verify` counts it under `missing_etag`, not as an issue).
- Disk headroom for HLS includes the temporary second copy made by the remux.
- 429/503 responses pause all workers for `Retry-After` and retry inline without
  consuming an attempt.
- 403/404/410 are permanent and never retried, even with `--retry-failed`, unless
  `--retry-permanent` is also passed.
- `--min-free-gb` (default 10) stops the run cleanly before the disk fills; affected
  videos stay `pending`.
- Ctrl-C drains in-flight work, records finished results, and restores the rest to
  `pending`.
- Companions (thumbnail, subtitles, sidecar) are fetched after each video, then a
  catch-up phase picks up companions for videos completed earlier. Use
  `--companions-only` to run just that phase, and `--skip-thumbnails`,
  `--skip-subtitles`, `--skip-metadata` to opt out.

Retry transient failures later:

```bash
arcxp-video download --retry-failed            # attempts < --max-attempts (5)
```

### Step 4: Verify

```bash
arcxp-video verify                                     # hash mode: size + SHA-256 + ETag MD5
arcxp-video verify --mode container --include-companions --report issues.csv
arcxp-video verify --sample 500 --seed 42              # reproducible spot check
arcxp-video verify --fail-on-issues                    # non-zero exit for CI/cron
```

ETag MD5 checks apply only to single-part S3/CloudFront ETags. Multipart (`-N` suffix),
weak, and missing ETags are counted separately and are not errors.

Healing:

```bash
arcxp-video verify --requeue --max-requeue 1000
arcxp-video download
```

`--requeue` only resets unambiguous storage/transfer corruption (missing, empty, size,
SHA-256, or MD5 mismatch). The file is first moved aside, the row reset to `pending`
under the download lock, then the quarantined file is removed. `container_failed` and
`decode_failed` are never requeued: the same bytes would come back from the origin, so
investigate those by hand. `--requeue` refuses to run against a missing or empty pool
directory (wrong working directory or unmounted volume).

### Step 5: Export

```bash
arcxp-video export --out videos-export.ndjson.gz --include-refs
arcxp-video export --format csv --out videos.csv --site mwnmexico
arcxp-video export --status failed --out failed.ndjson
```

## 5. Delta Runs

```bash
arcxp-video seed --from-mysql --tunnel --source-mode all --from 2026-02-01
arcxp-video download                     # never pass --force on a delta
arcxp-video verify --sample 1000 --seed 1
arcxp-video export --since 2026-02-01 --out delta-2026-02.ndjson.gz
```

`--since` matches `COALESCE(downloaded_at, updated_at)`, so a delta export contains
videos downloaded (or re-downloaded) since that time.

## 6. Downstream Uploader Contract

An uploader should treat the export manifest as its only input and must not write to
`videos.db`.

### Export record (`schema: "arcxp-video/export/v1"`)

One JSON object per line for `ndjson` (an array for `json`; flattened columns for `csv`):

```json
{
  "schema": "arcxp-video/export/v1",
  "remote_id": "AAAAAAAAAAAAAAAAAAAAAAAAAA",
  "status": "completed",
  "video_type": "clip",
  "title": "...",
  "description": "...",
  "duration_ms": 102000,
  "canonical_website": "mwnpuertorico",
  "canonical_url": "/videos/2026/01/15/...",
  "video": {"path": "pool/AAAA.../AAAA....mp4", "pool_rel": "AAAA.../AAAA....mp4", "status": "completed",
            "url": "https://.../file_960x540-1600-v4.mp4", "size": 22439590,
            "sha256": "...", "md5": "...", "etag": "\"...\"", "mime_type": "video/mp4"},
  "stream": {"url": "https://...", "type": "mp4", "width": 960, "height": 540, "bitrate": 1600, "declared_size": 22439590},
  "thumbnail": {"path": "pool/.../AAAA....thumb.jpg", "status": "completed", "...": "..."},
  "subtitles": [{"path": "pool/.../AAAA....sub.es.vtt", "lang": "es", "status": "completed"}],
  "metadata": {"path": "pool/.../AAAA....meta.json", "status": "completed"},
  "sites": ["mwnpuertorico"],
  "ref_count": 2,
  "refs": [{"blog_id": 13, "site_slug": "mwnpuertorico", "ref_type": "standalone"}],
  "created": "...", "published": "...", "modified": "...",
  "downloaded_at": "2026-02-01T00:00:00Z"
}
```

Rules an uploader can rely on:

- `video.path` exists and matches `video.size` and `video.sha256` for `status=completed`
  (re-check with `arcxp-video verify` before a large upload).
- Paths are relative to the working directory where `export` ran, unless `--abs-paths`.
- `remote_id` is the stable Arc video ID; use it as the idempotency key.
- `refs` (with `--include-refs`) list every site and story that uses the video:
  `standalone` (Video Center document), `story_body`, `story_lead_art`,
  `story_reference`, or `manifest`. `source_post_id` is the WordPress post ID when known.
- Companion entries are omitted when absent; check each companion's `status` before
  using it.
- `stream.type` is `mp4` or `hls` (CSV: trailing `stream_type` column). `video.path` is
  always an MP4: HLS streams are remuxed losslessly, so `video.etag` is empty for them.

### Metadata sidecar (`<uuid>.meta.json`, `schema: "arcxp-video/sidecar/v1"`)

Written atomically next to the video. It holds the same descriptive fields, the
`video`/`stream`/`thumbnail`/`subtitles` file entries (with `file` names relative to the
video's directory), the `refs`, `generated_at`, `generator` (`arcxp-video/<version>`), and
the original Arc ANS document under `arc_ans`. The sidecar is regenerated when a
completed video's Arc metadata changes on a later seed.

## 7. SQLite Schema Reference (`videos.db`, `schema_version` 2)

| Table        | Key                                      | Purpose |
|--------------|------------------------------------------|---------|
| `videos`     | `remote_id`                              | One row per Arc video: selected stream, status, hashes, raw ANS |
| `companions` | `id`, unique `(remote_id, pool_rel)`     | Thumbnails, subtitles, metadata sidecars |
| `video_refs` | unique `(remote_id, site_slug, ref_type, source_post_id, source_remote_id)` | Which sites/stories use each video |
| `meta`       | `key`                                    | `schema_version` |

Schema 2 added `videos.stream_type` (`mp4` or `hls`, default `mp4`). Opening a schema 1
database adds the column in place (existing rows keep every value; `.m3u8` stream URLs
are backfilled as `hls`), so v0.1.0 workspaces upgrade without a re-seed.

`source_remote_id` (the referencing story's Arc ID) is part of the `video_refs` key so
that several stories without a WordPress post ID do not collapse into one reference.

## 8. Troubleshooting

```bash
# Failures by HTTP status
arcxp-video query "SELECT http_status, permanent, COUNT(*) FROM videos WHERE status='failed' GROUP BY 1,2"

# Videos without a rendition matching --rendition
arcxp-video query "SELECT remote_id, canonical_website, error FROM videos WHERE error LIKE 'no %stream%' OR error LIKE 'no %rendition%'"

# HLS vs MP4 progress
arcxp-video query "SELECT stream_type, status, COUNT(*) FROM videos WHERE stream_url != '' GROUP BY 1,2"

# Encrypted or otherwise unsupported HLS
arcxp-video query "SELECT remote_id, error FROM videos WHERE stream_type='hls' AND status='failed'"

# Which stories use a video
arcxp-video query --format csv "SELECT * FROM video_refs WHERE remote_id='<id>'"

# Look at the source row in WordPress (read-only)
arcxp-video query --mysql --tunnel "SELECT id, posttype, website FROM wp_arcxp_migration_map_post WHERE remote_id='<id>'"
```

`query` refuses writes against `videos.db` without `--allow-write`, and always refuses
writes against MySQL.

### Stuck `in_progress` rows

A crashed run leaves rows `in_progress`. The next `download` restores them to `pending`
before claiming work; no manual step is needed.

### ffmpeg not found

`download` stops before claiming work when HLS videos are queued and ffmpeg is missing.
Install ffmpeg, pass `--ffmpeg /path/to/ffmpeg`, use the Docker image, or re-seed with
`--rendition mp4` to archive only progressive MP4s.

### Restore a pre-seed backup

```bash
ls -1t backups/videos-seed-*.db | head
cp backups/videos-seed-<timestamp>.db videos.db
rm -f videos.db-wal videos.db-shm
```

Stop all `arcxp-video` processes before restoring.
