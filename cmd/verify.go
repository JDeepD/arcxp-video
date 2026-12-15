package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/spf13/cobra"

	"github.com/jdeepd/arcxp-video/internal/verifier"
)

func init() {
	var (
		siteArg           string
		batchArg          string
		modeStr           string
		sample            int
		limit             int
		seed              int64
		concurrency       int
		includeCompanions bool
		requeue           bool
		maxRequeue        int
		reportPath        string
		asJSON            bool
		failOnIssues      bool
	)

	cmd := &cobra.Command{
		Use:   "verify",
		Short: "Verify archived pool/ files: size, SHA-256, ETag MD5, and MP4 container structure",
		Long: `Verifies completed videos (and with --include-companions, thumbnails, subtitles,
and sidecars) in pool/ against videos.db with three depths — pure Go, no ffmpeg:
  - stat:      file exists and exact byte size matches videos.db
  - hash:      (default) stat + streaming SHA-256 vs videos.db + MD5 vs single-part
               S3/CloudFront ETag (multipart, weak, and missing ETags are reported)
  - container: hash + ISO BMFF/MP4 box walk (ftyp brand, moov with mvhd + trak,
               mdat, box sizes summing exactly to EOF), thumbnail image decode
               (JPEG/PNG/GIF/WebP), and sidecar JSON validation

With --requeue, unambiguous storage/transfer corruption (missing, empty, size,
SHA-256 or MD5 mismatch) is quarantined, reset to pending under the download lock,
then removed so the next 'arcxp-video download' re-fetches it. Safety guards:
  - Refuses an empty/missing pool directory; stops at --max-requeue (default 1000).
  - Never requeues container_failed/decode_failed files (the origin may be corrupt).`,
		RunE: func(cmd *cobra.Command, args []string) error {
			mode, err := verifier.ParseMode(modeStr)
			if err != nil {
				return err
			}
			switch {
			case sample < 0:
				return fmt.Errorf("--sample must be >= 0")
			case limit < 0:
				return fmt.Errorf("--limit must be >= 0")
			case sample > 0 && limit > 0:
				return fmt.Errorf("--sample and --limit are mutually exclusive")
			case cmd.Flags().Changed("seed") && sample == 0:
				return fmt.Errorf("--seed requires --sample > 0")
			case maxRequeue < 0:
				return fmt.Errorf("--max-requeue must be >= 0")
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

			const maxPrinted = 25
			var printed atomic.Int64
			v := verifier.New(st, verifier.Options{
				PoolDir: cfg.PoolDir, Filter: filter, Mode: mode, Sample: sample, Limit: limit, Seed: seed,
				Concurrency: concurrency, IncludeCompanions: includeCompanions, Requeue: requeue,
				MaxRequeue: maxRequeue, ReportPath: reportPath,
				ProgressFn: func(s verifier.Stats) {
					stderrf(cmd, "[verify:%s] checked=%d ok=%d issues=%d read=%s elapsed=%s\n",
						s.Mode, s.Checked, s.OK, s.TotalIssues(), formatBytes(s.BytesRead), s.Elapsed.Round(time.Second))
				},
				IssueFn: func(iss verifier.Issue) {
					if asJSON {
						return
					}
					n := printed.Add(1)
					if n <= maxPrinted {
						tag := ""
						if iss.Requeued {
							tag = " [requeued]"
						}
						stderrf(cmd, "[verify] ISSUE kind=%s reason=%s remote_id=%s pool_rel=%s detail=%q%s\n",
							iss.Kind, iss.Reason, iss.RemoteID, iss.PoolRel, iss.Detail, tag)
					} else if n == maxPrinted+1 {
						hint := "pass --report issues.csv to log all issues"
						if reportPath != "" {
							hint = "full list written to " + reportPath
						}
						stderrf(cmd, "[verify] ... suppressing further console issue lines (%s)\n", hint)
					}
				},
			})

			stats, runErr := v.Run(cmd.Context())
			if errors.Is(runErr, context.Canceled) {
				stderrf(cmd, "interrupted: partial verification results preserved cleanly\n")
			}
			if runErr == nil || stats.Checked > 0 || errors.Is(runErr, context.Canceled) {
				if asJSON {
					enc := json.NewEncoder(cmd.OutOrStdout())
					enc.SetIndent("", "  ")
					if err := enc.Encode(stats); err != nil {
						return err
					}
				} else {
					printVerifySummary(cmd, stats, describeVerifyScope(sample, limit, siteArg, batchArg, includeCompanions), reportPath)
				}
			}
			if errors.Is(runErr, context.Canceled) {
				return fmt.Errorf("verification interrupted after %d file(s)", stats.Checked)
			}
			if runErr != nil {
				return runErr
			}
			if failOnIssues && stats.TotalIssues() > 0 {
				return fmt.Errorf("verification found %d issue(s) (transfer/storage=%d, container=%d, decode=%d, metadata=%d)",
					stats.TotalIssues(), stats.TransferCorruptionCount(), stats.ContainerFailed, stats.DecodeFailed, stats.InvalidMetadata)
			}
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVar(&modeStr, "mode", string(verifier.ModeHash), "Verification mode: stat, hash, or container")
	f.IntVar(&sample, "sample", 0, "Verify N random completed videos instead of all (0 = all)")
	f.IntVar(&limit, "limit", 0, "Maximum videos to verify in a full scan (0 = unlimited; exclusive with --sample)")
	f.Int64Var(&seed, "seed", 0, "RNG seed for reproducible --sample runs (requires --sample > 0)")
	f.IntVar(&concurrency, "concurrency", 0, "Concurrent verification workers (0 = auto, up to 8)")
	f.BoolVar(&includeCompanions, "include-companions", false, "Also verify thumbnails, subtitles, and metadata sidecars")
	f.StringVar(&siteArg, "site", "", "Only videos referenced by these site slug(s) or blog ID(s), comma-separated")
	f.StringVar(&batchArg, "batch", "", "Only videos for a rollout batch from --sites-file, or all")
	f.BoolVar(&requeue, "requeue", false, "Quarantine & remove corrupt files (missing/empty/size/SHA-256/MD5) and reset them to pending")
	f.IntVar(&maxRequeue, "max-requeue", verifier.DefaultMaxRequeue, "Safety circuit breaker: max files --requeue may reset (0 = unlimited)")
	f.StringVar(&reportPath, "report", "", "Write CSV report of every issue to this path (overwrites)")
	f.BoolVar(&asJSON, "json", false, "Emit machine-readable JSON summary")
	f.BoolVar(&failOnIssues, "fail-on-issues", false, "Exit non-zero if any issue is found")

	rootCmd.AddCommand(cmd)
}

func describeVerifyScope(sample, limit int, siteArg, batchArg string, companions bool) string {
	var parts []string
	switch {
	case sample > 0:
		parts = append(parts, fmt.Sprintf("sample=%d", sample))
	case limit > 0:
		parts = append(parts, fmt.Sprintf("limit=%d", limit))
	}
	if siteArg != "" {
		parts = append(parts, "site="+siteArg)
	}
	if batchArg != "" {
		parts = append(parts, "batch="+batchArg)
	}
	if companions {
		parts = append(parts, "with companions")
	}
	if len(parts) == 0 {
		return "full pool"
	}
	return strings.Join(parts, ", ")
}

func printVerifySummary(cmd *cobra.Command, s verifier.Stats, scope, reportPath string) {
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "verify summary (mode=%s, %s, %s):\n", s.Mode, scope, s.Elapsed.Round(time.Millisecond))
	fmt.Fprintf(out, "  checked=%d (videos=%d companions=%d)  ok=%d (unverified=%d)  issues=%d  bytes_read=%s\n",
		s.Checked, s.VideosChecked, s.CompanionsChecked, s.OK, s.OKUnverified, s.TotalIssues(), formatBytes(s.BytesRead))
	if s.Mode != verifier.ModeStat {
		fmt.Fprintf(out, "  sha256: matched=%d  mismatch=%d  missing=%d\n", s.SHA256Matched, s.SHA256Mismatch, s.SHA256Missing)
		fmt.Fprintf(out, "  md5/etag: matched=%d  mismatch=%d  multipart_etag=%d  weak_etag=%d  missing_etag=%d\n",
			s.MD5Matched, s.MD5Mismatch, s.MultipartETag, s.WeakETag, s.MissingETag)
	}
	if s.Mode == verifier.ModeContainer {
		fmt.Fprintf(out, "  container: ok=%d  failed=%d  |  thumbnails: decode_ok=%d  decode_failed=%d  unsupported=%d  |  invalid_metadata=%d\n",
			s.ContainerOK, s.ContainerFailed, s.DecodeOK, s.DecodeFailed, s.DecodeUnsupported, s.InvalidMetadata)
	}
	if s.TransferCorruptionCount() > 0 || s.Requeued > 0 || s.RequeueSkipped > 0 || s.RequeueErrors > 0 {
		fmt.Fprintf(out, "  storage: missing=%d  empty=%d  size_mismatch=%d  not_a_file=%d  unsafe_path=%d  read_error=%d\n",
			s.Missing, s.EmptyFile, s.SizeMismatch, s.NotFile, s.UnsafePath, s.ReadError)
	}
	if s.Requeued > 0 || s.RequeueSkipped > 0 || s.RequeueErrors > 0 {
		fmt.Fprintf(out, "  requeued=%d  requeue_skipped=%d  requeue_errors=%d\n", s.Requeued, s.RequeueSkipped, s.RequeueErrors)
	}
	if reportPath != "" {
		fmt.Fprintf(out, "  report: %s\n", reportPath)
	}
}
