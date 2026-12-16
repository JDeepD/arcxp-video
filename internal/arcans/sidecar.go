package arcans

import (
	"bytes"
	"encoding/json"
)

// SidecarSchema identifies the <uuid>.meta.json sidecar format.
const SidecarSchema = "arcxp-video/sidecar/v1"

// Sidecar is the destination-agnostic metadata document written next to each
// archived video as <uuid>.meta.json. Paths are relative to the video's directory.
type Sidecar struct {
	Schema           string          `json:"schema"`
	RemoteID         string          `json:"remote_id"`
	VideoType        string          `json:"video_type,omitempty"`
	Title            string          `json:"title,omitempty"`
	Description      string          `json:"description,omitempty"`
	DurationMS       int64           `json:"duration_ms,omitempty"`
	CanonicalWebsite string          `json:"canonical_website,omitempty"`
	CanonicalURL     string          `json:"canonical_url,omitempty"`
	Created          string          `json:"created,omitempty"`
	Published        string          `json:"published,omitempty"`
	Modified         string          `json:"modified,omitempty"`
	Video            SidecarFile     `json:"video"`
	Stream           SidecarStream   `json:"stream"`
	Thumbnail        *SidecarFile    `json:"thumbnail,omitempty"`
	Subtitles        []SidecarFile   `json:"subtitles,omitempty"`
	Refs             []SidecarRef    `json:"refs,omitempty"`
	GeneratedAt      string          `json:"generated_at"`
	Generator        string          `json:"generator"`
	ArcANS           json.RawMessage `json:"arc_ans,omitempty"`
}

// SidecarFile describes one archived file.
type SidecarFile struct {
	File     string `json:"file"`
	URL      string `json:"url,omitempty"`
	Lang     string `json:"lang,omitempty"`
	Status   string `json:"status,omitempty"`
	Size     int64  `json:"size,omitempty"`
	SHA256   string `json:"sha256,omitempty"`
	MD5      string `json:"md5,omitempty"`
	MimeType string `json:"mime_type,omitempty"`
}

// SidecarStream records the selected Arc rendition.
type SidecarStream struct {
	URL          string `json:"url"`
	Type         string `json:"type,omitempty"` // mp4 or hls
	Width        int    `json:"width,omitempty"`
	Height       int    `json:"height,omitempty"`
	Bitrate      int    `json:"bitrate,omitempty"`
	DeclaredSize int64  `json:"declared_size,omitempty"`
}

// SidecarRef records one site/story that references the video.
type SidecarRef struct {
	BlogID         int    `json:"blog_id,omitempty"`
	SiteSlug       string `json:"site_slug,omitempty"`
	RefType        string `json:"ref_type"`
	SourcePostID   int64  `json:"source_post_id,omitempty"`
	SourceRemoteID string `json:"source_remote_id,omitempty"`
	WebsiteURL     string `json:"website_url,omitempty"`
}

// Marshal renders the sidecar as indented JSON with a trailing newline.
// An invalid ArcANS payload is dropped rather than producing invalid JSON.
func (s Sidecar) Marshal() ([]byte, error) {
	if s.Schema == "" {
		s.Schema = SidecarSchema
	}
	if len(s.ArcANS) > 0 && !json.Valid(s.ArcANS) {
		s.ArcANS = nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(s); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
