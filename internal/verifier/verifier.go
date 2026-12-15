// Package verifier checks archived pool files against videos.db with three
// depths (stat, hash, container) using only pure Go (no ffmpeg/ffprobe).
package verifier

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"  // register GIF decoder
	_ "image/jpeg" // register JPEG decoder
	_ "image/png"  // register PNG decoder
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "golang.org/x/image/webp" // register WebP decoder

	"github.com/jdeepd/arcxp-video/internal/config"
	"github.com/jdeepd/arcxp-video/internal/lockfile"
	"github.com/jdeepd/arcxp-video/internal/store"
)

// Mode controls how deeply each archived file is verified.
type Mode string

const (
	// ModeStat verifies existence and exact byte size against videos.db.
	ModeStat Mode = "stat"
	// ModeHash adds streaming SHA-256 (vs videos.db) and MD5 (vs single-part S3/CloudFront ETag).
	ModeHash Mode = "hash"
	// ModeContainer adds a pure-Go MP4 box walk for videos, image decode for
	// thumbnails, and JSON validation for metadata sidecars.
	ModeContainer Mode = "container"
)

// ParseMode validates and normalizes a verification mode string.
func ParseMode(raw string) (Mode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(ModeHash):
		return ModeHash, nil
	case string(ModeStat):
		return ModeStat, nil
	case string(ModeContainer):
		return ModeContainer, nil
	default:
		return "", fmt.Errorf("invalid --mode %q (expected stat, hash, or container)", raw)
	}
}

// Failure reason codes recorded in reports and requeue errors.
const (
	ReasonUnsafePath      = "unsafe_path"
	ReasonMissing         = "missing"
	ReasonNotFile         = "not_a_file"
	ReasonEmptyFile       = "empty_file"
	ReasonSizeMismatch    = "size_mismatch"
	ReasonReadError       = "read_error"
	ReasonSHA256Mismatch  = "sha256_mismatch"
	ReasonMD5Mismatch     = "md5_mismatch"
	ReasonContainerFailed = "container_failed"
	ReasonDecodeFailed    = "decode_failed"
	ReasonInvalidMetadata = "invalid_metadata"
)

// DefaultMaxRequeue is the --requeue safety circuit breaker.
const DefaultMaxRequeue = 1000

// Options configures a verification run.
type Options struct {
	PoolDir           string
	Filter            store.Filter
	Mode              Mode
	Sample            int   // 0 = full scan; >0 = random sample of N completed videos
	Limit             int   // full-scan cap (mutually exclusive with Sample)
	Seed              int64 // RNG seed for reproducible samples
	Concurrency       int
	IncludeCompanions bool
	Requeue           bool
	MaxRequeue        int // 0 = unlimited
	ReportPath        string
	BatchSize         int
	ProgressInterval  time.Duration
	ProgressFn        func(Stats)
	IssueFn           func(Issue)
}

// Issue describes one file that failed verification.
type Issue struct {
	Kind        string `json:"kind"`
	RemoteID    string `json:"remote_id"`
	CompanionID int64  `json:"companion_id,omitempty"`
	PoolRel     string `json:"pool_rel"`
	Reason      string `json:"reason"`
	Detail      string `json:"detail"`
	DBSize      int64  `json:"db_size"`
	DiskSize    int64  `json:"disk_size"`
	ETag        string `json:"etag,omitempty"`
	DiskSHA256  string `json:"disk_sha256,omitempty"`
	DiskMD5     string `json:"disk_md5,omitempty"`
	Requeued    bool   `json:"requeued"`

	destPath string
}

