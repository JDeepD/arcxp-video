package store

import (
	"database/sql"
	"fmt"
	"strings"
)

// SeedVideo is one canonical video (plus companions and references) to upsert.
type SeedVideo struct {
	RemoteID         string
	VideoType        string
	Title            string
	Description      string
	DurationMS       int64
	CanonicalWebsite string
	CanonicalURL     string
	StreamURL        string
	StreamType       string // mp4 (default) or hls
	StreamWidth      int
	StreamHeight     int
	StreamBitrate    int
	DeclaredSize     int64
	PoolRel          string
	RawMetadata      string
	RmtCreated       string
	RmtPublished     string
	RmtModified      string

	// Canonical marks the video's own Arc Video Center document (map mode or an
	// ANS/flat manifest line). Canonical metadata overwrites existing values;
	// non-canonical inline story embeds only fill blanks.
	Canonical bool
	// Unresolved marks a bare story reference with no stream URL yet.
	Unresolved bool
	// NoStreamReason, when set on a canonical document without a matching rendition,
	// records the video as a permanent failure instead of leaving it unresolved.
	NoStreamReason string

	Companions []SeedCompanion
	Refs       []SeedRef
}

// SeedCompanion is one companion file planned for a video.
type SeedCompanion struct {
	Kind    string
	Lang    string
	URL     string
	PoolRel string
}

// SeedRef is one site/story reference to a video.
type SeedRef struct {
	BlogID         int
	SiteSlug       string
	RefType        string
	SourcePostID   int64
	SourceRemoteID string
	WebsiteURL     string
}

// SeedStats counts what a seed batch changed.
type SeedStats struct {
	VideosSeen      int
	VideosNew       int
	VideosResolved  int
	VideosUnresolve int
	VideosNoStream  int
	StreamsMP4      int // seeded rows carrying a progressive MP4 stream
	StreamsHLS      int // seeded rows carrying an HLS stream
	CompanionsNew   int
	RefsNew         int
}

// Add accumulates other into s.
func (s *SeedStats) Add(o SeedStats) {
	s.VideosSeen += o.VideosSeen
	s.VideosNew += o.VideosNew
	s.VideosResolved += o.VideosResolved
	s.VideosUnresolve += o.VideosUnresolve
	s.VideosNoStream += o.VideosNoStream
	s.StreamsMP4 += o.StreamsMP4
	s.StreamsHLS += o.StreamsHLS
	s.CompanionsNew += o.CompanionsNew
	s.RefsNew += o.RefsNew
}

// Stream types recorded in videos.stream_type.
const (
	StreamTypeMP4 = "mp4"
	StreamTypeHLS = "hls"
)

// NormalizeStreamType returns "hls" for an explicit HLS type or an .m3u8 URL,
// otherwise "mp4" (the v1 default).
func NormalizeStreamType(streamType, streamURL string) string {
	switch strings.ToLower(strings.TrimSpace(streamType)) {
	case "hls", "ts", "m3u8":
		return StreamTypeHLS
	case "mp4":
		return StreamTypeMP4
	}
	if IsHLSURL(streamURL) {
		return StreamTypeHLS
	}
	return StreamTypeMP4
}

// IsHLSURL reports whether a URL's path ends in .m3u8.
func IsHLSURL(raw string) bool {
	p := strings.TrimSpace(raw)
	if i := strings.IndexAny(p, "?#"); i >= 0 {
		p = p[:i]
	}
	return strings.HasSuffix(strings.ToLower(p), ".m3u8")
}

// IsHLS reports whether a stored row is an HLS stream: stream_type "hls" or
// an .m3u8 stream URL (whatever stream_type says).
func IsHLS(streamType, streamURL string) bool {
	return NormalizeStreamType(streamType, "") == StreamTypeHLS || IsHLSURL(streamURL)
}

// Shared SQL predicates for the video upsert (?21 = canonical flag).
const (
	seedStreamUpd     = `(videos.status IN ('pending', 'failed', 'unresolved') AND excluded.stream_url != '' AND (?21 = 1 OR videos.stream_url = ''))`
	seedStreamChanged = `(videos.status = 'failed' AND ` + seedStreamUpd + ` AND excluded.stream_url != videos.stream_url)`
)

