package cmd

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/jdeepd/arcxp-video/internal/arcans"
	"github.com/jdeepd/arcxp-video/internal/config"
	"github.com/jdeepd/arcxp-video/internal/lockfile"
	"github.com/jdeepd/arcxp-video/internal/source"
	"github.com/jdeepd/arcxp-video/internal/store"
)

func init() {
	var (
		manifestPath    string
		fromMySQL       bool
		sourceMode      string
		mapTable        string
		postType        string
		storiesPostType string
		siteArg         string
		batchArg        string
		modFrom         string
		modTo           string
		limit           int
		batchSize       int
		rendition       string
		maxBitrate      int
		maxHeight       int
		noBackup        bool
		keepBackups     int
		ssh             sshFlags
	)

	cmd := &cobra.Command{
		Use:   "seed",
		Short: "Idempotently seed videos, companions, and site/story references into videos.db",
		Long: `Seed videos.db from an NDJSON manifest (--manifest <file.ndjson[.gz]|->) whose lines
are full Arc Video ANS documents, Arc story ANS documents, or simplified flat rows
(remote_id, stream_url, thumbnail_url, title, site_slug, blog_id, ...), or directly
from the Arc migration map table (--from-mysql [--tunnel]):

  --source-mode map      posttype=<--post-type> rows (canonical Arc Video Center docs)
  --source-mode stories  posttype=<--stories-post-type> rows scanned for inline videos
                         (content_elements, lead art, and video references)
  --source-mode all      map, then stories

--rendition chooses which streams[] entries qualify:

  best  highest bitrate, then resolution, across progressive MP4 and HLS (.m3u8);
        an exact quality tie prefers the progressive MP4 (default)
  mp4   progressive MP4 only (v0.1.0 behavior)
  hls   HLS only (downloaded segment by segment, remuxed losslessly with ffmpeg)

Selection can be capped with --max-bitrate/--max-height. Videos with no matching
rendition are recorded as permanent failures; re-seeding with another --rendition
requeues them. Completed download state is NEVER reset by re-seeding.
Unless --no-backup is passed, a VACUUM INTO snapshot is saved in backups/ first.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if manifestPath == "" && !fromMySQL {
				return fmt.Errorf("specify either --manifest <file.ndjson[.gz]|-> or --from-mysql")
			}
			if manifestPath != "" && fromMySQL {
				return fmt.Errorf("cannot specify both --manifest and --from-mysql")
			}
			srcMode := strings.ToLower(strings.TrimSpace(sourceMode))
			switch srcMode {
			case source.ModeMap, source.ModeStories, source.ModeAll:
			default:
				return fmt.Errorf("invalid --source-mode %q (valid: map, stories, all)", sourceMode)
			}
			if _, _, err := source.ParseDateBound(modFrom, false); err != nil {
				return fmt.Errorf("invalid --from: %w", err)
			}
			if _, _, err := source.ParseDateBound(modTo, true); err != nil {
				return fmt.Errorf("invalid --to: %w", err)
			}
			mode, err := arcans.ParseRendition(rendition)
			if err != nil {
				return fmt.Errorf("invalid --rendition: %w", err)
			}
			if prefix := strings.Trim(cfg.PoolPrefix, "/"); prefix != "" && config.SafeRelPath(prefix) == "" {
				return fmt.Errorf("invalid --pool-prefix %q", cfg.PoolPrefix)
			}

			reg, err := loadRegistry()
			if err != nil {
				return err
			}
			targets, err := reg.ResolveTargets(siteArg, batchArg)
			if err != nil {
				return err
			}

			st, err := openStore()
			if err != nil {
				return err
			}
			defer st.Close()

			lock, err := lockfile.AcquireForDB(st.Path(), "seed")
			if err != nil {
				return err
			}
			defer lock.Release()

			if !noBackup {
				if bk, err := st.Backup(cfg.BackupsDir, "pre-seed"); err != nil {
					return err
				} else if bk != "" {
					stderrf(cmd, "backup saved: %s\n", bk)
					if pruned, err := store.PruneBackups(cfg.BackupsDir, keepBackups); err != nil {
						stderrf(cmd, "warning: prune old backups: %v\n", err)
					} else if pruned > 0 {
						stderrf(cmd, "pruned %d old backup(s) (keeping latest %d)\n", pruned, keepBackups)
					}
				}
			}

			builder := source.Builder{
				PoolPrefix: strings.Trim(cfg.PoolPrefix, "/"),
				Registry:   reg,
				Select:     arcans.SelectOptions{Rendition: mode, MaxBitrate: maxBitrate, MaxHeight: maxHeight},
			}
			emit := func(items []store.SeedVideo) (store.SeedStats, error) { return st.UpsertSeedBatch(items) }
			started := time.Now()
			out := cmd.OutOrStdout()

			if manifestPath != "" {
				sum, err := source.StreamManifest(source.ManifestOptions{
					Path: manifestPath, Builder: builder, Sites: targets,
					ModFrom: modFrom, ModTo: modTo, Limit: limit, BatchSize: batchSize,
					Stdin: cmd.InOrStdin(),
				}, emit)
				if err != nil {
					return err
				}
				fmt.Fprintf(out, "seed (manifest, rendition=%s) done in %s: lines=%d videos=%d skipped=%d %s\n",
					mode, time.Since(started).Round(time.Millisecond), sum.LinesRead, sum.VideosMatched, sum.RowsSkipped, seedStatsLine(sum.Stats))
				return nil
			}

			// Only filter the map table by website on multisite registries: a single-site
			// registry maps every Arc website onto blog 1.
			var websites []string
			if reg.IsMultisite() {
				websites = config.Slugs(targets)
			}
			ms, err := ssh.open()
			if err != nil {
				return err
			}
			defer ms.Close()
			sum, err := ms.StreamVideos(cmd.Context(), source.MySQLOptions{
				Mode: srcMode, MapTable: mapTable, PostType: postType, StoriesPostType: storiesPostType,
				Websites: websites, Builder: builder, ModFrom: modFrom, ModTo: modTo,
				Limit: limit, BatchSize: batchSize,
			}, emit)
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "seed (mysql %s, rendition=%s) done in %s: rows=%d skipped=%d videos=%d %s\n",
				srcMode, mode, time.Since(started).Round(time.Millisecond), sum.RowsRead, sum.RowsSkipped, sum.VideosEmitted, seedStatsLine(sum.Stats))
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVar(&manifestPath, "manifest", "", "NDJSON manifest of Arc Video ANS, story ANS, or flat rows (.ndjson, .ndjson.gz, or - for stdin)")
	f.BoolVar(&fromMySQL, "from-mysql", false, "Seed from the Arc migration map table in MySQL/MariaDB")
	f.StringVar(&sourceMode, "source-mode", source.ModeMap, "MySQL seeding mode: map, stories, or all")
	f.StringVar(&mapTable, "map-table", cfg.MySQLMapTable, "Migration map table (ARCXP_VIDEO_MYSQL_MAP_TABLE)")
	f.StringVar(&postType, "post-type", cfg.MySQLPostType, "Map table posttype holding Arc video documents (ARCXP_VIDEO_MYSQL_POST_TYPE)")
	f.StringVar(&storiesPostType, "stories-post-type", cfg.MySQLStoriesPostType, "Map table posttype holding Arc stories (ARCXP_VIDEO_MYSQL_STORIES_POST_TYPE)")
	f.StringVar(&siteArg, "site", "", "Only seed videos referenced by these site slug(s) or blog ID(s), comma-separated")
	f.StringVar(&batchArg, "batch", "", "Only seed videos for a rollout batch from --sites-file, or all")
	f.StringVar(&modFrom, "from", "", "Filter modified timestamp >= value (YYYY-MM-DD or RFC3339)")
	f.StringVar(&modTo, "to", "", "Filter modified timestamp <= value (YYYY-MM-DD or RFC3339)")
	f.IntVar(&limit, "limit", 0, "Maximum videos (manifest) or map rows per mode (mysql) to seed (0 = unlimited)")
	f.IntVar(&batchSize, "batch-size", 500, "Rows per SQLite upsert transaction / MySQL page")
	f.StringVar(&rendition, "rendition", cfg.Rendition, "Rendition to archive: best (MP4 or HLS), mp4 (progressive only), or hls (ARCXP_VIDEO_RENDITION)")
	f.IntVar(&maxBitrate, "max-bitrate", cfg.MaxBitrate, "Prefer renditions at or below this bitrate in kbps (0 = highest) (ARCXP_VIDEO_MAX_BITRATE)")
	f.IntVar(&maxHeight, "max-height", cfg.MaxHeight, "Prefer renditions at or below this height in pixels (0 = highest) (ARCXP_VIDEO_MAX_HEIGHT)")
	f.BoolVar(&noBackup, "no-backup", false, "Skip automatic pre-seed SQLite snapshot")
	f.IntVar(&keepBackups, "keep-backups", cfg.KeepBackups, "Pre-seed snapshots to retain (0 = unlimited) (ARCXP_VIDEO_KEEP_BACKUPS)")
	ssh.register(cmd)

	rootCmd.AddCommand(cmd)
}

func seedStatsLine(s store.SeedStats) string {
	return fmt.Sprintf("videos_new=%d resolved=%d unresolved_new=%d no_stream=%d streams_mp4=%d streams_hls=%d companions_new=%d refs_new=%d",
		s.VideosNew, s.VideosResolved, s.VideosUnresolve, s.VideosNoStream, s.StreamsMP4, s.StreamsHLS, s.CompanionsNew, s.RefsNew)
}
