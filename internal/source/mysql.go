package source

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/jdeepd/arcxp-video/internal/arcans"
	"github.com/jdeepd/arcxp-video/internal/store"
)

// SSHConfig describes an optional SSH bastion through which MySQL is dialed.
type SSHConfig struct {
	Host                  string
	User                  string
	KeyPath               string
	KeyPassphrase         string
	Password              string
	KnownHostsPath        string // defaults to ~/.ssh/known_hosts
	InsecureIgnoreHostKey bool   // explicit opt-in escape hatch; false by default
}

// MySQLSource wraps a MySQL/MariaDB connection (optionally tunneled over SSH).
type MySQLSource struct {
	db        *sql.DB
	sshClient *ssh.Client
}

// OpenMySQL connects to MySQL/MariaDB. When sshCfg is non-nil, the TCP connection
// is tunneled through SSH without requiring manual `ssh -L` (and sshCfg.Host is required).
func OpenMySQL(dsn string, sshCfg *SSHConfig) (*MySQLSource, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, fmt.Errorf("MySQL DSN is required (set ARCXP_VIDEO_MYSQL_DSN or --dsn)")
	}

	var client *ssh.Client
	if sshCfg != nil {
		if strings.TrimSpace(sshCfg.Host) == "" {
			return nil, fmt.Errorf("--tunnel requires --ssh-host (or ARCXP_VIDEO_SSH_HOST)")
		}
		c, err := dialSSH(sshCfg)
		if err != nil {
			return nil, fmt.Errorf("ssh dial %s: %w", sshCfg.Host, err)
		}
		client = c

		netName := fmt.Sprintf("arcxpssh-%d", time.Now().UnixNano())
		mysql.RegisterDialContext(netName, func(ctx context.Context, addr string) (net.Conn, error) {
			return c.Dial("tcp", addr)
		})
		if strings.Contains(dsn, "@tcp(") {
			dsn = strings.Replace(dsn, "@tcp(", "@"+netName+"(", 1)
		}
	}

	// Send literal values so MySQL plans keyset pagination with actual ID bounds.
	dsn = ensureDSNParam(dsn, "interpolateParams", "true")

	db, err := sql.Open("mysql", dsn)
	if err != nil {
		if client != nil {
			_ = client.Close()
		}
		return nil, fmt.Errorf("open mysql: %w", err)
	}
	db.SetMaxOpenConns(4)
	db.SetConnMaxLifetime(5 * time.Minute)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		if client != nil {
			_ = client.Close()
		}
		return nil, fmt.Errorf("ping mysql: %w", err)
	}
	return &MySQLSource{db: db, sshClient: client}, nil
}

// DB exposes the underlying *sql.DB for ad-hoc query commands.
func (s *MySQLSource) DB() *sql.DB { return s.db }

// Close closes the DB pool and underlying SSH client (if any).
func (s *MySQLSource) Close() error {
	err := s.db.Close()
	if s.sshClient != nil {
		_ = s.sshClient.Close()
	}
	return err
}

func dialSSH(c *SSHConfig) (*ssh.Client, error) {
	var auths []ssh.AuthMethod
	if c.KeyPath != "" {
		key, err := os.ReadFile(c.KeyPath)
		if err != nil {
			return nil, fmt.Errorf("read ssh key %q: %w", c.KeyPath, err)
		}
		var signer ssh.Signer
		if c.KeyPassphrase != "" {
			signer, err = ssh.ParsePrivateKeyWithPassphrase(key, []byte(c.KeyPassphrase))
		} else {
			signer, err = ssh.ParsePrivateKey(key)
		}
		if err != nil {
			return nil, fmt.Errorf("parse ssh key %q: %w", c.KeyPath, err)
		}
		auths = append(auths, ssh.PublicKeys(signer))
	}
	if c.Password != "" {
		auths = append(auths, ssh.Password(c.Password))
	}
	if len(auths) == 0 {
		return nil, fmt.Errorf("no SSH auth provided (set ARCXP_VIDEO_SSH_KEY or ARCXP_VIDEO_SSH_PASSWORD)")
	}

	hostKeyCallback, err := buildHostKeyCallback(c)
	if err != nil {
		return nil, err
	}

	host := strings.TrimSpace(c.Host)
	if !strings.Contains(host, ":") {
		host += ":22"
	}
	cfg := &ssh.ClientConfig{
		User:            c.User,
		Auth:            auths,
		HostKeyCallback: hostKeyCallback,
		Timeout:         15 * time.Second,
	}
	return ssh.Dial("tcp", host, cfg)
}

