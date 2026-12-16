package downloader

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/jdeepd/arcxp-video/internal/store"
)

// fetchOutcome is the result of one video GET (fresh or resumed).
type fetchOutcome struct {
	size        int64
	status      int
	mime        string
	etag        string
	sha256      string
	md5         string
	resumed     bool
	permanent   bool
	rateLimited bool
	hls         bool // remuxed from HLS: no origin ETag applies
	err         error
}

// partMeta is persisted next to a .part file so a later run can resume safely.
type partMeta struct {
	URL          string `json:"url"`
	ETag         string `json:"etag,omitempty"`
	LastModified string `json:"last_modified,omitempty"`
}

func partPath(dest string) string     { return dest + ".part" }
func partMetaPath(dest string) string { return dest + ".part.json" }

func removePart(dest string) {
	_ = os.Remove(partPath(dest))
	_ = os.Remove(partMetaPath(dest))
}

// resumeOffset returns the byte offset to resume from and the If-Range validator,
// or (0, "") if the partial file cannot be resumed safely (no strong validator,
// URL changed, or missing metadata). Unusable partials are removed.
func resumeOffset(dest, url string) (int64, string) {
	info, err := os.Stat(partPath(dest))
	if err != nil || info.IsDir() || info.Size() == 0 {
		removePart(dest)
		return 0, ""
	}
	raw, err := os.ReadFile(partMetaPath(dest))
	if err != nil {
		removePart(dest)
		return 0, ""
	}
	var m partMeta
	if json.Unmarshal(raw, &m) != nil || m.URL != url {
		removePart(dest)
		return 0, ""
	}
	validator := ""
	switch {
	case m.ETag != "" && !strings.HasPrefix(m.ETag, "W/") && !strings.HasPrefix(m.ETag, "w/"):
		validator = m.ETag
	case m.LastModified != "":
		validator = m.LastModified
	}
	if validator == "" {
		removePart(dest)
		return 0, ""
	}
	return info.Size(), validator
}

// fetchVideo downloads job.StreamURL into dest via dest.part, resuming with
// HTTP Range + If-Range when a validated partial exists. The final file is
// renamed into place only after its size matches Content-Length/Content-Range.
func (d *Downloader) fetchVideo(ctx context.Context, job store.DownloadJob, dest string) fetchOutcome {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return fetchOutcome{err: fmt.Errorf("mkdir %q: %w", filepath.Dir(dest), err)}
	}
	for pass := 0; pass < 2; pass++ {
		offset, validator := resumeOffset(dest, job.StreamURL)
		out, retryFresh := d.fetchVideoOnce(ctx, job.StreamURL, dest, offset, validator)
		if retryFresh {
			removePart(dest)
			continue
		}
		return out
	}
	return fetchOutcome{err: errors.New("range resume failed twice")}
}

