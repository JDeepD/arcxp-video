package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

const (
	idA = "AAAAAAAAAAAAAAAAAAAAAAAAAA"
	idB = "BBBBBBBBBBBBBBBBBBBBBBBBBB"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "videos.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func canonical(id, url string) SeedVideo {
	return SeedVideo{
		RemoteID: id, Title: "t-" + id, CanonicalWebsite: "mwn", StreamURL: url,
		PoolRel: id + "/" + id + ".mp4", RawMetadata: `{"_id":"` + id + `"}`, Canonical: true,
		Companions: []SeedCompanion{
			{Kind: "thumbnail", URL: "https://img/" + id + ".jpg", PoolRel: id + "/" + id + ".thumb.jpg"},
			{Kind: "metadata", PoolRel: id + "/" + id + ".meta.json"},
		},
		Refs: []SeedRef{{BlogID: 1, SiteSlug: "mwn", RefType: "standalone"}},
	}
}

func row(t *testing.T, st *Store, id string) (status, url string, permanent int) {
	t.Helper()
	if err := st.DB().QueryRow(`SELECT status, stream_url, permanent FROM videos WHERE remote_id=?`, id).
		Scan(&status, &url, &permanent); err != nil {
		t.Fatal(err)
	}
	return
}

func count(t *testing.T, st *Store, q string, args ...any) int {
	t.Helper()
	var n int
	if err := st.DB().QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSchemaVersionAndMeta(t *testing.T) {
	st := openTest(t)
	v, err := st.GetMeta("schema_version")
	if err != nil || v != SchemaVersion {
		t.Fatalf("schema_version = %q, %v", v, err)
	}
	var mode string
	_ = st.DB().QueryRow(`PRAGMA journal_mode`).Scan(&mode)
	if mode != "wal" {
		t.Fatalf("journal_mode = %s, want wal", mode)
	}
}

func TestSeedIsIdempotent(t *testing.T) {
	st := openTest(t)
	s1, err := st.UpsertSeedBatch([]SeedVideo{canonical(idA, "https://v/a.mp4")})
	if err != nil {
		t.Fatal(err)
	}
	if s1.VideosNew != 1 || s1.CompanionsNew != 2 || s1.RefsNew != 1 {
		t.Fatalf("first seed stats: %+v", s1)
	}
	s2, err := st.UpsertSeedBatch([]SeedVideo{canonical(idA, "https://v/a.mp4")})
	if err != nil {
		t.Fatal(err)
	}
	if s2.VideosNew != 0 || s2.CompanionsNew != 0 || s2.RefsNew != 0 {
		t.Fatalf("reseed should add nothing: %+v", s2)
	}
	if n := count(t, st, `SELECT COUNT(*) FROM companions`); n != 2 {
		t.Fatalf("companions = %d", n)
	}
}

func TestReseedNeverResetsCompleted(t *testing.T) {
	st := openTest(t)
	if _, err := st.UpsertSeedBatch([]SeedVideo{canonical(idA, "https://v/a.mp4")}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`UPDATE videos SET status='completed', sha256='abc', file_size=10 WHERE remote_id=?`, idA); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertSeedBatch([]SeedVideo{canonical(idA, "https://v/a-new-rendition.mp4")}); err != nil {
		t.Fatal(err)
	}
	status, url, _ := row(t, st, idA)
	if status != StatusCompleted || url != "https://v/a.mp4" {
		t.Fatalf("completed video was disturbed: status=%s url=%s", status, url)
	}
	var sha string
	_ = st.DB().QueryRow(`SELECT sha256 FROM videos WHERE remote_id=?`, idA).Scan(&sha)
	if sha != "abc" {
		t.Fatal("completed hashes were reset")
	}
}

func TestFailedVideoWithNewStreamResetsToPending(t *testing.T) {
	st := openTest(t)
	if _, err := st.UpsertSeedBatch([]SeedVideo{canonical(idA, "https://v/a.mp4")}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`UPDATE videos SET status='failed', permanent=1, http_status=403, attempts=1 WHERE remote_id=?`, idA); err != nil {
		t.Fatal(err)
	}
	// Same stream: stays failed.
	if _, err := st.UpsertSeedBatch([]SeedVideo{canonical(idA, "https://v/a.mp4")}); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := row(t, st, idA); status != StatusFailed {
		t.Fatalf("unchanged stream should stay failed, got %s", status)
	}
	// New stream URL: reset to pending.
	if _, err := st.UpsertSeedBatch([]SeedVideo{canonical(idA, "https://v/a2.mp4")}); err != nil {
		t.Fatal(err)
	}
	status, url, permanent := row(t, st, idA)
	if status != StatusPending || url != "https://v/a2.mp4" || permanent != 0 {
		t.Fatalf("changed stream should reset to pending: %s %s %d", status, url, permanent)
	}
}

func TestUnresolvedStoryRefBecomesPending(t *testing.T) {
	st := openTest(t)
	bare := SeedVideo{
		RemoteID: idA, PoolRel: idA + "/" + idA + ".mp4", Unresolved: true,
		Refs: []SeedRef{{BlogID: 1, SiteSlug: "mwn", RefType: "story_reference", SourceRemoteID: "STORY1"}},
	}
	s, err := st.UpsertSeedBatch([]SeedVideo{bare})
	if err != nil {
		t.Fatal(err)
	}
	if s.VideosUnresolve != 1 {
		t.Fatalf("stats: %+v", s)
	}
	if status, _, _ := row(t, st, idA); status != StatusUnresolved {
		t.Fatalf("bare ref status = %s", status)
	}
	s, err = st.UpsertSeedBatch([]SeedVideo{canonical(idA, "https://v/a.mp4")})
	if err != nil {
		t.Fatal(err)
	}
	if s.VideosResolved != 1 {
		t.Fatalf("expected resolution, stats: %+v", s)
	}
	if status, url, _ := row(t, st, idA); status != StatusPending || url == "" {
		t.Fatalf("resolved status=%s url=%s", status, url)
	}
	if n := count(t, st, `SELECT COUNT(*) FROM video_refs WHERE remote_id=?`, idA); n != 2 {
		t.Fatalf("refs = %d, want story_reference + standalone", n)
	}
}

func TestCanonicalWithoutMP4IsPermanentFailure(t *testing.T) {
	st := openTest(t)
	v := canonical(idA, "")
	v.NoStreamReason = "no progressive MP4 rendition in streams[]"
	if _, err := st.UpsertSeedBatch([]SeedVideo{v}); err != nil {
		t.Fatal(err)
	}
	status, _, permanent := row(t, st, idA)
	if status != StatusFailed || permanent != 1 {
		t.Fatalf("status=%s permanent=%d", status, permanent)
	}
}

func TestClaimSkipsPermanentUnlessRetryPermanent(t *testing.T) {
	st := openTest(t)
	if _, err := st.UpsertSeedBatch([]SeedVideo{canonical(idA, "https://v/a.mp4"), canonical(idB, "https://v/b.mp4")}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`UPDATE videos SET status='failed', permanent=1, attempts=1 WHERE remote_id=?`, idA); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`UPDATE videos SET status='failed', permanent=0, attempts=1 WHERE remote_id=?`, idB); err != nil {
		t.Fatal(err)
	}
	claim := func(o ClaimOptions) []string {
		jobs, err := st.ClaimDownloadBatch(o, Cursor{}, 10)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, j := range jobs {
			ids = append(ids, j.RemoteID)
		}
		_, _ = st.RequeueInProgress()
		// RequeueInProgress resets to pending; restore failed state for the next case.
		_, _ = st.DB().Exec(`UPDATE videos SET status='failed' WHERE status='pending'`)
		return ids
	}
	if ids := claim(ClaimOptions{MaxAttempts: 5}); len(ids) != 0 {
		t.Fatalf("plain claim should take nothing: %v", ids)
	}
	if ids := claim(ClaimOptions{MaxAttempts: 5, RetryFailed: true}); len(ids) != 1 || ids[0] != idB {
		t.Fatalf("retry-failed should only take transient: %v", ids)
	}
	if ids := claim(ClaimOptions{MaxAttempts: 5, RetryFailed: true, RetryPermanent: true}); len(ids) != 2 {
		t.Fatalf("retry-permanent should take both: %v", ids)
	}
	if ids := claim(ClaimOptions{MaxAttempts: 1, RetryFailed: true, RetryPermanent: true}); len(ids) != 0 {
		t.Fatalf("max-attempts should exclude both: %v", ids)
	}
}

