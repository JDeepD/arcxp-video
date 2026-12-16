package downloader

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"time"

	"github.com/jdeepd/arcxp-video/internal/arcans"
	"github.com/jdeepd/arcxp-video/internal/config"
	"github.com/jdeepd/arcxp-video/internal/store"
)

// maxCompanionBytes caps thumbnail/subtitle downloads (they are small files).
const maxCompanionBytes = 64 << 20

// processCompanions downloads claimable thumbnails/subtitles for a completed
// video and (re)writes its metadata sidecar. videoChanged forces the sidecar
// to be regenerated (the video itself was just archived in this run).
func (d *Downloader) processCompanions(ctx context.Context, job store.DownloadJob, videoChanged bool) []store.CompanionResult {
	opts := d.claimOptions(true)
	var results []store.CompanionResult
	final := make(map[int64]store.CompanionJob, len(job.Companions))
	var metaComp *store.CompanionJob
	changed := videoChanged

	for i := range job.Companions {
		c := job.Companions[i]
		final[c.ID] = c
		if c.Kind == arcans.KindMetadata {
			metaComp = &job.Companions[i]
			continue
		}
		if !c.Claimable(opts) || ctx.Err() != nil {
			continue
		}
		res := d.fetchCompanion(ctx, c)
		if res.Status == "" { // canceled
			continue
		}
		results = append(results, res)
		changed = true
		upd := c
		upd.Status = res.Status
		if res.Status == store.StatusCompleted {
			d.companionsCompleted.Add(1)
			upd.FileSize, upd.SHA256, upd.MD5, upd.MimeType = res.FileSize, res.SHA256, res.MD5, res.MimeType
		} else {
			d.companionsFailed.Add(1)
		}
		final[c.ID] = upd
	}

	if d.opts.SkipMetadata || metaComp == nil || ctx.Err() != nil {
		return results
	}
	if !changed && !metaComp.Claimable(opts) {
		return results
	}
	results = append(results, d.writeSidecar(job, *metaComp, final))
	return results
}

