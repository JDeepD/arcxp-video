package downloader

import (
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"

	"github.com/jdeepd/arcxp-video/internal/lockfile"
	"github.com/jdeepd/arcxp-video/internal/store"
)

// Probe outcome classes.
const (
	ProbeLive      = "live"
	ProbeDead      = "dead"
	ProbeTransient = "transient"
)

// ProbeOptions controls a preflight HEAD sweep.
type ProbeOptions struct {
	Filter      store.Filter
	All         bool // include completed and permanently failed videos
	Concurrency int
	RPS         float64
	Timeout     time.Duration
	Limit       int
	MarkDead    bool   // record 403/404/410 as permanent failures in videos.db
	ReportPath  string // optional CSV of every probed video
	UserAgent   string
	HTTPClient  *http.Client
	ProgressFn  func(ProbeStats)
}

// ProbeStats summarizes a probe run.
type ProbeStats struct {
	Checked         int64 `json:"checked"`
	Live            int64 `json:"live"`
	LiveBytes       int64 `json:"live_bytes"`
	LiveUnknownSize int64 `json:"live_unknown_size"`
	DeclaredBytes   int64 `json:"declared_bytes"`
	// HLSLive counts live HLS videos; their LiveBytes come from declared_size
	// (a HEAD on the .m3u8 only sizes the playlist text, not the video).
	HLSLive              int64            `json:"hls_live"`
	HLSLiveDeclaredBytes int64            `json:"hls_live_declared_bytes"`
	HLSLiveUnknownSize   int64            `json:"hls_live_unknown_size"`
	Dead                 int64            `json:"dead"`
	Transient            int64            `json:"transient"`
	ByStatus             map[string]int64 `json:"by_status"`
	MarkedDead           int64            `json:"marked_dead"`
	Elapsed              time.Duration    `json:"elapsed_ns"`
	ElapsedHuman         string           `json:"elapsed"`
}

// ProbeResult is one probed video.
type ProbeResult struct {
	RemoteID      string
	URL           string
	StreamType    string // mp4 or hls
	HTTPStatus    int
	ContentLength int64  // video bytes: Content-Length (MP4) or declared_size (HLS); -1 = unknown
	SizeSource    string // content_length, declared, or unknown
	Class         string
	Error         string
}

