package arcans

import (
	"encoding/json"
	"strings"
	"testing"
)

// realANS mirrors a Metro World News Arc Video Center document (trimmed).
const realANS = `{
  "_id": "76d123aa-870f-45a1-a9de-cfef32570752",
  "type": "video",
  "video_type": "clip",
  "headlines": {"basic": "Museo mundo de George Lucas"},
  "description": {"basic": "El monumental universo"},
  "duration": 102000,
  "canonical_website": "mwnpuertorico",
  "canonical_url": "/entretenimiento/2026/09/03/museo-mundo-de-george-lucas/video/",
  "subtitles": [],
  "promo_image": {"url": "https://d29sjhnsdwps24.cloudfront.net/09-03-2026/t_dcad_name_file_960x540_1600_v4_.jpg"},
  "promo_items": {"basic": {"type": "image", "url": "https://example.com/fallback.png"}},
  "streams": [
    {"provider": "mediaconvert", "width": 640, "stream_type": "ts", "bitrate": 580, "filesize": 10567668, "url": "https://dtjupcn4q18h3.cloudfront.net/x/mobile.m3u8", "height": 360},
    {"provider": "mediaconvert", "width": 1280, "stream_type": "ts", "bitrate": 3000, "filesize": 42112376, "url": "https://dtjupcn4q18h3.cloudfront.net/x/hlsv4_master.m3u8", "height": 720},
    {"provider": "mediaconvert", "width": 960, "stream_type": "mp4", "bitrate": 1600, "filesize": 22439590, "url": "https://dtjupcn4q18h3.cloudfront.net/x/file_960x540-1600-v4.mp4", "height": 540}
  ],
  "created_date": "2026-09-03T10:00:00Z",
  "first_publish_date": "2026-09-03T11:00:00Z",
  "last_updated_date": "2026-09-04T12:00:00Z"
}`

func TestParseVideoRealPayload(t *testing.T) {
	v, err := ParseVideo([]byte(realANS), SelectOptions{})
	if err != nil {
		t.Fatalf("ParseVideo: %v", err)
	}
	if v.RemoteID != "76d123aa-870f-45a1-a9de-cfef32570752" || v.VideoType != "clip" || v.DurationMS != 102000 {
		t.Fatalf("unexpected video: %+v", v)
	}
	if !v.HasStream || !strings.HasSuffix(v.Stream.URL, "file_960x540-1600-v4.mp4") || v.Stream.Bitrate != 1600 || v.Stream.Filesize != 22439590 {
		t.Fatalf("unexpected selected stream: %+v", v.Stream)
	}
	if !strings.Contains(v.ThumbnailURL, "d29sjhnsdwps24") {
		t.Fatalf("expected promo_image thumbnail, got %q", v.ThumbnailURL)
	}
	if len(v.Subtitles) != 0 {
		t.Fatalf("expected no subtitles from [], got %+v", v.Subtitles)
	}
	if v.Published != "2026-09-03T11:00:00Z" || v.Modified != "2026-09-04T12:00:00Z" {
		t.Fatalf("unexpected timestamps: %+v", v)
	}
	if !json.Valid(v.Raw) || strings.Contains(string(v.Raw), "\n") {
		t.Fatalf("expected compact raw JSON")
	}
}