// Stats summarizes a verification run.
type Stats struct {
	Mode              Mode          `json:"mode"`
	Sample            int           `json:"sample,omitempty"`
	Limit             int           `json:"limit,omitempty"`
	StartedAt         time.Time     `json:"started_at"`
	Elapsed           time.Duration `json:"elapsed_ns"`
	ElapsedHuman      string        `json:"elapsed"`
	Checked           int64         `json:"checked"`
	VideosChecked     int64         `json:"videos_checked"`
	CompanionsChecked int64         `json:"companions_checked"`
	OK                int64         `json:"ok"`
	OKUnverified      int64         `json:"ok_unverified"`
	BytesRead         int64         `json:"bytes_read"`
	SHA256Matched     int64         `json:"sha256_matched"`
	SHA256Mismatch    int64         `json:"sha256_mismatch"`
	SHA256Missing     int64         `json:"sha256_missing"`
	MD5Matched        int64         `json:"md5_matched"`
	MD5Mismatch       int64         `json:"md5_mismatch"`
	MultipartETag     int64         `json:"multipart_etag"`
	WeakETag          int64         `json:"weak_etag"`
	MissingETag       int64         `json:"missing_etag"`
	ContainerOK       int64         `json:"container_ok"`
	ContainerFailed   int64         `json:"container_failed"`
	DecodeOK          int64         `json:"decode_ok"`
	DecodeFailed      int64         `json:"decode_failed"`
	DecodeUnsupported int64         `json:"decode_unsupported"`
	InvalidMetadata   int64         `json:"invalid_metadata"`
	Missing           int64         `json:"missing"`
	EmptyFile         int64         `json:"empty_file"`
	SizeMismatch      int64         `json:"size_mismatch"`
	NotFile           int64         `json:"not_a_file"`
	UnsafePath        int64         `json:"unsafe_path"`
	ReadError         int64         `json:"read_error"`
	Requeued          int64         `json:"requeued"`
	RequeueSkipped    int64         `json:"requeue_skipped"`
	RequeueErrors     int64         `json:"requeue_errors"`
	Interrupted       bool          `json:"interrupted,omitempty"`
}

// TransferCorruptionCount counts storage/transfer failures (requeueable or path/IO problems).
func (s Stats) TransferCorruptionCount() int64 {
	return s.Missing + s.EmptyFile + s.SizeMismatch + s.SHA256Mismatch + s.MD5Mismatch +
		s.NotFile + s.UnsafePath + s.ReadError
}

// TotalIssues counts every detected problem, including container/decode/metadata failures.
func (s Stats) TotalIssues() int64 {
	return s.TransferCorruptionCount() + s.ContainerFailed + s.DecodeFailed + s.InvalidMetadata
}

// counters mirrors Stats with atomics.
type counters struct {
	checked, videos, companions, ok, okUnverified, bytesRead                             atomic.Int64
	shaMatched, shaMismatch, shaMissing, md5Matched, md5Mismatch                         atomic.Int64
	multipart, weak, missingETag                                                         atomic.Int64
	containerOK, containerFailed, decodeOK, decodeFailed, decodeUnsupported, invalidMeta atomic.Int64
	missing, empty, sizeMismatch, notFile, unsafePath, readError                         atomic.Int64
	requeued, requeueSkipped, requeueErrors                                              atomic.Int64
}

// Verifier checks archived files against videos.db.
type Verifier struct {
	st   *store.Store
	opts Options
	c    counters
}

// New constructs a Verifier with sensible defaults.
func New(st *store.Store, opts Options) *Verifier {
	if opts.Mode == "" {
		opts.Mode = ModeHash
	}
	if opts.Concurrency <= 0 {
		c := runtime.NumCPU()
		if c < 2 {
			c = 2
		}
		if c > 8 {
			c = 8
		}
		opts.Concurrency = c
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = 1000
	}
	if opts.ProgressInterval <= 0 {
		opts.ProgressInterval = 10 * time.Second
	}
	return &Verifier{st: st, opts: opts}
}

type workResult struct {
	canceled bool
	issue    *Issue
}

