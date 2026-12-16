package cmd

import (
	"bytes"
	"compress/gzip"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jdeepd/arcxp-video/internal/testutil"
)

const (
	vidA = "AAAAAAAAAAAAAAAAAAAAAAAAAA"
	vidB = "BBBBBBBBBBBBBBBBBBBBBBBBBB"
)

type cliEnv struct {
	t       *testing.T
	bin     string
	workDir string
}

func newCLIEnv(t *testing.T) *cliEnv {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "arcxp-video-test")
	build := exec.Command("go", "build", "-o", bin, "..")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v\n%s", err, out)
	}
	work := filepath.Join(dir, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	return &cliEnv{t: t, bin: bin, workDir: work}
}

func (e *cliEnv) run(args ...string) (string, error) {
	c := exec.Command(e.bin, args...)
	c.Dir = e.workDir
	// Isolate from any developer .env / ARCXP_VIDEO_* in the environment.
	env := []string{}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "ARCXP_VIDEO_") {
			env = append(env, kv)
		}
	}
	c.Env = append(env, "ARCXP_VIDEO_MIN_FREE_GB=0")
	out, err := c.CombinedOutput()
	return string(out), err
}

func (e *cliEnv) mustRun(args ...string) string {
	e.t.Helper()
	out, err := e.run(args...)
	if err != nil {
		e.t.Fatalf("%s failed: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

// originServer serves an MP4 with Range + ETag support, a JPEG thumbnail, a VTT
// subtitle, and a 403 for a dead video.
func originServer(t *testing.T, mp4 []byte) *httptest.Server {
	t.Helper()
	sum := md5.Sum(mp4)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	mod := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/a.mp4"):
			w.Header().Set("ETag", etag)
			w.Header().Set("Content-Type", "video/mp4")
			http.ServeContent(w, r, "a.mp4", mod, bytes.NewReader(mp4))
		case strings.HasSuffix(r.URL.Path, "/a.jpg"):
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(testutil.JPEG())
		case strings.HasSuffix(r.URL.Path, "/a.vtt"):
			w.Header().Set("Content-Type", "text/vtt")
			_, _ = w.Write(testutil.VTT("hola"))
		default:
			http.Error(w, "forbidden", http.StatusForbidden)
		}
	}))
}