func TestClaimMarksInProgressAndLoadsCompanions(t *testing.T) {
	st := openTest(t)
	if _, err := st.UpsertSeedBatch([]SeedVideo{canonical(idA, "https://v/a.mp4")}); err != nil {
		t.Fatal(err)
	}
	jobs, err := st.ClaimDownloadBatch(ClaimOptions{MaxAttempts: 5}, Cursor{}, 10)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("claim: %v %d", err, len(jobs))
	}
	if len(jobs[0].Companions) != 2 || len(jobs[0].Refs) != 1 {
		t.Fatalf("job companions/refs not loaded: %+v", jobs[0])
	}
	if status, _, _ := row(t, st, idA); status != "in_progress" {
		t.Fatalf("status = %s", status)
	}
	if n, err := st.RequeueInProgress(); err != nil || n < 1 {
		t.Fatalf("RequeueInProgress = %d, %v", n, err)
	}
	if status, _, _ := row(t, st, idA); status != StatusPending {
		t.Fatalf("status after requeue = %s", status)
	}
}

func TestMarkPermanentFailuresOnlyTouchesPendingOrFailed(t *testing.T) {
	st := openTest(t)
	if _, err := st.UpsertSeedBatch([]SeedVideo{canonical(idA, "https://v/a.mp4"), canonical(idB, "https://v/b.mp4")}); err != nil {
		t.Fatal(err)
	}
	_, _ = st.DB().Exec(`UPDATE videos SET status='completed' WHERE remote_id=?`, idB)
	n, err := st.MarkPermanentFailures([]DeadVideo{{RemoteID: idA, HTTPStatus: 404}, {RemoteID: idB, HTTPStatus: 404}})
	if err != nil || n != 1 {
		t.Fatalf("marked = %d, %v", n, err)
	}
	if status, _, p := row(t, st, idA); status != StatusFailed || p != 1 {
		t.Fatalf("A: %s %d", status, p)
	}
	if status, _, _ := row(t, st, idB); status != StatusCompleted {
		t.Fatalf("completed video was marked dead: %s", status)
	}
}