// Run executes the verification pass and returns final statistics.
func (v *Verifier) Run(ctx context.Context) (Stats, error) {
	started := time.Now()
	if _, err := ParseMode(string(v.opts.Mode)); err != nil {
		return Stats{}, err
	}
	switch {
	case v.opts.Sample < 0:
		return Stats{}, fmt.Errorf("--sample must be >= 0 (got %d)", v.opts.Sample)
	case v.opts.Limit < 0:
		return Stats{}, fmt.Errorf("--limit must be >= 0 (got %d)", v.opts.Limit)
	case v.opts.Sample > 0 && v.opts.Limit > 0:
		return Stats{}, fmt.Errorf("--sample and --limit are mutually exclusive")
	case v.opts.MaxRequeue < 0:
		return Stats{}, fmt.Errorf("--max-requeue must be >= 0 (got %d)", v.opts.MaxRequeue)
	}
	if err := validatePoolDir(v.opts.PoolDir, v.opts.Requeue); err != nil {
		return Stats{}, err
	}

	// Only lock when mutating disk/DB via --requeue so read-only verification runs freely.
	if v.opts.Requeue {
		lock, err := lockfile.AcquireForDB(v.st.Path(), "download")
		if err != nil {
			return Stats{}, err
		}
		defer lock.Release()
	}

	var reportFile *os.File
	var reportCSV *csv.Writer
	if strings.TrimSpace(v.opts.ReportPath) != "" {
		if dir := filepath.Dir(v.opts.ReportPath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return Stats{}, fmt.Errorf("create report dir %q: %w", dir, err)
			}
		}
		f, err := os.Create(v.opts.ReportPath)
		if err != nil {
			return Stats{}, fmt.Errorf("create report file %q: %w", v.opts.ReportPath, err)
		}
		reportFile = f
		reportCSV = csv.NewWriter(f)
		if err := reportCSV.Write([]string{
			"kind", "remote_id", "companion_id", "pool_rel", "reason", "detail",
			"db_size", "disk_size", "etag", "disk_sha256", "disk_md5", "requeued",
		}); err != nil {
			_ = f.Close()
			return Stats{}, fmt.Errorf("write report header: %w", err)
		}
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	jobsCh := make(chan store.VerifyItem, v.opts.Concurrency*4)
	resultsCh := make(chan workResult, v.opts.Concurrency*4)

	progDone := make(chan struct{})
	if v.opts.ProgressFn != nil {
		go func() {
			defer close(progDone)
			t := time.NewTicker(v.opts.ProgressInterval)
			defer t.Stop()
			for {
				select {
				case <-t.C:
					v.opts.ProgressFn(v.snapshot(started, false))
				case <-runCtx.Done():
					return
				}
			}
		}()
	} else {
		close(progDone)
	}

	var collectorErr error
	collectorDone := make(chan struct{})
	go func() {
		defer close(collectorDone)
		collectorErr = v.runCollector(resultsCh, reportCSV, cancelRun)
	}()

	var wg sync.WaitGroup
	for i := 0; i < v.opts.Concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, 256*1024)
			for it := range jobsCh {
				resultsCh <- v.verifyOne(runCtx, it, buf)
			}
		}()
	}

	producerErr := v.produce(runCtx, jobsCh)
	close(jobsCh)
	wg.Wait()
	close(resultsCh)
	<-collectorDone
	cancelRun()
	<-progDone

	var closeErr error
	if reportCSV != nil {
		reportCSV.Flush()
		if err := reportCSV.Error(); err != nil {
			closeErr = fmt.Errorf("flush report csv: %w", err)
		}
		if err := reportFile.Close(); err != nil && closeErr == nil {
			closeErr = fmt.Errorf("close report file: %w", err)
		}
	}

	interrupted := ctx.Err() != nil
	stats := v.snapshot(started, interrupted)
	if v.opts.ProgressFn != nil {
		v.opts.ProgressFn(stats)
	}
	switch {
	case collectorErr != nil:
		return stats, collectorErr
	case closeErr != nil:
		return stats, closeErr
	case producerErr != nil && !errors.Is(producerErr, context.Canceled):
		return stats, producerErr
	}
	return stats, ctx.Err()
}

func validatePoolDir(poolDir string, requeue bool) error {
	if strings.TrimSpace(poolDir) == "" {
		return fmt.Errorf("pool directory path is empty")
	}
	info, err := os.Stat(poolDir)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("pool directory %q does not exist (wrong working directory or unmounted volume?)", poolDir)
		}
		return fmt.Errorf("stat pool directory %q: %w", poolDir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("pool path %q is not a directory", poolDir)
	}
	if requeue {
		f, err := os.Open(poolDir)
		if err != nil {
			return fmt.Errorf("open pool directory %q: %w", poolDir, err)
		}
		entries, err := f.Readdirnames(1)
		_ = f.Close()
		if err != nil && !errors.Is(err, io.EOF) {
			return fmt.Errorf("read pool directory %q: %w", poolDir, err)
		}
		if len(entries) == 0 {
			return fmt.Errorf("refusing --requeue: pool directory %q is empty (wrong working directory or unmounted volume?)", poolDir)
		}
	}
	return nil
}

