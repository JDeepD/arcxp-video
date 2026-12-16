package store

import (
	"fmt"
)

// StatusSummary is the aggregate progress dashboard.
type StatusSummary struct {
	SchemaVersion string           `json:"schema_version"`
	Videos        VideoCounts      `json:"videos"`
	StreamTypes   []StreamTypeStat `json:"stream_types"`
	Companions    []CompanionStat  `json:"companions"`
	Refs          []RefStat        `json:"refs"`
	Sites         []SiteStatus     `json:"sites"`
}

// VideoCounts breaks down videos by status.
type VideoCounts struct {
	Total                  int64 `json:"total"`
	Pending                int64 `json:"pending"`
	InProgress             int64 `json:"in_progress"`
	Completed              int64 `json:"completed"`
	Failed                 int64 `json:"failed"`
	FailedPermanent        int64 `json:"failed_permanent"`
	FailedTransient        int64 `json:"failed_transient"`
	Unresolved             int64 `json:"unresolved"`
	DownloadedBytes        int64 `json:"downloaded_bytes"`
	DeclaredBytes          int64 `json:"declared_bytes"`
	DeclaredRemainingBytes int64 `json:"declared_remaining_bytes"`
}

// StreamTypeStat breaks down videos that have a stream URL by stream type (mp4 or hls).
type StreamTypeStat struct {
	StreamType      string `json:"stream_type"`
	Total           int64  `json:"total"`
	Pending         int64  `json:"pending"`
	InProgress      int64  `json:"in_progress"`
	Completed       int64  `json:"completed"`
	FailedPermanent int64  `json:"failed_permanent"`
	FailedTransient int64  `json:"failed_transient"`
	DownloadedBytes int64  `json:"downloaded_bytes"`
	DeclaredBytes   int64  `json:"declared_bytes"`
}

// CompanionStat counts companions by kind and status.
type CompanionStat struct {
	Kind      string `json:"kind"`
	Status    string `json:"status"`
	Permanent bool   `json:"permanent,omitempty"`
	Count     int64  `json:"count"`
	Bytes     int64  `json:"bytes"`
}

// RefStat counts references by type.
type RefStat struct {
	RefType string `json:"ref_type"`
	Refs    int64  `json:"refs"`
	Videos  int64  `json:"videos"`
}

// SiteStatus is per-site progress (a video counts once per site referencing it).
type SiteStatus struct {
	BlogID          int    `json:"blog_id"`
	SiteSlug        string `json:"site_slug"`
	Videos          int64  `json:"videos"`
	Pending         int64  `json:"pending"`
	Completed       int64  `json:"completed"`
	FailedPermanent int64  `json:"failed_permanent"`
	FailedTransient int64  `json:"failed_transient"`
	Unresolved      int64  `json:"unresolved"`
	DownloadedBytes int64  `json:"downloaded_bytes"`
}