func (d *Downloader) fetchVideoOnce(ctx context.Context, url, dest string, offset int64, validator string) (fetchOutcome, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fetchOutcome{err: fmt.Errorf("build request: %w", err), permanent: true}, false
	}
	req.Header.Set("User-Agent", d.opts.UserAgent)
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		req.Header.Set("If-Range", validator)
	}

	resp, cancel, err := doWithHeaderTimeout(ctx, d.client, req, d.opts.Timeout)
	defer cancel()
	if err != nil {
		return fetchOutcome{err: fmt.Errorf("http get: %w", err)}, false
	}
	defer resp.Body.Close()

	body := io.Reader(&idleTimeoutReader{parentCtx: ctx, r: resp.Body, timeout: d.opts.Timeout, cancel: cancel})
	discard := func() { _, _ = io.Copy(io.Discard, io.LimitReader(body, 4096)) }

	switch {
	case IsRateLimitStatus(resp.StatusCode):
		wait := parseRetryAfter(resp.Header.Get("Retry-After"), 0)
		d.backoff.extend(wait)
		discard()
		return fetchOutcome{status: resp.StatusCode, rateLimited: true,
			err: fmt.Errorf("HTTP %d (backoff %s)", resp.StatusCode, wait.Round(1e6))}, false

	case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable && offset > 0:
		discard()
		if _, _, total, ok := parseContentRange(resp.Header.Get("Content-Range")); ok && total == offset {
			// The partial is already complete: finalize it.
			return d.finalize(ctx, dest, resp, offset, true, nil), false
		}
		return fetchOutcome{}, true

	case IsPermanentStatus(resp.StatusCode):
		discard()
		return fetchOutcome{status: resp.StatusCode, permanent: true,
			err: fmt.Errorf("HTTP %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))}, false

	case resp.StatusCode == http.StatusPartialContent:
		if offset == 0 {
			discard()
			return fetchOutcome{status: resp.StatusCode, err: errors.New("unexpected 206 Partial Content without a Range request")}, false
		}
		start, _, total, ok := parseContentRange(resp.Header.Get("Content-Range"))
		if !ok || start != offset {
			discard()
			return fetchOutcome{}, true
		}
		f, err := os.OpenFile(partPath(dest), os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return fetchOutcome{status: resp.StatusCode, err: fmt.Errorf("open partial: %w", err)}, false
		}
		n, copyErr := io.Copy(f, d.wrapBody(ctx, body))
		d.bytesWritten.Add(n)
		if err := closeSynced(f, copyErr); err != nil {
			return fetchOutcome{status: resp.StatusCode, err: fmt.Errorf("read body (resumable): %w", err)}, false
		}
		final := offset + n
		if total >= 0 && final != total {
			return fetchOutcome{status: resp.StatusCode,
				err: fmt.Errorf("truncated download: have %d of %d bytes (resumable)", final, total)}, false
		}
		return d.finalize(ctx, dest, resp, final, true, nil), false

	case resp.StatusCode == http.StatusOK:
		// Fresh download (or the server ignored/invalidated our Range): start over.
		m := partMeta{URL: url, ETag: cleanETag(resp.Header.Get("ETag")), LastModified: resp.Header.Get("Last-Modified")}
		if raw, err := json.Marshal(m); err == nil {
			_ = os.WriteFile(partMetaPath(dest), raw, 0o644)
		}
		f, err := os.OpenFile(partPath(dest), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return fetchOutcome{status: resp.StatusCode, err: fmt.Errorf("create partial: %w", err)}, false
		}
		hs := newHashes()
		n, copyErr := io.Copy(io.MultiWriter(f, hs.writer()), d.wrapBody(ctx, body))
		d.bytesWritten.Add(n)
		if err := closeSynced(f, copyErr); err != nil {
			if n == 0 {
				removePart(dest)
			}
			return fetchOutcome{status: resp.StatusCode, err: fmt.Errorf("read body (resumable): %w", err)}, false
		}
		if resp.ContentLength >= 0 && n != resp.ContentLength {
			return fetchOutcome{status: resp.StatusCode,
				err: fmt.Errorf("truncated download: got %d bytes, expected %d (resumable)", n, resp.ContentLength)}, false
		}
		if n == 0 {
			removePart(dest)
			return fetchOutcome{status: resp.StatusCode, err: errors.New("empty response body (0 bytes)")}, false
		}
		return d.finalize(ctx, dest, resp, n, false, hs), false

	default:
		discard()
		return fetchOutcome{status: resp.StatusCode,
			err: fmt.Errorf("HTTP %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))}, false
	}
}

func (d *Downloader) wrapBody(ctx context.Context, r io.Reader) io.Reader {
	if d.byteLimiter != nil {
		r = &throttledReader{ctx: ctx, r: r, lim: d.byteLimiter}
	}
	return r
}

func closeSynced(f *os.File, copyErr error) error {
	syncErr := f.Sync()
	closeErr := f.Close()
	if copyErr != nil {
		return copyErr
	}
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

// finalize hashes (if needed), checks size, and atomically renames dest.part -> dest.
func (d *Downloader) finalize(ctx context.Context, dest string, resp *http.Response, size int64, resumed bool, hs *hashes) fetchOutcome {
	out := fetchOutcome{status: resp.StatusCode, size: size, resumed: resumed}
	pp := partPath(dest)
	if hs != nil {
		out.sha256, out.md5 = hs.sums()
	} else {
		n, sha, md, err := hashFile(ctx, pp)
		if err != nil {
			return fetchOutcome{status: resp.StatusCode, err: fmt.Errorf("hash partial: %w", err)}
		}
		if n != size {
			return fetchOutcome{status: resp.StatusCode, err: fmt.Errorf("partial size %d != expected %d", n, size)}
		}
		out.sha256, out.md5 = sha, md
	}
	etag := cleanETag(resp.Header.Get("ETag"))
	if etag == "" {
		if raw, err := os.ReadFile(partMetaPath(dest)); err == nil {
			var m partMeta
			if json.Unmarshal(raw, &m) == nil {
				etag = m.ETag
			}
		}
	}
	out.etag = etag
	if err := os.Rename(pp, dest); err != nil {
		return fetchOutcome{status: resp.StatusCode, err: fmt.Errorf("rename partial: %w", err)}
	}
	_ = os.Remove(partMetaPath(dest))
	out.mime = cleanMime(resp.Header.Get("Content-Type"))
	if out.mime == "" || out.mime == "application/octet-stream" || out.mime == "binary/octet-stream" {
		if sniffed := sniffVideoMime(dest); sniffed != "" {
			out.mime = sniffed
		}
	}
	return out
}

type hashes struct {
	sha hash.Hash
	md  hash.Hash
}

func newHashes() *hashes { return &hashes{sha: sha256.New(), md: md5.New()} }

func (h *hashes) writer() io.Writer { return io.MultiWriter(h.sha, h.md) }

func (h *hashes) sums() (string, string) {
	return hex.EncodeToString(h.sha.Sum(nil)), hex.EncodeToString(h.md.Sum(nil))
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// hashFile streams a file once, returning its size, SHA-256, and MD5 (hex).
func hashFile(ctx context.Context, path string) (int64, string, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", "", err
	}
	defer f.Close()
	hs := newHashes()
	n, err := io.CopyBuffer(hs.writer(), ctxReader{ctx: ctx, r: f}, make([]byte, 256*1024))
	if err != nil {
		return n, "", "", err
	}
	sha, md := hs.sums()
	return n, sha, md, nil
}

// sniffVideoMime recognizes ISO BMFF (ftyp) files as video/mp4 or video/quicktime.
func sniffVideoMime(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	head := make([]byte, 12)
	if _, err := io.ReadFull(f, head); err != nil {
		return ""
	}
	if !bytes.Equal(head[4:8], []byte("ftyp")) {
		return ""
	}
	if bytes.Equal(head[8:12], []byte("qt  ")) {
		return "video/quicktime"
	}
	return "video/mp4"
}