func TestFilterBySite(t *testing.T) {
	st := openTest(t)
	a := canonical(idA, "https://v/a.mp4")
	b := canonical(idB, "https://v/b.mp4")
	b.Refs = []SeedRef{{BlogID: 2, SiteSlug: "mwnmexico", RefType: "story_body", SourcePostID: 9}}
	if _, err := st.UpsertSeedBatch([]SeedVideo{a, b}); err != nil {
		t.Fatal(err)
	}
	sum, err := st.GetStatus(Filter{SiteSlugs: []string{"mwnmexico"}})
	if err != nil {
		t.Fatal(err)
	}
	if sum.Videos.Total != 1 || sum.Videos.Pending != 1 {
		t.Fatalf("filtered status: %+v", sum.Videos)
	}
	all, _ := st.GetStatus(Filter{})
	if all.Videos.Total != 2 || len(all.Sites) != 2 {
		t.Fatalf("unfiltered status: %+v", all)
	}
}

func TestBackupAndPrune(t *testing.T) {
	st := openTest(t)
	if _, err := st.UpsertSeedBatch([]SeedVideo{canonical(idA, "https://v/a.mp4")}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "backups")
	var paths []string
	for i := 0; i < 4; i++ {
		p, err := st.Backup(dir, "seed")
		if err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
		// Distinct timestamps in names.
		time.Sleep(1100 * time.Millisecond)
	}
	snap, err := Open(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	if n := count(t, snap, `SELECT COUNT(*) FROM videos`); n != 1 {
		t.Fatalf("snapshot has %d videos", n)
	}
	_ = snap.Close()

	removed, err := PruneBackups(dir, 2)
	if err != nil || removed != 2 {
		t.Fatalf("pruned %d, %v", removed, err)
	}
	entries, _ := os.ReadDir(dir)
	dbs := 0
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".db" {
			dbs++
		}
	}
	if dbs != 2 {
		t.Fatalf("%d snapshots left, want 2", dbs)
	}
	if _, err := os.Stat(paths[3]); err != nil {
		t.Fatal("newest snapshot was pruned")
	}
}
