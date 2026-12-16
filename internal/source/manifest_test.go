package source

import (
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jdeepd/arcxp-video/internal/arcans"
	"github.com/jdeepd/arcxp-video/internal/config"
	"github.com/jdeepd/arcxp-video/internal/store"
)

func singleSite(t *testing.T) *config.SiteRegistry {
	t.Helper()
	reg, err := config.LoadSiteRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

func multiSite(t *testing.T) *config.SiteRegistry {
	t.Helper()
	reg, err := config.LoadSiteRegistry(filepath.Join("..", "..", "examples", "sites.mwn.json"))
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

const (
	videoID = "VIDEOVIDEOVIDEOVIDEOVIDEO1"
	storyID = "STORYSTORYSTORYSTORYSTORY1"
)

// videoANS mirrors a real Arc Video Center document: HLS (ts) renditions plus
// one progressive MP4, empty subtitles, duration in milliseconds.
const videoANS = `{"_id":"` + videoID + `","type":"video","video_type":"clip","canonical_website":"mwnpuertorico",
"headlines":{"basic":"Titular"},"description":{"basic":"Desc"},"duration":102000,
"promo_image":{"url":"https://d29sjhnsdwps24.cloudfront.net/thumb.jpg"},
"subtitles":[],
"streams":[
 {"stream_type":"ts","url":"https://cdn/v/file_1280x720-2000-v4.m3u8","bitrate":2000,"width":1280,"height":720},
 {"stream_type":"mp4","url":"https://cdn/v/file_960x540-1600-v4.mp4","bitrate":1600,"width":960,"height":540,"filesize":22439590}
],
"last_updated_date":"2026-01-15T10:00:00Z"}`

const storyANS = `{"_id":"` + storyID + `","type":"story","canonical_website":"mwnmexico",
"promo_items":{"lead_art":{"_id":"LEADLEADLEADLEADLEADLEAD01","type":"video","streams":[{"stream_type":"mp4","url":"https://cdn/v/lead.mp4","bitrate":900}]}},
"content_elements":[
 {"type":"text","content":"hola"},
 {"_id":"` + videoID + `","type":"video","streams":[{"stream_type":"mp4","url":"https://cdn/v/file_960x540-1600-v4.mp4","bitrate":1600}]},
 {"_id":"BAREBAREBAREBAREBAREBARE01","type":"reference","referent":{"type":"video","id":"BAREBAREBAREBAREBAREBARE01"}}
],
"last_updated_date":"2026-01-16T10:00:00Z"}`

const flatRow = `{"remote_id":"FLATFLATFLATFLATFLATFLAT01","stream_url":"https://cdn/v/flat.mp4","thumbnail_url":"https://cdn/i/flat.png",
"site_slug":"mwnchile","rmt_modified":"2026-01-10 08:00:00","subtitles":{"urls":[{"url":"https://cdn/s/flat.vtt","language":"es"}]}}`

func collect(t *testing.T, opts ManifestOptions) ([]store.SeedVideo, Summary) {
	t.Helper()
	var got []store.SeedVideo
	sum, err := StreamManifest(opts, func(b []store.SeedVideo) (store.SeedStats, error) {
		got = append(got, b...)
		return store.SeedStats{VideosNew: len(b)}, nil
	})
	if err != nil {
		t.Fatalf("StreamManifest: %v", err)
	}
	return got, sum
}

func byID(items []store.SeedVideo) map[string][]store.SeedVideo {
	m := map[string][]store.SeedVideo{}
	for _, it := range items {
		m[it.RemoteID] = append(m[it.RemoteID], it)
	}
	return m
}

func TestManifestVideoStoryAndFlatRows(t *testing.T) {
	input := videoANS + "\n" + storyANS + "\n" + flatRow + "\n\n"
	// Collapse the pretty-printed docs onto single lines.
	var lines []string
	for _, doc := range []string{videoANS, storyANS, flatRow} {
		lines = append(lines, strings.ReplaceAll(doc, "\n", ""))
	}
	input = strings.Join(lines, "\n") + "\n\n"

	got, sum := collect(t, ManifestOptions{
		Path: "-", Stdin: strings.NewReader(input),
		Builder: Builder{Registry: multiSite(t), PoolPrefix: "metroworldnews"},
	})
	if sum.LinesRead != 3 {
		t.Fatalf("lines read = %d", sum.LinesRead)
	}
	m := byID(got)

	// Default rendition (best): the 2000 kbps HLS stream beats the 1600 kbps MP4.
	canon := m[videoID][0]
	if !canon.Canonical || canon.StreamURL != "https://cdn/v/file_1280x720-2000-v4.m3u8" || canon.StreamType != "hls" || canon.StreamBitrate != 2000 {
		t.Fatalf("canonical video: %+v", canon)
	}
	if canon.DurationMS != 102000 || canon.Title != "Titular" {
		t.Fatalf("metadata: %+v", canon)
	}
	if canon.PoolRel != "metroworldnews/"+videoID+"/"+videoID+".mp4" {
		t.Fatalf("pool_rel = %s", canon.PoolRel)
	}
	if len(canon.Refs) != 1 || canon.Refs[0].SiteSlug != "mwnpuertorico" || canon.Refs[0].BlogID != 13 || canon.Refs[0].RefType != arcans.RefManifest {
		t.Fatalf("canonical refs: %+v", canon.Refs)
	}
	var kinds []string
	for _, c := range canon.Companions {
		kinds = append(kinds, c.Kind+":"+filepath.Base(c.PoolRel))
	}
	if strings.Join(kinds, ",") != "thumbnail:"+videoID+".thumb.jpg,metadata:"+videoID+".meta.json" {
		t.Fatalf("companions: %v", kinds)
	}

	// Story body embed of the same video: non-canonical, story_body ref on blog 2.
	if len(m[videoID]) != 2 {
		t.Fatalf("expected canonical + story embed for %s, got %d", videoID, len(m[videoID]))
	}
	embed := m[videoID][1]
	if embed.Canonical || len(embed.Refs) != 1 || embed.Refs[0].RefType != arcans.RefStoryBody ||
		embed.Refs[0].BlogID != 2 || embed.Refs[0].SourceRemoteID != storyID {
		t.Fatalf("story embed: %+v", embed)
	}
	if lead := m["LEADLEADLEADLEADLEADLEAD01"]; len(lead) != 1 || lead[0].Refs[0].RefType != arcans.RefStoryLeadArt {
		t.Fatalf("lead art: %+v", lead)
	}
	if bare := m["BAREBAREBAREBAREBAREBARE01"]; len(bare) != 1 || !bare[0].Unresolved || bare[0].Refs[0].RefType != arcans.RefStoryReference {
		t.Fatalf("bare reference: %+v", bare)
	}

	flat := m["FLATFLATFLATFLATFLATFLAT01"][0]
	if flat.StreamURL != "https://cdn/v/flat.mp4" || flat.StreamType != "mp4" || flat.RmtModified != "2026-01-10T08:00:00Z" {
		t.Fatalf("flat row: %+v", flat)
	}
	if len(flat.Refs) != 1 || flat.Refs[0].BlogID != 3 {
		t.Fatalf("flat ref: %+v", flat.Refs)
	}
	var subs int
	for _, c := range flat.Companions {
		if c.Kind == "subtitle" {
			subs++
			if filepath.Base(c.PoolRel) != "FLATFLATFLATFLATFLATFLAT01.sub.es.vtt" {
				t.Fatalf("subtitle pool_rel = %s", c.PoolRel)
			}
		}
	}
	if subs != 1 {
		t.Fatalf("flat subtitles = %d", subs)
	}
}

func TestManifestSiteFilterAndGzip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "m.ndjson.gz")
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	for _, doc := range []string{videoANS, storyANS, flatRow} {
		_, _ = zw.Write([]byte(strings.ReplaceAll(doc, "\n", "") + "\n"))
	}
	_ = zw.Close()
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	reg := multiSite(t)
	mx, err := reg.Resolve("mwnmexico")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := collect(t, ManifestOptions{Path: path, Builder: Builder{Registry: reg}, Sites: []config.Site{mx}})
	if len(got) == 0 {
		t.Fatal("no rows for mwnmexico")
	}
	for _, it := range got {
		for _, r := range it.Refs {
			if r.SiteSlug != "mwnmexico" {
				t.Fatalf("row for another site leaked: %+v", it)
			}
		}
	}
}

