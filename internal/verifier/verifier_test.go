package verifier

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jdeepd/arcxp-video/internal/store"
	"github.com/jdeepd/arcxp-video/internal/testutil"
)

func validate(t *testing.T, b []byte) (MP4Info, error) {
	t.Helper()
	return ValidateMP4(bytes.NewReader(b), int64(len(b)))
}

func TestValidateMP4(t *testing.T) {
	good := testutil.MP4(5000, 1)
	info, err := validate(t, good)
	if err != nil {
		t.Fatalf("valid MP4 rejected: %v", err)
	}
	if info.MajorBrand != "isom" || info.Tracks != 1 || info.MdatBytes != 5000 {
		t.Fatalf("unexpected info: %+v", info)
	}

	// mdat with size 0 extends to EOF and is valid.
	zeroMdat := append(append(testutil.Ftyp("mp42", "mp42"), testutil.Moov(2)...), 0, 0, 0, 0, 'm', 'd', 'a', 't', 1, 2, 3)
	if _, err := validate(t, zeroMdat); err != nil {
		t.Fatalf("size-0 mdat rejected: %v", err)
	}

	cases := map[string][]byte{
		"truncated":       good[:len(good)-100],
		"missing moov":    append(testutil.Ftyp("isom"), testutil.Box("mdat", make([]byte, 100))...),
		"missing mdat":    append(testutil.Ftyp("isom"), testutil.Moov(1)...),
		"no tracks":       append(append(testutil.Ftyp("isom"), testutil.Moov(0)...), testutil.Box("mdat", []byte{1})...),
		"trailing bytes":  append(append([]byte(nil), good...), 1, 2, 3),
		"not mp4":         []byte("<html>Access Denied</html>"),
		"empty":           {},
		"missing ftyp":    append(testutil.Moov(1), testutil.Box("mdat", []byte{1})...),
		"bad box size":    append(testutil.Ftyp("isom"), 0, 0, 0, 3, 'm', 'o', 'o', 'v'),
		"oversized child": append(append(testutil.Ftyp("isom"), testutil.Moov(1)...), 0, 0, 0x10, 0, 'm', 'd', 'a', 't'),
	}
	for name, b := range cases {
		if _, err := validate(t, b); err == nil {
			t.Errorf("%s: expected validation error", name)
		}
	}
}

type vfixture struct {
	t    *testing.T
	st   *store.Store
	pool string
}

func newVFixture(t *testing.T) *vfixture {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "videos.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	pool := filepath.Join(dir, "pool")
	if err := os.MkdirAll(pool, 0o755); err != nil {
		t.Fatal(err)
	}
	return &vfixture{t: t, st: st, pool: pool}
}

func idFor(n int) string {
	return strings.Repeat(string(rune('A'+n)), 26)
}

// addCompleted seeds a completed video whose DB hashes describe `recorded`
// while `onDisk` is what is actually written to the pool.
func (f *vfixture) addCompleted(id string, recorded, onDisk []byte) string {
	f.t.Helper()
	rel := id + "/" + id + ".mp4"
	if _, err := f.st.UpsertSeedBatch([]store.SeedVideo{{
		RemoteID: id, StreamURL: "https://example.invalid/" + id + ".mp4", PoolRel: rel, Canonical: true,
		Refs: []store.SeedRef{{BlogID: 1, SiteSlug: "mwn", RefType: "standalone"}},
	}}); err != nil {
		f.t.Fatal(err)
	}
	s := sha256.Sum256(recorded)
	m := md5.Sum(recorded)
	if _, err := f.st.DB().Exec(`UPDATE videos SET status='completed', file_size=?, sha256=?, md5=?, etag=?,
		downloaded_at='2026-01-01T00:00:00Z' WHERE remote_id=?`,
		len(recorded), hex.EncodeToString(s[:]), hex.EncodeToString(m[:]), `"`+hex.EncodeToString(m[:])+`"`, id); err != nil {
		f.t.Fatal(err)
	}
	path := filepath.Join(f.pool, id, id+".mp4")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, onDisk, 0o644); err != nil {
		f.t.Fatal(err)
	}
	return path
}