// GetStatus aggregates progress, optionally scoped by filter.
func (s *Store) GetStatus(f Filter) (StatusSummary, error) {
	var sum StatusSummary
	ver, err := s.GetMeta("schema_version")
	if err != nil {
		return sum, err
	}
	sum.SchemaVersion = ver

	fc, fa := f.clause("v")
	where := joinWhere([]string{fc})

	row := s.db.QueryRow(fmt.Sprintf(`
SELECT COUNT(*),
       COALESCE(SUM(v.status = 'pending'), 0),
       COALESCE(SUM(v.status = 'in_progress'), 0),
       COALESCE(SUM(v.status = 'completed'), 0),
       COALESCE(SUM(v.status = 'failed'), 0),
       COALESCE(SUM(v.status = 'failed' AND v.permanent = 1), 0),
       COALESCE(SUM(v.status = 'failed' AND v.permanent = 0), 0),
       COALESCE(SUM(v.status = 'unresolved'), 0),
       COALESCE(SUM(CASE WHEN v.status = 'completed' THEN COALESCE(v.file_size, 0) ELSE 0 END), 0),
       COALESCE(SUM(COALESCE(v.declared_size, 0)), 0),
       COALESCE(SUM(CASE WHEN v.status IN ('pending', 'in_progress') OR (v.status = 'failed' AND v.permanent = 0)
                         THEN COALESCE(v.declared_size, 0) ELSE 0 END), 0)
FROM videos v WHERE %s`, where), fa...)
	vc := &sum.Videos
	if err := row.Scan(&vc.Total, &vc.Pending, &vc.InProgress, &vc.Completed, &vc.Failed, &vc.FailedPermanent,
		&vc.FailedTransient, &vc.Unresolved, &vc.DownloadedBytes, &vc.DeclaredBytes, &vc.DeclaredRemainingBytes); err != nil {
		return sum, fmt.Errorf("video status: %w", err)
	}

	typeWhere := joinWhere([]string{fc, `v.stream_url != ''`})
	rows, err := s.db.Query(fmt.Sprintf(`
SELECT CASE WHEN %s THEN 'hls' ELSE 'mp4' END AS kind, COUNT(*),
       COALESCE(SUM(v.status = 'pending'), 0),
       COALESCE(SUM(v.status = 'in_progress'), 0),
       COALESCE(SUM(v.status = 'completed'), 0),
       COALESCE(SUM(v.status = 'failed' AND v.permanent = 1), 0),
       COALESCE(SUM(v.status = 'failed' AND v.permanent = 0), 0),
       COALESCE(SUM(CASE WHEN v.status = 'completed' THEN COALESCE(v.file_size, 0) ELSE 0 END), 0),
       COALESCE(SUM(COALESCE(v.declared_size, 0)), 0)
FROM videos v WHERE %s
GROUP BY kind ORDER BY kind`, hlsPredicate, typeWhere), fa...)
	if err != nil {
		return sum, fmt.Errorf("stream type status: %w", err)
	}
	for rows.Next() {
		var ts StreamTypeStat
		if err := rows.Scan(&ts.StreamType, &ts.Total, &ts.Pending, &ts.InProgress, &ts.Completed, &ts.FailedPermanent,
			&ts.FailedTransient, &ts.DownloadedBytes, &ts.DeclaredBytes); err != nil {
			rows.Close()
			return sum, err
		}
		sum.StreamTypes = append(sum.StreamTypes, ts)
	}
	if err := rows.Close(); err != nil {
		return sum, err
	}

	rows, err = s.db.Query(fmt.Sprintf(`
SELECT c.kind, c.status, c.permanent, COUNT(*), COALESCE(SUM(COALESCE(c.file_size, 0)), 0)
FROM companions c JOIN videos v ON v.remote_id = c.remote_id
WHERE %s
GROUP BY c.kind, c.status, c.permanent ORDER BY c.kind, c.status, c.permanent`, where), fa...)
	if err != nil {
		return sum, fmt.Errorf("companion status: %w", err)
	}
	for rows.Next() {
		var cs CompanionStat
		var perm int
		if err := rows.Scan(&cs.Kind, &cs.Status, &perm, &cs.Count, &cs.Bytes); err != nil {
			rows.Close()
			return sum, err
		}
		cs.Permanent = perm != 0
		sum.Companions = append(sum.Companions, cs)
	}
	if err := rows.Close(); err != nil {
		return sum, err
	}

	rows, err = s.db.Query(fmt.Sprintf(`
SELECT r.ref_type, COUNT(*), COUNT(DISTINCT r.remote_id)
FROM video_refs r JOIN videos v ON v.remote_id = r.remote_id
WHERE %s
GROUP BY r.ref_type ORDER BY r.ref_type`, where), fa...)
	if err != nil {
		return sum, fmt.Errorf("ref status: %w", err)
	}
	for rows.Next() {
		var rs RefStat
		if err := rows.Scan(&rs.RefType, &rs.Refs, &rs.Videos); err != nil {
			rows.Close()
			return sum, err
		}
		sum.Refs = append(sum.Refs, rs)
	}
	if err := rows.Close(); err != nil {
		return sum, err
	}

	// Per-site: distinct (site, video) pairs.
	var siteWhere []string
	var siteArgs []any
	if len(f.BlogIDs) > 0 || len(f.SiteSlugs) > 0 {
		var ors []string
		if len(f.BlogIDs) > 0 {
			ors = append(ors, fmt.Sprintf(`r.blog_id IN (%s)`, placeholders(len(f.BlogIDs))))
			siteArgs = append(siteArgs, intArgs(f.BlogIDs)...)
		}
		if len(f.SiteSlugs) > 0 {
			ors = append(ors, fmt.Sprintf(`r.site_slug IN (%s)`, placeholders(len(f.SiteSlugs))))
			siteArgs = append(siteArgs, strArgs(f.SiteSlugs)...)
		}
		siteWhere = append(siteWhere, "("+joinOr(ors)+")")
	}
	rows, err = s.db.Query(fmt.Sprintf(`
WITH sv AS (
    SELECT DISTINCT r.blog_id, r.site_slug, r.remote_id FROM video_refs r WHERE %s
)
SELECT sv.blog_id, sv.site_slug, COUNT(*),
       COALESCE(SUM(v.status IN ('pending', 'in_progress')), 0),
       COALESCE(SUM(v.status = 'completed'), 0),
       COALESCE(SUM(v.status = 'failed' AND v.permanent = 1), 0),
       COALESCE(SUM(v.status = 'failed' AND v.permanent = 0), 0),
       COALESCE(SUM(v.status = 'unresolved'), 0),
       COALESCE(SUM(CASE WHEN v.status = 'completed' THEN COALESCE(v.file_size, 0) ELSE 0 END), 0)
FROM sv JOIN videos v ON v.remote_id = sv.remote_id
GROUP BY sv.blog_id, sv.site_slug
ORDER BY sv.blog_id, sv.site_slug`, joinWhere(siteWhere)), siteArgs...)
	if err != nil {
		return sum, fmt.Errorf("site status: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var ss SiteStatus
		if err := rows.Scan(&ss.BlogID, &ss.SiteSlug, &ss.Videos, &ss.Pending, &ss.Completed, &ss.FailedPermanent,
			&ss.FailedTransient, &ss.Unresolved, &ss.DownloadedBytes); err != nil {
			return sum, err
		}
		sum.Sites = append(sum.Sites, ss)
	}
	return sum, rows.Err()
}

func joinOr(parts []string) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += " OR "
		}
		out += p
	}
	return out
}