func TestManifestRenditionMP4Mode(t *testing.T) {
	line := strings.ReplaceAll(videoANS, "\n", "")
	got, _ := collect(t, ManifestOptions{
		Path: "-", Stdin: strings.NewReader(line + "\n"),
		Builder: Builder{Registry: multiSite(t), Select: arcans.SelectOptions{Rendition: arcans.RenditionMP4}},
	})
	if len(got) != 1 || got[0].StreamURL != "https://cdn/v/file_960x540-1600-v4.mp4" || got[0].StreamType != "mp4" ||
		got[0].StreamBitrate != 1600 || got[0].DeclaredSize != 22439590 {
		t.Fatalf("mp4 mode should keep v0.1.0 selection: %+v", got)
	}
}

func TestManifestNoMatchingRendition(t *testing.T) {
	hlsOnly := `{"_id":"HLSHLSHLSHLSHLSHLSHLSHLS01","type":"video","canonical_website":"mwn","streams":[{"stream_type":"ts","url":"https://cdn/a.m3u8","filesize":1234}]}`
	mp4Only := `{"_id":"MP4MP4MP4MP4MP4MP4MP4MP401","type":"video","canonical_website":"mwn","streams":[{"stream_type":"mp4","url":"https://cdn/a.mp4"}]}`
	dashOnly := `{"_id":"DASHDASHDASHDASHDASHDASH01","type":"video","canonical_website":"mwn","streams":[{"stream_type":"dash","url":"https://cdn/a.mpd"}]}`
	flatHLS := `{"remote_id":"FLATHLSFLATHLSFLATHLSFL01","stream_url":"https://cdn/f.m3u8","site_slug":"mwn"}`
	input := strings.Join([]string{hlsOnly, mp4Only, dashOnly, flatHLS}, "\n") + "\n"
	run := func(mode string) map[string]store.SeedVideo {
		got, _ := collect(t, ManifestOptions{Path: "-", Stdin: strings.NewReader(input),
			Builder: Builder{Registry: singleSite(t), Select: arcans.SelectOptions{Rendition: mode}}})
		out := map[string]store.SeedVideo{}
		for _, it := range got {
			out[it.RemoteID] = it
		}
		return out
	}
	best := run(arcans.RenditionBest)
	if h := best["HLSHLSHLSHLSHLSHLSHLSHLS01"]; h.StreamType != "hls" || h.StreamURL != "https://cdn/a.m3u8" || h.DeclaredSize != 1234 {
		t.Fatalf("best HLS-only: %+v", h)
	}
	if d := best["DASHDASHDASHDASHDASHDASH01"]; d.StreamURL != "" || d.NoStreamReason != NoMatchingStream {
		t.Fatalf("best DASH-only: %+v", d)
	}
	if f := best["FLATHLSFLATHLSFLATHLSFL01"]; f.StreamType != "hls" {
		t.Fatalf("flat .m3u8 row: %+v", f)
	}
	hls := run(arcans.RenditionHLS)
	if mp := hls["MP4MP4MP4MP4MP4MP4MP4MP401"]; mp.StreamURL != "" || mp.NoStreamReason != NoHLSStream {
		t.Fatalf("hls mode with MP4-only: %+v", mp)
	}
	mp4 := run(arcans.RenditionMP4)
	if f := mp4["FLATHLSFLATHLSFLATHLSFL01"]; f.StreamURL != "" || f.NoStreamReason != NoProgressiveMP4 {
		t.Fatalf("mp4 mode with flat .m3u8 row: %+v", f)
	}
}