func (v *Verifier) dispatch(ctx context.Context, jobsCh chan<- store.VerifyItem, videos []store.VerifyItem) error {
	items := videos
	if v.opts.IncludeCompanions && len(videos) > 0 {
		ids := make([]string, len(videos))
		for i, it := range videos {
			ids[i] = it.RemoteID
		}
		comps, err := v.st.ListCompletedCompanions(ctx, ids)
		if err != nil {
			return err
		}
		items = append(append([]store.VerifyItem(nil), videos...), comps...)
	}
	for _, it := range items {
		select {
		case jobsCh <- it:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (v *Verifier) produce(ctx context.Context, jobsCh chan<- store.VerifyItem) error {
	if v.opts.Sample > 0 {
		items, err := v.st.SampleCompletedVideos(ctx, v.opts.Filter, v.opts.Sample, v.opts.Seed)
		if err != nil {
			return err
		}
		for start := 0; start < len(items); start += v.opts.BatchSize {
			end := min(start+v.opts.BatchSize, len(items))
			if err := v.dispatch(ctx, jobsCh, items[start:end]); err != nil {
				return err
			}
		}
		return nil
	}

	var cursor store.Cursor
	dispatched := 0
	for ctx.Err() == nil {
		fetch := v.opts.BatchSize
		if v.opts.Limit > 0 {
			rem := v.opts.Limit - dispatched
			if rem <= 0 {
				return nil
			}
			fetch = min(fetch, rem)
		}
		batch, err := v.st.ListCompletedVideosBatch(ctx, v.opts.Filter, cursor, fetch)
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		last := batch[len(batch)-1]
		cursor = store.Cursor{CreatedAt: last.CreatedAt, RemoteID: last.RemoteID}
		if err := v.dispatch(ctx, jobsCh, batch); err != nil {
			return err
		}
		dispatched += len(batch)
		if len(batch) < fetch {
			return nil
		}
	}
	return ctx.Err()
}

// isRequeueableReason: unambiguous storage/transfer corruption only. Container,
// decode, and metadata failures are NEVER blindly requeued (the origin may be corrupt).
func isRequeueableReason(reason string) bool {
	switch reason {
	case ReasonMissing, ReasonEmptyFile, ReasonSizeMismatch, ReasonSHA256Mismatch, ReasonMD5Mismatch:
		return true
	}
	return false
}

func (v *Verifier) runCollector(resultsCh <-chan workResult, reportCSV *csv.Writer, cancelRun context.CancelFunc) error {
	const requeueBatchSize = 100
	pending := make([]*Issue, 0, requeueBatchSize)
	var firstErr error
	var quarantineSeq int64
	pid := os.Getpid()

	emit := func(iss *Issue) error {
		if reportCSV != nil {
			if err := reportCSV.Write([]string{
				iss.Kind, iss.RemoteID, strconv.FormatInt(iss.CompanionID, 10), iss.PoolRel, iss.Reason, iss.Detail,
				strconv.FormatInt(iss.DBSize, 10), strconv.FormatInt(iss.DiskSize, 10),
				iss.ETag, iss.DiskSHA256, iss.DiskMD5, strconv.FormatBool(iss.Requeued),
			}); err != nil {
				return fmt.Errorf("write report row for %s: %w", iss.RemoteID, err)
			}
		}
		if v.opts.IssueFn != nil {
			v.opts.IssueFn(*iss)
		}
		return nil
	}

	type staged struct {
		issue    *Issue
		origPath string
		qPath    string
	}
	restore := func(items []staged) {
		for _, s := range items {
			if s.qPath == "" {
				continue
			}
			if err := os.Rename(s.qPath, s.origPath); err != nil && !os.IsNotExist(err) {
				v.c.requeueErrors.Add(1)
			}
		}
	}

	flush := func() error {
		if len(pending) == 0 {
			return nil
		}
		defer func() { pending = pending[:0] }()

		if v.opts.MaxRequeue > 0 && v.c.requeued.Load()+int64(len(pending)) > int64(v.opts.MaxRequeue) {
			for _, iss := range pending {
				iss.Detail = fmt.Sprintf("%s (requeue aborted: --max-requeue=%d limit reached)", iss.Detail, v.opts.MaxRequeue)
				_ = emit(iss)
			}
			return fmt.Errorf("requeue circuit breaker tripped: corrupt/missing count exceeds --max-requeue=%d (inspect issues before raising --max-requeue)", v.opts.MaxRequeue)
		}

		// Step 1: quarantine via same-directory atomic rename (never delete before the DB commit).
		items := make([]store.RequeueItem, 0, len(pending))
		stagedItems := make([]staged, 0, len(pending))
		for _, iss := range pending {
			var qPath string
			if iss.Reason != ReasonMissing && iss.destPath != "" {
				quarantineSeq++
				cand := fmt.Sprintf("%s.verify-quarantine.%d.%d", iss.destPath, pid, quarantineSeq)
				if err := os.Rename(iss.destPath, cand); err != nil {
					if !os.IsNotExist(err) {
						v.c.requeueErrors.Add(1)
						iss.Detail = fmt.Sprintf("%s (requeue skipped: quarantine rename failed: %v)", iss.Detail, err)
						continue
					}
				} else {
					qPath = cand
				}
			}
			items = append(items, store.RequeueItem{RemoteID: iss.RemoteID, CompanionID: iss.CompanionID,
				Reason: fmt.Sprintf("%s: %s", iss.Reason, iss.Detail)})
			stagedItems = append(stagedItems, staged{issue: iss, origPath: iss.destPath, qPath: qPath})
		}

		// Step 2: commit the DB transition.
		if len(items) > 0 {
			outcomes, err := v.st.RequeueCorrupt(items)
			if err != nil {
				restore(stagedItems)
				for _, iss := range pending {
					_ = emit(iss)
				}
				return err
			}
			// Step 3: unlink quarantined files for committed rows; restore skipped rows.
			for i, out := range outcomes {
				s := stagedItems[i]
				if out.Requeued {
					s.issue.Requeued = true
					v.c.requeued.Add(1)
					if s.qPath != "" {
						if err := os.Remove(s.qPath); err != nil && !os.IsNotExist(err) {
							v.c.requeueErrors.Add(1)
						}
					}
					continue
				}
				v.c.requeueSkipped.Add(1)
				restore([]staged{s})
				if out.SkipReason != "" {
					s.issue.Detail = fmt.Sprintf("%s (requeue skipped: %s)", s.issue.Detail, out.SkipReason)
				}
			}
		}
		for _, iss := range pending {
			if err := emit(iss); err != nil {
				return err
			}
		}
		return nil
	}

	drain := func() error {
		for range resultsCh {
		}
		return firstErr
	}

	for res := range resultsCh {
		if res.canceled || res.issue == nil {
			continue
		}
		iss := res.issue
		if v.opts.Requeue && isRequeueableReason(iss.Reason) {
			pending = append(pending, iss)
			if len(pending) >= requeueBatchSize || (v.opts.MaxRequeue > 0 && v.c.requeued.Load()+int64(len(pending)) > int64(v.opts.MaxRequeue)) {
				if err := flush(); err != nil {
					firstErr = err
					cancelRun()
					return drain()
				}
			}
			continue
		}
		if err := emit(iss); err != nil {
			firstErr = err
			cancelRun()
			return drain()
		}
	}
	if err := flush(); err != nil {
		firstErr = err
	}
	return firstErr
}

func (v *Verifier) issue(it store.VerifyItem, reason, detail string, diskSize int64) *Issue {
	return &Issue{
		Kind: it.Kind, RemoteID: it.RemoteID, CompanionID: it.CompanionID, PoolRel: it.PoolRel,
		Reason: reason, Detail: detail, DBSize: it.FileSize, DiskSize: diskSize, ETag: it.ETag,
	}
}

func (v *Verifier) done(it store.VerifyItem, verified bool) workResult {
	v.c.checked.Add(1)
	if it.Kind == store.KindVideo {
		v.c.videos.Add(1)
	} else {
		v.c.companions.Add(1)
	}
	v.c.ok.Add(1)
	if !verified {
		v.c.okUnverified.Add(1)
	}
	return workResult{}
}

func (v *Verifier) fail(it store.VerifyItem, counter *atomic.Int64, iss *Issue) workResult {
	v.c.checked.Add(1)
	if it.Kind == store.KindVideo {
		v.c.videos.Add(1)
	} else {
		v.c.companions.Add(1)
	}
	counter.Add(1)
	return workResult{issue: iss}
}

func (v *Verifier) verifyOne(ctx context.Context, it store.VerifyItem, buf []byte) workResult {
	if ctx.Err() != nil {
		return workResult{canceled: true}
	}
	destPath, err := config.SafeJoin(v.opts.PoolDir, it.PoolRel)
	if err != nil {
		return v.fail(it, &v.c.unsafePath, v.issue(it, ReasonUnsafePath, err.Error(), 0))
	}
	info, err := os.Stat(destPath)
	if err != nil {
		if os.IsNotExist(err) {
			iss := v.issue(it, ReasonMissing, "file not found in pool", 0)
			iss.destPath = destPath
			return v.fail(it, &v.c.missing, iss)
		}
		return v.fail(it, &v.c.readError, v.issue(it, ReasonReadError, fmt.Sprintf("stat failed: %v", err), 0))
	}
	if info.IsDir() {
		return v.fail(it, &v.c.notFile, v.issue(it, ReasonNotFile, "pool path is a directory, not a regular file", 0))
	}
	diskSize := info.Size()
	if diskSize == 0 {
		iss := v.issue(it, ReasonEmptyFile, "0-byte file on disk", 0)
		iss.destPath = destPath
		return v.fail(it, &v.c.empty, iss)
	}
	if it.FileSize > 0 && diskSize != it.FileSize {
		iss := v.issue(it, ReasonSizeMismatch, fmt.Sprintf("disk=%d bytes != db=%d bytes", diskSize, it.FileSize), diskSize)
		iss.destPath = destPath
		return v.fail(it, &v.c.sizeMismatch, iss)
	}
	if v.opts.Mode == ModeStat {
		return v.done(it, it.FileSize > 0)
	}

	f, err := os.Open(destPath)
	if err != nil {
		return v.fail(it, &v.c.readError, v.issue(it, ReasonReadError, fmt.Sprintf("open failed: %v", err), diskSize))
	}
	defer f.Close()

	shaH, md5H := sha256.New(), md5.New()
	nRead, header, err := hashWithContext(ctx, f, io.MultiWriter(shaH, md5H), buf)
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, context.Canceled) {
			return workResult{canceled: true}
		}
		return v.fail(it, &v.c.readError, v.issue(it, ReasonReadError, fmt.Sprintf("read failed: %v", err), diskSize))
	}
	v.c.bytesRead.Add(nRead)
	if it.FileSize > 0 && nRead != it.FileSize {
		iss := v.issue(it, ReasonSizeMismatch, fmt.Sprintf("read=%d bytes != db=%d bytes", nRead, it.FileSize), nRead)
		iss.destPath = destPath
		return v.fail(it, &v.c.sizeMismatch, iss)
	}
	diskSHA := hex.EncodeToString(shaH.Sum(nil))
	diskMD5 := hex.EncodeToString(md5H.Sum(nil))

	verified := false
	switch want := strings.ToLower(strings.TrimSpace(it.SHA256)); {
	case want == "":
		v.c.shaMissing.Add(1)
	case want != diskSHA:
		iss := v.issue(it, ReasonSHA256Mismatch, fmt.Sprintf("sha256=%s != db=%s", diskSHA, want), nRead)
		iss.DiskSHA256, iss.DiskMD5, iss.destPath = diskSHA, diskMD5, destPath
		return v.fail(it, &v.c.shaMismatch, iss)
	default:
		v.c.shaMatched.Add(1)
		verified = true
	}

	kind, etagSum := classifyETag(it.ETag)
	switch kind {
	case etagMissing:
		v.c.missingETag.Add(1)
	case etagWeak:
		v.c.weak.Add(1)
	case etagMultipart:
		v.c.multipart.Add(1)
	case etagMD5:
		if diskMD5 != etagSum {
			iss := v.issue(it, ReasonMD5Mismatch, fmt.Sprintf("md5=%s != etag=%s", diskMD5, etagSum), nRead)
			iss.DiskSHA256, iss.DiskMD5, iss.destPath = diskSHA, diskMD5, destPath
			return v.fail(it, &v.c.md5Mismatch, iss)
		}
		v.c.md5Matched.Add(1)
		verified = true
	}

	if v.opts.Mode == ModeHash {
		return v.done(it, verified)
	}
	return v.verifyContainer(it, f, nRead, header, diskSHA, diskMD5, verified)
}

// verifyContainer runs ModeContainer structural checks by file kind.
func (v *Verifier) verifyContainer(it store.VerifyItem, f *os.File, size int64, header []byte, diskSHA, diskMD5 string, verified bool) workResult {
	withHashes := func(iss *Issue) *Issue {
		iss.DiskSHA256, iss.DiskMD5 = diskSHA, diskMD5
		return iss
	}
	switch it.Kind {
	case store.KindVideo:
		if _, err := ValidateMP4(f, size); err != nil {
			return v.fail(it, &v.c.containerFailed, withHashes(v.issue(it, ReasonContainerFailed, err.Error(), size)))
		}
		v.c.containerOK.Add(1)
		return v.done(it, verified)

	case "thumbnail":
		if !isDecodableImage(header) {
			if isKnownUndecodableImage(header) {
				v.c.decodeUnsupported.Add(1)
				return v.done(it, verified)
			}
			return v.fail(it, &v.c.decodeFailed, withHashes(v.issue(it, ReasonDecodeFailed,
				"not a recognised image (HTML error page or corrupt download?)", size)))
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return v.fail(it, &v.c.readError, v.issue(it, ReasonReadError, fmt.Sprintf("seek failed: %v", err), size))
		}
		cfg, _, err := image.DecodeConfig(f)
		if err == nil && (cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > 100_000_000) {
			err = fmt.Errorf("implausible dimensions %dx%d", cfg.Width, cfg.Height)
		}
		if err == nil {
			if _, err = f.Seek(0, io.SeekStart); err == nil {
				_, _, err = image.Decode(f)
			}
		}
		if err != nil {
			return v.fail(it, &v.c.decodeFailed, withHashes(v.issue(it, ReasonDecodeFailed, fmt.Sprintf("image decode failed: %v", err), size)))
		}
		v.c.decodeOK.Add(1)
		return v.done(it, verified)

	case "metadata":
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return v.fail(it, &v.c.readError, v.issue(it, ReasonReadError, fmt.Sprintf("seek failed: %v", err), size))
		}
		raw, err := io.ReadAll(io.LimitReader(f, 64<<20))
		if err != nil || !json.Valid(raw) {
			return v.fail(it, &v.c.invalidMeta, withHashes(v.issue(it, ReasonInvalidMetadata, "sidecar is not valid JSON", size)))
		}
		return v.done(it, verified)
	}
	return v.done(it, verified)
}

