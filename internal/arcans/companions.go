package arcans

import (
	"strconv"
	"strings"
)

// Companion kinds stored in the companions table.
const (
	KindThumbnail = "thumbnail"
	KindSubtitle  = "subtitle"
	KindMetadata  = "metadata"
)

// CompanionFile is a planned companion download (or generated sidecar) for a video.
type CompanionFile struct {
	Kind     string
	Lang     string
	Format   string
	URL      string // empty for the generated metadata sidecar
	FileName string // file name inside the video's UUID directory
}

// VideoFileName returns "<uuid>.mp4" for the canonical video binary.
func VideoFileName(remoteID string) string { return remoteID + ".mp4" }

// MetaFileName returns "<uuid>.meta.json" for the metadata sidecar.
func MetaFileName(remoteID string) string { return remoteID + ".meta.json" }

var imageExts = map[string]string{
	"jpg": "jpg", "jpeg": "jpg", "jpe": "jpg", "png": "png", "gif": "gif", "webp": "webp", "avif": "avif",
}

// ThumbnailExt derives a thumbnail extension from its URL (default "jpg").
func ThumbnailExt(rawURL string) string {
	if e, ok := imageExts[URLExt(rawURL)]; ok {
		return e
	}
	return "jpg"
}

var subtitleExts = map[string]string{
	"vtt": "vtt", "webvtt": "vtt", "srt": "srt", "dfxp": "dfxp", "ttml": "ttml", "xml": "xml", "scc": "scc", "sbv": "sbv",
}

// SubtitleExt derives a subtitle extension from the track format, then its URL (default "vtt").
func SubtitleExt(t SubtitleTrack) string {
	if e, ok := subtitleExts[strings.ToLower(strings.TrimSpace(t.Format))]; ok {
		return e
	}
	if e, ok := subtitleExts[URLExt(t.URL)]; ok {
		return e
	}
	return "vtt"
}

// NormalizeLang returns a filesystem-safe lowercase language tag ("und" if empty).
func NormalizeLang(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-' || r == '_':
			b.WriteByte('-')
		}
		if b.Len() >= 35 {
			break
		}
	}
	s := strings.Trim(b.String(), "-")
	if s == "" {
		return "und"
	}
	return s
}

// PlanCompanions returns the thumbnail, subtitle, and metadata companion files
// for a video. Subtitle names are de-duplicated deterministically when several
// tracks share a language and extension: <uuid>.sub.es.vtt, <uuid>.sub.es.2.vtt, ...
// Duplicate subtitle URLs are dropped.
func PlanCompanions(v *Video) []CompanionFile {
	if v == nil || v.RemoteID == "" {
		return nil
	}
	id := v.RemoteID
	var out []CompanionFile
	if v.ThumbnailURL != "" {
		out = append(out, CompanionFile{
			Kind:     KindThumbnail,
			URL:      v.ThumbnailURL,
			FileName: id + ".thumb." + ThumbnailExt(v.ThumbnailURL),
		})
	}
	used := make(map[string]int)
	seenURL := make(map[string]bool)
	for _, t := range v.Subtitles {
		if t.URL == "" || seenURL[t.URL] {
			continue
		}
		seenURL[t.URL] = true
		lang := NormalizeLang(t.Language)
		ext := SubtitleExt(t)
		key := lang + "." + ext
		used[key]++
		name := id + ".sub." + lang + "." + ext
		if n := used[key]; n > 1 {
			name = id + ".sub." + lang + "." + strconv.Itoa(n) + "." + ext
		}
		out = append(out, CompanionFile{
			Kind:     KindSubtitle,
			Lang:     lang,
			Format:   strings.ToLower(strings.TrimSpace(t.Format)),
			URL:      t.URL,
			FileName: name,
		})
	}
	out = append(out, CompanionFile{Kind: KindMetadata, FileName: MetaFileName(id)})
	return out
}
