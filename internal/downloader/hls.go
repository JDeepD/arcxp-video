package downloader

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jdeepd/arcxp-video/internal/store"
)

// ErrFFmpegMissing is returned when HLS videos are queued but ffmpeg cannot be found.
var ErrFFmpegMissing = errors.New("ffmpeg not found")

// maxPlaylistBytes bounds a playlist body (real Arc playlists are a few KB).
const maxPlaylistBytes = 8 << 20

// hlsCheckpoint is persisted as <dest>.hls.json next to <dest>.ts.part so an
// interrupted HLS download resumes at the next segment boundary.
type hlsCheckpoint struct {
	VariantURL    string `json:"variant_url"`
	TotalSegments int    `json:"total_segments"`
	NextIndex     int    `json:"next_index"`
	BytesWritten  int64  `json:"bytes_written"`
}

func tsPartPath(dest string) string        { return dest + ".ts.part" }
func hlsCheckpointPath(dest string) string { return dest + ".hls.json" }
func remuxPartPath(dest string) string     { return dest + ".remux.part" }

func removeHLSPart(dest string) {
	_ = os.Remove(tsPartPath(dest))
	_ = os.Remove(hlsCheckpointPath(dest))
	_ = os.Remove(remuxPartPath(dest))
}

// hlsVariant is one #EXT-X-STREAM-INF entry of a master playlist.
type hlsVariant struct {
	URI              string
	Bandwidth        int64
	AverageBandwidth int64
	Width, Height    int64
}

func (v hlsVariant) area() int64 { return v.Width * v.Height }

// hlsMedia is a parsed media playlist: an optional init segment and the
// ordered segment URIs, all resolved to absolute URLs.
type hlsMedia struct {
	MapURI   string
	Segments []string
}

// parts returns every URL to append, in order (init segment first).
func (m hlsMedia) parts() []string {
	if m.MapURI == "" {
		return m.Segments
	}
	return append([]string{m.MapURI}, m.Segments...)
}

// errHLSPermanent marks playlist problems that no retry can fix.
type errHLSPermanent struct{ msg string }

func (e errHLSPermanent) Error() string { return e.msg }

func permanentf(format string, args ...any) error {
	return errHLSPermanent{msg: fmt.Sprintf(format, args...)}
}

// isMasterPlaylist reports whether a playlist lists variant streams.
func isMasterPlaylist(body string) bool {
	return strings.Contains(body, "#EXT-X-STREAM-INF")
}

// parseMasterPlaylist returns the #EXT-X-STREAM-INF variants with absolute URIs.
// #EXT-X-IMAGE-STREAM-INF (thumbnail sprite playlists), #EXT-X-I-FRAME-STREAM-INF,
// #EXT-X-MEDIA renditions, and comments are ignored.
func parseMasterPlaylist(body string, base *url.URL) ([]hlsVariant, error) {
	var out []hlsVariant
	var pending *hlsVariant
	sc := bufio.NewScanner(strings.NewReader(body))
	sc.Buffer(make([]byte, 64*1024), maxPlaylistBytes)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "":
			continue
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			attrs := parseAttributes(strings.TrimPrefix(line, "#EXT-X-STREAM-INF:"))
			v := hlsVariant{}
			v.Bandwidth, _ = strconv.ParseInt(attrs["BANDWIDTH"], 10, 64)
			v.AverageBandwidth, _ = strconv.ParseInt(attrs["AVERAGE-BANDWIDTH"], 10, 64)
			if res := strings.ToLower(attrs["RESOLUTION"]); res != "" {
				if w, h, ok := strings.Cut(res, "x"); ok {
					v.Width, _ = strconv.ParseInt(strings.TrimSpace(w), 10, 64)
					v.Height, _ = strconv.ParseInt(strings.TrimSpace(h), 10, 64)
				}
			}
			pending = &v
		case strings.HasPrefix(line, "#"):
			// Tags (including #EXT-X-IMAGE-STREAM-INF, whose URI is an attribute,
			// never a following line) and comments never start a variant.
			continue
		default:
			if pending == nil {
				continue // URI line not preceded by #EXT-X-STREAM-INF
			}
			abs, err := resolveURI(base, line)
			if err != nil {
				return nil, permanentf("master playlist: bad variant URI %q: %v", line, err)
			}
			pending.URI = abs
			out = append(out, *pending)
			pending = nil
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read master playlist: %w", err)
	}
	if len(out) == 0 {
		return nil, permanentf("master playlist has no #EXT-X-STREAM-INF variants")
	}
	return out, nil
}