func (v *Verifier) snapshot(started time.Time, interrupted bool) Stats {
	el := time.Since(started)
	c := &v.c
	return Stats{
		Mode: v.opts.Mode, Sample: v.opts.Sample, Limit: v.opts.Limit, StartedAt: started,
		Elapsed: el, ElapsedHuman: el.Round(time.Millisecond).String(),
		Checked: c.checked.Load(), VideosChecked: c.videos.Load(), CompanionsChecked: c.companions.Load(),
		OK: c.ok.Load(), OKUnverified: c.okUnverified.Load(), BytesRead: c.bytesRead.Load(),
		SHA256Matched: c.shaMatched.Load(), SHA256Mismatch: c.shaMismatch.Load(), SHA256Missing: c.shaMissing.Load(),
		MD5Matched: c.md5Matched.Load(), MD5Mismatch: c.md5Mismatch.Load(),
		MultipartETag: c.multipart.Load(), WeakETag: c.weak.Load(), MissingETag: c.missingETag.Load(),
		ContainerOK: c.containerOK.Load(), ContainerFailed: c.containerFailed.Load(),
		DecodeOK: c.decodeOK.Load(), DecodeFailed: c.decodeFailed.Load(), DecodeUnsupported: c.decodeUnsupported.Load(),
		InvalidMetadata: c.invalidMeta.Load(),
		Missing:         c.missing.Load(), EmptyFile: c.empty.Load(), SizeMismatch: c.sizeMismatch.Load(),
		NotFile: c.notFile.Load(), UnsafePath: c.unsafePath.Load(), ReadError: c.readError.Load(),
		Requeued: c.requeued.Load(), RequeueSkipped: c.requeueSkipped.Load(), RequeueErrors: c.requeueErrors.Load(),
		Interrupted: interrupted,
	}
}