// Probe runs a parallel HTTP HEAD sweep over videos (falling back to a 1-byte
// ranged GET when HEAD is rejected) and reports live/dead/transient counts and
// total live bytes. With MarkDead, 403/404/410 videos become permanent failures.
func Probe(ctx context.Context, st *store.Store, opts ProbeOptions) (ProbeStats, error) {
	started := time.Now()
	if opts.Concurrency <= 0 {
		opts.Concurrency = 16
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 30 * time.Second
	}
	if opts.UserAgent == "" {
		opts.UserAgent = "arcxp-video/1.0"
	}
	client := opts.HTTPClient
	if client == nil {
		client = NewHTTPClient(opts.Concurrency, opts.Timeout)
	}
	var limiter *rate.Limiter
	if opts.RPS > 0 {
		burst := int(opts.RPS)
		if burst < 1 {
			burst = 1
		}
		limiter = rate.NewLimiter(rate.Limit(opts.RPS), burst)
	}

	if opts.MarkDead {
		lock, err := lockfile.AcquireForDB(st.Path(), "download")
		if err != nil {
			return ProbeStats{}, err
		}
		defer lock.Release()
	}

	var report *csv.Writer
	var reportFile *os.File
	if strings.TrimSpace(opts.ReportPath) != "" {
		if dir := filepath.Dir(opts.ReportPath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return ProbeStats{}, fmt.Errorf("create report dir: %w", err)
			}
		}
		f, err := os.Create(opts.ReportPath)
		if err != nil {
			return ProbeStats{}, fmt.Errorf("create report %q: %w", opts.ReportPath, err)
		}
		reportFile = f
		report = csv.NewWriter(f)
		_ = report.Write([]string{"remote_id", "url", "http_status", "content_length", "class", "error", "stream_type", "size_source"})
	}

	var (
		checked, live, liveBytes, liveUnknown, dead, transient, declared atomic.Int64
		hlsLive, hlsLiveBytes, hlsLiveUnknown                            atomic.Int64
		mu                                                               sync.Mutex
		byStatus                                                         = map[string]int64{}
		deadItems                                                        []store.DeadVideo
	)
	snapshot := func() ProbeStats {
		mu.Lock()
		bs := make(map[string]int64, len(byStatus))
		for k, v := range byStatus {
			bs[k] = v
		}
		mu.Unlock()
		el := time.Since(started)
		return ProbeStats{
			Checked: checked.Load(), Live: live.Load(), LiveBytes: liveBytes.Load(), LiveUnknownSize: liveUnknown.Load(),
			DeclaredBytes: declared.Load(), HLSLive: hlsLive.Load(), HLSLiveDeclaredBytes: hlsLiveBytes.Load(),
			HLSLiveUnknownSize: hlsLiveUnknown.Load(), Dead: dead.Load(), Transient: transient.Load(), ByStatus: bs,
			Elapsed: el, ElapsedHuman: el.Round(time.Millisecond).String(),
		}
	}

	jobs := make(chan store.ProbeTarget, opts.Concurrency*2)
	results := make(chan ProbeResult, opts.Concurrency*2)
	var wg sync.WaitGroup
	for i := 0; i < opts.Concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t := range jobs {
				if limiter != nil && limiter.Wait(ctx) != nil {
					continue
				}
				r := probeOne(ctx, client, opts, t)
				if ctx.Err() != nil {
					continue
				}
				declared.Add(t.DeclaredSize)
				results <- r
			}
		}()
	}

	collectDone := make(chan error, 1)
	go func() {
		var reportErr error
		for r := range results {
			checked.Add(1)
			key := strconv.Itoa(r.HTTPStatus)
			if r.HTTPStatus == 0 {
				key = "error"
			}
			mu.Lock()
			byStatus[key]++
			mu.Unlock()
			switch r.Class {
			case ProbeLive:
				live.Add(1)
				if r.ContentLength >= 0 {
					liveBytes.Add(r.ContentLength)
				} else {
					liveUnknown.Add(1)
				}
				if r.StreamType == store.StreamTypeHLS {
					hlsLive.Add(1)
					if r.ContentLength >= 0 {
						hlsLiveBytes.Add(r.ContentLength)
					} else {
						hlsLiveUnknown.Add(1)
					}
				}
			case ProbeDead:
				dead.Add(1)
				deadItems = append(deadItems, store.DeadVideo{RemoteID: r.RemoteID, HTTPStatus: r.HTTPStatus,
					ErrMsg: fmt.Sprintf("probe: HTTP %d %s", r.HTTPStatus, http.StatusText(r.HTTPStatus))})
			default:
				transient.Add(1)
			}
			if report != nil && reportErr == nil {
				reportErr = report.Write([]string{r.RemoteID, r.URL, strconv.Itoa(r.HTTPStatus),
					strconv.FormatInt(r.ContentLength, 10), r.Class, r.Error, r.StreamType, r.SizeSource})
			}
		}
		collectDone <- reportErr
	}()

	progDone := make(chan struct{})
	progCtx, stopProg := context.WithCancel(ctx)
	go func() {
		defer close(progDone)
		if opts.ProgressFn == nil {
			return
		}
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				opts.ProgressFn(snapshot())
			case <-progCtx.Done():
				return
			}
		}
	}()

	var produceErr error
	var cursor store.Cursor
	dispatched := 0
