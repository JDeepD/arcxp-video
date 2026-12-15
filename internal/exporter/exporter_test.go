package exporter

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/csv"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jdeepd/arcxp-video/internal/store"
)

const (
	idA = "AAAAAAAAAAAAAAAAAAAAAAAAAA"
	idB = "BBBBBBBBBBBBBBBBBBBBBBBBBB"
)

func fixture(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "videos.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	mk := func(id, site string, blog int) store.SeedVideo {
		return store.SeedVideo{
			RemoteID: id, Title: "Title " + id, CanonicalWebsite: site, StreamURL: "https://cdn/" + id + ".mp4",
			StreamWidth: 960, StreamHeight: 540, StreamBitrate: 1600, DeclaredSize: 1234,
			PoolRel: id + "/" + id + ".mp4", Canonical: true,
			Companions: []store.SeedCompanion{
				{Kind: "thumbnail", URL: "https://img/" + id + ".jpg", PoolRel: id + "/" + id + ".thumb.jpg"},
				{Kind: "subtitle", Lang: "es", URL: "https://sub/" + id + ".vtt", PoolRel: id + "/" + id + ".sub.es.vtt"},
				{Kind: "metadata", PoolRel: id + "/" + id + ".meta.json"},
			},
			Refs: []store.SeedRef{
				{BlogID: blog, SiteSlug: site, RefType: "standalone"},
				{BlogID: blog, SiteSlug: site, RefType: "story_body", SourcePostID: 77, SourceRemoteID: "STORY"},
			},
		}
	}
	if _, err := st.UpsertSeedBatch([]store.SeedVideo{mk(idA, "mwn", 14), mk(idB, "mwnmexico", 2)}); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		if _, err := st.DB().Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE videos SET status='completed', file_size=1234, sha256='aa', md5='bb', etag='"bb"', mime_type='video/mp4',
		downloaded_at='2026-02-01T00:00:00Z' WHERE remote_id=?`, idA)
	exec(`UPDATE companions SET status='completed', file_size=10, sha256='cc' WHERE remote_id=?`, idA)
	exec(`UPDATE videos SET status='failed', permanent=1, http_status=403, error='HTTP 403' WHERE remote_id=?`, idB)
	return st
}

func export(t *testing.T, st *store.Store, opts Options, since string) []byte {
	t.Helper()
	var buf bytes.Buffer
	opts.Stdout = &buf
	if opts.Out == "" {
		opts.Out = "-"
	}
	if opts.PoolDir == "" {
		opts.PoolDir = "pool"
	}
	if _, err := Export(context.Background(), st, opts, since); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestExportNDJSONCompletedWithRefs(t *testing.T) {
	st := fixture(t)
	out := export(t, st, Options{Format: FormatNDJSON, IncludeRefs: true}, "")
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected only the completed video, got %d lines:\n%s", len(lines), out)
	}
	var rec Record
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Schema != ExportSchema || rec.RemoteID != idA || rec.Status != "completed" {
		t.Fatalf("record: %+v", rec)
	}
	if rec.Video.Path != filepath.Join("pool", idA, idA+".mp4") || rec.Video.SHA256 != "aa" || rec.Video.Size != 1234 {
		t.Fatalf("video ref: %+v", rec.Video)
	}
	if rec.Stream.Bitrate != 1600 || rec.Stream.Height != 540 {
		t.Fatalf("stream spec: %+v", rec.Stream)
	}
	if rec.Thumbnail == nil || rec.Metadata == nil || len(rec.Subtitles) != 1 || rec.Subtitles[0].Lang != "es" {
		t.Fatalf("companions: thumb=%v meta=%v subs=%v", rec.Thumbnail, rec.Metadata, rec.Subtitles)
	}
	if rec.RefCount != 2 || len(rec.Refs) != 2 || len(rec.Sites) != 1 || rec.Sites[0] != "mwn" {
		t.Fatalf("refs: count=%d refs=%v sites=%v", rec.RefCount, rec.Refs, rec.Sites)
	}
}

func TestExportStatusSiteAndSinceFilters(t *testing.T) {
	st := fixture(t)
	all := export(t, st, Options{Format: FormatNDJSON, Status: "all"}, "")
	if n := strings.Count(string(all), "\n"); n != 2 {
		t.Fatalf("--status all: %d records", n)
	}
	failed := export(t, st, Options{Format: FormatNDJSON, Status: "failed"}, "")
	if !strings.Contains(string(failed), idB) || strings.Contains(string(failed), idA) {
		t.Fatalf("--status failed: %s", failed)
	}
	mx := export(t, st, Options{Format: FormatNDJSON, Status: "all", Filter: store.Filter{SiteSlugs: []string{"mwnmexico"}}}, "")
	if strings.Contains(string(mx), idA) || !strings.Contains(string(mx), idB) {
		t.Fatalf("site filter leaked: %s", mx)
	}
	since, err := NormalizeSince("2026-03-01")
	if err != nil {
		t.Fatal(err)
	}
	if out := export(t, st, Options{Format: FormatNDJSON}, since); len(bytes.TrimSpace(out)) != 0 {
		t.Fatalf("--since after download should exclude the video: %s", out)
	}
	since, _ = NormalizeSince("2026-01-15")
	if out := export(t, st, Options{Format: FormatNDJSON}, since); !strings.Contains(string(out), idA) {
		t.Fatal("--since before download should include the video")
	}
	if _, err := NormalizeSince("last tuesday"); err == nil {
		t.Fatal("invalid --since accepted")
	}
	if _, err := StatusList("done"); err == nil {
		t.Fatal("invalid --status accepted")
	}
}

func TestExportJSONAndCSV(t *testing.T) {
	st := fixture(t)
	var arr []Record
	if err := json.Unmarshal(export(t, st, Options{Format: FormatJSON, Status: "all"}, ""), &arr); err != nil || len(arr) != 2 {
		t.Fatalf("json array: %v len=%d", err, len(arr))
	}
	empty := export(t, st, Options{Format: FormatJSON, Status: "pending"}, "")
	var none []Record
	if err := json.Unmarshal(empty, &none); err != nil || none == nil || len(none) != 0 {
		t.Fatalf("empty json export should be an empty array, got %q (%v)", empty, err)
	}
	rows, err := csv.NewReader(bytes.NewReader(export(t, st, Options{Format: FormatCSV, Status: "all"}, ""))).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 || rows[0][0] != "remote_id" {
		t.Fatalf("csv rows: %v", rows)
	}
	for _, r := range rows[1:] {
		if len(r) != len(rows[0]) {
			t.Fatalf("csv row width mismatch: %v", r)
		}
	}
	if _, err := ParseFormat("xml"); err == nil {
		t.Fatal("invalid format accepted")
	}
}

func TestExportGzipFileAndAbsPaths(t *testing.T) {
	st := fixture(t)
	dir := t.TempDir()
	out := filepath.Join(dir, "export.ndjson.gz")
	pool := filepath.Join(dir, "pool")
	stats, err := Export(context.Background(), st, Options{Out: out, Format: FormatNDJSON, PoolDir: pool, AbsPaths: true}, "")
	if err != nil {
		t.Fatal(err)
	}
	if stats.Records != 1 {
		t.Fatalf("records = %d", stats.Records)
	}
	f, err := os.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("not gzip: %v", err)
	}
	body, _ := io.ReadAll(zr)
	var rec Record
	if err := json.Unmarshal(bytes.TrimSpace(body), &rec); err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(rec.Video.Path) || rec.Video.Path != filepath.Join(pool, idA, idA+".mp4") {
		t.Fatalf("abs path = %s", rec.Video.Path)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp") {
			t.Fatalf("temp file left behind: %s", e.Name())
		}
	}
}
