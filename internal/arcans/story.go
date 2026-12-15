package arcans

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Reference types recorded in video_refs.
const (
	RefStandalone     = "standalone"      // the video's own Arc Video Center document (map mode)
	RefStoryBody      = "story_body"      // inline video element in story content_elements[]
	RefStoryLeadArt   = "story_lead_art"  // promo_items.basic / promo_items.lead_art video
	RefStoryReference = "story_reference" // {"type":"reference","referent":{"type":"video"}}
	RefManifest       = "manifest"        // flat or ANS manifest line
)

// StoryVideo is one video referenced by a story. Video is nil for bare
// references (referent only) whose canonical document must come from map mode.
type StoryVideo struct {
	VideoID string
	RefType string
	Video   *Video
}

// Story is the subset of an Arc story used to discover inline videos.
type Story struct {
	ID               string
	CanonicalWebsite string
	CanonicalURL     string
	Videos           []StoryVideo
}

type storyDoc struct {
	ID               string                     `json:"_id"`
	Type             string                     `json:"type"`
	CanonicalWebsite string                     `json:"canonical_website"`
	CanonicalURL     string                     `json:"canonical_url"`
	WebsiteURL       string                     `json:"website_url"`
	ContentElements  []json.RawMessage          `json:"content_elements"`
	PromoItems       map[string]json.RawMessage `json:"promo_items"`
}

type element struct {
	Type     string `json:"type"`
	ID       string `json:"_id"`
	Referent *struct {
		Type string `json:"type"`
		ID   string `json:"id"`
	} `json:"referent"`
	ContentElements []json.RawMessage `json:"content_elements"`
	Items           []json.RawMessage `json:"items"`
}

// maxElementDepth bounds recursion into nested content_elements/items.
const maxElementDepth = 8

// ParseStory extracts every video referenced by an Arc story:
//   - content_elements[] (recursively) with type "video"            -> story_body
//   - promo_items.basic / promo_items.lead_art with type "video"   -> story_lead_art
//   - type "reference" whose referent.type is "video"              -> story_reference
//
// Results are de-duplicated by (video id, ref type) in document order.
func ParseStory(raw []byte, sel SelectOptions) (*Story, error) {
	var doc storyDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("decode story ANS: %w", err)
	}
	st := &Story{
		ID:               strings.TrimSpace(doc.ID),
		CanonicalWebsite: strings.ToLower(strings.TrimSpace(doc.CanonicalWebsite)),
		CanonicalURL:     firstNonEmpty(doc.CanonicalURL, doc.WebsiteURL),
	}
	seen := make(map[string]bool)
	add := func(sv StoryVideo) {
		if sv.VideoID == "" {
			return
		}
		key := sv.VideoID + "\x00" + sv.RefType
		if seen[key] {
			return
		}
		seen[key] = true
		st.Videos = append(st.Videos, sv)
	}

	for _, key := range []string{"basic", "lead_art"} {
		if rawItem, ok := doc.PromoItems[key]; ok {
			walkElement(rawItem, RefStoryLeadArt, sel, 0, add)
		}
	}
	for _, ce := range doc.ContentElements {
		walkElement(ce, RefStoryBody, sel, 0, add)
	}
	return st, nil
}

func walkElement(raw json.RawMessage, inlineRef string, sel SelectOptions, depth int, add func(StoryVideo)) {
	if depth > maxElementDepth || len(raw) == 0 || raw[0] != '{' {
		return
	}
	var el element
	if err := json.Unmarshal(raw, &el); err != nil {
		return
	}
	typ := strings.ToLower(strings.TrimSpace(el.Type))
	switch {
	case typ == "reference" && el.Referent != nil && strings.EqualFold(el.Referent.Type, "video"):
		add(StoryVideo{VideoID: strings.TrimSpace(el.Referent.ID), RefType: RefStoryReference})
		return
	case typ == "video":
		var a ANS
		if err := json.Unmarshal(raw, &a); err != nil {
			return
		}
		id := strings.TrimSpace(a.ID)
		if id == "" && el.Referent != nil {
			id = strings.TrimSpace(el.Referent.ID)
		}
		if id == "" {
			return
		}
		sv := StoryVideo{VideoID: id, RefType: inlineRef}
		if len(a.Streams) > 0 {
			v := FromANS(a, sel)
			v.RemoteID = id
			v.Raw = compactRaw(raw)
			sv.Video = v
		}
		add(sv)
		return
	}
	for _, child := range el.ContentElements {
		walkElement(child, inlineRef, sel, depth+1, add)
	}
	for _, child := range el.Items {
		walkElement(child, inlineRef, sel, depth+1, add)
	}
}