// selectVariant picks the highest RESOLUTION area, then the highest BANDWIDTH,
// then the lexicographically smallest URI.
func selectVariant(vs []hlsVariant) hlsVariant {
	sorted := append([]hlsVariant(nil), vs...)
	sort.SliceStable(sorted, func(i, j int) bool {
		a, b := sorted[i], sorted[j]
		if a.area() != b.area() {
			return a.area() > b.area()
		}
		if a.Bandwidth != b.Bandwidth {
			return a.Bandwidth > b.Bandwidth
		}
		return a.URI < b.URI
	})
	return sorted[0]
}

// parseMediaPlaylist extracts the optional #EXT-X-MAP init segment and every
// #EXTINF segment URI, resolved against base. Encrypted (#EXT-X-KEY with a
// METHOD other than NONE) and byte-range playlists are rejected permanently.
func parseMediaPlaylist(body string, base *url.URL) (hlsMedia, error) {
	var m hlsMedia
	sawExtinf := false
	sc := bufio.NewScanner(strings.NewReader(body))
	sc.Buffer(make([]byte, 64*1024), maxPlaylistBytes)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "":
			continue
		case strings.HasPrefix(line, "#EXT-X-KEY:"), strings.HasPrefix(line, "#EXT-X-SESSION-KEY:"):
			attrs := parseAttributes(line[strings.IndexByte(line, ':')+1:])
			if method := strings.ToUpper(attrs["METHOD"]); method != "" && method != "NONE" {
				return hlsMedia{}, permanentf("encrypted HLS stream (#EXT-X-KEY METHOD=%s) is not supported", method)
			}
		case strings.HasPrefix(line, "#EXT-X-BYTERANGE"):
			return hlsMedia{}, permanentf("byte-range HLS segments (#EXT-X-BYTERANGE) are not supported")
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			attrs := parseAttributes(strings.TrimPrefix(line, "#EXT-X-MAP:"))
			if attrs["BYTERANGE"] != "" {
				return hlsMedia{}, permanentf("byte-range #EXT-X-MAP is not supported")
			}
			if attrs["URI"] == "" {
				return hlsMedia{}, permanentf("#EXT-X-MAP without URI")
			}
			abs, err := resolveURI(base, attrs["URI"])
			if err != nil {
				return hlsMedia{}, permanentf("media playlist: bad #EXT-X-MAP URI %q: %v", attrs["URI"], err)
			}
			if m.MapURI != "" && m.MapURI != abs {
				return hlsMedia{}, permanentf("multiple distinct #EXT-X-MAP init segments are not supported")
			}
			m.MapURI = abs
		case strings.HasPrefix(line, "#EXTINF"):
			sawExtinf = true
		case strings.HasPrefix(line, "#"):
			continue
		default:
			if !sawExtinf {
				continue
			}
			abs, err := resolveURI(base, line)
			if err != nil {
				return hlsMedia{}, permanentf("media playlist: bad segment URI %q: %v", line, err)
			}
			m.Segments = append(m.Segments, abs)
			sawExtinf = false
		}
	}
	if err := sc.Err(); err != nil {
		return hlsMedia{}, fmt.Errorf("read media playlist: %w", err)
	}
	if len(m.Segments) == 0 {
		return hlsMedia{}, permanentf("media playlist has no #EXTINF segments")
	}
	return m, nil
}

// parseAttributes parses an HLS attribute list (KEY=VALUE,KEY="quoted,value").
func parseAttributes(s string) map[string]string {
	out := map[string]string{}
	for len(s) > 0 {
		s = strings.TrimLeft(s, " ,")
		eq := strings.IndexByte(s, '=')
		if eq <= 0 {
			break
		}
		key := strings.ToUpper(strings.TrimSpace(s[:eq]))
		s = s[eq+1:]
		var val string
		if strings.HasPrefix(s, `"`) {
			end := strings.IndexByte(s[1:], '"')
			if end < 0 {
				val, s = s[1:], ""
			} else {
				val, s = s[1:end+1], s[end+2:]
			}
		} else {
			comma := strings.IndexByte(s, ',')
			if comma < 0 {
				val, s = s, ""
			} else {
				val, s = s[:comma], s[comma+1:]
			}
		}
		out[key] = strings.TrimSpace(val)
	}
	return out
}

