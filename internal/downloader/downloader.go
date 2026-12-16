// Package downloader runs the HTTP/2 worker pool that archives Arc videos,
// thumbnails, subtitles, and metadata sidecars into pool/ and records
// outcomes in videos.db.
package downloader

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"

	"github.com/jdeepd/arcxp-video/internal/arcans"
	"github.com/jdeepd/arcxp-video/internal/config"
	"github.com/jdeepd/arcxp-video/internal/lockfile"
	"github.com/jdeepd/arcxp-video/internal/store"
)

// ErrInsufficientDisk is returned when the pool filesystem drops below --min-free-gb headroom.
var ErrInsufficientDisk = errors.New("insufficient disk headroom")

// Options controls a download run.
type Options struct {
	PoolDir        string
	Filter         store.Filter
	Concurrency    int
	RPS            float64 // 0 = unlimited
	MaxMbps        float64 // 0 = unlimited (megabits/sec)
	MaxAttempts    int
	Timeout        time.Duration // response-header and per-read idle timeout
	RetryFailed    bool
	RetryPermanent bool
	Force          bool
	Limit          int // max videos per phase (0 = unlimited)

	SkipThumbnails bool
	SkipSubtitles  bool
	SkipMetadata   bool
	CompanionsOnly bool

	MinFreeBytes uint64                      // 0 disables the disk headroom guard
	DiskFreeFn   func(string) (uint64, bool) // optional override for tests

	ClaimBatchSize   int
	FlushBatchSize   int
	ProgressInterval time.Duration
	UserAgent        string
	ProgressFn       func(Stats)
	HTTPClient       *http.Client // optional override for tests
	Version          string

	// FFmpegPath is the ffmpeg binary used to remux HLS downloads (default "ffmpeg").
	FFmpegPath string
	// SegmentRetryBase is the first backoff between transient HLS segment
	// retries (doubling per try, default 1s).
	SegmentRetryBase time.Duration
}

// Stats summarizes a download run.
type Stats struct {
	StartedAt           time.Time     `json:"started_at"`
	Completed           int64         `json:"completed"`
	Existing            int64         `json:"existing"`
	Resumed             int64         `json:"resumed"`
	Failed              int64         `json:"failed"`
	PermanentFailed     int64         `json:"permanent_failed"`
	RateLimited         int64         `json:"rate_limited"`
	CompanionsCompleted int64         `json:"companions_completed"`
	CompanionsFailed    int64         `json:"companions_failed"`
	SidecarsWritten     int64         `json:"sidecars_written"`
	BytesWritten        int64         `json:"bytes_written"`
	Elapsed             time.Duration `json:"elapsed_ns"`
}

// Downloader archives videos and companions with a bounded worker pool.
type Downloader struct {
	st   *store.Store
	opts Options

	client      *http.Client
	rpsLimiter  *rate.Limiter
	byteLimiter *rate.Limiter
	backoff     backoff
	diskFree    func(string) (uint64, bool)
	ffmpegPath  string // resolved by checkFFmpeg

	fatalMu  sync.Mutex
	fatalErr error

	completed           atomic.Int64
	existing            atomic.Int64
	resumed             atomic.Int64
	failed              atomic.Int64
	permanentFailed     atomic.Int64
	rateLimited         atomic.Int64
	companionsCompleted atomic.Int64
	companionsFailed    atomic.Int64
	sidecarsWritten     atomic.Int64
	bytesWritten        atomic.Int64
}

// New constructs a Downloader with sensible defaults.
func New(st *store.Store, opts Options) *Downloader {
	if opts.Concurrency <= 0 {
		opts.Concurrency = 8
	}
	if opts.MaxAttempts <= 0 {
		opts.MaxAttempts = 5
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 120 * time.Second
	}
	if opts.ClaimBatchSize <= 0 {
		opts.ClaimBatchSize = opts.Concurrency * 4
		if opts.ClaimBatchSize < 50 {
			opts.ClaimBatchSize = 50
		}
		if opts.ClaimBatchSize > 500 {
			opts.ClaimBatchSize = 500
		}
	}
	if opts.FlushBatchSize <= 0 {
		opts.FlushBatchSize = 50
	}
	if opts.ProgressInterval <= 0 {
		opts.ProgressInterval = 10 * time.Second
	}
	if opts.UserAgent == "" {
		opts.UserAgent = "arcxp-video/1.0"
	}
	if opts.FFmpegPath == "" {
		opts.FFmpegPath = "ffmpeg"
	}
	if opts.SegmentRetryBase <= 0 {
		opts.SegmentRetryBase = time.Second
	}

	client := opts.HTTPClient
	if client == nil {
		client = NewHTTPClient(opts.Concurrency, opts.Timeout)
	}
	d := &Downloader{st: st, opts: opts, client: client, diskFree: diskFree}
	if opts.DiskFreeFn != nil {
		d.diskFree = opts.DiskFreeFn
	}
	if opts.RPS > 0 {
		burst := int(opts.RPS)
		if burst < 1 {
			burst = 1
		}
		d.rpsLimiter = rate.NewLimiter(rate.Limit(opts.RPS), burst)
	}
	if opts.MaxMbps > 0 {
		bytesPerSec := (opts.MaxMbps * 1_000_000) / 8.0
		burst := int(bytesPerSec)
		if burst < 64*1024 {
			burst = 64 * 1024
		}
		d.byteLimiter = rate.NewLimiter(rate.Limit(bytesPerSec), burst)
	}
	return d
}

