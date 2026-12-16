// Package store is the pure-Go SQLite (WAL) source of truth for arcxp-video:
// canonical videos, companion files, per-site/story references, and metadata.
package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// SchemaVersion identifies the SQLite schema revision persisted in the meta table.
const SchemaVersion = "2"

// Video and companion download lifecycle statuses.
const (
	StatusPending    = "pending"
	StatusInProgress = "in_progress"
	StatusCompleted  = "completed"
	StatusFailed     = "failed"
	// StatusUnresolved marks a video known only from a bare story reference
	// (no stream URL yet). It becomes pending once its Arc video document is seeded.
	StatusUnresolved = "unresolved"
)

// Store wraps the single-writer SQLite tracking database (`videos.db`).
type Store struct {
	db   *sql.DB
	path string
}

// Open creates/opens the SQLite database at path with WAL mode and applies the schema.
func Open(path string) (*Store, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create db dir %q: %w", dir, err)
		}
	}

	dsn := fmt.Sprintf(
		"file:%s?_pragma=busy_timeout(15000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)&_pragma=temp_store(MEMORY)",
		path,
	)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", path, err)
	}
	// SQLite supports a single writer at a time; keep pool at 1 to avoid SQLITE_BUSY churn.
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite %q: %w", path, err)
	}

	s := &Store{db: db, path: path}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }
func (s *Store) DB() *sql.DB  { return s.db }
func (s *Store) Path() string { return s.path }

