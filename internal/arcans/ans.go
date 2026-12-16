// Package arcans parses Arc XP Video Center ANS payloads: canonical video
// documents, inline story video embeds, rendition selection (progressive MP4
// and HLS), subtitle tracks (tolerating both [] and {"urls": [...]}), companion
// file naming, and the per-video metadata sidecar.
package arcans

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// FlexInt decodes JSON numbers, numeric strings, floats, and null into an int64.
// Arc payloads occasionally carry bitrate/filesize/duration as strings or floats.
type FlexInt int64

// UnmarshalJSON implements json.Unmarshaler.
func (f *FlexInt) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	if strings.HasPrefix(s, `"`) {
		var str string
		if err := json.Unmarshal(b, &str); err != nil {
			return err
		}
		s = strings.TrimSpace(str)
		if s == "" {
			*f = 0
			return nil
		}
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		*f = FlexInt(n)
		return nil
	}
	fl, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(fl) || math.IsInf(fl, 0) {
		// Tolerate garbage rather than rejecting an otherwise valid video document.
		*f = 0
		return nil
	}
	*f = FlexInt(math.Round(fl))
	return nil
}

// Stream is one rendition from an Arc Video ANS `streams[]` array.
type Stream struct {
	URL        string  `json:"url"`
	StreamType string  `json:"stream_type"`
	Provider   string  `json:"provider,omitempty"`
	Bitrate    FlexInt `json:"bitrate"`
	Width      FlexInt `json:"width"`
	Height     FlexInt `json:"height"`
	Filesize   FlexInt `json:"filesize"`
}

// SubtitleTrack is one entry of `subtitles.urls[]`.
type SubtitleTrack struct {
	Format   string `json:"format"`
	URL      string `json:"url"`
	Language string `json:"language"`
}

// Subtitles tolerates both shapes seen in real Arc Video Center ANS:
//
//	"subtitles": []                                   (common: no captions)
//	"subtitles": {"urls": [{"format":..,"url":..,"language":..}]}
//
// A non-empty array of track objects and null are also accepted.
type Subtitles struct {
	URLs []SubtitleTrack `json:"urls"`
}

// UnmarshalJSON implements json.Unmarshaler.
func (s *Subtitles) UnmarshalJSON(b []byte) error {
	trimmed := bytes.TrimSpace(b)
	s.URLs = nil
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	switch trimmed[0] {
	case '[':
		var tracks []SubtitleTrack
		if err := json.Unmarshal(trimmed, &tracks); err != nil {
			// Unknown array element shape: ignore rather than fail the whole video.
			return nil
		}
		s.URLs = tracks
		return nil
	case '{':
		var obj struct {
			URLs []SubtitleTrack `json:"urls"`
		}
		if err := json.Unmarshal(trimmed, &obj); err != nil {
			return nil
		}
		s.URLs = obj.URLs
		return nil
	default:
		return nil
	}
}

type textField struct {
	Basic string `json:"basic"`
}

type promoImage struct {
	URL    string  `json:"url"`
	Width  FlexInt `json:"width"`
	Height FlexInt `json:"height"`
}

type promoItem struct {
	ID   string `json:"_id"`
	Type string `json:"type"`
	URL  string `json:"url"`
}

// ANS is the subset of an Arc Video Center document used for archival.
type ANS struct {
	ID               string     `json:"_id"`
	Type             string     `json:"type"`
	VideoType        string     `json:"video_type"`
	Headlines        textField  `json:"headlines"`
	Description      textField  `json:"description"`
	Subheadlines     textField  `json:"subheadlines"`
	Duration         FlexInt    `json:"duration"`
	CanonicalWebsite string     `json:"canonical_website"`
	CanonicalURL     string     `json:"canonical_url"`
	WebsiteURL       string     `json:"website_url"`
	Streams          []Stream   `json:"streams"`
	Subtitles        Subtitles  `json:"subtitles"`
	PromoImage       promoImage `json:"promo_image"`
	PromoItems       struct {
		Basic promoItem `json:"basic"`
	} `json:"promo_items"`
	CreatedDate      string `json:"created_date"`
	PublishDate      string `json:"publish_date"`
	FirstPublishDate string `json:"first_publish_date"`
	LastUpdatedDate  string `json:"last_updated_date"`
}

