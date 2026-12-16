// Package exporter writes a destination-agnostic manifest of archived videos
// (paths, hashes, stream specs, companions, references) for any downstream
// uploader: YouTube, Cloudflare Stream, JW Player, S3/R2, WordPress VIP, ...
package exporter

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jdeepd/arcxp-video/internal/source"
	"github.com/jdeepd/arcxp-video/internal/store"
)

// Formats.
const (
	FormatNDJSON = "ndjson"
	FormatJSON   = "json"
	FormatCSV    = "csv"
)

// ExportSchema identifies the export record format.
const ExportSchema = "arcxp-video/export/v1"

// Options configures an export.
type Options struct {
	Out         string // file path or "-" for stdout; ".gz" suffix gzips
	Stdout      io.Writer
	Format      string
	PoolDir     string
	Filter      store.Filter
	Status      string // completed | all | failed | pending
	Since       string // YYYY-MM-DD or RFC3339 (validated by caller via NormalizeSince)
	IncludeRefs bool
	AbsPaths    bool
}

// Record is one exported video.
type Record struct {
	Schema           string         `json:"schema"`
	RemoteID         string         `json:"remote_id"`
	Status           string         `json:"status"`
	Permanent        bool           `json:"permanent,omitempty"`
	HTTPStatus       int            `json:"http_status,omitempty"`
	Error            string         `json:"error,omitempty"`
	VideoType        string         `json:"video_type,omitempty"`
	Title            string         `json:"title,omitempty"`
	Description      string         `json:"description,omitempty"`
	DurationMS       int64          `json:"duration_ms,omitempty"`
	CanonicalWebsite string         `json:"canonical_website,omitempty"`
	CanonicalURL     string         `json:"canonical_url,omitempty"`
	Video            FileRef        `json:"video"`
	Stream           StreamSpec     `json:"stream"`
	Thumbnail        *FileRef       `json:"thumbnail,omitempty"`
	Subtitles        []FileRef      `json:"subtitles,omitempty"`
	Metadata         *FileRef       `json:"metadata,omitempty"`
	Sites            []string       `json:"sites,omitempty"`
	RefCount         int            `json:"ref_count"`
	Refs             []store.RefRow `json:"refs,omitempty"`
	Created          string         `json:"created,omitempty"`
	Published        string         `json:"published,omitempty"`
	Modified         string         `json:"modified,omitempty"`
	DownloadedAt     string         `json:"downloaded_at,omitempty"`
}

// FileRef describes one archived file.
type FileRef struct {
	Path     string `json:"path"`
	PoolRel  string `json:"pool_rel"`
	Status   string `json:"status"`
	URL      string `json:"url,omitempty"`
	Lang     string `json:"lang,omitempty"`
	Size     int64  `json:"size,omitempty"`
	SHA256   string `json:"sha256,omitempty"`
	MD5      string `json:"md5,omitempty"`
	ETag     string `json:"etag,omitempty"`
	MimeType string `json:"mime_type,omitempty"`
}

// StreamSpec is the selected Arc rendition.
type StreamSpec struct {
	URL          string `json:"url,omitempty"`
	Type         string `json:"type,omitempty"` // mp4 or hls
	Width        int    `json:"width,omitempty"`
	Height       int    `json:"height,omitempty"`
	Bitrate      int    `json:"bitrate,omitempty"`
	DeclaredSize int64  `json:"declared_size,omitempty"`
}

// Stats summarizes an export.
type Stats struct {
	Records int64  `json:"records"`
	Out     string `json:"out"`
	Format  string `json:"format"`
}

// ParseFormat validates --format.
func ParseFormat(raw string) (string, error) {
	switch f := strings.ToLower(strings.TrimSpace(raw)); f {
	case "", FormatNDJSON, "jsonl":
		return FormatNDJSON, nil
	case FormatJSON, FormatCSV:
		return f, nil
	default:
		return "", fmt.Errorf("invalid --format %q (expected ndjson, json, or csv)", raw)
	}
}

// StatusList maps --status onto store statuses.
func StatusList(raw string) ([]string, error) {
	switch s := strings.ToLower(strings.TrimSpace(raw)); s {
	case "", store.StatusCompleted:
		return []string{store.StatusCompleted}, nil
	case "all":
		return nil, nil
	case store.StatusFailed:
		return []string{store.StatusFailed}, nil
	case store.StatusPending:
		return []string{store.StatusPending, store.StatusInProgress, store.StatusUnresolved}, nil
	default:
		return nil, fmt.Errorf("invalid --status %q (expected completed, all, failed, or pending)", raw)
	}
}