// Backup creates a consistent point-in-time SQLite snapshot using VACUUM INTO.
// Returns the created backup path (or empty string if the DB has no videos yet).
func (s *Store) Backup(backupDir, label string) (string, error) {
	var count int64
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM videos`).Scan(&count); err != nil {
		return "", fmt.Errorf("count videos before backup: %w", err)
	}
	if count == 0 {
		return "", nil
	}

	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		return "", fmt.Errorf("create backup dir %q: %w", backupDir, err)
	}
	if label == "" {
		label = "snapshot"
	}
	ts := time.Now().UTC().Format("20060102-150405")
	dest := filepath.Join(backupDir, fmt.Sprintf("videos-%s-%s.db", label, ts))
	if _, err := os.Stat(dest); err == nil {
		for i := 1; i < 1000; i++ {
			cand := filepath.Join(backupDir, fmt.Sprintf("videos-%s-%s-%d.db", label, ts, i))
			if _, err := os.Stat(cand); os.IsNotExist(err) {
				dest = cand
				break
			}
		}
	}

	if _, err := s.db.Exec(`VACUUM INTO ?`, dest); err != nil {
		return "", fmt.Errorf("sqlite backup to %q: %w", dest, err)
	}
	return dest, nil
}

// PruneBackups deletes old videos-*.db snapshots in backupDir, keeping the `keep` newest.
// When keep <= 0, pruning is disabled and 0 is returned. Unrelated files are never touched.
func PruneBackups(backupDir string, keep int) (int, error) {
	if keep <= 0 {
		return 0, nil
	}
	entries, err := os.ReadDir(backupDir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("read backup dir %q: %w", backupDir, err)
	}

	type bkFile struct {
		path    string
		name    string
		modTime time.Time
	}
	var files []bkFile
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, "videos-") || !strings.HasSuffix(name, ".db") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, bkFile{path: filepath.Join(backupDir, name), name: name, modTime: info.ModTime()})
	}
	if len(files) <= keep {
		return 0, nil
	}

	// Newest first (ModTime descending, tie-break by name descending).
	sort.Slice(files, func(i, j int) bool {
		if !files[i].modTime.Equal(files[j].modTime) {
			return files[i].modTime.After(files[j].modTime)
		}
		return files[i].name > files[j].name
	})

	removed := 0
	for _, f := range files[keep:] {
		if err := os.Remove(f.path); err != nil && !os.IsNotExist(err) {
			return removed, fmt.Errorf("remove old backup %q: %w", f.path, err)
		}
		removed++
	}
	return removed, nil
}

func (s *Store) migrate() error {
	const schema = `
CREATE TABLE IF NOT EXISTS videos (
    remote_id         TEXT    PRIMARY KEY,
    video_type        TEXT,
    title             TEXT,
    description       TEXT,
    duration_ms       INTEGER,
    canonical_website TEXT,
    canonical_url     TEXT,
    stream_url        TEXT    NOT NULL DEFAULT '',
    stream_type       TEXT    NOT NULL DEFAULT 'mp4',
    stream_width      INTEGER,
    stream_height     INTEGER,
    stream_bitrate    INTEGER,
    declared_size     INTEGER,
    pool_rel          TEXT    NOT NULL,
    status            TEXT    NOT NULL DEFAULT 'pending',
    permanent         INTEGER NOT NULL DEFAULT 0,
    attempts          INTEGER NOT NULL DEFAULT 0,
    http_status       INTEGER,
    error             TEXT,
    mime_type         TEXT,
    file_size         INTEGER,
    etag              TEXT,
    sha256            TEXT,
    md5               TEXT,
    raw_metadata      TEXT,
    rmt_created       TEXT,
    rmt_published     TEXT,
    rmt_modified      TEXT,
    downloaded_at     TEXT,
    created_at        TEXT    NOT NULL,
    updated_at        TEXT    NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_videos_status_order ON videos(status, created_at, remote_id);
CREATE INDEX IF NOT EXISTS idx_videos_order        ON videos(created_at, remote_id);
CREATE INDEX IF NOT EXISTS idx_videos_website      ON videos(canonical_website);
CREATE INDEX IF NOT EXISTS idx_videos_pool_rel     ON videos(pool_rel);
CREATE INDEX IF NOT EXISTS idx_videos_downloaded   ON videos(downloaded_at);

CREATE TABLE IF NOT EXISTS companions (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    remote_id     TEXT    NOT NULL REFERENCES videos(remote_id),
    kind          TEXT    NOT NULL CHECK (kind IN ('thumbnail', 'subtitle', 'metadata')),
    lang          TEXT    NOT NULL DEFAULT '',
    url           TEXT    NOT NULL DEFAULT '',
    pool_rel      TEXT    NOT NULL,
    status        TEXT    NOT NULL DEFAULT 'pending',
    permanent     INTEGER NOT NULL DEFAULT 0,
    attempts      INTEGER NOT NULL DEFAULT 0,
    http_status   INTEGER,
    error         TEXT,
    mime_type     TEXT,
    file_size     INTEGER,
    etag          TEXT,
    sha256        TEXT,
    md5           TEXT,
    downloaded_at TEXT,
    created_at    TEXT    NOT NULL,
    updated_at    TEXT    NOT NULL,
    UNIQUE(remote_id, pool_rel)
);

CREATE INDEX IF NOT EXISTS idx_companions_status ON companions(status, kind);

CREATE TABLE IF NOT EXISTS video_refs (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    remote_id        TEXT    NOT NULL REFERENCES videos(remote_id),
    blog_id          INTEGER NOT NULL DEFAULT 0,
    site_slug        TEXT    NOT NULL DEFAULT '',
    ref_type         TEXT    NOT NULL,
    source_post_id   INTEGER NOT NULL DEFAULT 0,
    source_remote_id TEXT    NOT NULL DEFAULT '',
    website_url      TEXT,
    created_at       TEXT    NOT NULL,
    updated_at       TEXT    NOT NULL,
    UNIQUE(remote_id, site_slug, ref_type, source_post_id, source_remote_id)
);

CREATE INDEX IF NOT EXISTS idx_refs_blog ON video_refs(blog_id, remote_id);
CREATE INDEX IF NOT EXISTS idx_refs_site ON video_refs(site_slug, remote_id);

CREATE TABLE IF NOT EXISTS meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);`

	if _, err := s.db.Exec(schema); err != nil {
		return fmt.Errorf("apply sqlite schema: %w", err)
	}
	added, err := s.ensureColumns("videos", []columnDef{
		{name: "stream_type", ddl: `stream_type TEXT NOT NULL DEFAULT 'mp4'`},
	})
	if err != nil {
		return err
	}
	if added["stream_type"] {
		// v1 only seeded progressive MP4, but flat manifest rows could carry any URL.
		if _, err := s.db.Exec(`UPDATE videos SET stream_type = 'hls' WHERE lower(stream_url) LIKE '%.m3u8%'`); err != nil {
			return fmt.Errorf("backfill stream_type: %w", err)
		}
	}
	if err := s.SetMeta("schema_version", SchemaVersion); err != nil {
		return fmt.Errorf("record schema version: %w", err)
	}
	return nil
}

type columnDef struct {
	name string
	ddl  string // column definition for ALTER TABLE ... ADD COLUMN
}

// ensureColumns adds any missing columns to an existing table (CREATE TABLE IF
// NOT EXISTS never alters older databases) and reports which ones it added.
// ADD COLUMN with a constant default keeps every existing row and value.
func (s *Store) ensureColumns(table string, cols []columnDef) (map[string]bool, error) {
	rows, err := s.db.Query(fmt.Sprintf(`PRAGMA table_info(%s)`, table))
	if err != nil {
		return nil, fmt.Errorf("inspect %s columns: %w", table, err)
	}
	have := map[string]bool{}
	for rows.Next() {
		var (
			cid, notNull, pk int
			name, typ        string
			dflt             sql.NullString
		)
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			rows.Close()
			return nil, fmt.Errorf("inspect %s columns: %w", table, err)
		}
		have[strings.ToLower(name)] = true
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	added := map[string]bool{}
	for _, c := range cols {
		if have[strings.ToLower(c.name)] {
			continue
		}
		if _, err := s.db.Exec(fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s`, table, c.ddl)); err != nil {
			return nil, fmt.Errorf("add column %s.%s: %w", table, c.name, err)
		}
		added[c.name] = true
	}
	return added, nil
}