func (f *vfixture) status(id string) string {
	f.t.Helper()
	var s string
	if err := f.st.DB().QueryRow(`SELECT status FROM videos WHERE remote_id=?`, id).Scan(&s); err != nil {
		f.t.Fatal(err)
	}
	return s
}

func (f *vfixture) run(o Options) Stats {
	f.t.Helper()
	o.PoolDir = f.pool
	stats, err := New(f.st, o).Run(context.Background())
	if err != nil {
		f.t.Fatalf("verify: %v", err)
	}
	return stats
}

func TestVerifyHashAndContainer(t *testing.T) {
	f := newVFixture(t)
	good := testutil.MP4(4000, 1)
	f.addCompleted(idFor(0), good, good)

	s := f.run(Options{Mode: ModeHash})
	if s.Checked != 1 || s.OK != 1 || s.SHA256Matched != 1 || s.MD5Matched != 1 || s.TotalIssues() != 0 {
		t.Fatalf("hash mode: %+v", s)
	}
	s = f.run(Options{Mode: ModeContainer})
	if s.ContainerOK != 1 || s.TotalIssues() != 0 {
		t.Fatalf("container mode: %+v", s)
	}
}

func TestVerifyRequeuesTransferCorruptionOnly(t *testing.T) {
	f := newVFixture(t)
	good := testutil.MP4(4000, 1)
	corrupt := append([]byte(nil), good...)
	corrupt[len(corrupt)-5] ^= 0xFF
	corruptPath := f.addCompleted(idFor(0), good, corrupt)

	// Origin-side corruption: the hashes match what was downloaded but the
	// container is broken. It must be reported and never requeued.
	broken := append(testutil.Ftyp("isom"), testutil.Box("mdat", make([]byte, 50))...)
	brokenPath := f.addCompleted(idFor(1), broken, broken)

	f.addCompleted(idFor(2), good, good)
	missingPath := f.addCompleted(idFor(3), good, good)
	_ = os.Remove(missingPath)

	s := f.run(Options{Mode: ModeContainer, Requeue: true, MaxRequeue: 10})
	if s.SHA256Mismatch != 1 || s.ContainerFailed != 1 || s.Missing != 1 || s.OK != 1 {
		t.Fatalf("unexpected stats: %+v", s)
	}
	if s.Requeued != 2 {
		t.Fatalf("expected sha256 mismatch + missing requeued, got %+v", s)
	}
	if got := f.status(idFor(0)); got != "pending" {
		t.Fatalf("corrupt video status = %s, want pending", got)
	}
	if _, err := os.Stat(corruptPath); !os.IsNotExist(err) {
		t.Fatal("corrupt file should be removed after requeue")
	}
	if got := f.status(idFor(1)); got != "completed" {
		t.Fatalf("container_failed video must not be requeued, status=%s", got)
	}
	if _, err := os.Stat(brokenPath); err != nil {
		t.Fatal("container_failed file must be left in place")
	}
	if got := f.status(idFor(3)); got != "pending" {
		t.Fatalf("missing video status = %s, want pending", got)
	}
}

func TestVerifyMaxRequeueBreaker(t *testing.T) {
	f := newVFixture(t)
	good := testutil.MP4(1000, 1)
	for i := 0; i < 5; i++ {
		p := f.addCompleted(idFor(i), good, good)
		_ = os.WriteFile(p, []byte("x"), 0o644)
	}
	o := Options{Mode: ModeStat, Requeue: true, MaxRequeue: 2, PoolDir: f.pool}
	s, err := New(f.st, o).Run(context.Background())
	if err == nil {
		t.Fatalf("expected circuit breaker error, stats=%+v", s)
	}
	if s.Requeued > 2 {
		t.Fatalf("requeued %d > max 2", s.Requeued)
	}
	var pending int
	_ = f.st.DB().QueryRow(`SELECT COUNT(*) FROM videos WHERE status='pending'`).Scan(&pending)
	if pending > 2 {
		t.Fatalf("breaker leaked: %d pending", pending)
	}
}

