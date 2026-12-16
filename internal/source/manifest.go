package source

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/jdeepd/arcxp-video/internal/arcans"
	"github.com/jdeepd/arcxp-video/internal/config"
	"github.com/jdeepd/arcxp-video/internal/store"
)

// FlatRow is a simplified (non-ANS) manifest line.
type FlatRow struct {
	RemoteID         string           `json:"remote_id"`
	StreamURL        string           `json:"stream_url"`
	StreamType       string           `json:"stream_type"`
	ThumbnailURL     string           `json:"thumbnail_url"`
	Title            string           `json:"title"`
	Description      string           `json:"description"`
	DurationMS       arcans.FlexInt   `json:"duration_ms"`
	VideoType        string           `json:"video_type"`
	CanonicalWebsite string           `json:"canonical_website"`
	CanonicalURL     string           `json:"canonical_url"`
	Width            arcans.FlexInt   `json:"width"`
	Height           arcans.FlexInt   `json:"height"`
	Bitrate          arcans.FlexInt   `json:"bitrate"`
	Filesize         arcans.FlexInt   `json:"filesize"`
	DeclaredSize     arcans.FlexInt   `json:"declared_size"`
	Subtitles        arcans.Subtitles `json:"subtitles"`
	SiteSlug         string           `json:"site_slug"`
	Website          string           `json:"website"`
	BlogID           int              `json:"blog_id"`
	RefType          string           `json:"ref_type"`
	SourcePostID     arcans.FlexInt   `json:"source_post_id"`
	WPPostID         arcans.FlexInt   `json:"wp_post_id"`
	SourceRemoteID   string           `json:"source_remote_id"`
	WebsiteURL       string           `json:"website_url"`
	RmtCreated       string           `json:"rmt_created"`
	RmtPublished     string           `json:"rmt_published"`
	RmtModified      string           `json:"rmt_modified"`
}

// ManifestOptions controls manifest reading and filtering.
type ManifestOptions struct {
	Path      string // .ndjson, .jsonl, .gz, or "-" for stdin
	Builder   Builder
	Sites     []config.Site // nil = all sites
	ModFrom   string
	ModTo     string
	Limit     int // max videos to seed (0 = unlimited)
	BatchSize int
	Stdin     io.Reader // optional override for "-" (tests)
}

// Summary reports what a seed source read and wrote.
type Summary struct {
	LinesRead     int64
	VideosMatched int64
	RowsSkipped   int64
	Stats         store.SeedStats
}

type lineProbe struct {
	ID              string          `json:"_id"`
	Type            string          `json:"type"`
	RemoteID        string          `json:"remote_id"`
	Streams         json.RawMessage `json:"streams"`
	ContentElements json.RawMessage `json:"content_elements"`
	LastUpdated     string          `json:"last_updated_date"`
}

// StreamManifest reads an NDJSON (optionally gzipped) manifest whose lines are
// either full Arc Video ANS documents, Arc story ANS documents (inline videos
// are extracted), or simplified flat rows (remote_id + stream_url ...).
func StreamManifest(opts ManifestOptions, emit func([]store.SeedVideo) (store.SeedStats, error)) (Summary, error) {
	var sum Summary
	if opts.BatchSize <= 0 {
		opts.BatchSize = 500
	}
	fromBound, hasFrom, err := ParseDateBound(opts.ModFrom, false)
	if err != nil {
		return sum, fmt.Errorf("invalid --from: %w", err)
	}
	toBound, hasTo, err := ParseDateBound(opts.ModTo, true)
	if err != nil {
		return sum, fmt.Errorf("invalid --to: %w", err)
	}

	var rc io.Reader
	if opts.Path == "-" {
		rc = os.Stdin
		if opts.Stdin != nil {
			rc = opts.Stdin
		}
	} else {
		f, err := os.Open(opts.Path)
		if err != nil {
			return sum, fmt.Errorf("open manifest %q: %w", opts.Path, err)
		}
		defer f.Close()
		rc = f
	}
	reader := rc
	if strings.HasSuffix(strings.ToLower(opts.Path), ".gz") {
		gz, err := gzip.NewReader(rc)
		if err != nil {
			return sum, fmt.Errorf("open gzip manifest %q: %w", opts.Path, err)
		}
		defer gz.Close()
		reader = gz
	}

	matcher := newSiteMatcher(opts.Sites)
	inRange := func(modified string) bool {
		if !hasFrom && !hasTo || strings.TrimSpace(modified) == "" {
			return true
		}
		t, _, ok := parseFlexibleTime(modified)
		if !ok {
			return true
		}
		return !(hasFrom && t.Before(fromBound)) && !(hasTo && t.After(toBound))
	}

	batch := make([]store.SeedVideo, 0, opts.BatchSize)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		st, err := emit(batch)
		if err != nil {
			return err
		}
		sum.Stats.Add(st)
		batch = batch[:0]
		return nil
	}

	sc := bufio.NewScanner(reader)
	sc.Buffer(make([]byte, 256*1024), 64*1024*1024)
	lineNum := 0
	for sc.Scan() {
		lineNum++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		sum.LinesRead++

		items, skipped, err := parseManifestLine([]byte(line), opts.Builder, inRange)
		if err != nil {
			return sum, fmt.Errorf("manifest line %d: %w", lineNum, err)
		}
		sum.RowsSkipped += int64(skipped)
		for _, it := range items {
			if !matcher.match(it) {
				sum.RowsSkipped++
				continue
			}
			batch = append(batch, it)
			sum.VideosMatched++
			if len(batch) >= opts.BatchSize {
				if err := flush(); err != nil {
					return sum, err
				}
			}
			if opts.Limit > 0 && sum.VideosMatched >= int64(opts.Limit) {
				return sum, flush()
			}
		}
	}
	if err := sc.Err(); err != nil {
		return sum, fmt.Errorf("scan manifest: %w", err)
	}
	return sum, flush()
}

