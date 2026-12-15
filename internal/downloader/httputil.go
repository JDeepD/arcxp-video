package downloader

import (
	"context"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"
)

// IsPermanentStatus reports whether an HTTP status means the object is gone for
// good (purged/forbidden CloudFront objects) and must not be retried.
func IsPermanentStatus(code int) bool {
	switch code {
	case http.StatusForbidden, http.StatusNotFound, http.StatusGone:
		return true
	}
	return false
}

// IsRateLimitStatus reports whether an HTTP status is CDN throttling (429/503).
func IsRateLimitStatus(code int) bool {
	return code == http.StatusTooManyRequests || code == http.StatusServiceUnavailable
}

// NewHTTPClient builds an HTTP/2-capable client without an overall Timeout
// (stalled bodies are aborted per read by idleTimeoutReader instead).
func NewHTTPClient(concurrency int, timeout time.Duration) *http.Client {
	if concurrency <= 0 {
		concurrency = 8
	}
	dialTimeout := 15 * time.Second
	if timeout > 0 && timeout < dialTimeout {
		dialTimeout = timeout
	}
	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   dialTimeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          concurrency * 2,
		MaxIdleConnsPerHost:   concurrency * 2,
		MaxConnsPerHost:       concurrency * 2,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   dialTimeout,
		ResponseHeaderTimeout: timeout,
		DisableCompression:    true, // keep raw bytes & exact Content-Length
	}
	return &http.Client{Transport: tr}
}

// backoff is a shared adaptive Retry-After gate: every worker waits until it passes.
type backoff struct {
	until atomic.Int64 // unix nanos
}

func (b *backoff) extend(wait time.Duration) {
	if wait <= 0 {
		return
	}
	target := time.Now().Add(wait).UnixNano()
	for {
		cur := b.until.Load()
		if cur >= target {
			return
		}
		if b.until.CompareAndSwap(cur, target) {
			return
		}
	}
}

func (b *backoff) wait(ctx context.Context) error {
	until := b.until.Load()
	if until == 0 {
		return nil
	}
	d := time.Until(time.Unix(0, until))
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// parseRetryAfter honours Retry-After (seconds or HTTP date, capped at 120s) and
// otherwise falls back to exponential backoff 2s..60s with jitter.
func parseRetryAfter(hdr string, attempt int) time.Duration {
	hdr = strings.TrimSpace(hdr)
	if hdr != "" {
		if secs, err := strconv.Atoi(hdr); err == nil && secs > 0 {
			d := time.Duration(secs) * time.Second
			if d > 120*time.Second {
				d = 120 * time.Second
			}
			return d
		}
		if t, err := http.ParseTime(hdr); err == nil {
			if d := time.Until(t); d > 0 {
				if d > 120*time.Second {
					d = 120 * time.Second
				}
				return d
			}
		}
	}
	shift := attempt
	if shift < 0 {
		shift = 0
	}
	if shift > 5 {
		shift = 5
	}
	base := time.Duration(2<<shift) * time.Second
	if base > 60*time.Second {
		base = 60 * time.Second
	}
	return base + time.Duration(rand.Int63n(int64(500*time.Millisecond)))
}

// idleTimeoutReader aborts a request when a single Read makes no progress for timeout.
type idleTimeoutReader struct {
	parentCtx context.Context
	r         io.Reader
	timeout   time.Duration
	cancel    context.CancelFunc
	stalled   atomic.Bool
}

func (ir *idleTimeoutReader) Read(p []byte) (int, error) {
	timer := time.AfterFunc(ir.timeout, func() {
		ir.stalled.Store(true)
		ir.cancel()
	})
	n, err := ir.r.Read(p)
	timer.Stop()
	if err != nil && ir.stalled.Load() && ir.parentCtx.Err() == nil {
		return n, fmt.Errorf("body read stalled after %s", ir.timeout)
	}
	return n, err
}

// throttledReader enforces a shared byte-rate limiter (--max-mbps).
type throttledReader struct {
	ctx context.Context
	r   io.Reader
	lim *rate.Limiter
}

func (tr *throttledReader) Read(p []byte) (int, error) {
	// Cap single read to limiter burst so WaitN never fails with "exceeds burst".
	if maxChunk := tr.lim.Burst(); len(p) > maxChunk {
		p = p[:maxChunk]
	}
	n, err := tr.r.Read(p)
	if n > 0 {
		if waitErr := tr.lim.WaitN(tr.ctx, n); waitErr != nil {
			return n, waitErr
		}
	}
	return n, err
}

// countingReader counts bytes read (for live throughput stats).
type countingReader struct {
	r io.Reader
	n *atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.n.Add(int64(n))
	}
	return n, err
}

// doWithHeaderTimeout runs req and bounds the wait for response headers even
// when an injected client has no ResponseHeaderTimeout. The returned cancel
// must be called after the body is consumed.
func doWithHeaderTimeout(ctx context.Context, client *http.Client, req *http.Request, timeout time.Duration) (*http.Response, context.CancelFunc, error) {
	reqCtx, cancel := context.WithCancel(ctx)
	req = req.WithContext(reqCtx)
	var timedOut atomic.Bool
	var timer *time.Timer
	if timeout > 0 {
		timer = time.AfterFunc(timeout, func() {
			timedOut.Store(true)
			cancel()
		})
	}
	resp, err := client.Do(req)
	if timer != nil {
		timer.Stop()
	}
	if err != nil {
		cancel()
		if timedOut.Load() && ctx.Err() == nil {
			return nil, func() {}, fmt.Errorf("response headers timed out after %s", timeout)
		}
		return nil, func() {}, err
	}
	if timedOut.Load() && ctx.Err() == nil {
		resp.Body.Close()
		cancel()
		return nil, func() {}, fmt.Errorf("response headers timed out after %s", timeout)
	}
	return resp, cancel, nil
}

// parseContentRange parses "bytes start-end/total" or "bytes */total".
// total is -1 when unknown ("*"); start is -1 for unsatisfied ranges.
func parseContentRange(h string) (start, end, total int64, ok bool) {
	h = strings.TrimSpace(h)
	if !strings.HasPrefix(strings.ToLower(h), "bytes ") {
		return 0, 0, 0, false
	}
	h = strings.TrimSpace(h[6:])
	slash := strings.IndexByte(h, '/')
	if slash < 0 {
		return 0, 0, 0, false
	}
	rng, tot := h[:slash], h[slash+1:]
	total = -1
	if tot != "*" {
		t, err := strconv.ParseInt(tot, 10, 64)
		if err != nil || t < 0 {
			return 0, 0, 0, false
		}
		total = t
	}
	if rng == "*" {
		return -1, -1, total, true
	}
	dash := strings.IndexByte(rng, '-')
	if dash < 0 {
		return 0, 0, 0, false
	}
	s, err1 := strconv.ParseInt(rng[:dash], 10, 64)
	e, err2 := strconv.ParseInt(rng[dash+1:], 10, 64)
	if err1 != nil || err2 != nil || s < 0 || e < s {
		return 0, 0, 0, false
	}
	return s, e, total, true
}

func cleanMime(ct string) string {
	return strings.ToLower(strings.TrimSpace(strings.Split(ct, ";")[0]))
}

func cleanETag(raw string) string {
	return strings.TrimSpace(raw)
}