func TestManifestNoMP4AndUnsafeIDs(t *testing.T) {
	hlsOnly := `{"_id":"HLSHLSHLSHLSHLSHLSHLSHLS01","type":"video","canonical_website":"mwn","streams":[{"stream_type":"ts","url":"https://cdn/a.m3u8"}]}`
	unsafe := `{"remote_id":"../../etc/passwd","stream_url":"https://cdn/x.mp4"}`
	got, sum := collect(t, ManifestOptions{
		Path: "-", Stdin: strings.NewReader(hlsOnly + "\n" + unsafe + "\n"),
		Builder: Builder{Registry: singleSite(t), Select: arcans.SelectOptions{Rendition: arcans.RenditionMP4}},
	})
	if len(got) != 1 || got[0].NoStreamReason != NoProgressiveMP4 || got[0].StreamURL != "" {
		t.Fatalf("HLS-only video should be recorded without a stream: %+v", got)
	}
	if sum.RowsSkipped < 1 {
		t.Fatalf("unsafe id should be skipped, summary: %+v", sum)
	}

	// Malformed JSON fails fast with the line number instead of silently skipping.
	_, err := StreamManifest(ManifestOptions{Path: "-", Stdin: strings.NewReader(hlsOnly + "\nnot json\n"), Builder: Builder{Registry: singleSite(t)}},
		func(b []store.SeedVideo) (store.SeedStats, error) { return store.SeedStats{}, nil })
	if err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("expected line-numbered parse error, got %v", err)
	}
}

func TestBuildMapQuery(t *testing.T) {
	q, args := BuildMapQuery("`wp_arcxp_migration_map_post`", "video", false, nil, 0, "", "", 500)
	if !strings.Contains(q, "posttype = ? AND id > ?") || strings.Contains(q, "LIKE") || len(args) != 3 {
		t.Fatalf("map query: %s %v", q, args)
	}
	q, args = BuildMapQuery("`wp_arcxp_migration_map_post`", "post", true, []string{"mwn", "mwnchile"}, 42, "2026-01-01 00:00:00", "2026-01-31 23:59:59.999999", 100)
	for _, want := range []string{"remote_data LIKE ?", "website IN (?,?)", "rmt_modified >= ?", "rmt_modified <= ?", "ORDER BY id ASC LIMIT ?"} {
		if !strings.Contains(q, want) {
			t.Fatalf("stories query lacks %q:\n%s", want, q)
		}
	}
	if len(args) != 8 || args[1] != int64(42) || args[len(args)-1] != 100 {
		t.Fatalf("stories args: %v", args)
	}
}