func hashWithContext(ctx context.Context, r io.Reader, dst io.Writer, buf []byte) (int64, []byte, error) {
	var total int64
	header := make([]byte, 0, 32)
	for {
		if err := ctx.Err(); err != nil {
			return total, header, err
		}
		n, readErr := r.Read(buf)
		if n > 0 {
			if len(header) < 32 {
				header = append(header, buf[:min(n, 32-len(header))]...)
			}
			if _, err := dst.Write(buf[:n]); err != nil {
				return total, header, err
			}
			total += int64(n)
		}
		if readErr == io.EOF {
			return total, header, nil
		}
		if readErr != nil {
			return total, header, readErr
		}
	}
}

type etagClass int

const (
	etagMissing etagClass = iota
	etagMD5
	etagWeak
	etagMultipart
)

// classifyETag distinguishes single-part S3/CloudFront MD5 ETags from multipart
// ("<md5>-<parts>"), weak (W/"..."), and missing ETags.
func classifyETag(raw string) (etagClass, string) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return etagMissing, ""
	}
	if strings.HasPrefix(s, "W/") || strings.HasPrefix(s, "w/") {
		return etagWeak, s
	}
	trimmed := strings.Trim(s, `"`)
	if trimmed == "" {
		return etagMissing, ""
	}
	if isMD5Hex(trimmed) {
		return etagMD5, strings.ToLower(trimmed)
	}
	return etagMultipart, trimmed
}

