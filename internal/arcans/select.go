package arcans

import (
	"net/url"
	"path"
	"sort"
	"strings"
)

// IsProgressiveMP4 reports whether a stream is a single-file progressive MP4
// (as opposed to HLS/TS/DASH segment playlists). stream_type "mp4" wins;
// known segmented types are rejected; otherwise the URL path extension
// (.mp4, .m4v, .mov) decides.
func IsProgressiveMP4(s Stream) bool {
	if strings.TrimSpace(s.URL) == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(s.StreamType)) {
	case "mp4":
		return true
	case "ts", "hls", "m3u8", "dash", "mpd", "webm", "flv", "gif":
		return false
	}
	switch URLExt(s.URL) {
	case "mp4", "m4v", "mov":
		return true
	}
	return false
}

// SelectProgressiveMP4 picks the best progressive MP4 rendition:
// highest bitrate, then highest width*height, then highest filesize, then the
// lexicographically smallest URL for determinism. Optional caps (MaxBitrate,
// MaxHeight) exclude larger renditions; if every candidate exceeds the caps the
// smallest candidate is returned so a capped seed never silently drops a video.
func SelectProgressiveMP4(streams []Stream, opts SelectOptions) (Stream, bool) {
	var cands []Stream
	for _, s := range streams {
		if IsProgressiveMP4(s) {
			s.URL = strings.TrimSpace(s.URL)
			cands = append(cands, s)
		}
	}
	if len(cands) == 0 {
		return Stream{}, false
	}
	sort.SliceStable(cands, func(i, j int) bool { return betterStream(cands[i], cands[j]) })

	if opts.MaxBitrate <= 0 && opts.MaxHeight <= 0 {
		return cands[0], true
	}
	for _, s := range cands {
		if opts.MaxBitrate > 0 && int64(s.Bitrate) > int64(opts.MaxBitrate) {
			continue
		}
		if opts.MaxHeight > 0 && int64(s.Height) > int64(opts.MaxHeight) {
			continue
		}
		return s, true
	}
	return cands[len(cands)-1], true
}

func betterStream(a, b Stream) bool {
	if a.Bitrate != b.Bitrate {
		return a.Bitrate > b.Bitrate
	}
	pa, pb := int64(a.Width)*int64(a.Height), int64(b.Width)*int64(b.Height)
	if pa != pb {
		return pa > pb
	}
	if a.Filesize != b.Filesize {
		return a.Filesize > b.Filesize
	}
	return a.URL < b.URL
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
