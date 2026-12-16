package store

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

// v1Schema is the videos table exactly as v0.1.0 (schema_version 1) created it.
const v1Schema = `
CREATE TABLE videos (
    remote_id TEXT PRIMARY KEY, video_type TEXT, title TEXT, description TEXT, duration_ms INTEGER,
    canonical_website TEXT, canonical_url TEXT, stream_url TEXT NOT NULL DEFAULT '',
    stream_width INTEGER, stream_height INTEGER, stream_bitrate INTEGER, declared_size INTEGER,
    pool_rel TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'pending', permanent INTEGER NOT NULL DEFAULT 0,
    attempts INTEGER NOT NULL DEFAULT 0, http_status INTEGER, error TEXT, mime_type TEXT, file_size INTEGER,
    etag TEXT, sha256 TEXT, md5 TEXT, raw_metadata TEXT, rmt_created TEXT, rmt_published TEXT,
    rmt_modified TEXT, downloaded_at TEXT, created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);
CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
INSERT INTO meta (key, value) VALUES ('schema_version', '1');
INSERT INTO videos (remote_id, stream_url, pool_rel, status, file_size, sha256, etag, created_at, updated_at)
VALUES ('AAAAAAAAAAAAAAAAAAAAAAAAAA', 'https://cdn/a.mp4', 'A/A.mp4', 'completed', 123, 'abc', '"e"', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z'),
       ('BBBBBBBBBBBBBBBBBBBBBBBBBB', 'https://cdn/b.m3u8?sig=1', 'B/B.mp4', 'pending', NULL, NULL, NULL, '2026-01-01T00:00:01Z', '2026-01-01T00:00:01Z');
`

