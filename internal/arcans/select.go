package arcans

import (
	"fmt"
	"net/url"
	"path"
	"sort"
	"strings"
)

// Normalized stream kinds recorded in videos.stream_type.
const (
	KindMP4 = "mp4" // single-file progressive MP4/M4V/MOV
	KindHLS = "hls" // HLS (.m3u8) playlist of MPEG-TS/fMP4 segments
)

// Rendition modes for SelectOptions.Rendition (--rendition).
const (
	RenditionBest = "best" // highest quality across progressive MP4 and HLS
	RenditionMP4  = "mp4"  // progressive MP4 only (v0.1.0 behavior)
	RenditionHLS  = "hls"  // HLS only
)

// ParseRendition validates and normalizes a --rendition value ("" = best).
func ParseRendition(raw string) (string, error) {
	switch v := strings.ToLower(strings.TrimSpace(raw)); v {
	case "", RenditionBest:
		return RenditionBest, nil
	case RenditionMP4, RenditionHLS:
		return v, nil
	default:
		return "", fmt.Errorf("invalid rendition %q (valid: best, mp4, hls)", raw)
	}
}

// StreamKind classifies a stream as KindMP4, KindHLS, or "" (unsupported:
// DASH, WebM, GIF, missing URL, unknown extension). stream_type wins; the URL
// path extension decides when stream_type is empty or unknown.
func StreamKind(s Stream) string {
	if strings.TrimSpace(s.URL) == "" {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(s.StreamType)) {
	case "mp4":
		return KindMP4
	case "ts", "hls", "m3u8":
		return KindHLS
	case "dash", "mpd", "webm", "flv", "gif":
		return ""
	}
	return KindForURL(s.URL)
}

// KindForURL classifies a bare URL by its path extension (.mp4/.m4v/.mov or .m3u8).
func KindForURL(raw string) string {
	switch URLExt(raw) {
	case "mp4", "m4v", "mov":
		return KindMP4
	case "m3u8":
		return KindHLS
	}
	return ""
}

// IsProgressiveMP4 reports whether a stream is a single-file progressive MP4
// (as opposed to HLS/TS/DASH segment playlists).
func IsProgressiveMP4(s Stream) bool { return StreamKind(s) == KindMP4 }

// IsHLS reports whether a stream is an HLS (.m3u8) playlist.
func IsHLS(s Stream) bool { return StreamKind(s) == KindHLS }

func renditionAccepts(mode, kind string) bool {
	switch mode {
	case RenditionMP4:
		return kind == KindMP4
	case RenditionHLS:
		return kind == KindHLS
	default:
		return kind == KindMP4 || kind == KindHLS
	}
}

type candidate struct {
	s    Stream
	kind string
}

// SelectStream picks the best rendition allowed by opts.Rendition ("" = best):
// highest bitrate, then highest width*height, then (on an exact bitrate and
// resolution tie) progressive MP4 over HLS, then highest filesize, then the
// lexicographically smallest URL for determinism. Optional caps (MaxBitrate,
// MaxHeight) exclude larger renditions; if every candidate exceeds the caps the
// smallest candidate is returned so a capped seed never silently drops a video.
// It returns the selected stream and its normalized kind (KindMP4 or KindHLS).
func SelectStream(streams []Stream, opts SelectOptions) (Stream, string, bool) {
	mode, err := ParseRendition(opts.Rendition)
	if err != nil {
		mode = RenditionBest
	}
	var cands []candidate
	for _, s := range streams {
		kind := StreamKind(s)
		if kind == "" || !renditionAccepts(mode, kind) {
			continue
		}
		s.URL = strings.TrimSpace(s.URL)
		cands = append(cands, candidate{s: s, kind: kind})
	}
	if len(cands) == 0 {
		return Stream{}, "", false
	}
	sort.SliceStable(cands, func(i, j int) bool { return betterCandidate(cands[i], cands[j]) })

	if opts.MaxBitrate <= 0 && opts.MaxHeight <= 0 {
		return cands[0].s, cands[0].kind, true
	}
	for _, c := range cands {
		if opts.MaxBitrate > 0 && int64(c.s.Bitrate) > int64(opts.MaxBitrate) {
			continue
		}
		if opts.MaxHeight > 0 && int64(c.s.Height) > int64(opts.MaxHeight) {
			continue
		}
		return c.s, c.kind, true
	}
	last := cands[len(cands)-1]
	return last.s, last.kind, true
}

// SelectProgressiveMP4 picks the best progressive MP4 rendition (SelectStream
// restricted to RenditionMP4).
func SelectProgressiveMP4(streams []Stream, opts SelectOptions) (Stream, bool) {
	opts.Rendition = RenditionMP4
	s, _, ok := SelectStream(streams, opts)
	return s, ok
}

func betterCandidate(a, b candidate) bool {
	if a.s.Bitrate != b.s.Bitrate {
		return a.s.Bitrate > b.s.Bitrate
	}
	pa, pb := int64(a.s.Width)*int64(a.s.Height), int64(b.s.Width)*int64(b.s.Height)
	if pa != pb {
		return pa > pb
	}
	if a.kind != b.kind {
		return a.kind == KindMP4 // exact quality tie: a single progressive file needs no remux
	}
	if a.s.Filesize != b.s.Filesize {
		return a.s.Filesize > b.s.Filesize
	}
	return a.s.URL < b.s.URL
}

// URLExt returns the lowercase extension (without dot) of a URL's path, or "".
func URLExt(raw string) string {
	p := raw
	if u, err := url.Parse(strings.TrimSpace(raw)); err == nil {
		p = u.Path
	}
	ext := strings.ToLower(strings.TrimPrefix(path.Ext(p), "."))
	if len(ext) > 8 {
		return ""
	}
	return ext
}
