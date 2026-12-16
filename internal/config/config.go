package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Config holds runtime paths and defaults populated from ARCXP_VIDEO_* environment
// variables (loaded from .env if present) and overridden by CLI flags.
type Config struct {
	DBPath      string
	PoolDir     string
	PoolPrefix  string
	LogsDir     string
	BackupsDir  string
	KeepBackups int
	SitesFile   string

	// MySQL + optional SSH bastion
	MySQLDSN             string
	MySQLMapTable        string
	MySQLPostType        string
	MySQLStoriesPostType string

	SSHHost            string
	SSHUser            string
	SSHKeyPath         string
	SSHKeyPassphrase   string
	SSHPassword        string
	SSHKnownHosts      string
	SSHInsecureHostKey bool

	// Downloader
	Concurrency int
	RPS         float64
	MaxMbps     float64
	MaxAttempts int
	TimeoutSec  int
	MinFreeGB   float64
	UserAgent   string
	FFmpegPath  string // ffmpeg binary for lossless HLS -> MP4 remux

	// Stream selection applied at seed time: rendition mode (best, mp4, hls)
	// and caps (0 = no cap)
	Rendition  string
	MaxBitrate int
	MaxHeight  int
}

// FromEnv constructs Config with production defaults overridden by ARCXP_VIDEO_* env vars.
func FromEnv() Config {
	return Config{
		DBPath:      envStr("ARCXP_VIDEO_DB", "videos.db"),
		PoolDir:     envStr("ARCXP_VIDEO_POOL_DIR", "pool"),
		PoolPrefix:  strings.Trim(envStr("ARCXP_VIDEO_POOL_PREFIX", ""), "/"),
		LogsDir:     envStr("ARCXP_VIDEO_LOGS_DIR", "logs"),
		BackupsDir:  envStr("ARCXP_VIDEO_BACKUPS_DIR", "backups"),
		KeepBackups: envInt("ARCXP_VIDEO_KEEP_BACKUPS", 5),
		SitesFile:   envStr("ARCXP_VIDEO_SITES_FILE", ""),

		MySQLDSN:             envStr("ARCXP_VIDEO_MYSQL_DSN", ""),
		MySQLMapTable:        envStr("ARCXP_VIDEO_MYSQL_MAP_TABLE", "wp_arcxp_migration_map_post"),
		MySQLPostType:        envStr("ARCXP_VIDEO_MYSQL_POST_TYPE", "video"),
		MySQLStoriesPostType: envStr("ARCXP_VIDEO_MYSQL_STORIES_POST_TYPE", "post"),

		SSHHost:            envStr("ARCXP_VIDEO_SSH_HOST", ""),
		SSHUser:            envStr("ARCXP_VIDEO_SSH_USER", ""),
		SSHKeyPath:         expandHome(envStr("ARCXP_VIDEO_SSH_KEY", "")),
		SSHKeyPassphrase:   envStr("ARCXP_VIDEO_SSH_KEY_PASSPHRASE", ""),
		SSHPassword:        envStr("ARCXP_VIDEO_SSH_PASSWORD", ""),
		SSHKnownHosts:      expandHome(envStr("ARCXP_VIDEO_SSH_KNOWN_HOSTS", "")),
		SSHInsecureHostKey: envBool("ARCXP_VIDEO_SSH_INSECURE_HOST_KEY", false),

		Concurrency: envInt("ARCXP_VIDEO_CONCURRENCY", 8),
		RPS:         envFloat("ARCXP_VIDEO_RPS", 0),
		MaxMbps:     envFloat("ARCXP_VIDEO_MAX_MBPS", 0),
		MaxAttempts: envInt("ARCXP_VIDEO_MAX_ATTEMPTS", 5),
		TimeoutSec:  envInt("ARCXP_VIDEO_TIMEOUT_SEC", 120),
		MinFreeGB:   envFloat("ARCXP_VIDEO_MIN_FREE_GB", 10),
		UserAgent:   envStr("ARCXP_VIDEO_USER_AGENT", "arcxp-video/1.0"),
		FFmpegPath:  envStr("ARCXP_VIDEO_FFMPEG", "ffmpeg"),

		Rendition:  strings.ToLower(envStr("ARCXP_VIDEO_RENDITION", "best")),
		MaxBitrate: envInt("ARCXP_VIDEO_MAX_BITRATE", 0),
		MaxHeight:  envInt("ARCXP_VIDEO_MAX_HEIGHT", 0),
	}
}

func envStr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return n
}

func envBool(key string, fallback bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch v {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

func envFloat(key string, fallback float64) float64 {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return fallback
	}
	return f
}

func expandHome(p string) string {
	if p == "" || !strings.HasPrefix(p, "~/") {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	return filepath.Join(home, p[2:])
}

// ExpandHome expands a leading "~/" to the current user's home directory.
func ExpandHome(p string) string { return expandHome(p) }