func seedMetaCol(col string) string {
	return fmt.Sprintf(`%[1]s = CASE WHEN ?21 = 1 AND COALESCE(excluded.%[1]s, '') != '' THEN excluded.%[1]s ELSE COALESCE(NULLIF(videos.%[1]s, ''), excluded.%[1]s) END`, col)
}

func seedMetaIntCol(col string) string {
	return fmt.Sprintf(`%[1]s = CASE WHEN ?21 = 1 AND COALESCE(excluded.%[1]s, 0) != 0 THEN excluded.%[1]s ELSE COALESCE(NULLIF(videos.%[1]s, 0), excluded.%[1]s) END`, col)
}

func seedStreamCol(col string) string {
	return fmt.Sprintf(`%[1]s = CASE WHEN %[2]s THEN excluded.%[1]s ELSE videos.%[1]s END`, col, seedStreamUpd)
}

var videoUpsertSQL = `
INSERT INTO videos (
    remote_id, video_type, title, description, duration_ms, canonical_website, canonical_url,
    stream_url, stream_width, stream_height, stream_bitrate, declared_size, pool_rel, status,
    raw_metadata, rmt_created, rmt_published, rmt_modified, created_at, updated_at, permanent, error, stream_type
) VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11, ?12, ?13, ?14, ?15, ?16, ?17, ?18, ?19, ?20, ?22, ?23, ?24)
ON CONFLICT(remote_id) DO UPDATE SET
    ` + strings.Join([]string{
	seedMetaCol("video_type"),
	seedMetaCol("title"),
	seedMetaCol("description"),
	seedMetaIntCol("duration_ms"),
	seedMetaCol("canonical_website"),
	seedMetaCol("canonical_url"),
	seedMetaCol("raw_metadata"),
	`status = CASE
        WHEN videos.status = 'unresolved' AND ` + seedStreamUpd + ` THEN 'pending'
        WHEN videos.status = 'unresolved' AND ?22 = 1 THEN 'failed'
        WHEN ` + seedStreamChanged + ` THEN 'pending'
        ELSE videos.status END`,
	`permanent = CASE WHEN ` + seedStreamChanged + ` THEN 0 WHEN videos.status = 'unresolved' AND ?22 = 1 THEN 1 ELSE videos.permanent END`,
	`attempts = CASE WHEN ` + seedStreamChanged + ` THEN 0 ELSE videos.attempts END`,
	`error = CASE WHEN ` + seedStreamChanged + ` THEN NULL WHEN videos.status = 'unresolved' AND ?22 = 1 THEN ?23 ELSE videos.error END`,
	`http_status = CASE WHEN ` + seedStreamChanged + ` THEN NULL ELSE videos.http_status END`,
	seedStreamCol("stream_width"),
	seedStreamCol("stream_height"),
	seedStreamCol("stream_bitrate"),
	seedStreamCol("declared_size"),
	seedStreamCol("stream_type"),
	seedStreamCol("stream_url"),
	`pool_rel = CASE WHEN videos.status IN ('pending', 'failed', 'unresolved') AND excluded.pool_rel != '' THEN excluded.pool_rel ELSE videos.pool_rel END`,
	`rmt_created = COALESCE(NULLIF(videos.rmt_created, ''), excluded.rmt_created)`,
	`rmt_published = COALESCE(NULLIF(videos.rmt_published, ''), excluded.rmt_published)`,
	`rmt_modified = CASE
        WHEN COALESCE(excluded.rmt_modified, '') != '' AND (videos.rmt_modified IS NULL OR excluded.rmt_modified > videos.rmt_modified)
        THEN excluded.rmt_modified ELSE videos.rmt_modified END`,
	`updated_at = excluded.updated_at`,
}, ",\n    ")

