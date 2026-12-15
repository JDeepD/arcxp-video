package downloader

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jdeepd/arcxp-video/internal/store"
	"github.com/jdeepd/arcxp-video/internal/testutil"
)

const testID = "TESTVIDEOTESTVIDEOTESTVID1"

type fixture struct {
	t    *testing.T
	st   *store.Store
	pool string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "videos.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return &fixture{t: t, st: st, pool: filepath.Join(dir, "pool")}
}

func (f *fixture) seed(streamURL string, companions ...store.SeedCompanion) {
	f.t.Helper()
	_, err := f.st.UpsertSeedBatch([]store.SeedVideo{{
		RemoteID:         testID,
		Title:            "Test video",
		CanonicalWebsite: "mwn",
		StreamURL:        streamURL,
		PoolRel:          testID + "/" + testID + ".mp4",
		RawMetadata:      `{"_id":"` + testID + `","type":"video"}`,
		Canonical:        true,
		Companions:       companions,
		Refs:             []store.SeedRef{{BlogID: 1, SiteSlug: "mwn", RefType: "standalone"}},
	}})
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) run(mod func(*Options)) (Stats, error) {
	f.t.Helper()
	opts := Options{
		PoolDir: f.pool, Concurrency: 2, MaxAttempts: 3, Timeout: 5 * time.Second,
		UserAgent: "arcxp-video-test", Version: "test",
	}
	if mod != nil {
		mod(&opts)
	}
	return New(f.st, opts).Run(context.Background())
}

type videoRow struct {
	Status, SHA256, MD5, Err string
	Permanent, HTTPStatus    int
	Attempts                 int
	Size                     int64
}

