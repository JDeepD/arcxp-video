package store

import (
	"context"
	"fmt"
	"math/rand"
	"strings"
	"time"
)

// Item kinds verified by the verifier ("video" or a companion kind).
const KindVideo = "video"

// VerifyItem is one completed file to verify against videos.db.
type VerifyItem struct {
	Kind        string
	RemoteID    string
	CompanionID int64
	PoolRel     string
	FileSize    int64
	SHA256      string
	MD5         string
	ETag        string
	MimeType    string
	CreatedAt   string
}

// ListCompletedVideosBatch returns up to limit completed videos after cursor in
// (created_at, remote_id) order.
func (s *Store) ListCompletedVideosBatch(ctx context.Context, f Filter, cursor Cursor, limit int) ([]VerifyItem, error) {
	if limit <= 0 {
		limit = 1000
	}
	where := []string{`v.status = 'completed'`}
	var args []any
	if c, a := cursor.clause("v"); c != "" {
		where = append(where, c)
		args = append(args, a...)
	}
	if c, a := f.clause("v"); c != "" {
		where = append(where, c)
		args = append(args, a...)
	}
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
SELECT v.remote_id, v.pool_rel, COALESCE(v.file_size, 0), COALESCE(v.sha256, ''), COALESCE(v.md5, ''),
       COALESCE(v.etag, ''), COALESCE(v.mime_type, ''), v.created_at
FROM videos v WHERE %s
ORDER BY v.created_at ASC, v.remote_id ASC LIMIT ?`, joinWhere(where)), args...)
	if err != nil {
		return nil, fmt.Errorf("list completed videos: %w", err)
	}
	defer rows.Close()
	var out []VerifyItem
	for rows.Next() {
		it := VerifyItem{Kind: KindVideo}
		if err := rows.Scan(&it.RemoteID, &it.PoolRel, &it.FileSize, &it.SHA256, &it.MD5, &it.ETag, &it.MimeType, &it.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// ListCompletedCompanions returns completed companions for the given video IDs.
func (s *Store) ListCompletedCompanions(ctx context.Context, remoteIDs []string) ([]VerifyItem, error) {
	if len(remoteIDs) == 0 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
SELECT c.id, c.remote_id, c.kind, c.pool_rel, COALESCE(c.file_size, 0), COALESCE(c.sha256, ''), COALESCE(c.md5, ''),
       COALESCE(c.etag, ''), COALESCE(c.mime_type, ''), c.created_at
FROM companions c WHERE c.status = 'completed' AND c.remote_id IN (%s)
ORDER BY c.remote_id, c.id`, placeholders(len(remoteIDs))), strArgs(remoteIDs)...)
	if err != nil {
		return nil, fmt.Errorf("list completed companions: %w", err)
	}
	defer rows.Close()
	var out []VerifyItem
	for rows.Next() {
		var it VerifyItem
		if err := rows.Scan(&it.CompanionID, &it.RemoteID, &it.Kind, &it.PoolRel, &it.FileSize, &it.SHA256, &it.MD5,
			&it.ETag, &it.MimeType, &it.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// SampleCompletedVideos returns up to n uniformly sampled completed videos
// (Algorithm R reservoir over the indexed completed stream; O(n) memory).
// seed 0 uses the current time.
func (s *Store) SampleCompletedVideos(ctx context.Context, f Filter, n int, seed int64) ([]VerifyItem, error) {
	if n <= 0 {
		return nil, nil
	}
	if seed == 0 {
		seed = time.Now().UnixNano()
	}
	rng := rand.New(rand.NewSource(seed))
	reservoir := make([]VerifyItem, 0, n)
	var seen int64
	var cursor Cursor
	const batchSize = 2000
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		batch, err := s.ListCompletedVideosBatch(ctx, f, cursor, batchSize)
		if err != nil {
			return nil, err
		}
		if len(batch) == 0 {
			break
		}
		last := batch[len(batch)-1]
		cursor = Cursor{CreatedAt: last.CreatedAt, RemoteID: last.RemoteID}
		for _, it := range batch {
			seen++
			if len(reservoir) < n {
				reservoir = append(reservoir, it)
			} else if j := rng.Int63n(seen); j < int64(n) {
				reservoir[j] = it
			}
		}
		if len(batch) < batchSize {
			break
		}
	}
	return reservoir, nil
}

// RequeueItem identifies a corrupt or missing completed file to reset to pending.
type RequeueItem struct {
	RemoteID    string
	CompanionID int64 // 0 = the video itself
	Reason      string
}

// RequeueOutcome reports the per-item result of RequeueCorrupt.
type RequeueOutcome struct {
	RemoteID    string
	CompanionID int64
	Requeued    bool
	SkipReason  string
}

// RequeueCorrupt resets verified-corrupt or missing completed videos/companions
// back to pending in one transaction so the next download re-fetches them. A
// requeued video or companion also re-queues the video's metadata sidecar.
// Rows that are no longer completed are skipped ("not_completed").
func (s *Store) RequeueCorrupt(items []RequeueItem) ([]RequeueOutcome, error) {
	if len(items) == 0 {
		return nil, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("begin requeue tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	videoStmt, err := tx.Prepare(`
UPDATE videos
SET status = 'pending', attempts = 0, permanent = 0, http_status = NULL, error = ?,
    downloaded_at = NULL, updated_at = ?
WHERE remote_id = ? AND status = 'completed'`)
	if err != nil {
		return nil, err
	}
	defer videoStmt.Close()

	compStmt, err := tx.Prepare(`
UPDATE companions
SET status = 'pending', attempts = 0, permanent = 0, http_status = NULL, error = ?,
    downloaded_at = NULL, updated_at = ?
WHERE id = ? AND remote_id = ? AND status = 'completed'`)
	if err != nil {
		return nil, err
	}
	defer compStmt.Close()

	metaStmt, err := tx.Prepare(`
UPDATE companions SET status = 'pending', updated_at = ?
WHERE remote_id = ? AND kind = 'metadata' AND status = 'completed'`)
	if err != nil {
		return nil, err
	}
	defer metaStmt.Close()

	now := nowUTC()
	out := make([]RequeueOutcome, len(items))
	for i, it := range items {
		out[i] = RequeueOutcome{RemoteID: it.RemoteID, CompanionID: it.CompanionID}
		msg := strings.TrimSpace(it.Reason)
		if msg != "" && !strings.HasPrefix(msg, "verify:") {
			msg = "verify: " + msg
		}
		var n int64
		if it.CompanionID == 0 {
			res, err := videoStmt.Exec(nullIfEmpty(msg), now, it.RemoteID)
			if err != nil {
				return nil, fmt.Errorf("requeue video %s: %w", it.RemoteID, err)
			}
			n, _ = res.RowsAffected()
		} else {
			res, err := compStmt.Exec(nullIfEmpty(msg), now, it.CompanionID, it.RemoteID)
			if err != nil {
				return nil, fmt.Errorf("requeue companion %d: %w", it.CompanionID, err)
			}
			n, _ = res.RowsAffected()
		}
		if n == 0 {
			out[i].SkipReason = "not_completed"
			continue
		}
		out[i].Requeued = true
		if _, err := metaStmt.Exec(now, it.RemoteID); err != nil {
			return nil, fmt.Errorf("requeue sidecar %s: %w", it.RemoteID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit requeue tx: %w", err)
	}
	return out, nil
}