func TestThumbnailFallbackToPromoItems(t *testing.T) {
	v, err := ParseVideo([]byte(`{"_id":"a1","type":"video","promo_items":{"basic":{"type":"image","url":"https://x/y.png"}}}`), SelectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if v.ThumbnailURL != "https://x/y.png" || v.HasStream {
		t.Fatalf("unexpected: %+v", v)
	}
}

func TestSubtitlesBothShapes(t *testing.T) {
	cases := []struct {
		raw  string
		want int
	}{
		{`{"subtitles": []}`, 0},
		{`{"subtitles": null}`, 0},
		{`{}`, 0},
		{`{"subtitles": {"urls": []}}`, 0},
		{`{"subtitles": {"urls": [{"format":"WEB_VTT","url":"https://s/es.vtt","language":"es"},{"format":"SRT","url":"https://s/en.srt","language":"en"}]}}`, 2},
		{`{"subtitles": [{"format":"vtt","url":"https://s/a.vtt","language":"es"}]}`, 1},
		{`{"subtitles": ["weird"]}`, 0},
		{`{"subtitles": "nope"}`, 0},
	}
	for _, tc := range cases {
		var a ANS
		if err := json.Unmarshal([]byte(tc.raw), &a); err != nil {
			t.Fatalf("unmarshal %s: %v", tc.raw, err)
		}
		if got := len(a.Subtitles.URLs); got != tc.want {
			t.Errorf("%s: got %d tracks, want %d", tc.raw, got, tc.want)
		}
	}
}

func TestSelectProgressiveMP4Ordering(t *testing.T) {
	streams := []Stream{
		{URL: "https://c/a.m3u8", StreamType: "ts", Bitrate: 9000, Width: 1920, Height: 1080},
		{URL: "https://c/low.mp4", StreamType: "mp4", Bitrate: 800, Width: 640, Height: 360, Filesize: 10},
		{URL: "https://c/hi-b.mp4", StreamType: "mp4", Bitrate: 3000, Width: 1280, Height: 720, Filesize: 50},
		{URL: "https://c/hi-a.mp4", StreamType: "mp4", Bitrate: 3000, Width: 1280, Height: 720, Filesize: 50},
		{URL: "https://c/hi-res.mp4", StreamType: "mp4", Bitrate: 3000, Width: 1920, Height: 1080, Filesize: 10},
		{URL: "https://c/hi-big.mp4", StreamType: "mp4", Bitrate: 3000, Width: 1280, Height: 720, Filesize: 99},
		{URL: "https://c/legacy.MOV?sig=1", Bitrate: 100},
	}
	got, ok := SelectProgressiveMP4(streams, SelectOptions{})
	if !ok || got.URL != "https://c/hi-res.mp4" {
		t.Fatalf("resolution tie-break failed: %+v", got)
	}
	got, _ = SelectProgressiveMP4(streams[:4], SelectOptions{})
	if got.URL != "https://c/hi-a.mp4" {
		t.Fatalf("URL tie-break failed: %+v", got)
	}
	got, _ = SelectProgressiveMP4(append(streams[:4:4], streams[5]), SelectOptions{})
	if got.URL != "https://c/hi-big.mp4" {
		t.Fatalf("filesize tie-break failed: %+v", got)
	}
	got, _ = SelectProgressiveMP4(streams, SelectOptions{MaxHeight: 720})
	if got.URL != "https://c/hi-a.mp4" && got.URL != "https://c/hi-big.mp4" {
		t.Fatalf("max-height cap failed: %+v", got)
	}
	got, _ = SelectProgressiveMP4(streams, SelectOptions{MaxBitrate: 1000})
	if got.URL != "https://c/low.mp4" {
		t.Fatalf("max-bitrate cap failed: %+v", got)
	}
	got, _ = SelectProgressiveMP4(streams, SelectOptions{MaxBitrate: 50})
	if got.URL != "https://c/legacy.MOV?sig=1" {
		t.Fatalf("all-capped fallback should pick smallest, got %+v", got)
	}
	if _, ok := SelectProgressiveMP4(streams[:1], SelectOptions{}); ok {
		t.Fatalf("HLS-only streams must not select an MP4")
	}
	if !IsProgressiveMP4(Stream{URL: "https://c/x.m4v"}) || IsProgressiveMP4(Stream{URL: "https://c/x.mp4", StreamType: "hls"}) {
		t.Fatalf("IsProgressiveMP4 URL fallback wrong")
	}
}

func TestFlexIntTolerance(t *testing.T) {
	var s struct {
		A FlexInt `json:"a"`
		B FlexInt `json:"b"`
		C FlexInt `json:"c"`
		D FlexInt `json:"d"`
		E FlexInt `json:"e"`
	}
	if err := json.Unmarshal([]byte(`{"a":"1600","b":102000.6,"c":null,"d":"","e":"abc"}`), &s); err != nil {
		t.Fatal(err)
	}
	if s.A != 1600 || s.B != 102001 || s.C != 0 || s.D != 0 || s.E != 0 {
		t.Fatalf("unexpected FlexInt values: %+v", s)
	}
}

func TestParseStoryInlineVideos(t *testing.T) {
	story := `{
	  "_id": "STORY1", "type": "story", "canonical_website": "MWNMexico",
	  "canonical_url": "/noticias/2026/01/01/story/",
	  "promo_items": {
	    "basic": {"type": "video", "_id": "vid-lead", "streams": [{"stream_type":"mp4","url":"https://c/lead.mp4","bitrate":1000}], "promo_image": {"url":"https://c/lead.jpg"}},
	    "lead_art": {"type": "video", "_id": "vid-lead", "streams": [{"stream_type":"mp4","url":"https://c/lead.mp4"}]}
	  },
	  "content_elements": [
	    {"type": "text", "content": "hello"},
	    {"type": "video", "_id": "vid-body", "subtitles": [], "streams": [{"stream_type":"mp4","url":"https://c/body.mp4","bitrate":500}]},
	    {"type": "reference", "referent": {"type": "video", "id": "vid-ref"}},
	    {"type": "reference", "referent": {"type": "image", "id": "img-1"}},
	    {"type": "list", "items": [{"type": "video", "_id": "vid-nested", "streams": [{"stream_type":"mp4","url":"https://c/n.mp4"}]}]},
	    {"type": "video", "_id": "vid-body", "streams": [{"stream_type":"mp4","url":"https://c/body.mp4"}]}
	  ]
	}`
	st, err := ParseStory([]byte(story), SelectOptions{})
	if err != nil {
		t.Fatalf("ParseStory: %v", err)
	}
	if st.ID != "STORY1" || st.CanonicalWebsite != "mwnmexico" {
		t.Fatalf("unexpected story meta: %+v", st)
	}
	want := []struct{ id, ref string }{
		{"vid-lead", RefStoryLeadArt},
		{"vid-body", RefStoryBody},
		{"vid-ref", RefStoryReference},
		{"vid-nested", RefStoryBody},
	}
	if len(st.Videos) != len(want) {
		t.Fatalf("got %d videos: %+v", len(st.Videos), st.Videos)
	}
	for i, w := range want {
		if st.Videos[i].VideoID != w.id || st.Videos[i].RefType != w.ref {
			t.Errorf("video %d = %s/%s, want %s/%s", i, st.Videos[i].VideoID, st.Videos[i].RefType, w.id, w.ref)
		}
	}
	if st.Videos[0].Video == nil || st.Videos[0].Video.Stream.URL != "https://c/lead.mp4" || st.Videos[0].Video.ThumbnailURL != "https://c/lead.jpg" {
		t.Fatalf("expected inflated lead video, got %+v", st.Videos[0].Video)
	}
	if st.Videos[2].Video != nil {
		t.Fatalf("bare reference must not carry a video document")
	}
}

func TestPlanCompanionsDedupesSubtitleNames(t *testing.T) {
	v := &Video{
		RemoteID:     "abc",
		ThumbnailURL: "https://c/thumb.webp?x=1",
		Subtitles: []SubtitleTrack{
			{Format: "WEB_VTT", URL: "https://s/1.vtt", Language: "es"},
			{Format: "", URL: "https://s/2.vtt", Language: "ES"},
			{Format: "SRT", URL: "https://s/3.srt", Language: "es"},
			{Format: "", URL: "https://s/4", Language: ""},
			{Format: "vtt", URL: "https://s/1.vtt", Language: "es"},
			{Format: "vtt", URL: "https://s/5.vtt", Language: "es"},
		},
	}
	got := PlanCompanions(v)
	names := make([]string, len(got))
	for i, c := range got {
		names[i] = c.FileName
	}
	want := []string{
		"abc.thumb.webp",
		"abc.sub.es.vtt",
		"abc.sub.es.2.vtt",
		"abc.sub.es.srt",
		"abc.sub.und.vtt",
		"abc.sub.es.3.vtt",
		"abc.meta.json",
	}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("companion names:\n got %v\nwant %v", names, want)
	}
	if got[len(got)-1].Kind != KindMetadata || got[0].Kind != KindThumbnail {
		t.Fatalf("unexpected kinds: %+v", got)
	}
}

func TestSidecarMarshalDropsInvalidANS(t *testing.T) {
	b, err := Sidecar{RemoteID: "x", ArcANS: json.RawMessage(`{bad`)}.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(b) || strings.Contains(string(b), "arc_ans") || !strings.Contains(string(b), SidecarSchema) {
		t.Fatalf("unexpected sidecar: %s", b)
	}
}