// Video is a normalized Arc video ready for seeding.
type Video struct {
	RemoteID         string
	VideoType        string
	Title            string
	Description      string
	DurationMS       int64
	CanonicalWebsite string
	CanonicalURL     string
	Streams          []Stream
	Stream           Stream // selected rendition (zero value if none)
	StreamKind       string // KindMP4 or KindHLS when HasStream
	HasStream        bool
	ThumbnailURL     string
	Subtitles        []SubtitleTrack
	Created          string
	Published        string
	Modified         string
	Raw              json.RawMessage
}

// SelectOptions controls rendition selection: which stream kinds qualify
// (Rendition: best, mp4, or hls; "" = best) and optional caps (0 = no cap).
type SelectOptions struct {
	Rendition  string
	MaxBitrate int // kbps as reported in streams[].bitrate
	MaxHeight  int // pixels
}

// ParseVideo decodes one Arc Video ANS document and selects its rendition.
func ParseVideo(raw []byte, sel SelectOptions) (*Video, error) {
	var a ANS
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, fmt.Errorf("decode video ANS: %w", err)
	}
	v := FromANS(a, sel)
	if v.RemoteID == "" {
		return nil, fmt.Errorf("video ANS has no _id")
	}
	v.Raw = compactRaw(raw)
	return v, nil
}

// FromANS normalizes a decoded ANS struct into a Video (Raw is left empty).
func FromANS(a ANS, sel SelectOptions) *Video {
	v := &Video{
		RemoteID:         strings.TrimSpace(a.ID),
		VideoType:        strings.TrimSpace(a.VideoType),
		Title:            strings.TrimSpace(a.Headlines.Basic),
		Description:      strings.TrimSpace(a.Description.Basic),
		DurationMS:       int64(a.Duration),
		CanonicalWebsite: strings.ToLower(strings.TrimSpace(a.CanonicalWebsite)),
		CanonicalURL:     strings.TrimSpace(a.CanonicalURL),
		Streams:          a.Streams,
		Created:          strings.TrimSpace(a.CreatedDate),
		Published:        firstNonEmpty(a.FirstPublishDate, a.PublishDate),
		Modified:         strings.TrimSpace(a.LastUpdatedDate),
	}
	if v.Description == "" {
		v.Description = strings.TrimSpace(a.Subheadlines.Basic)
	}
	if v.CanonicalURL == "" {
		v.CanonicalURL = strings.TrimSpace(a.WebsiteURL)
	}
	v.ThumbnailURL = strings.TrimSpace(a.PromoImage.URL)
	if v.ThumbnailURL == "" {
		v.ThumbnailURL = strings.TrimSpace(a.PromoItems.Basic.URL)
	}
	for _, t := range a.Subtitles.URLs {
		if strings.TrimSpace(t.URL) == "" {
			continue
		}
		t.URL = strings.TrimSpace(t.URL)
		v.Subtitles = append(v.Subtitles, t)
	}
	if s, kind, ok := SelectStream(a.Streams, sel); ok {
		v.Stream = s
		v.StreamKind = kind
		v.HasStream = true
	}
	return v
}

// LooksLikeVideo reports whether a decoded ANS document is an Arc video
// (type "video", or carrying a streams[] array).
func (a ANS) LooksLikeVideo() bool {
	return strings.EqualFold(a.Type, "video") || len(a.Streams) > 0
}

func compactRaw(raw []byte) json.RawMessage {
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return append(json.RawMessage(nil), raw...)
	}
	return json.RawMessage(buf.Bytes())
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