func parseManifestLine(line []byte, b Builder, inRange func(string) bool) ([]store.SeedVideo, int, error) {
	var p lineProbe
	if err := json.Unmarshal(line, &p); err != nil {
		return nil, 0, err
	}
	switch {
	case strings.TrimSpace(p.ID) == "" && strings.TrimSpace(p.RemoteID) != "":
		var row FlatRow
		if err := json.Unmarshal(line, &row); err != nil {
			return nil, 0, err
		}
		if !inRange(row.RmtModified) {
			return nil, 1, nil
		}
		item, ok := b.fromFlat(row)
		if !ok {
			return nil, 1, nil
		}
		return []store.SeedVideo{item}, 0, nil

	case strings.EqualFold(p.Type, "video") || (len(p.Streams) > 0 && string(p.Streams) != "null"):
		v, err := arcans.ParseVideo(line, b.Select)
		if err != nil {
			return nil, 0, err
		}
		if !inRange(v.Modified) {
			return nil, 1, nil
		}
		ref := b.Ref(v.CanonicalWebsite, 0, arcans.RefManifest, 0, "", v.CanonicalURL)
		item, ok := b.FromVideo(v, true, []store.SeedRef{ref})
		if !ok {
			return nil, 1, nil
		}
		return []store.SeedVideo{item}, 0, nil

	case strings.TrimSpace(p.ID) != "":
		if !inRange(p.LastUpdated) {
			return nil, 1, nil
		}
		st, err := arcans.ParseStory(line, b.Select)
		if err != nil {
			return nil, 0, err
		}
		items, skipped := b.FromStory(st, "", 0, 0)
		return items, skipped, nil
	}
	return nil, 0, fmt.Errorf("unrecognized line: expected Arc ANS (_id) or flat row (remote_id)")
}

func (b Builder) fromFlat(row FlatRow) (store.SeedVideo, bool) {
	declared := int64(row.DeclaredSize)
	if declared == 0 {
		declared = int64(row.Filesize)
	}
	v := &arcans.Video{
		RemoteID:         strings.TrimSpace(row.RemoteID),
		VideoType:        strings.TrimSpace(row.VideoType),
		Title:            strings.TrimSpace(row.Title),
		Description:      strings.TrimSpace(row.Description),
		DurationMS:       int64(row.DurationMS),
		CanonicalWebsite: strings.ToLower(strings.TrimSpace(row.CanonicalWebsite)),
		CanonicalURL:     strings.TrimSpace(row.CanonicalURL),
		ThumbnailURL:     strings.TrimSpace(row.ThumbnailURL),
		Subtitles:        row.Subtitles.URLs,
		Created:          row.RmtCreated,
		Published:        row.RmtPublished,
		Modified:         row.RmtModified,
	}
	if u := strings.TrimSpace(row.StreamURL); u != "" {
		s := arcans.Stream{URL: u, StreamType: row.StreamType, Width: row.Width, Height: row.Height, Bitrate: row.Bitrate, Filesize: arcans.FlexInt(declared)}
		kind := arcans.StreamKind(s)
		if kind == "" && strings.TrimSpace(row.StreamType) == "" {
			kind = arcans.KindMP4 // flat rows are trusted: an extension-less URL is a progressive file
		}
		mode, _ := arcans.ParseRendition(b.Select.Rendition)
		if kind != "" && (mode == arcans.RenditionBest || mode == kind) {
			v.HasStream = true
			v.Stream = s
			v.StreamKind = kind
		}
	}
	website := firstNonEmptyStr(row.SiteSlug, row.Website, row.CanonicalWebsite)
	refType := strings.TrimSpace(row.RefType)
	if refType == "" {
		refType = arcans.RefManifest
	}
	postID := int64(row.SourcePostID)
	if postID == 0 {
		postID = int64(row.WPPostID)
	}
	websiteURL := firstNonEmptyStr(row.WebsiteURL, row.CanonicalURL)
	ref := b.Ref(website, row.BlogID, refType, postID, row.SourceRemoteID, websiteURL)
	return b.FromVideo(v, true, []store.SeedRef{ref})
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
