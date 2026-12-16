package cmd

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/jdeepd/arcxp-video/internal/downloader"
)

func init() {
	var (
		siteArg        string
		batchArg       string
		concurrency    int
		rps            float64
		maxMbps        float64
		maxAttempts    int
		timeout        time.Duration
		retryFailed    bool
		retryPermanent bool
		force          bool
		limit          int
		minFreeGB      float64
		skipThumbs     bool
		skipSubs       bool
		skipMeta       bool
		companionsOnly bool
		ffmpegPath     string
	)

	cmd := &cobra.Command{
		Use:   "download",
		Short: "Download pending videos, thumbnails, subtitles, and sidecars into pool/",
		Long: `Downloads each pending canonical video once into pool/<prefix>/<uuid>/<uuid>.mp4
with an HTTP/2 worker pool, then its thumbnail, subtitles, and <uuid>.meta.json
sidecar. A second pass catches up companions of already-completed videos.

  - Resumable .part files (HTTP Range + If-Range) survive Ctrl-C and network drops.
  - Streaming SHA-256 + MD5; Content-Length/Content-Range verified before atomic rename.
  - 403/404/410 are permanent failures (never retried unless --retry-permanent).
  - 429/503 trigger a shared Retry-After backoff (no attempt consumed).
  - --min-free-gb stops the run before the pool filesystem fills up.

HLS (.m3u8) videos (seeded with --rendition best or hls) are fetched segment by
segment into ONE <uuid>.mp4.ts.part plus a tiny <uuid>.mp4.hls.json checkpoint
(resumable at the next segment), then remuxed losslessly with
"ffmpeg -c copy" (no re-encoding) into <uuid>.mp4. ffmpeg is required only when
HLS videos are queued: the run fails fast if --ffmpeg cannot be found.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if retryPermanent && !retryFailed && !force {
				return fmt.Errorf("--retry-permanent requires --retry-failed (or --force)")
			}
			if minFreeGB < 0 {
				return fmt.Errorf("--min-free-gb must be >= 0")
			}
			if companionsOnly && skipThumbs && skipSubs && skipMeta {
				return fmt.Errorf("--companions-only with every companion kind skipped has nothing to do")
			}
			reg, err := loadRegistry()
			if err != nil {
				return err
			}
			filter, _, err := resolveFilter(reg, siteArg, batchArg)
			if err != nil {
				return err
			}
			st, err := openStore()
			if err != nil {
				return err
			}
			defer st.Close()

			if force {
				stderrf(cmd, "WARNING: --force enabled — re-downloading already completed videos\n")
			}
			dl := downloader.New(st, downloader.Options{
				PoolDir: cfg.PoolDir, Filter: filter, Concurrency: concurrency, RPS: rps, MaxMbps: maxMbps,
				MaxAttempts: maxAttempts, Timeout: timeout, RetryFailed: retryFailed, RetryPermanent: retryPermanent,
				Force: force, Limit: limit, SkipThumbnails: skipThumbs, SkipSubtitles: skipSubs, SkipMetadata: skipMeta,
				CompanionsOnly: companionsOnly, MinFreeBytes: uint64(minFreeGB * 1e9), UserAgent: cfg.UserAgent,
				Version: Version, FFmpegPath: ffmpegPath,
				ProgressFn: func(s downloader.Stats) {
					secs := s.Elapsed.Seconds()
					if secs < 0.001 {
						secs = 0.001
					}
					stderrf(cmd, "[download] completed=%d (existing=%d resumed=%d) failed=%d (permanent=%d) 429/503=%d companions=%d/%d sidecars=%d downloaded=%s rate=%.2f MB/s elapsed=%s\n",
						s.Completed, s.Existing, s.Resumed, s.Failed, s.PermanentFailed, s.RateLimited,
						s.CompanionsCompleted, s.CompanionsFailed, s.SidecarsWritten, formatBytes(s.BytesWritten),
						float64(s.BytesWritten)/(1024*1024)/secs, s.Elapsed.Round(time.Second))
				},
			})
			stats, err := dl.Run(cmd.Context())
			if errors.Is(err, context.Canceled) {
				stderrf(cmd, "interrupted: in-flight results flushed, partial .part/.ts.part files kept for resume\n")
			}
			fmt.Fprintf(cmd.OutOrStdout(), "download summary: completed=%d existing=%d resumed=%d failed=%d permanent=%d companions_ok=%d companions_failed=%d sidecars=%d bytes=%s elapsed=%s\n",
				stats.Completed, stats.Existing, stats.Resumed, stats.Failed, stats.PermanentFailed,
				stats.CompanionsCompleted, stats.CompanionsFailed, stats.SidecarsWritten,
				formatBytes(stats.BytesWritten), stats.Elapsed.Round(time.Millisecond))
			if err != nil && !errors.Is(err, context.Canceled) {
				return err
			}
			if errors.Is(err, context.Canceled) {
				return fmt.Errorf("download interrupted")
			}
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVar(&siteArg, "site", "", "Only videos referenced by these site slug(s) or blog ID(s), comma-separated")
	f.StringVar(&batchArg, "batch", "", "Only videos for a rollout batch from --sites-file, or all")
	f.IntVar(&concurrency, "concurrency", cfg.Concurrency, "Concurrent HTTP/2 download workers (ARCXP_VIDEO_CONCURRENCY)")
	f.Float64Var(&rps, "rps", cfg.RPS, "Max HTTP requests per second, 0 = unlimited (ARCXP_VIDEO_RPS)")
	f.Float64Var(&maxMbps, "max-mbps", cfg.MaxMbps, "Max download bandwidth in Mbps, 0 = unlimited (ARCXP_VIDEO_MAX_MBPS)")
	f.IntVar(&maxAttempts, "max-attempts", cfg.MaxAttempts, "Max attempts for --retry-failed and inline 429/503 retries (ARCXP_VIDEO_MAX_ATTEMPTS)")
	f.DurationVar(&timeout, "timeout", time.Duration(cfg.TimeoutSec)*time.Second, "Response-header and per-read idle timeout (ARCXP_VIDEO_TIMEOUT_SEC)")
	f.BoolVar(&retryFailed, "retry-failed", false, "Also retry transient failures with attempts < --max-attempts")
	f.BoolVar(&retryPermanent, "retry-permanent", false, "With --retry-failed: also retry permanent 403/404/410 failures")
	f.BoolVar(&force, "force", false, "Re-download completed videos/companions (never use on routine deltas)")
	f.IntVar(&limit, "limit", 0, "Maximum videos per pass in this run (0 = unlimited)")
	f.Float64Var(&minFreeGB, "min-free-gb", cfg.MinFreeGB, "Stop when free space on the pool filesystem would drop below N GB (0 disables) (ARCXP_VIDEO_MIN_FREE_GB)")
	f.BoolVar(&skipThumbs, "skip-thumbnails", false, "Do not download thumbnails")
	f.BoolVar(&skipSubs, "skip-subtitles", false, "Do not download subtitles")
	f.BoolVar(&skipMeta, "skip-metadata", false, "Do not write <uuid>.meta.json sidecars")
	f.BoolVar(&companionsOnly, "companions-only", false, "Only fetch companions/sidecars for already-completed videos")
	f.StringVar(&ffmpegPath, "ffmpeg", cfg.FFmpegPath, "ffmpeg binary for lossless HLS -> MP4 remux (ARCXP_VIDEO_FFMPEG)")

	rootCmd.AddCommand(cmd)
}
