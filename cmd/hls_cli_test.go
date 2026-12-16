package cmd

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// writeHLSManifest writes one Arc video whose best rendition is an HLS master
// (the lower-bitrate progressive MP4 does not exist on the origin).
func writeHLSManifest(t *testing.T, path, base string) {
	t.Helper()
	video := map[string]any{
		"_id":               vidA,
		"type":              "video",
		"headlines":         map[string]any{"basic": "HLS video"},
		"canonical_website": "mwn",
		"subtitles":         []any{},
		"streams": []map[string]any{
			{"stream_type": "ts", "url": base + "/hls/hlsv4_master.m3u8", "bitrate": 3000, "width": 160, "height": 90, "filesize": 40000},
			{"stream_type": "mp4", "url": base + "/missing.mp4", "bitrate": 1600, "width": 160, "height": 90},
		},
		"last_updated_date": "2026-01-15T10:00:00Z",
	}
	b, err := json.Marshal(video)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCLIHLSFailsFastWithoutFFmpeg(t *testing.T) {
	e := newCLIEnv(t)
	manifest := filepath.Join(e.workDir, "videos.ndjson")
	writeHLSManifest(t, manifest, "https://cdn.invalid")

	out := e.mustRun("seed", "--manifest", manifest)
	if !strings.Contains(out, "rendition=best") || !strings.Contains(out, "streams_hls=1") {
		t.Fatalf("seed output should report HLS streams:\n%s", out)
	}
	out, err := e.run("download", "--ffmpeg", filepath.Join(e.workDir, "no-ffmpeg"))
	if err == nil || !strings.Contains(out, "ffmpeg not found") || !strings.Contains(out, "--ffmpeg") || !strings.Contains(out, "Docker") {
		t.Fatalf("download should fail fast with guidance:\n%s", out)
	}
	if out, err := e.run("seed", "--manifest", manifest, "--rendition", "dash"); err == nil {
		t.Fatalf("invalid --rendition should fail:\n%s", out)
	}
}

func TestCLIHLSEndToEnd(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed; skipping HLS end-to-end test")
	}
	e := newCLIEnv(t)

	hlsDir := t.TempDir()
	gen := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=160x90:rate=10", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=22050",
		"-t", "3", "-c:v", "mpeg2video", "-g", "10", "-c:a", "aac", "-b:a", "32k",
		"-f", "hls", "-hls_time", "1", "-hls_list_size", "0",
		"-hls_segment_filename", filepath.Join(hlsDir, "seg%d.ts"), filepath.Join(hlsDir, "file_160x90.m3u8"))
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("generate HLS: %v\n%s", err, out)
	}
	master := "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=300000,RESOLUTION=160x90\nfile_160x90.m3u8\n" +
		"#EXT-X-IMAGE-STREAM-INF:BANDWIDTH=9000,RESOLUTION=88x48,URI=\"thumbs.m3u8\"\n"
	if err := os.WriteFile(filepath.Join(hlsDir, "hlsv4_master.m3u8"), []byte(master), 0o644); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/hls/", http.StripPrefix("/hls/", http.FileServer(http.Dir(hlsDir))))
	srv := httptest.NewServer(mux)
	defer srv.Close()

	manifest := filepath.Join(e.workDir, "videos.ndjson")
	writeHLSManifest(t, manifest, srv.URL)
	e.mustRun("seed", "--manifest", manifest)

	statusOut := e.mustRun("status", "--json")
	var status struct {
		StreamTypes []struct {
			StreamType string `json:"stream_type"`
			Pending    int64  `json:"pending"`
		} `json:"stream_types"`
	}
	if err := json.Unmarshal([]byte(statusOut), &status); err != nil {
		t.Fatalf("parse status: %v\n%s", err, statusOut)
	}
	if len(status.StreamTypes) != 1 || status.StreamTypes[0].StreamType != "hls" || status.StreamTypes[0].Pending != 1 {
		t.Fatalf("status should show one pending HLS video: %+v", status)
	}

	probeOut := e.mustRun("probe", "--json")
	var probe struct {
		Live                 int64 `json:"live"`
		LiveBytes            int64 `json:"live_bytes"`
		HLSLive              int64 `json:"hls_live"`
		HLSLiveDeclaredBytes int64 `json:"hls_live_declared_bytes"`
	}
	if err := json.Unmarshal([]byte(jsonTail(probeOut)), &probe); err != nil {
		t.Fatalf("parse probe: %v\n%s", err, probeOut)
	}
	if probe.Live != 1 || probe.HLSLive != 1 || probe.LiveBytes != 40000 || probe.HLSLiveDeclaredBytes != 40000 {
		t.Fatalf("probe should size HLS from declared_size: %+v", probe)
	}

	e.mustRun("download", "--ffmpeg", ffmpeg, "--skip-thumbnails")
	videoDir := filepath.Join(e.workDir, "pool", vidA)
	entries, _ := os.ReadDir(videoDir)
	var names []string
	for _, en := range entries {
		names = append(names, en.Name())
	}
	if strings.Join(names, ",") != vidA+".meta.json,"+vidA+".mp4" {
		t.Fatalf("pool dir should hold only the mp4 and sidecar, got %v", names)
	}

	verifyOut := e.mustRun("verify", "--mode", "container", "--json", "--fail-on-issues")
	var vstats struct {
		ContainerOK   int64 `json:"container_ok"`
		SHA256Matched int64 `json:"sha256_matched"`
		MissingETag   int64 `json:"missing_etag"`
	}
	if err := json.Unmarshal([]byte(jsonTail(verifyOut)), &vstats); err != nil {
		t.Fatalf("parse verify: %v\n%s", err, verifyOut)
	}
	if vstats.ContainerOK != 1 || vstats.SHA256Matched != 1 || vstats.MissingETag != 1 {
		t.Fatalf("verify: %+v\n%s", vstats, verifyOut)
	}

	exportPath := filepath.Join(e.workDir, "export.ndjson")
	e.mustRun("export", "--out", exportPath)
	raw, err := os.ReadFile(exportPath)
	if err != nil {
		t.Fatal(err)
	}
	var rec struct {
		Video struct {
			ETag     string `json:"etag"`
			MimeType string `json:"mime_type"`
		} `json:"video"`
		Stream struct {
			Type string `json:"type"`
			URL  string `json:"url"`
		} `json:"stream"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(raw), &rec); err != nil {
		t.Fatalf("parse export: %v\n%s", err, raw)
	}
	if rec.Stream.Type != "hls" || !strings.HasSuffix(rec.Stream.URL, "hlsv4_master.m3u8") || rec.Video.ETag != "" || rec.Video.MimeType != "video/mp4" {
		t.Fatalf("export record: %+v", rec)
	}

	var sidecar struct {
		Stream struct {
			Type string `json:"type"`
		} `json:"stream"`
	}
	sc, _ := os.ReadFile(filepath.Join(videoDir, vidA+".meta.json"))
	if err := json.Unmarshal(sc, &sidecar); err != nil || sidecar.Stream.Type != "hls" {
		t.Fatalf("sidecar stream.type: %v %s", err, sc)
	}
}