// NormalizeSince validates --since (YYYY-MM-DD or RFC3339) into UTC RFC3339.
func NormalizeSince(raw string) (string, error) {
	t, ok, err := source.ParseDateBound(raw, false)
	if err != nil {
		return "", fmt.Errorf("invalid --since: %w", err)
	}
	if !ok {
		return "", nil
	}
	return t.UTC().Format(time.RFC3339), nil
}

// Export streams matching videos to opts.Out. File outputs are written to a
// temp file in the same directory and renamed into place on success.
func Export(ctx context.Context, st *store.Store, opts Options, since string) (Stats, error) {
	format, err := ParseFormat(opts.Format)
	if err != nil {
		return Stats{}, err
	}
	statuses, err := StatusList(opts.Status)
	if err != nil {
		return Stats{}, err
	}
	stats := Stats{Out: opts.Out, Format: format}

	var (
		sink     io.Writer
		tmpPath  string
		tmpFile  *os.File
		gz       *gzip.Writer
		finished bool
	)
	if opts.Out == "" || opts.Out == "-" {
		sink = opts.Stdout
		if sink == nil {
			sink = os.Stdout
		}
	} else {
		if dir := filepath.Dir(opts.Out); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return stats, fmt.Errorf("create output dir: %w", err)
			}
		}
		tmpFile, err = os.CreateTemp(filepath.Dir(opts.Out), filepath.Base(opts.Out)+".*.tmp")
		if err != nil {
			return stats, fmt.Errorf("create output: %w", err)
		}
		tmpPath = tmpFile.Name()
		sink = tmpFile
		defer func() {
			if !finished {
				_ = tmpFile.Close()
				_ = os.Remove(tmpPath)
			}
		}()
	}
	if strings.HasSuffix(strings.ToLower(opts.Out), ".gz") {
		gz = gzip.NewWriter(sink)
		sink = gz
	}
	bw := bufio.NewWriterSize(sink, 256*1024)

	absPool := opts.PoolDir
	if opts.AbsPaths {
		if a, err := filepath.Abs(opts.PoolDir); err == nil {
			absPool = a
		}
	}

	var csvw *csv.Writer
	enc := json.NewEncoder(bw)
	enc.SetEscapeHTML(false)
	switch format {
	case FormatCSV:
		csvw = csv.NewWriter(bw)
		if err := csvw.Write(csvHeader); err != nil {
			return stats, err
		}
	case FormatJSON:
		if _, err := bw.WriteString("[\n"); err != nil {
			return stats, err
		}
	}

	n, err := st.StreamExport(ctx, store.ExportQuery{Filter: opts.Filter, Statuses: statuses, Since: since}, func(v store.ExportVideo) error {
		rec := buildRecord(v, absPool, opts.IncludeRefs)
		switch format {
		case FormatCSV:
			return csvw.Write(csvRow(rec))
		case FormatJSON:
			if stats.Records > 0 {
				if _, err := bw.WriteString(",\n"); err != nil {
					return err
				}
			}
			raw, err := json.Marshal(rec)
			if err != nil {
				return err
			}
			_, err = bw.Write(raw)
			stats.Records++
			return err
		default:
			stats.Records++
			return enc.Encode(rec)
		}
	})
	stats.Records = n
	if err != nil {
		return stats, err
	}
	switch format {
	case FormatCSV:
		csvw.Flush()
		if err := csvw.Error(); err != nil {
			return stats, err
		}
	case FormatJSON:
		closing := "]\n"
		if n > 0 {
			closing = "\n]\n"
		}
		if _, err := bw.WriteString(closing); err != nil {
			return stats, err
		}
	}
	if err := bw.Flush(); err != nil {
		return stats, err
	}
	if gz != nil {
		if err := gz.Close(); err != nil {
			return stats, err
		}
	}
	if tmpFile != nil {
		if err := tmpFile.Sync(); err != nil {
			return stats, err
		}
		if err := tmpFile.Close(); err != nil {
			return stats, err
		}
		_ = os.Chmod(tmpPath, 0o644)
		if err := os.Rename(tmpPath, opts.Out); err != nil {
			return stats, fmt.Errorf("rename output: %w", err)
		}
	}
	finished = true
	return stats, nil
}