func resolveURI(base *url.URL, ref string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(ref))
	if err != nil {
		return "", err
	}
	abs := base.ResolveReference(u)
	if abs.Scheme != "http" && abs.Scheme != "https" {
		return "", fmt.Errorf("unsupported scheme %q", abs.Scheme)
	}
	return abs.String(), nil
}

// fetchPlaylist GETs a playlist and returns its body and final (post-redirect) URL.
// limit is false for the stream URL itself, whose --rps token the retry loop
// already took.
func (d *Downloader) fetchPlaylist(ctx context.Context, rawURL string, limit bool) (string, *url.URL, fetchOutcome) {
	if limit && d.rpsLimiter != nil {
		if err := d.rpsLimiter.Wait(ctx); err != nil {
			return "", nil, fetchOutcome{err: err}
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", nil, fetchOutcome{err: fmt.Errorf("build playlist request: %w", err), permanent: true}
	}
	req.Header.Set("User-Agent", d.opts.UserAgent)
	resp, cancel, err := doWithHeaderTimeout(ctx, d.client, req, d.opts.Timeout)
	defer cancel()
	if err != nil {
		return "", nil, fetchOutcome{err: fmt.Errorf("playlist http get: %w", err)}
	}
	defer resp.Body.Close()
	body := io.Reader(&idleTimeoutReader{parentCtx: ctx, r: resp.Body, timeout: d.opts.Timeout, cancel: cancel})
	if out, ok := d.classifyStatus(resp, body, "playlist"); !ok {
		return "", nil, out
	}
	raw, err := io.ReadAll(io.LimitReader(body, maxPlaylistBytes+1))
	if err != nil {
		return "", nil, fetchOutcome{status: resp.StatusCode, err: fmt.Errorf("read playlist: %w", err)}
	}
	if len(raw) > maxPlaylistBytes {
		return "", nil, fetchOutcome{status: resp.StatusCode, permanent: true, err: fmt.Errorf("playlist exceeds %d bytes", maxPlaylistBytes)}
	}
	text := strings.TrimPrefix(string(raw), "\ufeff")
	if !strings.HasPrefix(strings.TrimSpace(text), "#EXTM3U") {
		return "", nil, fetchOutcome{status: resp.StatusCode, permanent: true,
			err: fmt.Errorf("not an HLS playlist (missing #EXTM3U) at %s", rawURL)}
	}
	final := resp.Request.URL
	if final == nil {
		final, _ = url.Parse(rawURL)
	}
	return text, final, fetchOutcome{status: resp.StatusCode}
}

// classifyStatus maps a non-200 response to a fetchOutcome (draining the body);
// ok is true for 200 OK.
func (d *Downloader) classifyStatus(resp *http.Response, body io.Reader, what string) (fetchOutcome, bool) {
	if resp.StatusCode == http.StatusOK {
		return fetchOutcome{status: resp.StatusCode}, true
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 4096))
	switch {
	case IsRateLimitStatus(resp.StatusCode):
		wait := parseRetryAfter(resp.Header.Get("Retry-After"), 0)
		d.backoff.extend(wait)
		return fetchOutcome{status: resp.StatusCode, rateLimited: true,
			err: fmt.Errorf("%s HTTP %d (backoff %s)", what, resp.StatusCode, wait.Round(time.Millisecond))}, false
	case IsPermanentStatus(resp.StatusCode):
		return fetchOutcome{status: resp.StatusCode, permanent: true,
			err: fmt.Errorf("%s HTTP %d %s", what, resp.StatusCode, http.StatusText(resp.StatusCode))}, false
	default:
		return fetchOutcome{status: resp.StatusCode,
			err: fmt.Errorf("%s HTTP %d %s", what, resp.StatusCode, http.StatusText(resp.StatusCode))}, false
	}
}