func (d *Downloader) companionKinds() []string {
	var kinds []string
	if !d.opts.SkipThumbnails {
		kinds = append(kinds, arcans.KindThumbnail)
	}
	if !d.opts.SkipSubtitles {
		kinds = append(kinds, arcans.KindSubtitle)
	}
	if !d.opts.SkipMetadata {
		kinds = append(kinds, arcans.KindMetadata)
	}
	return kinds
}

func (d *Downloader) claimOptions(companionsOnly bool) store.ClaimOptions {
	return store.ClaimOptions{
		Filter:         d.opts.Filter,
		MaxAttempts:    d.opts.MaxAttempts,
		RetryFailed:    d.opts.RetryFailed,
		RetryPermanent: d.opts.RetryPermanent,
		Force:          d.opts.Force,
		CompanionsOnly: companionsOnly,
		Kinds:          d.companionKinds(),
	}
}

// Run drains matching videos (phase 1) and then any completed videos that still
// have pending companions (phase 2: thumbnails, subtitles, sidecars) until the
// queue is empty, the limit is reached, or ctx is canceled.
func (d *Downloader) Run(ctx context.Context) (Stats, error) {
	started := time.Now()

	// One downloader per videos.db: prevents racing on in_progress rows and pool files.
	lock, err := lockfile.AcquireForDB(d.st.Path(), "download")
	if err != nil {
		return Stats{}, err
	}
	defer lock.Release()

	if err := os.MkdirAll(d.opts.PoolDir, 0o755); err != nil {
		return Stats{}, fmt.Errorf("create pool dir %q: %w", d.opts.PoolDir, err)
	}
	if _, err := d.st.RequeueInProgress(); err != nil {
		return Stats{}, err
	}
	// Fail fast (before any work) when HLS videos are queued but ffmpeg is missing.
	if err := d.checkFFmpeg(); err != nil {
		return Stats{}, err
	}

	progCtx, stopProg := context.WithCancel(ctx)
	progDone := make(chan struct{})
	if d.opts.ProgressFn != nil {
		go func() {
			defer close(progDone)
			t := time.NewTicker(d.opts.ProgressInterval)
			defer t.Stop()
			for {
				select {
				case <-t.C:
					d.opts.ProgressFn(d.snapshot(started))
				case <-progCtx.Done():
					return
				}
			}
		}()
	} else {
		close(progDone)
	}

	var runErr error
	if !d.opts.CompanionsOnly {
		runErr = d.runPhase(ctx, false)
	}
	if runErr == nil && ctx.Err() == nil && d.fatal() == nil && len(d.companionKinds()) > 0 {
		runErr = d.runPhase(ctx, true)
	}

	stopProg()
	<-progDone

	if ctx.Err() != nil && runErr == nil {
		_, _ = d.st.RequeueInProgress()
	}

	stats := d.snapshot(started)
	if d.opts.ProgressFn != nil {
		d.opts.ProgressFn(stats)
	}
	if runErr != nil {
		return stats, runErr
	}
	if err := d.fatal(); err != nil {
		return stats, err
	}
	return stats, ctx.Err()
}

func (d *Downloader) setFatal(err error) {
	d.fatalMu.Lock()
	defer d.fatalMu.Unlock()
	if d.fatalErr == nil {
		d.fatalErr = err
	}
}

func (d *Downloader) fatal() error {
	d.fatalMu.Lock()
	defer d.fatalMu.Unlock()
	return d.fatalErr
}

