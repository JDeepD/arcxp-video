package store

import (
	"database/sql"
	"fmt"
	"strings"
)

// ClaimOptions controls which videos (and companions) a download run picks up.
type ClaimOptions struct {
	Filter         Filter
	MaxAttempts    int
	RetryFailed    bool // include failed rows with attempts < MaxAttempts
	RetryPermanent bool // with RetryFailed/Force: also include permanent (403/404/410) failures
	Force          bool // also re-download completed rows
	// CompanionsOnly claims completed videos that still have claimable companions
	// without touching the video row's status.
	CompanionsOnly bool
	// Kinds limits which companion kinds are considered (nil = all kinds).
	Kinds []string
}

// VideoMeta carries the video fields needed to build the metadata sidecar.
type VideoMeta struct {
	VideoType        string
	Title            string
	Description      string
	DurationMS       int64
	CanonicalWebsite string
	CanonicalURL     string
	StreamWidth      int
	StreamHeight     int
	StreamBitrate    int
	RawMetadata      string
	RmtCreated       string
	RmtPublished     string
	RmtModified      string
}

// DownloadJob is a claimed video plus its companions and references.
type DownloadJob struct {
	RemoteID     string
	StreamURL    string
	StreamType   string // mp4 or hls
	PoolRel      string
	PrevStatus   string
	CreatedAt    string
	Attempts     int
	DeclaredSize int64
	FileSize     int64
	ETag         string
	SHA256       string
	MD5          string
	MimeType     string
	Meta         VideoMeta
	Companions   []CompanionJob
	Refs         []RefRow
}

// CompanionJob is one companion row attached to a claimed video.
type CompanionJob struct {
	ID        int64
	Kind      string
	Lang      string
	URL       string
	PoolRel   string
	Status    string
	Permanent bool
	Attempts  int
	FileSize  int64
	SHA256    string
	MD5       string
	MimeType  string
}

// Claimable reports whether a companion should be (re)fetched under opts.
func (c CompanionJob) Claimable(opts ClaimOptions) bool {
	if !kindAllowed(opts.Kinds, c.Kind) {
		return false
	}
	switch c.Status {
	case StatusPending, StatusInProgress:
		return true
	case StatusCompleted:
		return opts.Force
	case StatusFailed:
		if c.Permanent && !opts.RetryPermanent {
			return false
		}
		if opts.Force {
			return true
		}
		return opts.RetryFailed && (opts.MaxAttempts <= 0 || c.Attempts < opts.MaxAttempts)
	}
	return false
}

func kindAllowed(kinds []string, kind string) bool {
	if len(kinds) == 0 {
		return true
	}
	for _, k := range kinds {
		if k == kind {
			return true
		}
	}
	return false
}

// RefRow is one video_refs row.
type RefRow struct {
	RemoteID       string `json:"-"`
	BlogID         int    `json:"blog_id"`
	SiteSlug       string `json:"site_slug"`
	RefType        string `json:"ref_type"`
	SourcePostID   int64  `json:"source_post_id,omitempty"`
	SourceRemoteID string `json:"source_remote_id,omitempty"`
	WebsiteURL     string `json:"website_url,omitempty"`
}

// RequeueInProgress resets videos left in_progress by an interrupted run.
func (s *Store) RequeueInProgress() (int64, error) {
	res, err := s.db.Exec(`UPDATE videos SET status = 'pending', updated_at = ? WHERE status = 'in_progress'`, nowUTC())
	if err != nil {
		return 0, fmt.Errorf("requeue in_progress videos: %w", err)
	}
	n, _ := res.RowsAffected()
	if _, err := s.db.Exec(`UPDATE companions SET status = 'pending', updated_at = ? WHERE status = 'in_progress'`, nowUTC()); err != nil {
		return n, fmt.Errorf("requeue in_progress companions: %w", err)
	}
	return n, nil
}

const videoJobCols = `v.remote_id, v.stream_url, v.stream_type, v.pool_rel, v.status, v.created_at, v.attempts,
       COALESCE(v.declared_size, 0), COALESCE(v.file_size, 0), COALESCE(v.etag, ''),
       COALESCE(v.sha256, ''), COALESCE(v.md5, ''), COALESCE(v.mime_type, ''),
       COALESCE(v.video_type, ''), COALESCE(v.title, ''), COALESCE(v.description, ''),
       COALESCE(v.duration_ms, 0), COALESCE(v.canonical_website, ''), COALESCE(v.canonical_url, ''),
       COALESCE(v.stream_width, 0), COALESCE(v.stream_height, 0), COALESCE(v.stream_bitrate, 0),
       COALESCE(v.raw_metadata, ''), COALESCE(v.rmt_created, ''), COALESCE(v.rmt_published, ''),
       COALESCE(v.rmt_modified, '')`