// resolveHLS fetches the stream URL and, for a master playlist, its best variant,
// returning the media playlist URL and parsed segments.
func (d *Downloader) resolveHLS(ctx context.Context, streamURL string) (string, hlsMedia, fetchOutcome) {
	body, base, out := d.fetchPlaylist(ctx, streamURL, false)
	if out.err != nil {
		return "", hlsMedia{}, out
	}
	variantURL := base.String()
	if isMasterPlaylist(body) {
		variants, err := parseMasterPlaylist(body, base)
		if err != nil {
			return "", hlsMedia{}, playlistErr(out.status, err)
		}
		best := selectVariant(variants)
		body, base, out = d.fetchPlaylist(ctx, best.URI, true)
		if out.err != nil {
			return "", hlsMedia{}, out
		}
		if isMasterPlaylist(body) {
			return "", hlsMedia{}, fetchOutcome{status: out.status, permanent: true,
				err: fmt.Errorf("variant %s is itself a master playlist", best.URI)}
		}
		variantURL = best.URI
	}
	media, err := parseMediaPlaylist(body, base)
	if err != nil {
		return "", hlsMedia{}, playlistErr(out.status, err)
	}
	return variantURL, media, out
}

func playlistErr(status int, err error) fetchOutcome {
	var perm errHLSPermanent
	return fetchOutcome{status: status, err: err, permanent: errors.As(err, &perm)}
}

func loadHLSCheckpoint(dest string) (hlsCheckpoint, bool) {
	raw, err := os.ReadFile(hlsCheckpointPath(dest))
	if err != nil {
		return hlsCheckpoint{}, false
	}
	var cp hlsCheckpoint
	if json.Unmarshal(raw, &cp) != nil {
		return hlsCheckpoint{}, false
	}
	return cp, true
}

// saveHLSCheckpoint writes the checkpoint atomically (temp file + rename).
func saveHLSCheckpoint(dest string, cp hlsCheckpoint) error {
	raw, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	tmp := hlsCheckpointPath(dest) + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, hlsCheckpointPath(dest))
}

// fetchHLS downloads an HLS stream into ONE <dest>.ts.part (plus a tiny
// <dest>.hls.json checkpoint), then remuxes it losslessly (-c copy) into MP4
// with ffmpeg and atomically renames the result to dest.
func (d *Downloader) fetchHLS(ctx context.Context, job store.DownloadJob, dest string) fetchOutcome {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return fetchOutcome{err: fmt.Errorf("mkdir %q: %w", filepath.Dir(dest), err)}
	}
	variantURL, media, out := d.resolveHLS(ctx, job.StreamURL)
	if out.err != nil {
		if out.permanent {
			removeHLSPart(dest)
		}
		return withHLS(out)
	}
	parts := media.parts()
	total := len(parts)

	// Resume only when the checkpoint describes this exact variant and the
	// .ts.part length matches what was checkpointed; otherwise start over.
	start, offset := 0, int64(0)
	if cp, ok := loadHLSCheckpoint(dest); ok && cp.VariantURL == variantURL && cp.TotalSegments == total &&
		cp.NextIndex >= 0 && cp.NextIndex <= total && cp.BytesWritten >= 0 {
		if info, err := os.Stat(tsPartPath(dest)); err == nil && info.Mode().IsRegular() && info.Size() == cp.BytesWritten {
			start, offset = cp.NextIndex, cp.BytesWritten
		}
	}
	flags := os.O_CREATE | os.O_WRONLY
	if start == 0 {
		flags |= os.O_TRUNC
		offset = 0
	}
	f, err := os.OpenFile(tsPartPath(dest), flags, 0o644)
	if err != nil {
		return withHLS(fetchOutcome{err: fmt.Errorf("open %s: %w", tsPartPath(dest), err)})
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		_ = f.Close()
		return withHLS(fetchOutcome{err: fmt.Errorf("seek ts part: %w", err)})
	}
	if start == 0 {
		if err := saveHLSCheckpoint(dest, hlsCheckpoint{VariantURL: variantURL, TotalSegments: total}); err != nil {
			_ = f.Close()
			return withHLS(fetchOutcome{err: fmt.Errorf("write checkpoint: %w", err)})
		}
	}

	for i := start; i < total; i++ {
		n, segOut := d.fetchSegmentWithRetry(ctx, f, parts[i], offset, i, total)
		if segOut.err != nil {
			_ = f.Close()
			if segOut.permanent {
				removeHLSPart(dest)
			}
			return withHLS(segOut)
		}
		offset += n
		if err := f.Sync(); err != nil {
			_ = f.Close()
			return withHLS(fetchOutcome{err: fmt.Errorf("sync ts part: %w", err)})
		}
		if err := saveHLSCheckpoint(dest, hlsCheckpoint{VariantURL: variantURL, TotalSegments: total,
			NextIndex: i + 1, BytesWritten: offset}); err != nil {
			_ = f.Close()
			return withHLS(fetchOutcome{err: fmt.Errorf("write checkpoint: %w", err)})
		}
	}
	if err := f.Close(); err != nil {
		return withHLS(fetchOutcome{err: fmt.Errorf("close ts part: %w", err)})
	}

	res := d.remuxHLS(ctx, dest)
	res.resumed = start > 0
	return withHLS(res)
}

