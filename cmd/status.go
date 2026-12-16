package cmd

import (
	"encoding/json"
	"fmt"
	"text/tabwriter"

	"github.com/spf13/cobra"
)

func init() {
	var (
		siteArg  string
		batchArg string
		asJSON   bool
	)

	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show archival progress: videos by status, bytes, companions, references, and sites",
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

			sum, err := st.GetStatus(filter)
			if err != nil {
				return err
			}
			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(sum)
			}

			out := cmd.OutOrStdout()
			v := sum.Videos
			fmt.Fprintf(out, "Videos (unique):\n")
			fmt.Fprintf(out, "  total=%d  pending=%d  in_progress=%d  completed=%d  failed=%d (permanent=%d transient=%d)  unresolved=%d\n",
				v.Total, v.Pending, v.InProgress, v.Completed, v.Failed, v.FailedPermanent, v.FailedTransient, v.Unresolved)
			fmt.Fprintf(out, "  downloaded=%s  declared=%s  declared_remaining=%s\n\n",
				formatBytes(v.DownloadedBytes), formatBytes(v.DeclaredBytes), formatBytes(v.DeclaredRemainingBytes))

			if len(sum.StreamTypes) > 0 {
				fmt.Fprintln(out, "Stream types (videos with a stream URL):")
				tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
				fmt.Fprintln(tw, "TYPE\tTOTAL\tPENDING\tIN_PROGRESS\tCOMPLETED\tFAIL_PERM\tFAIL_TRANS\tDOWNLOADED\tDECLARED")
				for _, t := range sum.StreamTypes {
					fmt.Fprintf(tw, "%s\t%d\t%d\t%d\t%d\t%d\t%d\t%s\t%s\n", t.StreamType, t.Total, t.Pending, t.InProgress,
						t.Completed, t.FailedPermanent, t.FailedTransient, formatBytes(t.DownloadedBytes), formatBytes(t.DeclaredBytes))
				}
				_ = tw.Flush()
				fmt.Fprintln(out)
			}

			if len(sum.Companions) > 0 {
				fmt.Fprintln(out, "Companions:")
				tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
				fmt.Fprintln(tw, "KIND\tSTATUS\tPERMANENT\tCOUNT\tBYTES")
				for _, c := range sum.Companions {
					fmt.Fprintf(tw, "%s\t%s\t%v\t%d\t%s\n", c.Kind, c.Status, c.Permanent, c.Count, formatBytes(c.Bytes))
				}
				_ = tw.Flush()
				fmt.Fprintln(out)
			}
			if len(sum.Refs) > 0 {
				fmt.Fprintln(out, "References:")
				tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
				fmt.Fprintln(tw, "REF_TYPE\tREFS\tVIDEOS")
				for _, r := range sum.Refs {
					fmt.Fprintf(tw, "%s\t%d\t%d\n", r.RefType, r.Refs, r.Videos)
				}
				_ = tw.Flush()
				fmt.Fprintln(out)
			}
			if len(sum.Sites) == 0 {
				fmt.Fprintln(out, "No site references seeded yet.")
				return nil
			}
			fmt.Fprintln(out, "Per-Site:")
			tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
			fmt.Fprintln(tw, "BLOG\tSITE\tSLUG\tVIDEOS\tPENDING\tCOMPLETED\tFAIL_PERM\tFAIL_TRANS\tUNRESOLVED\tBYTES")
			for _, s := range sum.Sites {
				name := s.SiteSlug
				if info, ok := reg.BySlug(s.SiteSlug); ok && reg.IsMultisite() {
					name = info.Name
				}
				fmt.Fprintf(tw, "%d\t%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%s\n",
					s.BlogID, name, s.SiteSlug, s.Videos, s.Pending, s.Completed, s.FailedPermanent,
					s.FailedTransient, s.Unresolved, formatBytes(s.DownloadedBytes))
			}
			return tw.Flush()
		},
	}

	f := cmd.Flags()
	f.StringVar(&siteArg, "site", "", "Filter by site slug(s) or blog ID(s), comma-separated")
	f.StringVar(&batchArg, "batch", "", "Filter by rollout batch from --sites-file, or all")
	f.BoolVar(&asJSON, "json", false, "Emit machine-readable JSON output")

	rootCmd.AddCommand(cmd)
}