func scanVideoJob(scan func(...any) error) (DownloadJob, error) {
	var j DownloadJob
	err := scan(&j.RemoteID, &j.StreamURL, &j.StreamType, &j.PoolRel, &j.PrevStatus, &j.CreatedAt, &j.Attempts,
		&j.DeclaredSize, &j.FileSize, &j.ETag, &j.SHA256, &j.MD5, &j.MimeType,
		&j.Meta.VideoType, &j.Meta.Title, &j.Meta.Description, &j.Meta.DurationMS,
		&j.Meta.CanonicalWebsite, &j.Meta.CanonicalURL, &j.Meta.StreamWidth, &j.Meta.StreamHeight,
		&j.Meta.StreamBitrate, &j.Meta.RawMetadata, &j.Meta.RmtCreated, &j.Meta.RmtPublished, &j.Meta.RmtModified)
	return j, err
}

// IsHLS reports whether the claimed video is an HLS stream.
func (j DownloadJob) IsHLS() bool { return IsHLS(j.StreamType, j.StreamURL) }

// buildClaimQuery returns the SELECT for the next claim batch.
func buildClaimQuery(opts ClaimOptions, cursor Cursor, limit int) (string, []any) {
	where, args := buildClaimWhere(opts, cursor)
	q := fmt.Sprintf(`
SELECT %s
FROM videos v
WHERE %s
ORDER BY v.created_at ASC, v.remote_id ASC
LIMIT ?`, videoJobCols, joinWhere(where))
	args = append(args, limit)
	return q, args
}

// hlsPredicate matches HLS rows (stream_type 'hls' or an .m3u8 stream URL).
const hlsPredicate = `(v.stream_type = 'hls' OR lower(v.stream_url) LIKE '%.m3u8' OR lower(v.stream_url) LIKE '%.m3u8?%' OR lower(v.stream_url) LIKE '%.m3u8#%')`

