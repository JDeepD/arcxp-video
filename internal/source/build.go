// Package source reads Arc XP video documents from NDJSON manifests or the
// WordPress migration map table (optionally over an SSH tunnel) and turns them
// into store.SeedVideo rows.
package source

import (
	"strings"

	"github.com/jdeepd/arcxp-video/internal/arcans"
	"github.com/jdeepd/arcxp-video/internal/config"
	"github.com/jdeepd/arcxp-video/internal/store"
)

// Reasons recorded on canonical videos whose streams[] has no rendition allowed
// by --rendition (permanent failures; a reseed with another mode requeues them).
const (
	NoProgressiveMP4 = "no progressive MP4 rendition in streams[]"
	NoHLSStream      = "no HLS (.m3u8) rendition in streams[]"
	NoMatchingStream = "no matching stream in streams[]"
)

// NoStreamReason returns the permanent-failure reason for a rendition mode.
func NoStreamReason(rendition string) string {
	switch rendition {
	case arcans.RenditionMP4:
		return NoProgressiveMP4
	case arcans.RenditionHLS:
		return NoHLSStream
	default:
		return NoMatchingStream
	}
}

// Builder converts parsed Arc documents into seed rows with canonical pool paths.
type Builder struct {
	PoolPrefix string
	Registry   *config.SiteRegistry
	Select     arcans.SelectOptions
}

// Ref builds a video reference for an Arc website, resolving blog_id via the registry.
// An explicit blogID > 0 wins over registry resolution.
func (b Builder) Ref(website string, blogID int, refType string, postID int64, sourceRemoteID, websiteURL string) store.SeedRef {
	slug := strings.ToLower(strings.TrimSpace(website))
	resolvedID := 0
	if b.Registry != nil {
		resolvedID, slug = b.Registry.SiteForWebsite(slug)
		if blogID > 0 && slug == "" {
			if s, ok := b.Registry.ByID(blogID); ok {
				slug = s.Slug
			}
		}
	}
	if blogID <= 0 {
		blogID = resolvedID
	}
	return store.SeedRef{
		BlogID:         blogID,
		SiteSlug:       slug,
		RefType:        refType,
		SourcePostID:   postID,
		SourceRemoteID: strings.TrimSpace(sourceRemoteID),
		WebsiteURL:     strings.TrimSpace(websiteURL),
	}
}

// FromVideo converts a parsed Arc video into a seed row. ok is false when the
// video ID is not a safe path segment (the row must then be skipped).
func (b Builder) FromVideo(v *arcans.Video, canonical bool, refs []store.SeedRef) (store.SeedVideo, bool) {
	if v == nil {
		return store.SeedVideo{}, false
	}
	poolRel := config.VideoPoolRel(b.PoolPrefix, v.RemoteID, arcans.VideoFileName(v.RemoteID))
	if poolRel == "" {
		return store.SeedVideo{}, false
	}
	sv := store.SeedVideo{
		RemoteID:         v.RemoteID,
		VideoType:        v.VideoType,
		Title:            v.Title,
		Description:      v.Description,
		DurationMS:       v.DurationMS,
		CanonicalWebsite: v.CanonicalWebsite,
		CanonicalURL:     v.CanonicalURL,
		PoolRel:          poolRel,
		RawMetadata:      string(v.Raw),
		RmtCreated:       NormalizeTimestampUTC(v.Created),
		RmtPublished:     NormalizeTimestampUTC(v.Published),
		RmtModified:      NormalizeTimestampUTC(v.Modified),
		Canonical:        canonical,
		Refs:             refs,
	}
	if v.HasStream {
		sv.StreamURL = v.Stream.URL
		sv.StreamType = store.NormalizeStreamType(v.StreamKind, v.Stream.URL)
		sv.StreamWidth = int(v.Stream.Width)
		sv.StreamHeight = int(v.Stream.Height)
		sv.StreamBitrate = int(v.Stream.Bitrate)
		sv.DeclaredSize = int64(v.Stream.Filesize)
	} else if canonical {
		sv.NoStreamReason = NoStreamReason(b.Select.Rendition)
	} else {
		sv.Unresolved = true
	}
	for _, c := range arcans.PlanCompanions(v) {
		rel := config.VideoPoolRel(b.PoolPrefix, v.RemoteID, c.FileName)
		if rel == "" {
			continue
		}
		sv.Companions = append(sv.Companions, store.SeedCompanion{Kind: c.Kind, Lang: c.Lang, URL: c.URL, PoolRel: rel})
	}
	return sv, true
}

// Unresolved builds a placeholder for a bare story reference (no Arc document yet).
func (b Builder) Unresolved(remoteID string, refs []store.SeedRef) (store.SeedVideo, bool) {
	remoteID = strings.TrimSpace(remoteID)
	poolRel := config.VideoPoolRel(b.PoolPrefix, remoteID, arcans.VideoFileName(remoteID))
	if poolRel == "" {
		return store.SeedVideo{}, false
	}
	return store.SeedVideo{RemoteID: remoteID, PoolRel: poolRel, Unresolved: true, Refs: refs}, true
}

// FromStory converts every video found in a story into seed rows referencing it.
// website/postID describe the story's WordPress site and post (postID may be 0).
func (b Builder) FromStory(st *arcans.Story, website string, blogID int, postID int64) (items []store.SeedVideo, skipped int) {
	if website == "" {
		website = st.CanonicalWebsite
	}
	for _, sv := range st.Videos {
		ref := b.Ref(website, blogID, sv.RefType, postID, st.ID, st.CanonicalURL)
		var (
			item store.SeedVideo
			ok   bool
		)
		if sv.Video != nil {
			item, ok = b.FromVideo(sv.Video, false, []store.SeedRef{ref})
		} else {
			item, ok = b.Unresolved(sv.VideoID, []store.SeedRef{ref})
		}
		if !ok {
			skipped++
			continue
		}
		items = append(items, item)
	}
	return items, skipped
}

// siteMatcher filters seed rows by target sites (nil matcher = everything).
type siteMatcher struct {
	blogs map[int]bool
	slugs map[string]bool
}

func newSiteMatcher(sites []config.Site) *siteMatcher {
	if len(sites) == 0 {
		return nil
	}
	m := &siteMatcher{blogs: map[int]bool{}, slugs: map[string]bool{}}
	for _, s := range sites {
		m.blogs[s.BlogID] = true
		m.slugs[strings.ToLower(s.Slug)] = true
	}
	return m
}

func (m *siteMatcher) match(item store.SeedVideo) bool {
	if m == nil {
		return true
	}
	for _, r := range item.Refs {
		if (r.BlogID > 0 && m.blogs[r.BlogID]) || m.slugs[r.SiteSlug] {
			return true
		}
	}
	return false
}