func poolPath(pool, rel string) string {
	if rel == "" {
		return ""
	}
	return filepath.ToSlash(filepath.Join(pool, filepath.FromSlash(rel)))
}

func buildRecord(v store.ExportVideo, pool string, includeRefs bool) Record {
	rec := Record{
		Schema: ExportSchema, RemoteID: v.RemoteID, Status: v.Status, Permanent: v.Permanent,
		HTTPStatus: v.HTTPStatus, Error: v.Error, VideoType: v.VideoType, Title: v.Title,
		Description: v.Description, DurationMS: v.DurationMS, CanonicalWebsite: v.CanonicalWebsite,
		CanonicalURL: v.CanonicalURL,
		Video: FileRef{
			Path: poolPath(pool, v.PoolRel), PoolRel: v.PoolRel, Status: v.Status, URL: v.StreamURL,
			Size: v.FileSize, SHA256: v.SHA256, MD5: v.MD5, ETag: v.ETag, MimeType: v.MimeType,
		},
		Stream: StreamSpec{URL: v.StreamURL, Width: v.StreamWidth, Height: v.StreamHeight,
			Bitrate: v.StreamBitrate, DeclaredSize: v.DeclaredSize},
		Created: v.RmtCreated, Published: v.RmtPublished, Modified: v.RmtModified, DownloadedAt: v.DownloadedAt,
	}
	if v.StreamURL != "" {
		rec.Stream.Type = store.StreamTypeMP4
		if store.IsHLS(v.StreamType, v.StreamURL) {
			rec.Stream.Type = store.StreamTypeHLS
		}
	}
	for _, c := range v.Companions {
		f := FileRef{Path: poolPath(pool, c.PoolRel), PoolRel: c.PoolRel, Status: c.Status, URL: c.URL, Lang: c.Lang,
			Size: c.FileSize, SHA256: c.SHA256, MD5: c.MD5, MimeType: c.MimeType}
		switch c.Kind {
		case "thumbnail":
			ff := f
			rec.Thumbnail = &ff
		case "subtitle":
			rec.Subtitles = append(rec.Subtitles, f)
		case "metadata":
			ff := f
			rec.Metadata = &ff
		}
	}
	seen := map[string]bool{}
	for _, r := range v.Refs {
		if r.SiteSlug != "" && !seen[r.SiteSlug] {
			seen[r.SiteSlug] = true
			rec.Sites = append(rec.Sites, r.SiteSlug)
		}
	}
	rec.RefCount = len(v.Refs)
	if includeRefs {
		rec.Refs = v.Refs
	}
	return rec
}

var csvHeader = []string{
	"remote_id", "status", "permanent", "http_status", "error", "video_type", "title", "duration_ms",
	"canonical_website", "canonical_url", "video_path", "file_size", "sha256", "md5", "etag", "mime_type",
	"stream_url", "stream_width", "stream_height", "stream_bitrate", "declared_size",
	"thumbnail_path", "subtitle_paths", "subtitle_langs", "metadata_path", "sites", "ref_count",
	"created", "published", "modified", "downloaded_at", "stream_type",
}

func csvRow(r Record) []string {
	var subPaths, subLangs []string
	for _, s := range r.Subtitles {
		subPaths = append(subPaths, s.Path)
		subLangs = append(subLangs, s.Lang)
	}
	thumb, meta := "", ""
	if r.Thumbnail != nil {
		thumb = r.Thumbnail.Path
	}
	if r.Metadata != nil {
		meta = r.Metadata.Path
	}
	return []string{
		r.RemoteID, r.Status, strconv.FormatBool(r.Permanent), strconv.Itoa(r.HTTPStatus), r.Error, r.VideoType,
		r.Title, strconv.FormatInt(r.DurationMS, 10), r.CanonicalWebsite, r.CanonicalURL, r.Video.Path,
		strconv.FormatInt(r.Video.Size, 10), r.Video.SHA256, r.Video.MD5, r.Video.ETag, r.Video.MimeType,
		r.Stream.URL, strconv.Itoa(r.Stream.Width), strconv.Itoa(r.Stream.Height), strconv.Itoa(r.Stream.Bitrate),
		strconv.FormatInt(r.Stream.DeclaredSize, 10), thumb, strings.Join(subPaths, ";"), strings.Join(subLangs, ";"),
		meta, strings.Join(r.Sites, ";"), strconv.Itoa(r.RefCount), r.Created, r.Published, r.Modified, r.DownloadedAt,
		r.Stream.Type,
	}
}