produce:
	for ctx.Err() == nil {
		limit := 1000
		if opts.Limit > 0 {
			rem := opts.Limit - dispatched
			if rem <= 0 {
				break
			}
			if rem < limit {
				limit = rem
			}
		}
		batch, err := st.ListProbeTargets(opts.Filter, opts.All, cursor, limit)
		if err != nil {
			produceErr = err
			break
		}
		if len(batch) == 0 {
			break
		}
		last := batch[len(batch)-1]
		cursor = store.Cursor{CreatedAt: last.CreatedAt, RemoteID: last.RemoteID}
		for _, t := range batch {
			select {
			case jobs <- t:
				dispatched++
			case <-ctx.Done():
				break produce
			}
		}
	}
	close(jobs)
	wg.Wait()
	close(results)
	reportErr := <-collectDone
	stopProg()
	<-progDone

	stats := snapshot()
	if opts.MarkDead && len(deadItems) > 0 && ctx.Err() == nil && produceErr == nil {
		sort.Slice(deadItems, func(i, j int) bool { return deadItems[i].RemoteID < deadItems[j].RemoteID })
		n, err := st.MarkPermanentFailures(deadItems)
		stats.MarkedDead = n
		if err != nil {
			return stats, err
		}
	}
	if report != nil {
		report.Flush()
		if err := report.Error(); err != nil && reportErr == nil {
			reportErr = err
		}
		if err := reportFile.Close(); err != nil && reportErr == nil {
			reportErr = err
		}
	}
	if produceErr != nil {
		return stats, produceErr
	}
	if reportErr != nil {
		return stats, fmt.Errorf("write probe report: %w", reportErr)
	}
	return stats, ctx.Err()
}

// probeOne checks one video. For HLS the request only proves the playlist is
// live (200 vs 403/404/410); its Content-Length is the playlist text, so the
// video size falls back to declared_size from streams[].filesize.
func probeOne(ctx context.Context, client *http.Client, opts ProbeOptions, t store.ProbeTarget) ProbeResult {
	r := ProbeResult{RemoteID: t.RemoteID, URL: t.StreamURL, StreamType: store.StreamTypeMP4, ContentLength: -1}
	hls := t.IsHLS()
	if hls {
		r.StreamType = store.StreamTypeHLS
	}
	status, length, err := probeRequest(ctx, client, opts, http.MethodHead, t.StreamURL)
	if err == nil && (status == http.StatusMethodNotAllowed || status == http.StatusNotImplemented) {
		status, length, err = probeRequest(ctx, client, opts, http.MethodGet, t.StreamURL)
	}
	r.HTTPStatus = status
	switch {
	case hls && t.DeclaredSize > 0:
		r.ContentLength, r.SizeSource = t.DeclaredSize, "declared"
	case hls:
		r.ContentLength, r.SizeSource = -1, "unknown"
	case length >= 0:
		r.ContentLength, r.SizeSource = length, "content_length"
	default:
		r.ContentLength, r.SizeSource = -1, "unknown"
	}
	switch {
	case err != nil:
		r.Class, r.Error = ProbeTransient, err.Error()
	case status >= 200 && status < 300:
		r.Class = ProbeLive
	case IsPermanentStatus(status):
		r.Class = ProbeDead
	default:
		r.Class = ProbeTransient
	}
	return r
}

// probeRequest issues HEAD, or a 1-byte ranged GET whose Content-Range carries the total size.
func probeRequest(ctx context.Context, client *http.Client, opts ProbeOptions, method, url string) (int, int64, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return 0, -1, err
	}
	req.Header.Set("User-Agent", opts.UserAgent)
	if method == http.MethodGet {
		req.Header.Set("Range", "bytes=0-0")
	}
	resp, cancel, err := doWithHeaderTimeout(ctx, client, req, opts.Timeout)
	defer cancel()
	if err != nil {
		return 0, -1, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	length := resp.ContentLength
	status := resp.StatusCode
	if resp.StatusCode == http.StatusPartialContent {
		status = http.StatusOK
		if _, _, total, ok := parseContentRange(resp.Header.Get("Content-Range")); ok {
			length = total
		}
	}
	return status, length, nil
}
