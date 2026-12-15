// Package cmd implements the arcxp-video CLI.
package cmd

import (
	"context"
	"fmt"
	"os/signal"
	"syscall"

	"github.com/joho/godotenv"
	"github.com/spf13/cobra"

	"github.com/jdeepd/arcxp-video/internal/config"
	"github.com/jdeepd/arcxp-video/internal/source"
	"github.com/jdeepd/arcxp-video/internal/store"
)

// Version is set at build time via -ldflags.
var Version = "dev"

var cfg config.Config

var rootCmd = &cobra.Command{
	Use:   "arcxp-video",
	Short: "Destination-agnostic Arc XP Video Center archival CLI",
	Long: `arcxp-video archives Arc XP Video Center videos (progressive MP4), thumbnails,
subtitles, and metadata sidecars into a local pool/ tracked by a single SQLite
source of truth (videos.db), ready for any downstream uploader.

Pipeline:
  seed  ->  [probe]  ->  download  ->  verify  ->  export`,
	SilenceUsage: true,
	Version:      Version,
}

func init() {
	// Load .env if present in cwd (ignore missing file).
	_ = godotenv.Load()
	cfg = config.FromEnv()

	pf := rootCmd.PersistentFlags()
	pf.StringVar(&cfg.DBPath, "db", cfg.DBPath, "Path to SQLite tracking database (ARCXP_VIDEO_DB)")
	pf.StringVar(&cfg.PoolDir, "pool", cfg.PoolDir, "Directory for archived videos and companions (ARCXP_VIDEO_POOL_DIR)")
	pf.StringVar(&cfg.PoolPrefix, "pool-prefix", cfg.PoolPrefix, "Optional sub-directory inside pool/ for new seeds, e.g. metroworldnews (ARCXP_VIDEO_POOL_PREFIX)")
	pf.StringVar(&cfg.LogsDir, "logs", cfg.LogsDir, "Directory for run logs (ARCXP_VIDEO_LOGS_DIR)")
	pf.StringVar(&cfg.BackupsDir, "backups", cfg.BackupsDir, "Directory for automatic pre-seed DB snapshots (ARCXP_VIDEO_BACKUPS_DIR)")
	pf.StringVar(&cfg.SitesFile, "sites-file", cfg.SitesFile, "Optional JSON file defining multisite blogs/batches (ARCXP_VIDEO_SITES_FILE)")
}

// Execute runs the root command with SIGINT/SIGTERM handling.
func Execute() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	rootCmd.SetContext(ctx)
	return rootCmd.Execute()
}

func loadRegistry() (*config.SiteRegistry, error) {
	return config.LoadSiteRegistry(cfg.SitesFile)
}

func openStore() (*store.Store, error) {
	return store.Open(cfg.DBPath)
}

// resolveFilter turns --site/--batch into a store.Filter.
func resolveFilter(reg *config.SiteRegistry, siteArg, batchArg string) (store.Filter, []config.Site, error) {
	sites, err := reg.ResolveTargets(siteArg, batchArg)
	if err != nil {
		return store.Filter{}, nil, err
	}
	return store.Filter{BlogIDs: config.BlogIDs(sites), SiteSlugs: config.Slugs(sites)}, sites, nil
}

// sshFlags holds the shared SSH bastion flags for seed --from-mysql and query --mysql.
type sshFlags struct {
	dsn          string
	tunnel       bool
	host         string
	user         string
	key          string
	passphrase   string
	password     string
	knownHosts   string
	insecureHost bool
}

func (s *sshFlags) register(cmd *cobra.Command) {
	f := cmd.Flags()
	f.StringVar(&s.dsn, "dsn", cfg.MySQLDSN, "MySQL DSN; prefer ARCXP_VIDEO_MYSQL_DSN/.env to avoid exposing secrets in ps")
	f.BoolVar(&s.tunnel, "tunnel", false, "Dial MySQL through SSH bastion (ARCXP_VIDEO_SSH_*)")
	f.StringVar(&s.host, "ssh-host", cfg.SSHHost, "SSH bastion host[:port] (ARCXP_VIDEO_SSH_HOST)")
	f.StringVar(&s.user, "ssh-user", cfg.SSHUser, "SSH bastion user (ARCXP_VIDEO_SSH_USER)")
	f.StringVar(&s.key, "ssh-key", cfg.SSHKeyPath, "SSH private key path (ARCXP_VIDEO_SSH_KEY)")
	f.StringVar(&s.passphrase, "ssh-passphrase", cfg.SSHKeyPassphrase, "SSH key passphrase; prefer ARCXP_VIDEO_SSH_KEY_PASSPHRASE/.env")
	f.StringVar(&s.password, "ssh-password", cfg.SSHPassword, "SSH password; prefer ARCXP_VIDEO_SSH_PASSWORD/.env")
	f.StringVar(&s.knownHosts, "ssh-known-hosts", cfg.SSHKnownHosts, "SSH known_hosts file for host key verification (default ~/.ssh/known_hosts) (ARCXP_VIDEO_SSH_KNOWN_HOSTS)")
	f.BoolVar(&s.insecureHost, "ssh-insecure-host-key", cfg.SSHInsecureHostKey, "Disable SSH host key verification (INSECURE; use only when known_hosts is unavailable)")
}

func (s *sshFlags) open() (*source.MySQLSource, error) {
	var sshCfg *source.SSHConfig
	if s.tunnel {
		sshCfg = &source.SSHConfig{
			Host:                  s.host,
			User:                  s.user,
			KeyPath:               config.ExpandHome(s.key),
			KeyPassphrase:         s.passphrase,
			Password:              s.password,
			KnownHostsPath:        config.ExpandHome(s.knownHosts),
			InsecureIgnoreHostKey: s.insecureHost,
		}
	}
	return source.OpenMySQL(s.dsn, sshCfg)
}

func formatBytes(b int64) string {
	const (
		KB = 1024
		MB = 1024 * KB
		GB = 1024 * MB
		TB = 1024 * GB
	)
	switch {
	case b >= TB:
		return fmt.Sprintf("%.2f TB", float64(b)/float64(TB))
	case b >= GB:
		return fmt.Sprintf("%.2f GB", float64(b)/float64(GB))
	case b >= MB:
		return fmt.Sprintf("%.2f MB", float64(b)/float64(MB))
	case b >= KB:
		return fmt.Sprintf("%.1f KB", float64(b)/float64(KB))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

// stderrf writes a formatted line to stderr.
func stderrf(cmd *cobra.Command, format string, args ...any) {
	fmt.Fprintf(cmd.ErrOrStderr(), format, args...)
}