func (f *fixture) video() videoRow {
	f.t.Helper()
	var r videoRow
	err := f.st.DB().QueryRow(`SELECT status, COALESCE(sha256,''), COALESCE(md5,''), COALESCE(error,''), permanent,
		COALESCE(http_status,0), attempts, COALESCE(file_size,0) FROM videos WHERE remote_id = ?`, testID).
		Scan(&r.Status, &r.SHA256, &r.MD5, &r.Err, &r.Permanent, &r.HTTPStatus, &r.Attempts, &r.Size)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (f *fixture) videoPath() string {
	return filepath.Join(f.pool, testID, testID+".mp4")
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func serveMP4(w http.ResponseWriter, r *http.Request, body []byte, etag string) {
	w.Header().Set("ETag", etag)
	w.Header().Set("Content-Type", "video/mp4")
	http.ServeContent(w, r, "v.mp4", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), bytes.NewReader(body))
}

func TestDownloadSuccessHashesAndCompanions(t *testing.T) {
	mp4 := testutil.MP4(40_000, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, ".mp4"):
			serveMP4(w, r, mp4, `"abc"`)
		case strings.HasSuffix(r.URL.Path, ".jpg"):
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(testutil.JPEG())
		case strings.HasSuffix(r.URL.Path, ".vtt"):
			_, _ = w.Write(testutil.VTT("hello"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	f := newFixture(t)
	f.seed(srv.URL+"/v.mp4",
		store.SeedCompanion{Kind: "thumbnail", URL: srv.URL + "/t.jpg", PoolRel: testID + "/" + testID + ".thumb.jpg"},
		store.SeedCompanion{Kind: "subtitle", Lang: "es", URL: srv.URL + "/s.vtt", PoolRel: testID + "/" + testID + ".sub.es.vtt"},
		store.SeedCompanion{Kind: "metadata", PoolRel: testID + "/" + testID + ".meta.json"},
	)
	stats, err := f.run(nil)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Completed != 1 || stats.CompanionsCompleted < 2 || stats.SidecarsWritten != 1 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	got, err := os.ReadFile(f.videoPath())
	if err != nil || !bytes.Equal(got, mp4) {
		t.Fatalf("video bytes mismatch: %v", err)
	}
	row := f.video()
	if row.Status != "completed" || row.SHA256 != sha(mp4) || row.Size != int64(len(mp4)) || row.MD5 == "" {
		t.Fatalf("unexpected video row: %+v", row)
	}
	for _, name := range []string{".thumb.jpg", ".sub.es.vtt", ".meta.json"} {
		if _, err := os.Stat(filepath.Join(f.pool, testID, testID+name)); err != nil {
			t.Fatalf("missing companion %s: %v", name, err)
		}
	}
	raw, _ := os.ReadFile(filepath.Join(f.pool, testID, testID+".meta.json"))
	var side map[string]any
	if err := json.Unmarshal(raw, &side); err != nil {
		t.Fatalf("sidecar not JSON: %v", err)
	}
	if !strings.Contains(string(raw), sha(mp4)) {
		t.Fatalf("sidecar lacks video sha256:\n%s", raw)
	}
	if _, err := os.Stat(f.videoPath() + ".part"); !os.IsNotExist(err) {
		t.Fatal(".part file should be gone after finalize")
	}

	// Second run is a no-op.
	stats, err = f.run(nil)
	if err != nil || stats.Completed != 0 {
		t.Fatalf("second run should be a no-op: %+v %v", stats, err)
	}
}

func TestRangeResumeAfterTruncation(t *testing.T) {
	mp4 := testutil.MP4(200_000, 2)
	var calls atomic.Int64
	var mu sync.Mutex
	var ranges []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		mu.Lock()
		ranges = append(ranges, r.Header.Get("Range")+"|"+r.Header.Get("If-Range"))
		mu.Unlock()
		if n == 1 {
			// Send half of the body, then abort the connection.
			w.Header().Set("ETag", `"strong"`)
			w.Header().Set("Content-Length", "200000")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(mp4[:len(mp4)/2])
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
		serveMP4(w, r, mp4, `"strong"`)
	}))
	defer srv.Close()

	f := newFixture(t)
	f.seed(srv.URL + "/v.mp4")
	if _, err := f.run(nil); err != nil {
		t.Fatal(err)
	}
	if row := f.video(); row.Status != "failed" || row.Permanent != 0 {
		t.Fatalf("truncated download should be a transient failure: %+v", row)
	}
	info, err := os.Stat(f.videoPath() + ".part")
	if err != nil || info.Size() == 0 {
		t.Fatalf("expected a resumable .part file: %v", err)
	}

	stats, err := f.run(func(o *Options) { o.RetryFailed = true })
	if err != nil {
		t.Fatal(err)
	}
	if stats.Resumed != 1 || stats.Completed != 1 {
		t.Fatalf("expected a resumed completion: %+v", stats)
	}
	mu.Lock()
	second := ranges[len(ranges)-1]
	mu.Unlock()
	if !strings.HasPrefix(second, "bytes=") || !strings.HasSuffix(second, `|"strong"`) {
		t.Fatalf("resume request lacked Range/If-Range: %q", second)
	}
	got, _ := os.ReadFile(f.videoPath())
	if !bytes.Equal(got, mp4) {
		t.Fatal("resumed file differs from origin")
	}
	if row := f.video(); row.Status != "completed" || row.SHA256 != sha(mp4) {
		t.Fatalf("unexpected row after resume: %+v", row)
	}
}

func writePartial(t *testing.T, dest string, data []byte, url, etag string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest+".part", data, 0o644); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(partMeta{URL: url, ETag: etag})
	if err := os.WriteFile(dest+".part.json", raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestIfRangeMismatchRestartsFromZero(t *testing.T) {
	mp4 := testutil.MP4(30_000, 3)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveMP4(w, r, mp4, `"new"`)
	}))
	defer srv.Close()

	f := newFixture(t)
	f.seed(srv.URL + "/v.mp4")
	writePartial(t, f.videoPath(), bytes.Repeat([]byte{0xAB}, 1000), srv.URL+"/v.mp4", `"old"`)

	stats, err := f.run(nil)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Completed != 1 || stats.Resumed != 0 {
		t.Fatalf("expected fresh completion: %+v", stats)
	}
	got, _ := os.ReadFile(f.videoPath())
	if !bytes.Equal(got, mp4) {
		t.Fatal("stale partial bytes leaked into the final file")
	}
}

func TestRange416FinalizesCompletePartial(t *testing.T) {
	mp4 := testutil.MP4(20_000, 4)
	var full atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "" {
			full.Add(1)
		}
		serveMP4(w, r, mp4, `"same"`)
	}))
	defer srv.Close()

	f := newFixture(t)
	f.seed(srv.URL + "/v.mp4")
	writePartial(t, f.videoPath(), mp4, srv.URL+"/v.mp4", `"same"`)

	stats, err := f.run(nil)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Completed != 1 || full.Load() != 0 {
		t.Fatalf("complete partial should finalize via 416 without a full GET: stats=%+v full=%d", stats, full.Load())
	}
	if row := f.video(); row.SHA256 != sha(mp4) {
		t.Fatalf("sha256 not computed for finalized partial: %+v", row)
	}
}

