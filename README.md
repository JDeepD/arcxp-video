# `arcxp-video` — Arc XP Video Center Archival CLI

`arcxp-video` archives Arc XP Video Center videos into a local `pool/` directory: the
highest-quality rendition (progressive MP4, or HLS remuxed losslessly into MP4), its
thumbnail, subtitles, and a JSON metadata sidecar. A
single SQLite database (`videos.db`) tracks every video, companion file, and site/story
reference, so runs are resumable, idempotent, and safe to repeat for delta catch-ups.

The tool is destination-agnostic. It does not upload anywhere. `export` writes a manifest
that any downstream uploader (YouTube, Cloudflare Stream, JW Player, S3/R2, WordPress
VIP, ...) can consume without touching `videos.db`.

```
seed  ->  [probe]  ->  download  ->  verify  ->  export
```

## Features

- **Single static binary**: pure Go (`CGO_ENABLED=0`), SQLite via `modernc.org/sqlite`
  in WAL mode. `ffmpeg` is needed only to remux HLS downloads (the Docker image
  includes it); progressive-MP4-only runs have no runtime dependencies.
- **Seeding** from NDJSON manifests (Arc Video ANS, story ANS, or flat rows; `.gz` and
  stdin supported) or directly from the `wp_arcxp_migration_map_post` table over an
  optional SSH tunnel with known_hosts verification. Videos embedded in stories
  (`story_body`, lead art, bare references) are discovered and linked to their sites.
- **Rendition selection** (`--rendition best|mp4|hls`, default `best`): highest
  bitrate, then resolution, across progressive MP4 and HLS (`.m3u8`) entries of
  `streams[]`; an exact tie prefers the progressive MP4. Real Arc ANS often carries a
  720p HLS master next to a single 540p MP4, so `best` archives the 720p stream.
  Optional caps: `--max-bitrate` / `--max-height`.
- **HLS without inode bloat**: the highest-resolution `#EXT-X-STREAM-INF` variant
  (`#EXT-X-IMAGE-STREAM-INF` thumbnail sprites ignored) is streamed segment by segment
  into one `<uuid>.mp4.ts.part` plus a tiny `<uuid>.mp4.hls.json` checkpoint (resumes
  at the next segment after Ctrl-C), then remuxed with `ffmpeg -c copy` (no
  re-encoding) into `<uuid>.mp4`. Encrypted streams are rejected as permanent failures.
- **Robust downloads**: HTTP/2 worker pool, HTTP Range resume with `If-Range`, per-read
  idle timeouts (no whole-request timeout, so multi-GB files are safe), streaming
  SHA-256 + MD5, Content-Length verification before the atomic rename, shared
  `Retry-After` backoff for 429/503, permanent 403/404/410 classification, request and
  bandwidth limits, and a free-disk-space guard.
- **Verification**: size, SHA-256, single-part ETag MD5, and a pure-Go MP4 box walk
  (`ftyp`, `moov` with `mvhd` + `trak`, `mdat`, box sizes summing to EOF). Thumbnails
  are decoded (JPEG/PNG/GIF/WebP). `--requeue` heals transfer corruption only, with an
  empty-pool guard and a circuit breaker.
- **Multisite aware**: `--site` / `--batch` scoping using the same sites file format as
  `arcxp-media` (see `examples/`).

## Install

```bash
curl -fsSL https://raw.githubusercontent.com/JDeepD/arcxp-video/main/install.sh | sh
```

Pin a version or install directory:

```bash
curl -fsSL https://raw.githubusercontent.com/JDeepD/arcxp-video/main/install.sh | VERSION=v0.1.0 INSTALL_DIR=~/bin sh
```

Releases are built by `.github/workflows/release.yml` when a `v*` tag is pushed
(linux/darwin × amd64/arm64 archives plus `checksums.txt`, and the
`ghcr.io/jdeepd/arcxp-video:<tag>` / `:latest` Docker images).

The binary itself has no runtime dependencies. To download HLS renditions it needs
`ffmpeg` (any recent version) on `PATH` or via `--ffmpeg` / `ARCXP_VIDEO_FFMPEG`:
`apt-get install ffmpeg`, `apk add ffmpeg`, or `brew install ffmpeg`. Alternatively use
the Docker image below, or seed with `--rendition mp4`.

### Docker

Multi-arch (`linux/amd64`, `linux/arm64`) images with `ffmpeg` are published to GHCR
for every release. Mount the workspace (holding `.env`, `videos.db`, `pool/`) at `/work`:

```bash
docker pull ghcr.io/jdeepd/arcxp-video:latest

docker run --rm -v /root/workspaces/metroworldnews:/work ghcr.io/jdeepd/arcxp-video:latest status

docker run --rm -v /root/workspaces/metroworldnews:/work \
  ghcr.io/jdeepd/arcxp-video:latest seed --manifest videos.ndjson.gz --rendition best

docker run --rm -v /root/workspaces/metroworldnews:/work \
  ghcr.io/jdeepd/arcxp-video:latest download --concurrency 8

# Seeding over the SSH bastion: also mount your SSH key and known_hosts read-only
docker run --rm -v /root/workspaces/metroworldnews:/work -v ~/.ssh:/root/.ssh:ro \
  ghcr.io/jdeepd/arcxp-video:latest seed --from-mysql --tunnel --source-mode all
```