func writeManifest(t *testing.T, path, base string) {
	t.Helper()
	video := map[string]any{
		"_id":               vidA,
		"type":              "video",
		"video_type":        "clip",
		"headlines":         map[string]any{"basic": "Video A"},
		"duration":          102000,
		"canonical_website": "mwn",
		"promo_image":       map[string]any{"url": base + "/img/a.jpg"},
		"subtitles":         map[string]any{"urls": []map[string]any{{"format": "WEB_VTT", "url": base + "/subs/a.vtt", "language": "es"}}},
		"streams": []map[string]any{
			{"stream_type": "ts", "url": base + "/hls/a.m3u8", "bitrate": 5400},
			{"stream_type": "mp4", "url": base + "/v/a.mp4", "bitrate": 1600, "width": 960, "height": 540},
		},
		"last_updated_date": "2026-01-15T10:00:00Z",
	}
	dead := map[string]any{
		"remote_id":         vidB,
		"stream_url":        base + "/v/b.mp4",
		"canonical_website": "mwn",
		"site_slug":         "mwn",
		"rmt_modified":      "2026-01-15T10:00:00Z",
	}
	story := map[string]any{
		"_id":               "STORYSTORYSTORYSTORYSTORY1",
		"type":              "story",
		"canonical_website": "mwn",
		"content_elements": []map[string]any{
			{"_id": vidA, "type": "video", "streams": video["streams"]},
		},
		"last_updated_date": "2026-01-16T10:00:00Z",
	}
	var buf bytes.Buffer
	for _, doc := range []any{video, dead, story} {
		b, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCLIEndToEndPipeline(t *testing.T) {
	e := newCLIEnv(t)
	mp4 := testutil.MP4(64*1024, 7)
	srv := originServer(t, mp4)
	defer srv.Close()

	manifest := filepath.Join(e.workDir, "videos.ndjson")
	writeManifest(t, manifest, srv.URL)

	// Seed is idempotent. --rendition mp4 pins the v0.1.0 progressive-only path
	// (the manifest also lists a higher-bitrate HLS stream).
	e.mustRun("seed", "--manifest", manifest, "--rendition", "mp4")
	e.mustRun("seed", "--manifest", manifest, "--no-backup", "--rendition", "mp4")

	// Probe reports one live and one dead video.
	probeOut := e.mustRun("probe", "--json", "--mark-dead")
	var probe struct {
		Live int64 `json:"live"`
		Dead int64 `json:"dead"`
	}
	if err := json.Unmarshal([]byte(jsonTail(probeOut)), &probe); err != nil {
		t.Fatalf("parse probe json: %v\n%s", err, probeOut)
	}
	if probe.Live != 1 || probe.Dead != 1 {
		t.Fatalf("unexpected probe result: %+v\n%s", probe, probeOut)
	}

	e.mustRun("download", "--concurrency", "2")

	videoPath := filepath.Join(e.workDir, "pool", vidA, vidA+".mp4")
	got, err := os.ReadFile(videoPath)
	if err != nil {
		t.Fatalf("video not downloaded: %v", err)
	}
	if !bytes.Equal(got, mp4) {
		t.Fatal("downloaded video bytes differ from origin")
	}
	for _, name := range []string{vidA + ".thumb.jpg", vidA + ".sub.es.vtt", vidA + ".meta.json"} {
		if _, err := os.Stat(filepath.Join(e.workDir, "pool", vidA, name)); err != nil {
			t.Fatalf("companion %s missing: %v", name, err)
		}
	}
	var sidecar map[string]any
	raw, _ := os.ReadFile(filepath.Join(e.workDir, "pool", vidA, vidA+".meta.json"))
	if err := json.Unmarshal(raw, &sidecar); err != nil {
		t.Fatalf("sidecar not JSON: %v", err)
	}
	wantSHA := sha256.Sum256(mp4)
	if !strings.Contains(string(raw), hex.EncodeToString(wantSHA[:])) {
		t.Fatalf("sidecar lacks sha256: %s", raw)
	}

	verifyOut := e.mustRun("verify", "--mode", "container", "--include-companions", "--json", "--fail-on-issues")
	var vstats struct {
		Checked     int64 `json:"checked"`
		ContainerOK int64 `json:"container_ok"`
		MD5Matched  int64 `json:"md5_matched"`
		DecodeOK    int64 `json:"decode_ok"`
	}
	if err := json.Unmarshal([]byte(jsonTail(verifyOut)), &vstats); err != nil {
		t.Fatalf("parse verify json: %v\n%s", err, verifyOut)
	}
	if vstats.ContainerOK != 1 || vstats.MD5Matched != 1 || vstats.DecodeOK != 1 || vstats.Checked < 4 {
		t.Fatalf("unexpected verify stats: %+v\n%s", vstats, verifyOut)
	}

	// Export to gzip NDJSON with refs.
	exportPath := filepath.Join(e.workDir, "export.ndjson.gz")
	e.mustRun("export", "--out", exportPath, "--include-refs")
	f, err := os.Open(exportPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("export is not gzip: %v", err)
	}
	body, _ := io.ReadAll(gz)
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 completed record, got %d:\n%s", len(lines), body)
	}
	var rec struct {
		Schema   string `json:"schema"`
		RemoteID string `json:"remote_id"`
		Video    struct {
			Path   string `json:"path"`
			SHA256 string `json:"sha256"`
		} `json:"video"`
		RefCount int `json:"ref_count"`
		Refs     []struct {
			RefType string `json:"ref_type"`
		} `json:"refs"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatalf("parse export record: %v\n%s", err, lines[0])
	}
	if rec.Schema != "arcxp-video/export/v1" || rec.RemoteID != vidA || rec.Video.SHA256 != hex.EncodeToString(wantSHA[:]) {
		t.Fatalf("unexpected export record: %+v", rec)
	}
	if rec.RefCount != 2 || len(rec.Refs) != 2 {
		t.Fatalf("expected standalone + story_body refs, got %+v", rec)
	}

	// Status JSON.
	statusOut := e.mustRun("status", "--json")
	var status struct {
		Videos struct {
			Total           int64 `json:"total"`
			Completed       int64 `json:"completed"`
			FailedPermanent int64 `json:"failed_permanent"`
		} `json:"videos"`
	}
	if err := json.Unmarshal([]byte(statusOut), &status); err != nil {
		t.Fatalf("parse status: %v\n%s", err, statusOut)
	}
	if status.Videos.Total != 2 || status.Videos.Completed != 1 || status.Videos.FailedPermanent != 1 {
		t.Fatalf("unexpected status: %+v", status)
	}

	// Query read path with a leading comment; write path refused without --allow-write.
	qOut := e.mustRun("query", "--json", "--", "-- count\nSELECT COUNT(*) AS c FROM videos WHERE status='completed'")
	if !strings.Contains(qOut, `"c": 1`) {
		t.Fatalf("unexpected query output: %s", qOut)
	}
	if out, err := e.run("query", "UPDATE videos SET status='pending'"); err == nil {
		t.Fatalf("write query without --allow-write should fail:\n%s", out)
	}
	csvOut := e.mustRun("query", "--format", "csv", "SELECT remote_id FROM videos ORDER BY remote_id")
	if !strings.HasPrefix(csvOut, "remote_id\n"+vidA+"\n"+vidB) {
		t.Fatalf("unexpected csv output: %q", csvOut)
	}

	// Re-running download is a no-op (403 stays permanent, completed stays completed).
	e.mustRun("download")
	e.mustRun("download", "--retry-failed")
	out := e.mustRun("query", "--format", "csv", "SELECT status, permanent FROM videos WHERE remote_id='"+vidB+"'")
	if !strings.Contains(out, "failed,1") {
		t.Fatalf("403 video should remain a permanent failure: %s", out)
	}
}

func TestCLIVerifyRequeueHeals(t *testing.T) {
	e := newCLIEnv(t)
	mp4 := testutil.MP4(32*1024, 3)
	srv := originServer(t, mp4)
	defer srv.Close()
	manifest := filepath.Join(e.workDir, "videos.ndjson")
	writeManifest(t, manifest, srv.URL)

	e.mustRun("seed", "--manifest", manifest, "--rendition", "mp4")
	e.mustRun("download")

	videoPath := filepath.Join(e.workDir, "pool", vidA, vidA+".mp4")
	corrupt := append([]byte(nil), mp4...)
	corrupt[len(corrupt)-10] ^= 0xFF
	if err := os.WriteFile(videoPath, corrupt, 0o644); err != nil {
		t.Fatal(err)
	}

	if out, err := e.run("verify", "--fail-on-issues"); err == nil {
		t.Fatalf("verify should fail on sha256 mismatch:\n%s", out)
	}
	e.mustRun("verify", "--requeue")
	if _, err := os.Stat(videoPath); !os.IsNotExist(err) {
		t.Fatalf("corrupt file should be removed after requeue, stat err=%v", err)
	}
	e.mustRun("download")
	got, err := os.ReadFile(videoPath)
	if err != nil || !bytes.Equal(got, mp4) {
		t.Fatalf("requeued video not healed: err=%v", err)
	}
	e.mustRun("verify", "--mode", "container", "--fail-on-issues")
}

func TestCLIFlagValidation(t *testing.T) {
	e := newCLIEnv(t)
	cases := [][]string{
		{"verify", "--seed", "5"},
		{"verify", "--sample", "5", "--limit", "5"},
		{"verify", "--mode", "deep"},
		{"export", "--since", "yesterday"},
		{"export", "--format", "xml"},
		{"seed"},
		{"query", "--format", "yaml", "SELECT 1"},
	}
	for _, args := range cases {
		if out, err := e.run(args...); err == nil {
			t.Errorf("%v should fail:\n%s", args, out)
		}
	}
	// Empty pool guard: verify --requeue refuses a missing pool directory.
	e.mustRun("query", "--allow-write", "CREATE TABLE IF NOT EXISTS scratch (x INTEGER)")
	if out, err := e.run("verify", "--requeue"); err == nil {
		t.Errorf("verify --requeue without a pool dir should fail:\n%s", out)
	}
	if out := e.mustRun("--version"); !strings.Contains(out, "arcxp-video") {
		t.Errorf("unexpected --version output: %s", out)
	}
}

// jsonTail returns the JSON object at the end of combined stdout/stderr output.
func jsonTail(out string) string {
	if i := strings.Index(out, "\n{"); i >= 0 {
		return out[i+1:]
	}
	return out
}