func TestVerifyEmptyPoolGuard(t *testing.T) {
	f := newVFixture(t)
	if _, err := New(f.st, Options{PoolDir: f.pool, Mode: ModeStat, Requeue: true}).Run(context.Background()); err == nil {
		t.Fatal("--requeue on an empty pool must be refused")
	}
	if _, err := New(f.st, Options{PoolDir: filepath.Join(f.pool, "nope"), Mode: ModeStat}).Run(context.Background()); err == nil {
		t.Fatal("missing pool directory must be refused")
	}
}

func TestVerifySampleIsReproducible(t *testing.T) {
	f := newVFixture(t)
	good := testutil.MP4(500, 1)
	for i := 0; i < 8; i++ {
		f.addCompleted(idFor(i), good, good)
	}
	a := f.run(Options{Mode: ModeStat, Sample: 3, Seed: 42})
	b := f.run(Options{Mode: ModeStat, Sample: 3, Seed: 42})
	if a.Checked != 3 || b.Checked != 3 {
		t.Fatalf("sample size not honoured: %d %d", a.Checked, b.Checked)
	}
	items1, _ := f.st.SampleCompletedVideos(context.Background(), store.Filter{}, 3, 42)
	items2, _ := f.st.SampleCompletedVideos(context.Background(), store.Filter{}, 3, 42)
	for i := range items1 {
		if items1[i].RemoteID != items2[i].RemoteID {
			t.Fatal("sample with the same seed is not reproducible")
		}
	}
}

func TestVerifyCompanionThumbnailDecode(t *testing.T) {
	f := newVFixture(t)
	good := testutil.MP4(500, 1)
	id := idFor(0)
	f.addCompleted(id, good, good)
	thumbRel := id + "/" + id + ".thumb.jpg"
	if _, err := f.st.UpsertSeedBatch([]store.SeedVideo{{
		RemoteID: id, StreamURL: "https://example.invalid/" + id + ".mp4", PoolRel: id + "/" + id + ".mp4", Canonical: true,
		Companions: []store.SeedCompanion{{Kind: "thumbnail", URL: "https://example.invalid/t.jpg", PoolRel: thumbRel}},
	}}); err != nil {
		t.Fatal(err)
	}
	thumb := []byte("this is not a jpeg")
	s := sha256.Sum256(thumb)
	if _, err := f.st.DB().Exec(`INSERT INTO companions (remote_id, kind, url, pool_rel, status, file_size, sha256, created_at, updated_at)
		VALUES (?, 'thumbnail', 'https://example.invalid/t.jpg', ?, 'completed', ?, ?, 'x', 'x')
		ON CONFLICT(remote_id, pool_rel) DO UPDATE SET status='completed', file_size=excluded.file_size, sha256=excluded.sha256`,
		id, thumbRel, len(thumb), hex.EncodeToString(s[:])); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.pool, thumbRel), thumb, 0o644); err != nil {
		t.Fatal(err)
	}
	st := f.run(Options{Mode: ModeContainer, IncludeCompanions: true, Requeue: true})
	if st.DecodeFailed != 1 || st.Requeued != 0 {
		t.Fatalf("undecodable thumbnail should be reported, not requeued: %+v", st)
	}
}

func TestClassifyETag(t *testing.T) {
	cases := map[string]etagClass{
		`"0123456789abcdef0123456789abcdef"`:   etagMD5,
		`"0123456789abcdef0123456789abcdef-3"`: etagMultipart,
		`W/"0123456789abcdef0123456789abcdef"`: etagWeak,
		``:                                     etagMissing,
	}
	for in, want := range cases {
		if got, _ := classifyETag(in); got != want {
			t.Errorf("classifyETag(%q) = %d, want %d", in, got, want)
		}
	}
}