// fetchCompanion downloads one thumbnail/subtitle with the skip-existing fast path.
func (d *Downloader) fetchCompanion(ctx context.Context, c store.CompanionJob) store.CompanionResult {
	dest, err := config.SafeJoin(d.opts.PoolDir, c.PoolRel)
	if err != nil {
		return store.CompanionResult{ID: c.ID, Status: store.StatusFailed, Permanent: true, IncAttempt: true,
			ErrMsg: fmt.Sprintf("unsafe pool_rel %q: %v", c.PoolRel, err)}
	}
	if c.URL == "" {
		return store.CompanionResult{ID: c.ID, Status: store.StatusFailed, Permanent: true, IncAttempt: true, ErrMsg: "empty companion URL"}
	}
	if !d.opts.Force {
		if info, err := os.Stat(dest); err == nil && !info.IsDir() && info.Size() > 0 {
			if n, sha, md, err := hashFile(ctx, dest); err == nil && (c.SHA256 == "" || c.SHA256 == sha) {
				return store.CompanionResult{ID: c.ID, Status: store.StatusCompleted, FileSize: n, SHA256: sha, MD5: md, MimeType: c.MimeType}
			}
		}
	}
	if err := d.backoff.wait(ctx); err != nil {
		return store.CompanionResult{}
	}
	if d.rpsLimiter != nil {
		if err := d.rpsLimiter.Wait(ctx); err != nil {
			return store.CompanionResult{}
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.URL, nil)
	if err != nil {
		return store.CompanionResult{ID: c.ID, Status: store.StatusFailed, Permanent: true, IncAttempt: true, ErrMsg: fmt.Sprintf("build request: %v", err)}
	}
	req.Header.Set("User-Agent", d.opts.UserAgent)
	resp, cancel, err := doWithHeaderTimeout(ctx, d.client, req, d.opts.Timeout)
	defer cancel()
	if err != nil {
		if ctx.Err() != nil {
			return store.CompanionResult{}
		}
		return store.CompanionResult{ID: c.ID, Status: store.StatusFailed, IncAttempt: true, ErrMsg: fmt.Sprintf("http get: %v", err)}
	}
	defer resp.Body.Close()
	body := io.Reader(&idleTimeoutReader{parentCtx: ctx, r: resp.Body, timeout: d.opts.Timeout, cancel: cancel})

	fail := func(permanent, inc bool, msg string) store.CompanionResult {
		_, _ = io.Copy(io.Discard, io.LimitReader(body, 4096))
		return store.CompanionResult{ID: c.ID, Status: store.StatusFailed, Permanent: permanent, IncAttempt: inc,
			HTTPStatus: resp.StatusCode, ErrMsg: msg}
	}
	switch {
	case IsRateLimitStatus(resp.StatusCode):
		d.rateLimited.Add(1)
		d.backoff.extend(parseRetryAfter(resp.Header.Get("Retry-After"), c.Attempts))
		return fail(false, false, fmt.Sprintf("HTTP %d (rate limited)", resp.StatusCode))
	case IsPermanentStatus(resp.StatusCode):
		return fail(true, true, fmt.Sprintf("HTTP %d %s", resp.StatusCode, http.StatusText(resp.StatusCode)))
	case resp.StatusCode != http.StatusOK:
		return fail(false, true, fmt.Sprintf("HTTP %d %s", resp.StatusCode, http.StatusText(resp.StatusCode)))
	}

	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return fail(false, true, fmt.Sprintf("mkdir: %v", err))
	}
	f, err := os.CreateTemp(filepath.Dir(dest), filepath.Base(dest)+".*.tmp")
	if err != nil {
		return fail(false, true, fmt.Sprintf("create temp: %v", err))
	}
	tmp := f.Name()
	hs := newHashes()
	n, copyErr := io.Copy(io.MultiWriter(f, hs.writer()), io.LimitReader(d.wrapBody(ctx, body), maxCompanionBytes+1))
	if err := closeSynced(f, copyErr); err != nil {
		_ = os.Remove(tmp)
		if ctx.Err() != nil || errors.Is(err, context.Canceled) {
			return store.CompanionResult{}
		}
		return store.CompanionResult{ID: c.ID, Status: store.StatusFailed, IncAttempt: true, HTTPStatus: resp.StatusCode, ErrMsg: fmt.Sprintf("read body: %v", err)}
	}
	var sizeErr string
	switch {
	case n > maxCompanionBytes:
		sizeErr = fmt.Sprintf("companion exceeds %d bytes", maxCompanionBytes)
	case resp.ContentLength >= 0 && n != resp.ContentLength:
		sizeErr = fmt.Sprintf("truncated download: got %d bytes, expected %d", n, resp.ContentLength)
	case n == 0:
		sizeErr = "empty response body (0 bytes)"
	}
	if sizeErr != "" {
		_ = os.Remove(tmp)
		return store.CompanionResult{ID: c.ID, Status: store.StatusFailed, IncAttempt: true, HTTPStatus: resp.StatusCode, ErrMsg: sizeErr}
	}
	_ = os.Chmod(tmp, 0o644)
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		return store.CompanionResult{ID: c.ID, Status: store.StatusFailed, IncAttempt: true, HTTPStatus: resp.StatusCode, ErrMsg: fmt.Sprintf("rename: %v", err)}
	}
	d.bytesWritten.Add(n)
	sha, md := hs.sums()
	return store.CompanionResult{
		ID: c.ID, Status: store.StatusCompleted, HTTPStatus: resp.StatusCode, FileSize: n,
		MimeType: cleanMime(resp.Header.Get("Content-Type")), ETag: cleanETag(resp.Header.Get("ETag")),
		SHA256: sha, MD5: md, IncAttempt: true,
	}
}

