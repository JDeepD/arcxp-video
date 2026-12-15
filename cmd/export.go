package cmd

import (
	"encoding/json"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/jdeepd/arcxp-video/internal/exporter"
)

func init() {
	var (
		out         string
		format      string
		siteArg     string
		batchArg    string
		status      string
		since       string
		includeRefs bool
		absPaths    bool
		asJSON      bool
	)

	cmd := &cobra.Command{
		Use:   "export",
		Short: "Export a destination-agnostic manifest of archived videos for downstream uploaders",
		Long: `Writes one record per video with its local pool paths, SHA-256/MD5 hashes, selected
stream spec, thumbnail/subtitle/sidecar files, and referencing sites (plus every
site/story reference with --include-refs). Any uploader (YouTube, Cloudflare Stream,
JW Player, S3/R2, WordPress VIP, ...) can consume it without touching videos.db.

--out - writes to stdout; a .gz suffix gzips the output. File outputs are written to
a temp file and atomically renamed into place.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := exporter.ParseFormat(format); err != nil {
				return err
			}
			if _, err := exporter.StatusList(status); err != nil {
				return err
			}
			sinceNorm, err := exporter.NormalizeSince(since)
			if err != nil {
				return err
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

			stats, err := exporter.Export(cmd.Context(), st, exporter.Options{
				Out: out, Stdout: cmd.OutOrStdout(), Format: format, PoolDir: cfg.PoolDir, Filter: filter,
				Status: status, IncludeRefs: includeRefs, AbsPaths: absPaths,
			}, sinceNorm)
			if err != nil {
				return err
			}
			if out == "-" || out == "" {
				stderrf(cmd, "exported %d record(s) to stdout\n", stats.Records)
				return nil
			}
			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(stats)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "exported %d record(s) to %s (%s)\n", stats.Records, out, stats.Format)
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVar(&out, "out", "-", "Output path (.gz to gzip) or - for stdout")
	f.StringVar(&format, "format", exporter.FormatNDJSON, "Output format: ndjson, json, or csv")
	f.StringVar(&siteArg, "site", "", "Only videos referenced by these site slug(s) or blog ID(s), comma-separated")
	f.StringVar(&batchArg, "batch", "", "Only videos for a rollout batch from --sites-file, or all")
	f.StringVar(&status, "status", "completed", "Video status filter: completed, all, failed, or pending")
	f.StringVar(&since, "since", "", "Only videos downloaded/updated at or after this time (YYYY-MM-DD or RFC3339)")
	f.BoolVar(&includeRefs, "include-refs", false, "Include every site/story reference per video")
	f.BoolVar(&absPaths, "abs-paths", false, "Emit absolute file paths instead of paths relative to the working directory")
	f.BoolVar(&asJSON, "json", false, "Print the export summary as JSON (file outputs only)")

	rootCmd.AddCommand(cmd)
}