func buildHostKeyCallback(c *SSHConfig) (ssh.HostKeyCallback, error) {
	if c.InsecureIgnoreHostKey {
		return ssh.InsecureIgnoreHostKey(), nil
	}
	khPath := strings.TrimSpace(c.KnownHostsPath)
	if khPath == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return nil, fmt.Errorf("cannot resolve ~/.ssh/known_hosts (set --ssh-known-hosts or ARCXP_VIDEO_SSH_KNOWN_HOSTS)")
		}
		khPath = filepath.Join(home, ".ssh", "known_hosts")
	}
	cb, err := knownhosts.New(khPath)
	if err != nil {
		return nil, fmt.Errorf("load SSH known_hosts %q: %w (add host with ssh-keyscan or pass --ssh-known-hosts; --ssh-insecure-host-key disables verification)", khPath, err)
	}
	return cb, nil
}

func ensureDSNParam(dsn, key, value string) string {
	if strings.Contains(dsn, key+"=") {
		return dsn
	}
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	return dsn + sep + key + "=" + value
}

func isValidMySQLIdentPart(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

func validateMySQLPrefix(prefix string) error {
	if !isValidMySQLIdentPart(prefix) {
		return fmt.Errorf("invalid MySQL table prefix %q (only ASCII letters, digits, and underscores allowed)", prefix)
	}
	return nil
}

func validateAndQuoteMySQLTable(table string) (string, error) {
	parts := strings.Split(table, ".")
	if len(parts) < 1 || len(parts) > 2 {
		return "", fmt.Errorf("invalid MySQL table name %q", table)
	}
	quoted := make([]string, len(parts))
	for i, part := range parts {
		if !isValidMySQLIdentPart(part) {
			return "", fmt.Errorf("invalid MySQL table identifier %q (only ASCII letters, digits, underscores, and optional db.table allowed)", table)
		}
		quoted[i] = "`" + part + "`"
	}
	return strings.Join(quoted, "."), nil
}

// Source modes for StreamVideos.
const (
	ModeMap     = "map"
	ModeStories = "stories"
	ModeAll     = "all"
)

// MySQLOptions configures seeding from the Arc migration map table.
type MySQLOptions struct {
	Mode            string // map | stories | all
	MapTable        string // default "wp_arcxp_migration_map_post"
	PostType        string // default "video"
	StoriesPostType string // default "post"
	Websites        []string
	Builder         Builder
	ModFrom         string
	ModTo           string
	Limit           int // max map rows read per mode (0 = unlimited)
	BatchSize       int
}

// MySQLSummary reports seeding counts from MySQL.
type MySQLSummary struct {
	RowsRead      int64
	RowsSkipped   int64
	VideosEmitted int64
	Stats         store.SeedStats
}

type mapRow struct {
	id         int64
	remoteID   string
	website    string
	wpID       int64
	remoteData string
	created    string
	published  string
	modified   string
}

// StreamVideos reads videos from `wp_arcxp_migration_map_post` via keyset
// pagination (`id > ?`):
//   - map:     posttype=<PostType> rows hold canonical Arc Video Center documents;
//   - stories: posttype=<StoriesPostType> rows are scanned for inline videos
//     (content_elements, promo_items lead art, and video references);
//   - all:     map, then stories.
func (s *MySQLSource) StreamVideos(ctx context.Context, opts MySQLOptions, emit func([]store.SeedVideo) (store.SeedStats, error)) (MySQLSummary, error) {
	var sum MySQLSummary
	mode := strings.ToLower(strings.TrimSpace(opts.Mode))
	if mode == "" {
		mode = ModeMap
	}
	switch mode {
	case ModeMap:
		return sum, s.streamMapRows(ctx, opts, false, &sum, emit)
	case ModeStories:
		return sum, s.streamMapRows(ctx, opts, true, &sum, emit)
	case ModeAll:
		if err := s.streamMapRows(ctx, opts, false, &sum, emit); err != nil {
			return sum, err
		}
		return sum, s.streamMapRows(ctx, opts, true, &sum, emit)
	default:
		return sum, fmt.Errorf("invalid --source-mode %q (valid: map, stories, all)", opts.Mode)
	}
}

// BuildMapQuery returns the keyset-paginated SELECT for one batch (exported for tests).
func BuildMapQuery(qTable, postType string, stories bool, websites []string, afterID int64, fromSQL, toSQL string, limit int) (string, []any) {
	q := fmt.Sprintf(`
SELECT id, remote_id, COALESCE(website, ''), COALESCE(wp_id, 0), COALESCE(remote_data, ''),
       COALESCE(CAST(rmt_created AS CHAR), ''), COALESCE(CAST(rmt_published AS CHAR), ''),
       COALESCE(CAST(rmt_modified AS CHAR), '')
FROM %s
WHERE posttype = ? AND id > ?`, qTable)
	args := []any{postType, afterID}
	if stories {
		// Cheap server-side prefilter: only stories whose JSON mentions "video" at all.
		q += ` AND remote_data LIKE ?`
		args = append(args, `%"video"%`)
	}
	if len(websites) > 0 {
		q += fmt.Sprintf(` AND website IN (%s)`, strings.TrimSuffix(strings.Repeat("?,", len(websites)), ","))
		for _, w := range websites {
			args = append(args, w)
		}
	}
	if fromSQL != "" {
		q += ` AND rmt_modified >= ?`
		args = append(args, fromSQL)
	}
	if toSQL != "" {
		q += ` AND rmt_modified <= ?`
		args = append(args, toSQL)
	}
	q += ` ORDER BY id ASC LIMIT ?`
	args = append(args, limit)
	return q, args
}

func (s *MySQLSource) streamMapRows(ctx context.Context, opts MySQLOptions, stories bool, sum *MySQLSummary, emit func([]store.SeedVideo) (store.SeedStats, error)) error {
	if opts.BatchSize <= 0 {
		opts.BatchSize = 500
	}
	table := opts.MapTable
	if table == "" {
		table = "wp_arcxp_migration_map_post"
	}
	qTable, err := validateAndQuoteMySQLTable(table)
	if err != nil {
		return err
	}
	postType := opts.PostType
	if postType == "" {
		postType = "video"
	}
	if stories {
		postType = opts.StoriesPostType
		if postType == "" {
			postType = "post"
		}
	}
	fromBound, hasFrom, err := ParseDateBound(opts.ModFrom, false)
	if err != nil {
		return fmt.Errorf("invalid --from: %w", err)
	}
	toBound, hasTo, err := ParseDateBound(opts.ModTo, true)
	if err != nil {
		return fmt.Errorf("invalid --to: %w", err)
	}
	var fromSQL, toSQL string
	if hasFrom {
		fromSQL = formatMySQLBound(fromBound)
	}
	if hasTo {
		toSQL = formatMySQLBound(toBound)
	}

	var afterID, readThisMode int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		batchLimit := opts.BatchSize
		if opts.Limit > 0 {
			rem := int64(opts.Limit) - readThisMode
			if rem <= 0 {
				return nil
			}
			if int64(batchLimit) > rem {
				batchLimit = int(rem)
			}
		}

		q, args := BuildMapQuery(qTable, postType, stories, opts.Websites, afterID, fromSQL, toSQL, batchLimit)
		rows, err := s.db.QueryContext(ctx, q, args...)
		if err != nil {
			return fmt.Errorf("query %s: %w", table, err)
		}
		var batch []mapRow
		for rows.Next() {
			var r mapRow
			if err := rows.Scan(&r.id, &r.remoteID, &r.website, &r.wpID, &r.remoteData, &r.created, &r.published, &r.modified); err != nil {
				rows.Close()
				return err
			}
			batch = append(batch, r)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}

		var items []store.SeedVideo
		for _, r := range batch {
			if r.id > afterID {
				afterID = r.id
			}
			readThisMode++
			sum.RowsRead++
			var (
				out     []store.SeedVideo
				skipped int
			)
			if stories {
				out, skipped = storyRowToSeed(opts.Builder, r)
			} else {
				out, skipped = videoRowToSeed(opts.Builder, r)
			}
			sum.RowsSkipped += int64(skipped)
			items = append(items, out...)
		}
		if len(items) > 0 {
			st, err := emit(items)
			if err != nil {
				return err
			}
			sum.VideosEmitted += int64(len(items))
			sum.Stats.Add(st)
		}
		if len(batch) < batchLimit {
			return nil
		}
	}
}