// UpsertSeedBatch idempotently upserts videos, companions, and references in one
// transaction. It NEVER resets completed (or in-progress) download state:
//   - stream/pool fields only change while a video is pending, failed, or unresolved;
//   - a failed video is re-queued (attempts/permanent cleared) only if its stream URL changed;
//   - an unresolved video becomes pending once a stream URL is seeded;
//   - completed companions keep their URL; stale not-yet-downloaded companions are
//     pruned on canonical reseeds; the metadata sidecar is re-queued when a completed
//     video's canonical metadata changes.
func (s *Store) UpsertSeedBatch(items []SeedVideo) (SeedStats, error) {
	var stats SeedStats
	if len(items) == 0 {
		return stats, nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return stats, fmt.Errorf("begin seed tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	checkVideo, err := tx.Prepare(`SELECT status, COALESCE(raw_metadata, ''), COALESCE(stream_url, '') FROM videos WHERE remote_id = ?`)
	if err != nil {
		return stats, err
	}
	defer checkVideo.Close()

	videoStmt, err := tx.Prepare(videoUpsertSQL)
	if err != nil {
		return stats, fmt.Errorf("prepare video upsert: %w", err)
	}
	defer videoStmt.Close()

	checkComp, err := tx.Prepare(`SELECT 1 FROM companions WHERE remote_id = ? AND pool_rel = ?`)
	if err != nil {
		return stats, err
	}
	defer checkComp.Close()

	compStmt, err := tx.Prepare(`
INSERT INTO companions (remote_id, kind, lang, url, pool_rel, status, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, 'pending', ?, ?)
ON CONFLICT(remote_id, pool_rel) DO UPDATE SET
    kind       = excluded.kind,
    lang       = CASE WHEN excluded.lang != '' THEN excluded.lang ELSE companions.lang END,
    status     = CASE WHEN companions.status = 'failed' AND excluded.url != '' AND excluded.url != companions.url THEN 'pending' ELSE companions.status END,
    permanent  = CASE WHEN companions.status = 'failed' AND excluded.url != '' AND excluded.url != companions.url THEN 0 ELSE companions.permanent END,
    attempts   = CASE WHEN companions.status = 'failed' AND excluded.url != '' AND excluded.url != companions.url THEN 0 ELSE companions.attempts END,
    url        = CASE WHEN companions.status IN ('pending', 'failed') AND excluded.url != '' THEN excluded.url ELSE companions.url END,
    updated_at = excluded.updated_at
`)
	if err != nil {
		return stats, fmt.Errorf("prepare companion upsert: %w", err)
	}
	defer compStmt.Close()

	requeueMeta, err := tx.Prepare(`
UPDATE companions SET status = 'pending', updated_at = ?
WHERE remote_id = ? AND kind = 'metadata' AND status = 'completed'
`)
	if err != nil {
		return stats, err
	}
	defer requeueMeta.Close()

	checkRef, err := tx.Prepare(`
SELECT 1 FROM video_refs
WHERE remote_id = ? AND site_slug = ? AND ref_type = ? AND source_post_id = ? AND source_remote_id = ?
`)
	if err != nil {
		return stats, err
	}
	defer checkRef.Close()

	refStmt, err := tx.Prepare(`
INSERT INTO video_refs (remote_id, blog_id, site_slug, ref_type, source_post_id, source_remote_id, website_url, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(remote_id, site_slug, ref_type, source_post_id, source_remote_id) DO UPDATE SET
    blog_id     = CASE WHEN excluded.blog_id > 0 THEN excluded.blog_id ELSE video_refs.blog_id END,
    website_url = COALESCE(NULLIF(excluded.website_url, ''), video_refs.website_url),
    updated_at  = excluded.updated_at
`)
	if err != nil {
		return stats, fmt.Errorf("prepare ref upsert: %w", err)
	}
	defer refStmt.Close()

	now := nowUTC()
	for _, it := range items {
		if strings.TrimSpace(it.RemoteID) == "" || strings.TrimSpace(it.PoolRel) == "" {
			return stats, fmt.Errorf("seed video requires remote_id and pool_rel (remote_id=%q)", it.RemoteID)
		}
		stats.VideosSeen++

		var prevStatus, prevRaw, prevStream string
		existed := true
		switch err := checkVideo.QueryRow(it.RemoteID).Scan(&prevStatus, &prevRaw, &prevStream); err {
		case nil:
		case sql.ErrNoRows:
			existed = false
		default:
			return stats, fmt.Errorf("check video %s: %w", it.RemoteID, err)
		}

		streamURL := strings.TrimSpace(it.StreamURL)
		status := StatusPending
		if it.Unresolved || streamURL == "" {
			status = StatusUnresolved
			streamURL = ""
		}
		canonical := 0
		if it.Canonical && !it.Unresolved {
			canonical = 1
		}
		noStream := 0
		var noStreamErr any
		if streamURL == "" && !it.Unresolved && strings.TrimSpace(it.NoStreamReason) != "" {
			status = StatusFailed
			noStream = 1
			noStreamErr = strings.TrimSpace(it.NoStreamReason)
		}

		streamType := NormalizeStreamType(it.StreamType, streamURL)

		if _, err := videoStmt.Exec(
			it.RemoteID, nullIfEmpty(it.VideoType), nullIfEmpty(it.Title), nullIfEmpty(it.Description),
			nullIfZero(it.DurationMS), nullIfEmpty(strings.ToLower(it.CanonicalWebsite)), nullIfEmpty(it.CanonicalURL),
			streamURL, nullIfZero(it.StreamWidth), nullIfZero(it.StreamHeight), nullIfZero(it.StreamBitrate),
			nullIfZero(it.DeclaredSize), it.PoolRel, status,
			nullIfEmpty(it.RawMetadata), nullIfEmpty(it.RmtCreated), nullIfEmpty(it.RmtPublished), nullIfEmpty(it.RmtModified),
			now, now, canonical, noStream, noStreamErr, streamType,
		); err != nil {
			return stats, fmt.Errorf("upsert video %s: %w", it.RemoteID, err)
		}

		if streamURL != "" {
			if streamType == StreamTypeHLS {
				stats.StreamsHLS++
			} else {
				stats.StreamsMP4++
			}
		}

		switch {
		case !existed:
			stats.VideosNew++
			if status == StatusUnresolved {
				stats.VideosUnresolve++
			}
			if noStream == 1 {
				stats.VideosNoStream++
			}
		case prevStatus == StatusUnresolved && streamURL != "":
			stats.VideosResolved++
		}

		if existed && canonical == 1 && prevStatus == StatusCompleted &&
			it.RawMetadata != "" && it.RawMetadata != prevRaw {
			if _, err := requeueMeta.Exec(now, it.RemoteID); err != nil {
				return stats, fmt.Errorf("requeue sidecar %s: %w", it.RemoteID, err)
			}
		}

		if status == StatusPending {
			var keepRels []string
			for _, c := range it.Companions {
				if c.PoolRel == "" || c.Kind == "" {
					continue
				}
				keepRels = append(keepRels, c.PoolRel)
				var dummy int
				compExisted := checkComp.QueryRow(it.RemoteID, c.PoolRel).Scan(&dummy) == nil
				if _, err := compStmt.Exec(it.RemoteID, c.Kind, c.Lang, strings.TrimSpace(c.URL), c.PoolRel, now, now); err != nil {
					return stats, fmt.Errorf("upsert companion %s %s: %w", it.RemoteID, c.PoolRel, err)
				}
				if !compExisted {
					stats.CompanionsNew++
				}
			}
			if canonical == 1 {
				q := `DELETE FROM companions
WHERE remote_id = ? AND kind IN ('thumbnail', 'subtitle') AND status IN ('pending', 'failed')`
				args := []any{it.RemoteID}
				if len(keepRels) > 0 {
					q += fmt.Sprintf(` AND pool_rel NOT IN (%s)`, placeholders(len(keepRels)))
					args = append(args, strArgs(keepRels)...)
				}
				if _, err := tx.Exec(q, args...); err != nil {
					return stats, fmt.Errorf("prune stale companions %s: %w", it.RemoteID, err)
				}
			}
		}

		for _, r := range it.Refs {
			if strings.TrimSpace(r.RefType) == "" {
				continue
			}
			slug := strings.ToLower(strings.TrimSpace(r.SiteSlug))
			var dummy int
			refExisted := checkRef.QueryRow(it.RemoteID, slug, r.RefType, r.SourcePostID, r.SourceRemoteID).Scan(&dummy) == nil
			if _, err := refStmt.Exec(it.RemoteID, r.BlogID, slug, r.RefType, r.SourcePostID, r.SourceRemoteID,
				nullIfEmpty(r.WebsiteURL), now, now); err != nil {
				return stats, fmt.Errorf("upsert ref %s (%s/%s): %w", it.RemoteID, slug, r.RefType, err)
			}
			if !refExisted {
				stats.RefsNew++
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return stats, fmt.Errorf("commit seed tx: %w", err)
	}
	return stats, nil
}