// GetMeta returns the stored value for key in the meta table (or "" if absent).
func (s *Store) GetMeta(key string) (string, error) {
	var val string
	err := s.db.QueryRow(`SELECT value FROM meta WHERE key = ?`, key).Scan(&val)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read meta %q: %w", key, err)
	}
	return val, nil
}

// SetMeta upserts a key/value pair in the meta table.
func (s *Store) SetMeta(key, value string) error {
	if _, err := s.db.Exec(`
INSERT INTO meta (key, value) VALUES (?, ?)
ON CONFLICT(key) DO UPDATE SET value = excluded.value
`, key, value); err != nil {
		return fmt.Errorf("write meta %q: %w", key, err)
	}
	return nil
}

// Filter scopes videos to those referenced by any of the given blogs or site slugs.
// An empty filter matches every video.
type Filter struct {
	BlogIDs   []int
	SiteSlugs []string
}

// Empty reports whether the filter matches everything.
func (f Filter) Empty() bool { return len(f.BlogIDs) == 0 && len(f.SiteSlugs) == 0 }

// clause returns an EXISTS predicate over video_refs for alias (e.g. "v").
func (f Filter) clause(alias string) (string, []any) {
	if f.Empty() {
		return "", nil
	}
	var ors []string
	var args []any
	if len(f.BlogIDs) > 0 {
		ors = append(ors, fmt.Sprintf(`r.blog_id IN (%s)`, placeholders(len(f.BlogIDs))))
		args = append(args, intArgs(f.BlogIDs)...)
	}
	if len(f.SiteSlugs) > 0 {
		ors = append(ors, fmt.Sprintf(`r.site_slug IN (%s)`, placeholders(len(f.SiteSlugs))))
		for _, s := range f.SiteSlugs {
			args = append(args, strings.ToLower(strings.TrimSpace(s)))
		}
	}
	return fmt.Sprintf(`EXISTS (SELECT 1 FROM video_refs r WHERE r.remote_id = %s.remote_id AND (%s))`,
		alias, strings.Join(ors, " OR ")), args
}

// Cursor is a keyset pagination cursor over (created_at, remote_id).
type Cursor struct {
	CreatedAt string
	RemoteID  string
}

func (c Cursor) clause(alias string) (string, []any) {
	if c.CreatedAt == "" && c.RemoteID == "" {
		return "", nil
	}
	return fmt.Sprintf(`(%s.created_at, %s.remote_id) > (?, ?)`, alias, alias), []any{c.CreatedAt, c.RemoteID}
}

func nowUTC() string {
	return time.Now().UTC().Format(time.RFC3339)
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?,", n-1) + "?"
}

func intArgs(ids []int) []any {
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = id
	}
	return out
}

func strArgs(vals []string) []any {
	out := make([]any, len(vals))
	for i, v := range vals {
		out[i] = v
	}
	return out
}

func nullIfEmpty(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

func nullIfZero[T int | int64](n T) any {
	if n == 0 {
		return nil
	}
	return n
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func joinWhere(parts []string) string {
	var keep []string
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			keep = append(keep, p)
		}
	}
	if len(keep) == 0 {
		return "1=1"
	}
	return strings.Join(keep, " AND ")
}