// BuildSidecar assembles the <uuid>.meta.json document for a video.
func BuildSidecar(job store.DownloadJob, comps map[int64]store.CompanionJob, generator string) arcans.Sidecar {
	sc := arcans.Sidecar{
		Schema:           arcans.SidecarSchema,
		RemoteID:         job.RemoteID,
		VideoType:        job.Meta.VideoType,
		Title:            job.Meta.Title,
		Description:      job.Meta.Description,
		DurationMS:       job.Meta.DurationMS,
		CanonicalWebsite: job.Meta.CanonicalWebsite,
		CanonicalURL:     job.Meta.CanonicalURL,
		Created:          job.Meta.RmtCreated,
		Published:        job.Meta.RmtPublished,
		Modified:         job.Meta.RmtModified,
		Video: arcans.SidecarFile{
			File: path.Base(job.PoolRel), URL: job.StreamURL, Status: store.StatusCompleted,
			Size: job.FileSize, SHA256: job.SHA256, MD5: job.MD5, MimeType: job.MimeType,
		},
		Stream: arcans.SidecarStream{
			URL: job.StreamURL, Type: sidecarStreamType(job), Width: job.Meta.StreamWidth, Height: job.Meta.StreamHeight,
			Bitrate: job.Meta.StreamBitrate, DeclaredSize: job.DeclaredSize,
		},
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		Generator:   generator,
	}
	if job.Meta.RawMetadata != "" {
		sc.ArcANS = []byte(job.Meta.RawMetadata)
	}
	for _, orig := range job.Companions {
		c := comps[orig.ID]
		if c.ID == 0 {
			c = orig
		}
		f := arcans.SidecarFile{File: path.Base(c.PoolRel), URL: c.URL, Lang: c.Lang, Status: c.Status}
		if c.Status == store.StatusCompleted {
			f.Size, f.SHA256, f.MD5, f.MimeType = c.FileSize, c.SHA256, c.MD5, c.MimeType
		}
		switch c.Kind {
		case arcans.KindThumbnail:
			ff := f
			sc.Thumbnail = &ff
		case arcans.KindSubtitle:
			sc.Subtitles = append(sc.Subtitles, f)
		}
	}
	for _, r := range job.Refs {
		sc.Refs = append(sc.Refs, arcans.SidecarRef{
			BlogID: r.BlogID, SiteSlug: r.SiteSlug, RefType: r.RefType, SourcePostID: r.SourcePostID,
			SourceRemoteID: r.SourceRemoteID, WebsiteURL: r.WebsiteURL,
		})
	}
	return sc
}

// writeSidecar atomically writes <uuid>.meta.json (temp file + rename).
func (d *Downloader) writeSidecar(job store.DownloadJob, meta store.CompanionJob, comps map[int64]store.CompanionJob) store.CompanionResult {
	fail := func(msg string) store.CompanionResult {
		d.companionsFailed.Add(1)
		return store.CompanionResult{ID: meta.ID, Status: store.StatusFailed, IncAttempt: true, ErrMsg: msg}
	}
	dest, err := config.SafeJoin(d.opts.PoolDir, meta.PoolRel)
	if err != nil {
		return fail(fmt.Sprintf("unsafe pool_rel %q: %v", meta.PoolRel, err))
	}
	gen := "arcxp-video"
	if d.opts.Version != "" {
		gen += "/" + d.opts.Version
	}
	raw, err := BuildSidecar(job, comps, gen).Marshal()
	if err != nil {
		return fail(fmt.Sprintf("marshal sidecar: %v", err))
	}
	if err := writeFileAtomic(dest, raw); err != nil {
		return fail(err.Error())
	}
	d.sidecarsWritten.Add(1)
	hs := newHashes()
	_, _ = hs.writer().Write(raw)
	sha, md := hs.sums()
	return store.CompanionResult{ID: meta.ID, Status: store.StatusCompleted, FileSize: int64(len(raw)),
		MimeType: "application/json", SHA256: sha, MD5: md}
}

func writeFileAtomic(dest string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return fmt.Errorf("mkdir: %w", err)
	}
	f, err := os.CreateTemp(filepath.Dir(dest), filepath.Base(dest)+".*.tmp")
	if err != nil {
		return fmt.Errorf("create temp: %w", err)
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	if err := closeSynced(f, werr); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("write sidecar: %w", err)
	}
	_ = os.Chmod(tmp, 0o644)
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename sidecar: %w", err)
	}
	return nil
}

func sidecarStreamType(job store.DownloadJob) string {
	if job.IsHLS() {
		return store.StreamTypeHLS
	}
	return store.StreamTypeMP4
}