func isMD5Hex(s string) bool {
	if len(s) != 32 {
		return false
	}
	for i := 0; i < 32; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

var pngSignature = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

// isKnownUndecodableImage recognises real image formats the pure-Go decoders do
// not support (AVIF/HEIC, SVG, BMP, TIFF, animated WebP); these are counted as
// unsupported rather than failed.
func isKnownUndecodableImage(header []byte) bool {
	h := bytes.TrimLeft(header, " \t\r\n\xef\xbb\xbf")
	switch {
	case len(header) >= 12 && bytes.Equal(header[4:8], []byte("ftyp")):
		brand := string(header[8:12])
		return brand == "avif" || brand == "avis" || brand == "heic" || brand == "heix" || brand == "mif1" || brand == "msf1"
	case bytes.HasPrefix(h, []byte("<svg")), bytes.HasPrefix(h, []byte("<?xml")):
		return bytes.Contains(header, []byte("<svg"))
	case len(header) >= 2 && header[0] == 'B' && header[1] == 'M':
		return true
	case len(header) >= 4 && (bytes.Equal(header[:4], []byte("II*\x00")) || bytes.Equal(header[:4], []byte("MM\x00*"))):
		return true
	case len(header) >= 12 && bytes.Equal(header[:4], []byte("RIFF")) && bytes.Equal(header[8:12], []byte("WEBP")):
		return true
	}
	return false
}

func isDecodableImage(header []byte) bool {
	switch {
	case len(header) >= 3 && header[0] == 0xff && header[1] == 0xd8 && header[2] == 0xff:
		return true
	case len(header) >= 8 && bytes.Equal(header[:8], pngSignature):
		return true
	case len(header) >= 6 && (bytes.Equal(header[:6], []byte("GIF87a")) || bytes.Equal(header[:6], []byte("GIF89a"))):
		return true
	case len(header) >= 12 && bytes.Equal(header[:4], []byte("RIFF")) && bytes.Equal(header[8:12], []byte("WEBP")):
		// golang.org/x/image/webp cannot decode animated WebP (VP8X animation bit).
		return !(len(header) >= 21 && bytes.Equal(header[12:16], []byte("VP8X")) && header[20]&0x02 != 0)
	}
	return false
}