func (d *Downloader) runPhase(ctx context.Context, companionsOnly bool) error {
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	jobsCh := make(chan store.DownloadJob, d.opts.Concurrency*2)
	resultsCh := make(chan store.DownloadResult, d.opts.Concurrency*4)

	// Dedicated SQLite batch writer. On write failure it cancels the phase and
	// keeps draining resultsCh so workers/producer never deadlock.
	var writerErr error
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		writerErr = d.runResultWriter(resultsCh, cancelRun)
	}()

	var wg sync.WaitGroup
	for i := 0; i < d.opts.Concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobsCh {
				if companionsOnly {
					resultsCh <- d.processCompanionsOnly(runCtx, job)
				} else {
					resultsCh <- d.processVideo(runCtx, cancelRun, job)
				}
			}
		}()
	}

	claimOpts := d.claimOptions(companionsOnly)
	var producerErr error
	var totalClaimed int
	var cursor store.Cursor
	for runCtx.Err() == nil {
		claimLimit := d.opts.ClaimBatchSize
		if d.opts.Limit > 0 {
			rem := d.opts.Limit - totalClaimed
			if rem <= 0 {
				break
			}
			if claimLimit > rem {
				claimLimit = rem
			}
		}
		batch, err := d.st.ClaimDownloadBatch(claimOpts, cursor, claimLimit)
		if err != nil {
			producerErr = err
			cancelRun()
			break
		}
		if len(batch) == 0 {
			break
		}
		last := batch[len(batch)-1]
		cursor = store.Cursor{CreatedAt: last.CreatedAt, RemoteID: last.RemoteID}

		for _, job := range batch {
			if runCtx.Err() != nil {
				if !companionsOnly {
					resultsCh <- restoreJobResult(job)
				}
				continue
			}
			select {
			case jobsCh <- job:
				totalClaimed++
			case <-runCtx.Done():
				if !companionsOnly {
					resultsCh <- restoreJobResult(job)
				}
			}
		}
	}

	close(jobsCh)
	wg.Wait()
	close(resultsCh)
	<-writerDone

	if writerErr != nil {
		return writerErr
	}
	return producerErr
}

func restoreJobResult(job store.DownloadJob) store.DownloadResult {
	status := job.PrevStatus
	if status == "" || status == store.StatusInProgress {
		status = store.StatusPending
	}
	return store.DownloadResult{RemoteID: job.RemoteID, VideoTouched: true, Status: status, RestoreStatus: true}
}

func (d *Downloader) snapshot(started time.Time) Stats {
	return Stats{
		StartedAt:           started,
		Completed:           d.completed.Load(),
		Existing:            d.existing.Load(),
		Resumed:             d.resumed.Load(),
		Failed:              d.failed.Load(),
		PermanentFailed:     d.permanentFailed.Load(),
		RateLimited:         d.rateLimited.Load(),
		CompanionsCompleted: d.companionsCompleted.Load(),
		CompanionsFailed:    d.companionsFailed.Load(),
		SidecarsWritten:     d.sidecarsWritten.Load(),
		BytesWritten:        d.bytesWritten.Load(),
		Elapsed:             time.Since(started),
	}
}

func (d *Downloader) runResultWriter(resultsCh <-chan store.DownloadResult, cancelRun context.CancelFunc) error {
	buf := make([]store.DownloadResult, 0, d.opts.FlushBatchSize)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	var firstErr error
	flush := func() bool {
		if len(buf) == 0 {
			return true
		}
		if err := d.st.ApplyDownloadResults(buf); err != nil {
			firstErr = err
			buf = buf[:0]
			cancelRun()
			return false
		}
		buf = buf[:0]
		return true
	}
	drain := func() error {
		for range resultsCh {
		}
		return firstErr
	}
	for {
		select {
		case res, ok := <-resultsCh:
			if !ok {
				flush()
				return firstErr
			}
			buf = append(buf, res)
			if len(buf) >= d.opts.FlushBatchSize && !flush() {
				return drain()
			}
		case <-ticker.C:
			if !flush() {
				return drain()
			}
		}
	}
}

// processVideo downloads one claimed video, then its companions and sidecar.
func (d *Downloader) processVideo(ctx context.Context, cancelRun context.CancelFunc, job store.DownloadJob) store.DownloadResult {
	destPath, err := config.SafeJoin(d.opts.PoolDir, job.PoolRel)
	if err != nil {
		d.failed.Add(1)
		return store.DownloadResult{
			RemoteID: job.RemoteID, VideoTouched: true, Status: store.StatusFailed,
			ErrMsg: fmt.Sprintf("unsafe pool_rel %q: %v", job.PoolRel, err), IncAttempt: true,
		}
	}
	if ctx.Err() != nil {
		return restoreJobResult(job)
	}

	var res store.DownloadResult
	if ok, out := d.existingVideo(ctx, job, destPath); ok {
		res = out
	} else {
		if err := d.checkDisk(job, destPath); err != nil {
			d.setFatal(err)
			cancelRun()
			return restoreJobResult(job)
		}
		res = d.downloadVideoWithRetry(ctx, job, destPath)
		if res.RestoreStatus {
			return res
		}
	}

	if res.Status != store.StatusCompleted {
		return res
	}
	job.FileSize, job.SHA256, job.MD5 = res.FileSize, res.SHA256, res.MD5
	if res.MimeType != "" {
		job.MimeType = res.MimeType
	}
	if res.ETag != "" {
		job.ETag = res.ETag
	}
	res.Companions = d.processCompanions(ctx, job, true)
	return res
}