func TestPermanent403IsNotRetried(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "nope", http.StatusForbidden)
	}))
	defer srv.Close()

	f := newFixture(t)
	f.seed(srv.URL + "/v.mp4")
	stats, err := f.run(func(o *Options) { o.MaxAttempts = 5 })
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 || stats.PermanentFailed != 1 {
		t.Fatalf("403 should be tried once: calls=%d stats=%+v", calls.Load(), stats)
	}
	if row := f.video(); row.Status != "failed" || row.Permanent != 1 || row.HTTPStatus != 403 {
		t.Fatalf("unexpected row: %+v", row)
	}
	if _, err := f.run(func(o *Options) { o.RetryFailed = true }); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("--retry-failed must skip permanent failures, calls=%d", calls.Load())
	}
	if _, err := f.run(func(o *Options) { o.RetryFailed = true; o.RetryPermanent = true }); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("--retry-permanent should retry once more, calls=%d", calls.Load())
	}
}

func TestRateLimit503RetriesThenSucceeds(t *testing.T) {
	mp4 := testutil.MP4(10_000, 5)
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "slow down", http.StatusServiceUnavailable)
			return
		}
		serveMP4(w, r, mp4, `"x"`)
	}))
	defer srv.Close()

	f := newFixture(t)
	f.seed(srv.URL + "/v.mp4")
	start := time.Now()
	stats, err := f.run(nil)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Completed != 1 || calls.Load() != 2 || stats.RateLimited != 1 {
		t.Fatalf("expected retry then success: calls=%d stats=%+v", calls.Load(), stats)
	}
	if time.Since(start) < 900*time.Millisecond {
		t.Fatal("Retry-After backoff was not honoured")
	}
	if row := f.video(); row.Status != "completed" || row.Attempts > 1 {
		t.Fatalf("rate-limit retries must not burn attempts: %+v", row)
	}
}

func TestDiskGuardStopsWithoutFailingVideos(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		serveMP4(w, r, []byte("x"), `"x"`)
	}))
	defer srv.Close()

	f := newFixture(t)
	f.seed(srv.URL + "/v.mp4")
	_, err := f.run(func(o *Options) {
		o.MinFreeBytes = 10 << 30
		o.DiskFreeFn = func(string) (uint64, bool) { return 1 << 30, true }
	})
	if !errors.Is(err, ErrInsufficientDisk) {
		t.Fatalf("expected ErrInsufficientDisk, got %v", err)
	}
	if calls.Load() != 0 {
		t.Fatal("no request should be made when disk headroom is insufficient")
	}
	if row := f.video(); row.Status != "pending" || row.Attempts != 0 {
		t.Fatalf("disk guard must leave the video pending: %+v", row)
	}
}

func TestCancelRestoresPending(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(make([]byte, 10))
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	f := newFixture(t)
	f.seed(srv.URL + "/v.mp4")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, _ = New(f.st, Options{PoolDir: f.pool, Concurrency: 1, MaxAttempts: 3, Timeout: 5 * time.Second}).Run(ctx)
	if row := f.video(); row.Status == "in_progress" || row.Status == "completed" {
		t.Fatalf("interrupted download must not stay in_progress/completed: %+v", row)
	}
}

func TestIdleTimeoutReader(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	r := &idleTimeoutReader{parentCtx: context.Background(), r: pr, timeout: 100 * time.Millisecond, cancel: func() { _ = pr.Close() }}
	start := time.Now()
	_, err := r.Read(make([]byte, 1))
	if err == nil {
		t.Fatal("expected idle timeout error")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("idle timeout did not fire promptly")
	}
}

func TestStatusClassification(t *testing.T) {
	for _, c := range []int{403, 404, 410} {
		if !IsPermanentStatus(c) {
			t.Errorf("%d should be permanent", c)
		}
	}
	for _, c := range []int{429, 503} {
		if !IsRateLimitStatus(c) || IsPermanentStatus(c) {
			t.Errorf("%d should be rate-limit, not permanent", c)
		}
	}
	if IsPermanentStatus(500) {
		t.Error("500 should be transient")
	}
}