// CountClaimableHLS counts HLS videos a non-companions download run under opts
// would claim (used to require ffmpeg before any work starts).
func (s *Store) CountClaimableHLS(opts ClaimOptions) (int64, error) {
	opts.CompanionsOnly = false
	where, args := buildClaimWhere(opts, Cursor{})
	where = append(where, hlsPredicate)
	var n int64
	if err := s.db.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM videos v WHERE %s`, joinWhere(where)), args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("count claimable HLS videos: %w", err)
	}
	return n, nil
}

// buildClaimWhere returns the WHERE predicates and args selecting claimable videos.
func buildClaimWhere(opts ClaimOptions, cursor Cursor) ([]string, []any) {
	var where []string
	var args []any

	if opts.CompanionsOnly {
		where = append(where, `v.status = 'completed'`)
		compWhere := []string{`c.remote_id = v.remote_id`}
		var compArgs []any
		if len(opts.Kinds) > 0 {
			compWhere = append(compWhere, fmt.Sprintf(`c.kind IN (%s)`, placeholders(len(opts.Kinds))))
			compArgs = append(compArgs, strArgs(opts.Kinds)...)
		}
		var states []string
		states = append(states, `c.status IN ('pending', 'in_progress')`)
		if opts.Force {
			states = append(states, `c.status = 'completed'`)
		}
		if opts.Force || opts.RetryFailed {
			st := `(c.status = 'failed' AND (c.permanent = 0 OR ? = 1)`
			compArgs = append(compArgs, boolInt(opts.RetryPermanent))
			if !opts.Force && opts.MaxAttempts > 0 {
				st += ` AND c.attempts < ?`
				compArgs = append(compArgs, opts.MaxAttempts)
			}
			states = append(states, st+`)`)
		}
		compWhere = append(compWhere, "("+strings.Join(states, " OR ")+")")
		where = append(where, fmt.Sprintf(`EXISTS (SELECT 1 FROM companions c WHERE %s)`, strings.Join(compWhere, " AND ")))
		args = append(args, compArgs...)
	} else {
		where = append(where, `v.stream_url != ''`)
		var states []string
		states = append(states, `v.status = 'pending'`)
		if opts.Force {
			states = append(states, `v.status = 'completed'`)
		}
		if opts.Force || opts.RetryFailed {
			st := `(v.status = 'failed' AND (v.permanent = 0 OR ? = 1)`
			args = append(args, boolInt(opts.RetryPermanent))
			if !opts.Force && opts.MaxAttempts > 0 {
				st += ` AND v.attempts < ?`
				args = append(args, opts.MaxAttempts)
			}
			states = append(states, st+`)`)
		}
		// +v.status keeps SQLite on idx_videos_order for multi-status scans.
		if len(states) == 1 {
			where = append(where, states[0])
		} else {
			where = append(where, "("+strings.ReplaceAll(strings.Join(states, " OR "), "v.status", "+v.status")+")")
		}
	}

	if c, a := cursor.clause("v"); c != "" {
		where = append(where, c)
		args = append(args, a...)
	}
	if c, a := opts.Filter.clause("v"); c != "" {
		where = append(where, c)
		args = append(args, a...)
	}
	return where, args
}

// ClaimDownloadBatch claims the next batch of videos in (created_at, remote_id)
// order after cursor, marks them in_progress (unless CompanionsOnly), and loads
// their companions and references.
func (s *Store) ClaimDownloadBatch(opts ClaimOptions, cursor Cursor, limit int) ([]DownloadJob, error) {
	if limit <= 0 {
		limit = 200
	}
	q, args := buildClaimQuery(opts, cursor, limit)

	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("begin claim tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("query claim batch: %w", err)
	}
	var jobs []DownloadJob
	for rows.Next() {
		j, err := scanVideoJob(rows.Scan)
		if err != nil {
			rows.Close()
			return nil, err
		}
		jobs = append(jobs, j)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(jobs) == 0 {
		return nil, nil
	}

	ids := make([]any, len(jobs))
	idx := make(map[string]int, len(jobs))
	for i, j := range jobs {
		ids[i] = j.RemoteID
		idx[j.RemoteID] = i
	}

	compRows, err := tx.Query(fmt.Sprintf(`
SELECT remote_id, id, kind, lang, url, pool_rel, status, permanent, attempts,
       COALESCE(file_size, 0), COALESCE(sha256, ''), COALESCE(md5, ''), COALESCE(mime_type, '')
FROM companions WHERE remote_id IN (%s) ORDER BY remote_id, id`, placeholders(len(ids))), ids...)
	if err != nil {
		return nil, fmt.Errorf("load companions: %w", err)
	}
	for compRows.Next() {
		var rid string
		var c CompanionJob
		var perm int
		if err := compRows.Scan(&rid, &c.ID, &c.Kind, &c.Lang, &c.URL, &c.PoolRel, &c.Status, &perm, &c.Attempts,
			&c.FileSize, &c.SHA256, &c.MD5, &c.MimeType); err != nil {
			compRows.Close()
			return nil, err
		}
		c.Permanent = perm != 0
		if i, ok := idx[rid]; ok {
			jobs[i].Companions = append(jobs[i].Companions, c)
		}
	}
	if err := compRows.Close(); err != nil {
		return nil, err
	}

	refs, err := loadRefs(tx, ids)
	if err != nil {
		return nil, err
	}
	for rid, rr := range refs {
		if i, ok := idx[rid]; ok {
			jobs[i].Refs = rr
		}
	}

	if !opts.CompanionsOnly {
		updStmt, err := tx.Prepare(`UPDATE videos SET status = 'in_progress', updated_at = ? WHERE remote_id = ?`)
		if err != nil {
			return nil, err
		}
		defer updStmt.Close()
		now := nowUTC()
		for _, j := range jobs {
			if _, err := updStmt.Exec(now, j.RemoteID); err != nil {
				return nil, fmt.Errorf("mark in_progress %s: %w", j.RemoteID, err)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit claim tx: %w", err)
	}
	return jobs, nil
}

// loadRefs loads video_refs for the given remote IDs grouped by remote_id.
func loadRefs(q interface {
	Query(string, ...any) (*sql.Rows, error)
}, ids []any) (map[string][]RefRow, error) {
	out := make(map[string][]RefRow)
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.Query(fmt.Sprintf(`
SELECT remote_id, blog_id, site_slug, ref_type, source_post_id, source_remote_id, COALESCE(website_url, '')
FROM video_refs WHERE remote_id IN (%s) ORDER BY remote_id, id`, placeholders(len(ids))), ids...)
	if err != nil {
		return nil, fmt.Errorf("load refs: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var r RefRow
		if err := rows.Scan(&r.RemoteID, &r.BlogID, &r.SiteSlug, &r.RefType, &r.SourcePostID, &r.SourceRemoteID, &r.WebsiteURL); err != nil {
			return nil, err
		}
		out[r.RemoteID] = append(out[r.RemoteID], r)
	}
	return out, rows.Err()
}

// DownloadResult records the outcome of processing one claimed video.
type DownloadResult struct {
	RemoteID string
	// VideoTouched is false for companions-only results (video row untouched).
	VideoTouched  bool
	Status        string // completed | failed | pending (restored on shutdown)
	Permanent     bool
	HTTPStatus    int
	FileSize      int64
	MimeType      string
	ETag          string
	SHA256        string
	MD5           string
	ErrMsg        string
	IncAttempt    bool
	ClearETag     bool // HLS remux output has no origin ETag: drop any stale one
	RestoreStatus bool // only restore status + updated_at
	Companions    []CompanionResult
}

// CompanionResult records the outcome of one companion download or sidecar write.
type CompanionResult struct {
	ID         int64
	Status     string
	Permanent  bool
	HTTPStatus int
	FileSize   int64
	MimeType   string
	ETag       string
	SHA256     string
	MD5        string
	ErrMsg     string
	IncAttempt bool
}

// ApplyDownloadResults persists a batch of video and companion outcomes in one transaction.
func (s *Store) ApplyDownloadResults(results []DownloadResult) error {
	if len(results) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin result tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmtCompleted, err := tx.Prepare(`
UPDATE videos
SET status = 'completed',
    permanent = 0,
    attempts = attempts + ?,
    http_status = COALESCE(NULLIF(?, 0), http_status),
    file_size = ?,
    mime_type = COALESCE(NULLIF(?, ''), mime_type),
    etag = CASE WHEN ? = 1 THEN NULL ELSE COALESCE(NULLIF(?, ''), etag) END,
    sha256 = COALESCE(NULLIF(?, ''), sha256),
    md5 = COALESCE(NULLIF(?, ''), md5),
    error = NULL,
    downloaded_at = ?,
    updated_at = ?
WHERE remote_id = ?`)
	if err != nil {
		return err
	}
	defer stmtCompleted.Close()

	stmtFailed, err := tx.Prepare(`
UPDATE videos
SET status = 'failed',
    permanent = ?,
    attempts = attempts + ?,
    http_status = COALESCE(NULLIF(?, 0), http_status),
    error = ?,
    updated_at = ?
WHERE remote_id = ?`)
	if err != nil {
		return err
	}
	defer stmtFailed.Close()

	stmtRestore, err := tx.Prepare(`UPDATE videos SET status = ?, updated_at = ? WHERE remote_id = ? AND status = 'in_progress'`)
	if err != nil {
		return err
	}
	defer stmtRestore.Close()

	compCompleted, err := tx.Prepare(`
UPDATE companions
SET status = 'completed',
    permanent = 0,
    attempts = attempts + ?,
    http_status = COALESCE(NULLIF(?, 0), http_status),
    file_size = ?,
    mime_type = COALESCE(NULLIF(?, ''), mime_type),
    etag = COALESCE(NULLIF(?, ''), etag),
    sha256 = ?,
    md5 = ?,
    error = NULL,
    downloaded_at = ?,
    updated_at = ?
WHERE id = ?`)
	if err != nil {
		return err
	}
	defer compCompleted.Close()

	compFailed, err := tx.Prepare(`
UPDATE companions
SET status = 'failed',
    permanent = ?,
    attempts = attempts + ?,
    http_status = COALESCE(NULLIF(?, 0), http_status),
    error = ?,
    updated_at = ?
WHERE id = ?`)
	if err != nil {
		return err
	}
	defer compFailed.Close()

	now := nowUTC()
	for _, r := range results {
		if r.VideoTouched {
			switch {
			case r.RestoreStatus:
				st := r.Status
				if st == "" || st == StatusInProgress {
					st = StatusPending
				}
				if _, err := stmtRestore.Exec(st, now, r.RemoteID); err != nil {
					return fmt.Errorf("restore %s %s: %w", st, r.RemoteID, err)
				}
			case r.Status == StatusCompleted:
				if _, err := stmtCompleted.Exec(boolInt(r.IncAttempt), r.HTTPStatus, r.FileSize, r.MimeType,
					boolInt(r.ClearETag), r.ETag, r.SHA256, r.MD5, now, now, r.RemoteID); err != nil {
					return fmt.Errorf("update completed %s: %w", r.RemoteID, err)
				}
			default:
				if _, err := stmtFailed.Exec(boolInt(r.Permanent), boolInt(r.IncAttempt), r.HTTPStatus,
					nullIfEmpty(r.ErrMsg), now, r.RemoteID); err != nil {
					return fmt.Errorf("update failed %s: %w", r.RemoteID, err)
				}
			}
		}
		for _, c := range r.Companions {
			if c.Status == StatusCompleted {
				if _, err := compCompleted.Exec(boolInt(c.IncAttempt), c.HTTPStatus, c.FileSize, c.MimeType, c.ETag,
					nullIfEmpty(c.SHA256), nullIfEmpty(c.MD5), now, now, c.ID); err != nil {
					return fmt.Errorf("update companion %d: %w", c.ID, err)
				}
			} else {
				if _, err := compFailed.Exec(boolInt(c.Permanent), boolInt(c.IncAttempt), c.HTTPStatus,
					nullIfEmpty(c.ErrMsg), now, c.ID); err != nil {
					return fmt.Errorf("update companion %d: %w", c.ID, err)
				}
			}
		}
	}
	return tx.Commit()
}

// ProbeTarget is one video to HEAD-check.
type ProbeTarget struct {
	RemoteID     string
	StreamURL    string
	StreamType   string
	Status       string
	DeclaredSize int64
	CreatedAt    string
}

// ListProbeTargets lists videos with a stream URL for preflight probing:
// pending and non-permanent failed videos by default, or every video when all is true.
func (s *Store) ListProbeTargets(f Filter, all bool, cursor Cursor, limit int) ([]ProbeTarget, error) {
	if limit <= 0 {
		limit = 1000
	}
	where := []string{`v.stream_url != ''`}
	var args []any
	if !all {
		where = append(where, `(+v.status = 'pending' OR (+v.status = 'failed' AND v.permanent = 0))`)
	}
	if c, a := cursor.clause("v"); c != "" {
		where = append(where, c)
		args = append(args, a...)
	}
	if c, a := f.clause("v"); c != "" {
		where = append(where, c)
		args = append(args, a...)
	}
	args = append(args, limit)
	rows, err := s.db.Query(fmt.Sprintf(`
SELECT v.remote_id, v.stream_url, v.stream_type, v.status, COALESCE(v.declared_size, 0), v.created_at
FROM videos v WHERE %s
ORDER BY v.created_at ASC, v.remote_id ASC LIMIT ?`, joinWhere(where)), args...)
	if err != nil {
		return nil, fmt.Errorf("list probe targets: %w", err)
	}
	defer rows.Close()
	var out []ProbeTarget
	for rows.Next() {
		var p ProbeTarget
		if err := rows.Scan(&p.RemoteID, &p.StreamURL, &p.StreamType, &p.Status, &p.DeclaredSize, &p.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// IsHLS reports whether the probe target is an HLS stream.
func (p ProbeTarget) IsHLS() bool { return IsHLS(p.StreamType, p.StreamURL) }

// DeadVideo is a permanent failure discovered by probe.
type DeadVideo struct {
	RemoteID   string
	HTTPStatus int
	ErrMsg     string
}

// MarkPermanentFailures marks pending/failed videos as permanently failed.
// Completed and in-progress videos are never touched. Returns rows updated.
func (s *Store) MarkPermanentFailures(items []DeadVideo) (int64, error) {
	if len(items) == 0 {
		return 0, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`
UPDATE videos SET status = 'failed', permanent = 1, http_status = ?, error = ?, updated_at = ?
WHERE remote_id = ? AND status IN ('pending', 'failed')`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	now := nowUTC()
	var total int64
	for _, d := range items {
		res, err := stmt.Exec(nullIfZero(d.HTTPStatus), nullIfEmpty(d.ErrMsg), now, d.RemoteID)
		if err != nil {
			return total, fmt.Errorf("mark dead %s: %w", d.RemoteID, err)
		}
		n, _ := res.RowsAffected()
		total += n
	}
	return total, tx.Commit()
}
