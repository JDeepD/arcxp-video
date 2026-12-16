package store

import (
	"context"
	"fmt"
	"strings"
)

// ExportQuery selects videos for export.
type ExportQuery struct {
	Filter   Filter
	Statuses []string // nil = all statuses
	Since    string   // normalized UTC RFC3339; matches COALESCE(downloaded_at, updated_at) >= Since
}

// ExportVideo is one video with its companions and references.
type ExportVideo struct {
	RemoteID         string
	VideoType        string
	Title            string
	Description      string
	DurationMS       int64
	CanonicalWebsite string
	CanonicalURL     string
	StreamURL        string
	StreamType       string
	StreamWidth      int
	StreamHeight     int
	StreamBitrate    int
	DeclaredSize     int64
	PoolRel          string
	Status           string
	Permanent        bool
	Attempts         int
	HTTPStatus       int
	Error            string
	MimeType         string
	FileSize         int64
	ETag             string
	SHA256           string
	MD5              string
	RmtCreated       string
	RmtPublished     string
	RmtModified      string
	DownloadedAt     string
	CreatedAt        string
	UpdatedAt        string
	Companions       []ExportCompanion
	Refs             []RefRow
}

// ExportCompanion is one companion row.
type ExportCompanion struct {
	ID           int64
	Kind         string
	Lang         string
	URL          string
	PoolRel      string
	Status       string
	Permanent    bool
	HTTPStatus   int
	Error        string
	MimeType     string
	FileSize     int64
	SHA256       string
	MD5          string
	DownloadedAt string
}

// StreamExport pages through matching videos in (created_at, remote_id) order,
// loading companions and refs per page, and calls fn for each video.
func (s *Store) StreamExport(ctx context.Context, q ExportQuery, fn func(ExportVideo) error) (int64, error) {
	var count int64
	var cursor Cursor
	const page = 500
	for {
		if err := ctx.Err(); err != nil {
			return count, err
		}
		where := []string{}
		var args []any
		if len(q.Statuses) > 0 {
			where = append(where, fmt.Sprintf(`v.status IN (%s)`, placeholders(len(q.Statuses))))
			args = append(args, strArgs(q.Statuses)...)
		}
		if strings.TrimSpace(q.Since) != "" {
			where = append(where, `COALESCE(v.downloaded_at, v.updated_at) >= ?`)
			args = append(args, q.Since)
		}
		if c, a := cursor.clause("v"); c != "" {
			where = append(where, c)
			args = append(args, a...)
		}
		if c, a := q.Filter.clause("v"); c != "" {
			where = append(where, c)
			args = append(args, a...)
		}
		args = append(args, page)
		rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
SELECT v.remote_id, COALESCE(v.video_type, ''), COALESCE(v.title, ''), COALESCE(v.description, ''),
       COALESCE(v.duration_ms, 0), COALESCE(v.canonical_website, ''), COALESCE(v.canonical_url, ''),
       v.stream_url, v.stream_type, COALESCE(v.stream_width, 0), COALESCE(v.stream_height, 0), COALESCE(v.stream_bitrate, 0),
       COALESCE(v.declared_size, 0), v.pool_rel, v.status, v.permanent, v.attempts, COALESCE(v.http_status, 0),
       COALESCE(v.error, ''), COALESCE(v.mime_type, ''), COALESCE(v.file_size, 0), COALESCE(v.etag, ''),
       COALESCE(v.sha256, ''), COALESCE(v.md5, ''), COALESCE(v.rmt_created, ''), COALESCE(v.rmt_published, ''),
       COALESCE(v.rmt_modified, ''), COALESCE(v.downloaded_at, ''), v.created_at, v.updated_at
FROM videos v WHERE %s
ORDER BY v.created_at ASC, v.remote_id ASC LIMIT ?`, joinWhere(where)), args...)
		if err != nil {
			return count, fmt.Errorf("export query: %w", err)
		}
		var batch []ExportVideo
		for rows.Next() {
			var v ExportVideo
			var perm int
			if err := rows.Scan(&v.RemoteID, &v.VideoType, &v.Title, &v.Description, &v.DurationMS, &v.CanonicalWebsite,
				&v.CanonicalURL, &v.StreamURL, &v.StreamType, &v.StreamWidth, &v.StreamHeight, &v.StreamBitrate, &v.DeclaredSize,
				&v.PoolRel, &v.Status, &perm, &v.Attempts, &v.HTTPStatus, &v.Error, &v.MimeType, &v.FileSize, &v.ETag,
				&v.SHA256, &v.MD5, &v.RmtCreated, &v.RmtPublished, &v.RmtModified, &v.DownloadedAt, &v.CreatedAt, &v.UpdatedAt); err != nil {
				rows.Close()
				return count, err
			}
			v.Permanent = perm != 0
			batch = append(batch, v)
		}
		if err := rows.Close(); err != nil {
			return count, err
		}
		if err := rows.Err(); err != nil {
			return count, err
		}
		if len(batch) == 0 {
			return count, nil
		}

		ids := make([]any, len(batch))
		idx := make(map[string]int, len(batch))
		for i, v := range batch {
			ids[i] = v.RemoteID
			idx[v.RemoteID] = i
		}
		crow, err := s.db.QueryContext(ctx, fmt.Sprintf(`
SELECT remote_id, id, kind, lang, url, pool_rel, status, permanent, COALESCE(http_status, 0), COALESCE(error, ''),
       COALESCE(mime_type, ''), COALESCE(file_size, 0), COALESCE(sha256, ''), COALESCE(md5, ''), COALESCE(downloaded_at, '')
FROM companions WHERE remote_id IN (%s) ORDER BY remote_id, id`, placeholders(len(ids))), ids...)
		if err != nil {
			return count, fmt.Errorf("export companions: %w", err)
		}
		for crow.Next() {
			var rid string
			var c ExportCompanion
			var perm int
			if err := crow.Scan(&rid, &c.ID, &c.Kind, &c.Lang, &c.URL, &c.PoolRel, &c.Status, &perm, &c.HTTPStatus, &c.Error,
				&c.MimeType, &c.FileSize, &c.SHA256, &c.MD5, &c.DownloadedAt); err != nil {
				crow.Close()
				return count, err
			}
			c.Permanent = perm != 0
			if i, ok := idx[rid]; ok {
				batch[i].Companions = append(batch[i].Companions, c)
			}
		}
		if err := crow.Close(); err != nil {
			return count, err
		}
		refs, err := loadRefs(s.db, ids)
		if err != nil {
			return count, err
		}
		for rid, rr := range refs {
			if i, ok := idx[rid]; ok {
				batch[i].Refs = rr
			}
		}
		for _, v := range batch {
			if err := fn(v); err != nil {
				return count, err
			}
			count++
		}
		last := batch[len(batch)-1]
		cursor = Cursor{CreatedAt: last.CreatedAt, RemoteID: last.RemoteID}
		if len(batch) < page {
			return count, nil
		}
	}
}