func TestMigrateV1AddsStreamType(t *testing.T) {
	path := filepath.Join(t.TempDir(), "videos.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(v1Schema); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()

	for pass := 0; pass < 2; pass++ { // migration is idempotent
		st, err := Open(path)
		if err != nil {
			t.Fatalf("open v1 db (pass %d): %v", pass, err)
		}
		if v, _ := st.GetMeta("schema_version"); v != "2" {
			t.Fatalf("schema_version = %q, want 2", v)
		}
		var typA, typB, sha, etag string
		var size int64
		if err := st.DB().QueryRow(`SELECT stream_type, sha256, etag, file_size FROM videos WHERE remote_id = ?`, idA).
			Scan(&typA, &sha, &etag, &size); err != nil {
			t.Fatal(err)
		}
		if err := st.DB().QueryRow(`SELECT stream_type FROM videos WHERE remote_id = ?`, idB).Scan(&typB); err != nil {
			t.Fatal(err)
		}
		if typA != "mp4" || sha != "abc" || etag != `"e"` || size != 123 {
			t.Fatalf("v1 completed row changed: type=%s sha=%s etag=%s size=%d", typA, sha, etag, size)
		}
		if typB != "hls" {
			t.Fatalf(".m3u8 v1 row should be backfilled as hls, got %s", typB)
		}
		// Statements that read stream_type work against the migrated DB.
		if _, err := st.GetStatus(Filter{}); err != nil {
			t.Fatalf("status on migrated db: %v", err)
		}
		_ = st.Close()
	}
}

func TestSeedRecordsStreamTypeAndSwitchesPendingOnly(t *testing.T) {
	st := openTest(t)
	hls := canonical(idA, "https://cdn/a/master.m3u8")
	hls.StreamType = "hls"
	mp4 := canonical(idB, "https://cdn/b.mp4")
	stats, err := st.UpsertSeedBatch([]SeedVideo{hls, mp4})
	if err != nil {
		t.Fatal(err)
	}
	if stats.StreamsHLS != 1 || stats.StreamsMP4 != 1 {
		t.Fatalf("seed stats: %+v", stats)
	}
	streamType := func(id string) string {
		var s string
		if err := st.DB().QueryRow(`SELECT stream_type FROM videos WHERE remote_id = ?`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if streamType(idA) != "hls" || streamType(idB) != "mp4" {
		t.Fatalf("stream types: %s %s", streamType(idA), streamType(idB))
	}

	// Completed B keeps its MP4 stream; pending A switches with a --rendition mp4 reseed.
	if _, err := st.DB().Exec(`UPDATE videos SET status = 'completed' WHERE remote_id = ?`, idB); err != nil {
		t.Fatal(err)
	}
	a2 := canonical(idA, "https://cdn/a.mp4")
	a2.StreamType = "mp4"
	b2 := canonical(idB, "https://cdn/b/master.m3u8")
	b2.StreamType = "hls"
	if _, err := st.UpsertSeedBatch([]SeedVideo{a2, b2}); err != nil {
		t.Fatal(err)
	}
	if _, url, _ := row(t, st, idA); url != "https://cdn/a.mp4" || streamType(idA) != "mp4" {
		t.Fatalf("pending video should switch: %s %s", url, streamType(idA))
	}
	if _, url, _ := row(t, st, idB); url != "https://cdn/b.mp4" || streamType(idB) != "mp4" {
		t.Fatalf("completed video must keep its stream: %s %s", url, streamType(idB))
	}
}

func TestNoMatchingRenditionRequeuedByAnotherMode(t *testing.T) {
	st := openTest(t)
	none := canonical(idA, "")
	none.NoStreamReason = "no progressive MP4 rendition in streams[]"
	if _, err := st.UpsertSeedBatch([]SeedVideo{none}); err != nil {
		t.Fatal(err)
	}
	if status, _, perm := row(t, st, idA); status != StatusFailed || perm != 1 {
		t.Fatalf("no-rendition video: %s perm=%d", status, perm)
	}
	hls := canonical(idA, "https://cdn/a.m3u8")
	hls.StreamType = "hls"
	if _, err := st.UpsertSeedBatch([]SeedVideo{hls}); err != nil {
		t.Fatal(err)
	}
	if status, url, perm := row(t, st, idA); status != StatusPending || perm != 0 || url != "https://cdn/a.m3u8" {
		t.Fatalf("reseed with HLS should requeue: %s %s perm=%d", status, url, perm)
	}
}

func TestCountClaimableHLSAndStatusByType(t *testing.T) {
	st := openTest(t)
	a := canonical(idA, "https://cdn/a/master.m3u8")
	a.StreamType = "hls"
	a.DeclaredSize = 1000
	c := canonical("CCCCCCCCCCCCCCCCCCCCCCCCCC", "https://cdn/c.m3u8?Policy=x") // type inferred from URL
	if _, err := st.UpsertSeedBatch([]SeedVideo{a, canonical(idB, "https://cdn/b.mp4"), c}); err != nil {
		t.Fatal(err)
	}
	n, err := st.CountClaimableHLS(ClaimOptions{})
	if err != nil || n != 2 {
		t.Fatalf("claimable HLS = %d, %v", n, err)
	}
	if _, err := st.DB().Exec(`UPDATE videos SET status = 'completed', file_size = 900 WHERE remote_id = ?`, idA); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.CountClaimableHLS(ClaimOptions{}); n != 1 {
		t.Fatalf("completed HLS must not count without --force: %d", n)
	}
	if n, _ := st.CountClaimableHLS(ClaimOptions{Force: true}); n != 2 {
		t.Fatalf("--force should count completed HLS: %d", n)
	}

	sum, err := st.GetStatus(Filter{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]StreamTypeStat{}
	for _, s := range sum.StreamTypes {
		got[s.StreamType] = s
	}
	if h := got["hls"]; h.Total != 2 || h.Completed != 1 || h.Pending != 1 || h.DownloadedBytes != 900 || h.DeclaredBytes != 1000 {
		t.Fatalf("hls status: %+v", h)
	}
	if m := got["mp4"]; m.Total != 1 || m.Pending != 1 {
		t.Fatalf("mp4 status: %+v", m)
	}
}

func TestCompletedResultClearsStaleETagForHLS(t *testing.T) {
	st := openTest(t)
	if _, err := st.UpsertSeedBatch([]SeedVideo{canonical(idA, "https://cdn/a.m3u8")}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`UPDATE videos SET etag = '"stale"' WHERE remote_id = ?`, idA); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyDownloadResults([]DownloadResult{{RemoteID: idA, VideoTouched: true, Status: StatusCompleted,
		FileSize: 10, SHA256: "s", MD5: "m", MimeType: "video/mp4", ClearETag: true}}); err != nil {
		t.Fatal(err)
	}
	var etag sql.NullString
	if err := st.DB().QueryRow(`SELECT etag FROM videos WHERE remote_id = ?`, idA).Scan(&etag); err != nil {
		t.Fatal(err)
	}
	if etag.Valid {
		t.Fatalf("HLS remux must clear the ETag, got %q", etag.String)
	}
}

func TestIsHLS(t *testing.T) {
	cases := []struct {
		typ, url string
		want     bool
	}{
		{"hls", "https://c/x", true},
		{"mp4", "https://c/x.m3u8", true},
		{"", "https://c/x.M3U8?sig=1#t", true},
		{"mp4", "https://c/x.mp4", false},
		{"", "https://c/m3u8/x.mp4", false},
	}
	for _, tc := range cases {
		if got := IsHLS(tc.typ, tc.url); got != tc.want {
			t.Errorf("IsHLS(%q, %q) = %v", tc.typ, tc.url, got)
		}
	}
}
