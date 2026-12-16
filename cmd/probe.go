package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/spf13/cobra"

	"github.com/jdeepd/arcxp-video/internal/downloader"
)

func init() {
	var (
		siteArg     string
		batchArg    string
		all         bool
		concurrency int
		rps         float64
		timeout     time.Duration
		limit       int
		markDead    bool
		reportPath  string
		asJSON      bool
	)

	cmd := &cobra.Command{
		Use:   "probe",
		Short: "Preflight HTTP HEAD sweep: live vs dead (403/404/410) videos and total bytes",
		Long: `Sends parallel HTTP HEAD requests (falling back to a 1-byte ranged GET when HEAD is
rejected) for pending and transiently failed videos (or --all) and reports how many
are live (2xx) with their total Content-Length, how many are dead (403/404/410), and
how many hit transient errors. HLS (.m3u8) videos are checked for liveness only: the
playlist's Content-Length is a few hundred bytes of text, so their live bytes come
from declared_size (streams[].filesize) and are reported separately as hls_live. --mark-dead records dead videos as permanent failures
so download never wastes requests on them.`,
		RunE: func(cmd *cobra.Command, args []string) error {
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

			stats, runErr := downloader.Probe(cmd.Context(), st, downloader.ProbeOptions{
				Filter: filter, All: all, Concurrency: concurrency, RPS: rps, Timeout: timeout, Limit: limit,
				MarkDead: markDead, ReportPath: reportPath, UserAgent: cfg.UserAgent,
				ProgressFn: func(s downloader.ProbeStats) {
					stderrf(cmd, "[probe] checked=%d live=%d (%s) dead=%d transient=%d elapsed=%s\n",
						s.Checked, s.Live, formatBytes(s.LiveBytes), s.Dead, s.Transient, s.Elapsed.Round(time.Second))
				},
			})
			if runErr != nil && !errors.Is(runErr, context.Canceled) {
				return runErr
			}
			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				if err := enc.Encode(stats); err != nil {
					return err
				}
			} else {
				out := cmd.OutOrStdout()
				fmt.Fprintf(out, "probe summary (%s):\n", stats.Elapsed.Round(time.Millisecond))
				fmt.Fprintf(out, "  checked=%d  live=%d  dead=%d  transient=%d\n", stats.Checked, stats.Live, stats.Dead, stats.Transient)
				fmt.Fprintf(out, "  live_bytes=%s (%d)  live_unknown_size=%d  declared_bytes=%s\n",
					formatBytes(stats.LiveBytes), stats.LiveBytes, stats.LiveUnknownSize, formatBytes(stats.DeclaredBytes))
				if stats.HLSLive > 0 {
					fmt.Fprintf(out, "  hls_live=%d  hls_live_bytes=%s (declared_size; included in live_bytes)  hls_live_unknown_size=%d\n",
						stats.HLSLive, formatBytes(stats.HLSLiveDeclaredBytes), stats.HLSLiveUnknownSize)
				}
				keys := make([]string, 0, len(stats.ByStatus))
				for k := range stats.ByStatus {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				for _, k := range keys {
					fmt.Fprintf(out, "  http_%s=%d\n", k, stats.ByStatus[k])
				}
				if markDead {
					fmt.Fprintf(out, "  marked_dead=%d\n", stats.MarkedDead)
				}
				if reportPath != "" {
					fmt.Fprintf(out, "  report: %s\n", reportPath)
				}
			}
			if errors.Is(runErr, context.Canceled) {
				return fmt.Errorf("probe interrupted after %d video(s)", stats.Checked)
			}
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVar(&siteArg, "site", "", "Only videos referenced by these site slug(s) or blog ID(s), comma-separated")
	f.StringVar(&batchArg, "batch", "", "Only videos for a rollout batch from --sites-file, or all")
	f.BoolVar(&all, "all", false, "Probe every video with a stream URL (default: pending + transient failures)")
	f.IntVar(&concurrency, "concurrency", 16, "Concurrent HEAD requests")
	f.Float64Var(&rps, "rps", cfg.RPS, "Max requests per second, 0 = unlimited (ARCXP_VIDEO_RPS)")
	f.DurationVar(&timeout, "timeout", 30*time.Second, "Per-request response-header timeout")
	f.IntVar(&limit, "limit", 0, "Maximum videos to probe (0 = unlimited)")
	f.BoolVar(&markDead, "mark-dead", false, "Record 403/404/410 videos as permanent failures in videos.db")
	f.StringVar(&reportPath, "report", "", "Write a CSV of every probed video to this path")
	f.BoolVar(&asJSON, "json", false, "Emit machine-readable JSON summary")

	rootCmd.AddCommand(cmd)
}