func withHLS(o fetchOutcome) fetchOutcome {
	o.hls = true
	return o
}

// fetchSegmentWithRetry appends one segment at segOffset, truncating back to
// segOffset and retrying transient failures. Rate limiting (429/503), permanent
// statuses, and cancellation return immediately: the checkpoint still marks the
// last complete segment, so the next attempt resumes exactly here.
func (d *Downloader) fetchSegmentWithRetry(ctx context.Context, f *os.File, segURL string, segOffset int64, idx, total int) (int64, fetchOutcome) {
	for try := 0; ; try++ {
		n, out := d.fetchSegment(ctx, f, segURL)
		if out.err == nil {
			return n, out
		}
		if err := truncateTo(f, segOffset); err != nil {
			return 0, fetchOutcome{err: fmt.Errorf("rewind ts part after failed segment: %w", err)}
		}
		out.err = fmt.Errorf("segment %d/%d: %w", idx+1, total, out.err)
		if ctx.Err() != nil || out.permanent || out.rateLimited || try+1 >= d.opts.MaxAttempts {
			if !out.permanent && !out.rateLimited && ctx.Err() == nil {
				out.err = fmt.Errorf("%w (resumable)", out.err)
			}
			return 0, out
		}
		delay := d.opts.SegmentRetryBase << try
		if delay > 30*time.Second {
			delay = 30 * time.Second
		}
		t := time.NewTimer(delay)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return 0, fetchOutcome{err: ctx.Err()}
		}
	}
}

func truncateTo(f *os.File, off int64) error {
	if err := f.Truncate(off); err != nil {
		return err
	}
	_, err := f.Seek(off, io.SeekStart)
	return err
}