func videoRowToSeed(b Builder, r mapRow) ([]store.SeedVideo, int) {
	if strings.TrimSpace(r.remoteData) == "" {
		return nil, 1
	}
	v, err := arcans.ParseVideo([]byte(r.remoteData), b.Select)
	if err != nil {
		return nil, 1
	}
	if strings.TrimSpace(r.remoteID) != "" {
		v.RemoteID = strings.TrimSpace(r.remoteID)
	}
	fillTimestamps(v, r)
	website := r.website
	if strings.TrimSpace(website) == "" {
		website = v.CanonicalWebsite
	}
	ref := b.Ref(website, 0, arcans.RefStandalone, r.wpID, "", v.CanonicalURL)
	item, ok := b.FromVideo(v, true, []store.SeedRef{ref})
	if !ok {
		return nil, 1
	}
	return []store.SeedVideo{item}, 0
}

func storyRowToSeed(b Builder, r mapRow) ([]store.SeedVideo, int) {
	if strings.TrimSpace(r.remoteData) == "" {
		return nil, 0
	}
	st, err := arcans.ParseStory([]byte(r.remoteData), b.Select)
	if err != nil {
		return nil, 1
	}
	if st.ID == "" {
		st.ID = strings.TrimSpace(r.remoteID)
	}
	return b.FromStory(st, r.website, 0, r.wpID)
}

// fillTimestamps prefers the map table's indexed timestamps when the ANS lacks them.
func fillTimestamps(v *arcans.Video, r mapRow) {
	if v.Created == "" {
		v.Created = r.created
	}
	if v.Published == "" {
		v.Published = r.published
	}
	if v.Modified == "" {
		v.Modified = r.modified
	}
}