// processCompanionsOnly handles a completed video whose companions need work.
func (d *Downloader) processCompanionsOnly(ctx context.Context, job store.DownloadJob) store.DownloadResult {
	return store.DownloadResult{RemoteID: job.RemoteID, Companions: d.processCompanions(ctx, job, false)}
}

// existingVideo implements the skip-existing fast path: a non-empty final file
// already on disk (and not --force) is hashed and recorded as completed, unless
// its SHA-256 contradicts a hash already recorded in videos.db.
func (d *Downloader) existingVideo(ctx context.Context, job store.DownloadJob, destPath string) (bool, store.DownloadResult) {
	if d.opts.Force {
		return false, store.DownloadResult{}
	}
	info, err := os.Stat(destPath)
	if err != nil || info.IsDir() || info.Size() == 0 {
		return false, store.DownloadResult{}
	}
	size, sha, md, err := hashFile(ctx, destPath)
	if err != nil {
		return false, store.DownloadResult{}
	}
	if job.SHA256 != "" && job.SHA256 != sha {
		return false, store.DownloadResult{}
	}
	d.existing.Add(1)
	d.completed.Add(1)
	mime := job.MimeType
	if mime == "" {
		mime = sniffVideoMime(destPath)
	}
	return true, store.DownloadResult{
		RemoteID: job.RemoteID, VideoTouched: true, Status: store.StatusCompleted,
		FileSize: size, SHA256: sha, MD5: md, MimeType: mime,
	}
}

func (d *Downloader) checkDisk(job store.DownloadJob, destPath string) error {
	if d.opts.MinFreeBytes == 0 {
		return nil
	}
	free, ok := d.diskFree(d.opts.PoolDir)
	if !ok {
		return nil
	}
	need := d.opts.MinFreeBytes
	if job.DeclaredSize > 0 {
		remaining := job.DeclaredSize
		part := partPath(destPath)
		if job.IsHLS() {
			part = tsPartPath(destPath)
			// The lossless remux briefly needs a second copy next to the .ts.part.
			need += uint64(job.DeclaredSize)
		}
		if info, err := os.Stat(part); err == nil {
			remaining -= info.Size()
		}
		if remaining > 0 {
			need += uint64(remaining)
		}
	}
	if free < need {
		return fmt.Errorf("%w: %.2f GB free on %s, need %.2f GB (--min-free-gb headroom + next video); free space or lower --min-free-gb (0 disables)",
			ErrInsufficientDisk, float64(free)/1e9, d.opts.PoolDir, float64(need)/1e9)
	}
	return nil
}

// downloadVideoWithRetry fetches a video (progressive MP4, or HLS segments +
// ffmpeg remux), retrying inline on 429/503 after the shared Retry-After backoff
// (up to MaxAttempts tries) without consuming attempts. HLS retries resume from
// the last checkpointed segment.
func (d *Downloader) downloadVideoWithRetry(ctx context.Context, job store.DownloadJob, destPath string) store.DownloadResult {
	for try := 0; ; try++ {
		if err := d.backoff.wait(ctx); err != nil {
			return restoreJobResult(job)
		}
		if d.rpsLimiter != nil {
			if err := d.rpsLimiter.Wait(ctx); err != nil {
				return restoreJobResult(job)
			}
		}
		var out fetchOutcome
		if job.IsHLS() {
			out = d.fetchHLS(ctx, job, destPath)
		} else {
			out = d.fetchVideo(ctx, job, destPath)
		}
		if out.err != nil && (errors.Is(out.err, context.Canceled) || ctx.Err() != nil) {
			return restoreJobResult(job)
		}
		if out.rateLimited {
			d.rateLimited.Add(1)
			if try+1 < d.opts.MaxAttempts {
				continue
			}
		}
		if out.err != nil {
			d.failed.Add(1)
			if out.permanent {
				d.permanentFailed.Add(1)
			}
			return store.DownloadResult{
				RemoteID: job.RemoteID, VideoTouched: true, Status: store.StatusFailed,
				Permanent: out.permanent, HTTPStatus: out.status, ErrMsg: out.err.Error(),
				// CDN throttling is not an asset failure: never consume attempts on 429/503.
				IncAttempt: !out.rateLimited,
			}
		}
		d.completed.Add(1)
		if out.resumed {
			d.resumed.Add(1)
		}
		return store.DownloadResult{
			RemoteID: job.RemoteID, VideoTouched: true, Status: store.StatusCompleted,
			HTTPStatus: out.status, FileSize: out.size, MimeType: out.mime, ETag: out.etag, ClearETag: out.hls,
			SHA256: out.sha256, MD5: out.md5, IncAttempt: true,
		}
	}
}