Build locally with `docker build --build-arg VERSION=dev -t arcxp-video .`.

## Build from Source

```bash
make build    # bin/arcxp-video (static, CGO_ENABLED=0)
make cross    # linux/amd64, linux/arm64, darwin/amd64, darwin/arm64 into bin/
make test     # go test -race -count=1 ./...
make lint     # go vet, gofmt check, sh -n install.sh (+ shellcheck if installed)
```

## Quick Start

```bash
cp .env.example .env   # adjust paths, DSN, SSH bastion

# 1. Seed (idempotent; snapshots videos.db into backups/ first)
#    --rendition best (default) | mp4 (progressive only) | hls
arcxp-video seed --manifest videos.ndjson.gz
#   or from the migration map table:
arcxp-video seed --from-mysql --tunnel --source-mode all

# 2. Optional preflight: how many videos are live, how many bytes, which are dead
arcxp-video probe --report probe.csv --mark-dead

# 3. Download videos, thumbnails, subtitles, and sidecars
#    (HLS videos need ffmpeg on PATH, or --ffmpeg /path/to/ffmpeg)
arcxp-video download --concurrency 8

# 4. Verify (hash is the default; container adds the MP4 structure walk)
arcxp-video verify --mode container --include-companions --report issues.csv

# 5. Export a manifest for a downstream uploader
arcxp-video export --out videos-export.ndjson.gz --include-refs

# Progress at any time
arcxp-video status
```

### Metro World News multisite

```bash
export ARCXP_VIDEO_SITES_FILE=examples/sites.mwn.json
arcxp-video sites
arcxp-video seed --from-mysql --tunnel --source-mode all --batch pilot
arcxp-video download --batch pilot
arcxp-video status --site mwnmexico
```

## Pool Layout

```
pool/[<prefix>/]<uuid>/<uuid>.mp4            selected rendition (progressive MP4, or HLS remuxed to MP4)
pool/[<prefix>/]<uuid>/<uuid>.thumb.<ext>    promo_image.url (fallback promo_items.basic.url)
pool/[<prefix>/]<uuid>/<uuid>.sub.<lang>.<ext>  one per subtitle track (deduplicated)
pool/[<prefix>/]<uuid>/<uuid>.meta.json      metadata sidecar (written atomically)
```

While a download is in flight a video has exactly one temporary data file next to it:
`<uuid>.mp4.part` (+ `.part.json`) for progressive MP4, or `<uuid>.mp4.ts.part`
(+ `.hls.json` checkpoint) for HLS. Both are removed after the atomic rename.

`<prefix>` comes from `--pool-prefix` / `ARCXP_VIDEO_POOL_PREFIX` at seed time and is
stored per video, so changing it later does not move existing files.

## Commands

| Command    | Purpose |
|------------|---------|
| `seed`     | Upsert videos, companions, and references from a manifest or MySQL |
| `probe`    | Parallel HEAD sweep: live count and bytes (HLS sized from `declared_size`), dead (403/404/410), transient |
| `download` | Fetch pending videos and companions into `pool/` |
| `verify`   | Check archived files (`stat`, `hash`, `container`), optionally requeue corruption |
| `export`   | Write an NDJSON/JSON/CSV manifest of archived videos |
| `status`   | Progress by status, stream type (mp4/hls), bytes, companions, references, and site |
| `query`    | Ad-hoc SQL against `videos.db` or WordPress MySQL (read-only by default) |
| `sites`    | List configured blogs, slugs, domains, and rollout batches |

Run `arcxp-video <command> --help` for every flag. See [`docs/runbook.md`](docs/runbook.md)
for the operator runbook, schema reference, and the downstream uploader contract.

## Repository Layout

```
cmd/                 cobra commands (seed, probe, download, verify, export, status, query, sites)
internal/arcans/     Arc ANS parsing, MP4/HLS rendition selection, story extraction, sidecar schema
internal/config/     env/.env configuration, sites registry, safe pool paths
internal/source/     NDJSON manifest + MySQL map-table readers, SSH tunnel
internal/store/      SQLite schema, seeding upserts, claims, verification and export queries
internal/downloader/ HTTP downloader, Range resume, HLS segments + ffmpeg remux, companions, probe
internal/verifier/   stat/hash/container verification, MP4 box walker, safe requeue
internal/exporter/   export formats (ndjson/json/csv, optional gzip)
internal/lockfile/   flock-based run locks
examples/            sites files (Metro World News and a generic multisite sample)
docs/runbook.md      operator runbook
Dockerfile           multi-stage image (static binary + ffmpeg on Alpine)
```