// fetchSegment GETs one segment and appends it to f, verifying Content-Length.
func (d *Downloader) fetchSegment(ctx context.Context, f *os.File, segURL string) (int64, fetchOutcome) {
	if err := d.backoff.wait(ctx); err != nil {
		return 0, fetchOutcome{err: err}
	}
	if d.rpsLimiter != nil {
		if err := d.rpsLimiter.Wait(ctx); err != nil {
			return 0, fetchOutcome{err: err}
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, segURL, nil)
	if err != nil {
		return 0, fetchOutcome{err: fmt.Errorf("build segment request: %w", err), permanent: true}
	}
	req.Header.Set("User-Agent", d.opts.UserAgent)
	resp, cancel, err := doWithHeaderTimeout(ctx, d.client, req, d.opts.Timeout)
	defer cancel()
	if err != nil {
		return 0, fetchOutcome{err: fmt.Errorf("http get: %w", err)}
	}
	defer resp.Body.Close()
	body := io.Reader(&idleTimeoutReader{parentCtx: ctx, r: resp.Body, timeout: d.opts.Timeout, cancel: cancel})
	if out, ok := d.classifyStatus(resp, body, "segment"); !ok {
		return 0, out
	}
	n, err := io.Copy(f, d.wrapBody(ctx, body))
	d.bytesWritten.Add(n)
	if err != nil {
		return n, fetchOutcome{status: resp.StatusCode, err: fmt.Errorf("read body: %w", err)}
	}
	if resp.ContentLength >= 0 && n != resp.ContentLength {
		return n, fetchOutcome{status: resp.StatusCode, err: fmt.Errorf("truncated segment: got %d bytes, expected %d", n, resp.ContentLength)}
	}
	if n == 0 {
		return 0, fetchOutcome{status: resp.StatusCode, err: errors.New("empty segment (0 bytes)")}
	}
	return n, fetchOutcome{status: resp.StatusCode}
}

// remuxHLS converts <dest>.ts.part into dest with a lossless stream copy.
func (d *Downloader) remuxHLS(ctx context.Context, dest string) fetchOutcome {
	tsPath, outPath := tsPartPath(dest), remuxPartPath(dest)
	_ = os.Remove(outPath)
	stderr, err := d.runFFmpeg(ctx, tsPath, outPath, true)
	if err != nil && ctx.Err() == nil && mentionsADTSFilter(stderr) {
		// Some ffmpeg builds reject the AAC bitstream filter on unusual inputs:
		// retry the same lossless copy without it.
		_ = os.Remove(outPath)
		stderr, err = d.runFFmpeg(ctx, tsPath, outPath, false)
	}
	if err != nil {
		_ = os.Remove(outPath)
		if ctx.Err() != nil {
			// Keep .ts.part + checkpoint: the next run goes straight to remux.
			return fetchOutcome{status: http.StatusOK, err: ctx.Err()}
		}
		// A broken concatenation would fail forever: start the download over next time.
		_ = os.Remove(tsPath)
		_ = os.Remove(hlsCheckpointPath(dest))
		return fetchOutcome{status: http.StatusOK, err: fmt.Errorf("ffmpeg remux failed: %v: %s", err, tailString(stderr, 600))}
	}
	size, sha, md, err := hashFile(ctx, outPath)
	if err != nil {
		_ = os.Remove(outPath)
		return fetchOutcome{status: http.StatusOK, err: fmt.Errorf("hash remuxed mp4: %w", err)}
	}
	if size == 0 {
		_ = os.Remove(outPath)
		return fetchOutcome{status: http.StatusOK, err: errors.New("ffmpeg produced an empty mp4")}
	}
	if err := os.Rename(outPath, dest); err != nil {
		return fetchOutcome{status: http.StatusOK, err: fmt.Errorf("rename remuxed mp4: %w", err)}
	}
	_ = os.Remove(tsPath)
	_ = os.Remove(hlsCheckpointPath(dest))
	return fetchOutcome{status: http.StatusOK, size: size, mime: "video/mp4", sha256: sha, md5: md}
}

func (d *Downloader) runFFmpeg(ctx context.Context, in, out string, adtsFilter bool) (string, error) {
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-i", in, "-map", "0:v?", "-map", "0:a?", "-c", "copy"}
	if adtsFilter {
		args = append(args, "-bsf:a", "aac_adtstoasc")
	}
	args = append(args, "-movflags", "+faststart", "-f", "mp4", out)
	cmd := exec.CommandContext(ctx, d.ffmpegBin(), args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.Stdout = io.Discard
	err := cmd.Run()
	return strings.TrimSpace(stderr.String()), err
}

func mentionsADTSFilter(stderr string) bool {
	s := strings.ToLower(stderr)
	return strings.Contains(s, "adtstoasc") || strings.Contains(s, "bitstream filter")
}

func tailString(s string, n int) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "(no stderr)"
	}
	if len(s) > n {
		s = "..." + s[len(s)-n:]
	}
	return strings.ReplaceAll(s, "\n", " | ")
}

func (d *Downloader) ffmpegBin() string {
	if d.ffmpegPath != "" {
		return d.ffmpegPath
	}
	if d.opts.FFmpegPath != "" {
		return d.opts.FFmpegPath
	}
	return "ffmpeg"
}

// checkFFmpeg resolves the ffmpeg binary when any claimable video is HLS.
func (d *Downloader) checkFFmpeg() error {
	if d.opts.CompanionsOnly {
		return nil
	}
	n, err := d.st.CountClaimableHLS(d.claimOptions(false))
	if err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	bin := d.opts.FFmpegPath
	if bin == "" {
		bin = "ffmpeg"
	}
	path, err := exec.LookPath(bin)
	if err != nil {
		return fmt.Errorf("%w (%q): %d queued HLS video(s) need ffmpeg for the lossless .ts -> .mp4 remux; "+
			"install it (apt-get install ffmpeg / apk add ffmpeg / brew install ffmpeg), pass --ffmpeg /path/to/ffmpeg "+
			"(ARCXP_VIDEO_FFMPEG), run the ghcr.io/jdeepd/arcxp-video Docker image (ffmpeg included), "+
			"or re-seed with --rendition mp4", ErrFFmpegMissing, bin, n)
	}
	d.ffmpegPath = path
	return nil
}
