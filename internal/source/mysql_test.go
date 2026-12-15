package source

import (
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/jdeepd/arcxp-video/internal/store"
)

func TestDialSSHHostKeyVerification(t *testing.T) {
	// Generate server host key and an alternate (MITM) key.
	_, srvPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	srvSigner, err := ssh.NewSignerFromKey(srvPriv)
	if err != nil {
		t.Fatal(err)
	}
	_, otherPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	otherSigner, err := ssh.NewSignerFromKey(otherPriv)
	if err != nil {
		t.Fatal(err)
	}

	srvCfg := &ssh.ServerConfig{
		PasswordCallback: func(conn ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if conn.User() == "testuser" && string(pass) == "secret" {
				return nil, nil
			}
			return nil, os.ErrPermission
		},
	}
	srvCfg.AddHostKey(srvSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				sc, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				go func() {
					for ch := range chans {
						_ = ch.Reject(ssh.UnknownChannelType, "unused")
					}
				}()
				_ = sc.Wait()
			}(conn)
		}
	}()

	addr := ln.Addr().String()
	dir := t.TempDir()

	// 1. Valid known_hosts entry -> succeeds.
	validKH := filepath.Join(dir, "known_hosts_valid")
	line := knownhosts.Line([]string{knownhosts.Normalize(addr)}, srvSigner.PublicKey()) + "\n"
	if err := os.WriteFile(validKH, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	cl, err := dialSSH(&SSHConfig{
		Host:           addr,
		User:           "testuser",
		Password:       "secret",
		KnownHostsPath: validKH,
	})
	if err != nil {
		t.Fatalf("expected valid known_hosts dial to succeed, got: %v", err)
	}
	_ = cl.Close()

	// 2. Mismatched host key in known_hosts (MITM) -> rejected.
	wrongKH := filepath.Join(dir, "known_hosts_wrong")
	wrongLine := knownhosts.Line([]string{knownhosts.Normalize(addr)}, otherSigner.PublicKey()) + "\n"
	if err := os.WriteFile(wrongKH, []byte(wrongLine), 0o600); err != nil {
		t.Fatal(err)
	}
	if cl2, err := dialSSH(&SSHConfig{
		Host:           addr,
		User:           "testuser",
		Password:       "secret",
		KnownHostsPath: wrongKH,
	}); err == nil {
		_ = cl2.Close()
		t.Fatalf("expected mismatched host key to fail")
	}

	// 3. Missing known_hosts file with default secure mode -> rejected.
	if cl3, err := dialSSH(&SSHConfig{
		Host:           addr,
		User:           "testuser",
		Password:       "secret",
		KnownHostsPath: filepath.Join(dir, "does_not_exist"),
	}); err == nil {
		_ = cl3.Close()
		t.Fatalf("expected missing known_hosts to fail")
	} else if !strings.Contains(err.Error(), "known_hosts") {
		t.Fatalf("expected helpful known_hosts error, got: %v", err)
	}

	// 4. Explicit opt-in InsecureIgnoreHostKey -> succeeds even without known_hosts.
	cl4, err := dialSSH(&SSHConfig{
		Host:                  addr,
		User:                  "testuser",
		Password:              "secret",
		KnownHostsPath:        filepath.Join(dir, "does_not_exist"),
		InsecureIgnoreHostKey: true,
	})
	if err != nil {
		t.Fatalf("expected explicit InsecureIgnoreHostKey to succeed, got: %v", err)
	}
	_ = cl4.Close()
}

func TestDateBoundsInclusiveEndOfDayAndTimestampNormalization(t *testing.T) {
	// Verify YYYY-MM-DD --to includes the entire day and normalizes mixed MySQL/RFC3339 formats.
	dir := t.TempDir()
	manifestPath := filepath.Join(dir, "dates.ndjson")
	lines := `{"remote_id":"D1","stream_url":"https://v.example/D1.mp4","rmt_modified":"2025-11-19 23:59:59"}
{"remote_id":"D2","stream_url":"https://v.example/D2.mp4","rmt_modified":"2025-11-20 12:30:00"}
{"remote_id":"D3","stream_url":"https://v.example/D3.mp4","rmt_modified":"2025-11-20T23:59:59Z"}
{"remote_id":"D4","stream_url":"https://v.example/D4.mp4","rmt_modified":"2025-11-21T00:00:00Z"}
{"remote_id":"D5","stream_url":"https://v.example/D5.mp4","rmt_modified":"2025-11-21T02:00:00+05:30"}
`
	if err := os.WriteFile(manifestPath, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	var got []store.SeedVideo
	_, err := StreamManifest(ManifestOptions{
		Path:    manifestPath,
		Builder: Builder{Registry: singleSite(t)},
		ModFrom: "2025-11-20",
		ModTo:   "2025-11-20",
	}, func(batch []store.SeedVideo) (store.SeedStats, error) {
		got = append(got, batch...)
		return store.SeedStats{VideosNew: len(batch)}, nil
	})
	if err != nil {
		t.Fatalf("StreamManifest: %v", err)
	}
	// D2 (12:30 UTC), D3 (23:59:59 UTC), and D5 (2025-11-20T20:30:00Z in UTC!) must all match 2025-11-20;
	// D1 (Nov 19) and D4 (Nov 21 00:00Z) must be excluded.
	if len(got) != 3 {
		t.Fatalf("expected 3 matched rows on 2025-11-20, got %d: %+v", len(got), got)
	}
	if got[0].RemoteID != "D2" || got[0].RmtModified != "2025-11-20T12:30:00Z" {
		t.Errorf("D2 mismatch: %+v", got[0])
	}
	if got[1].RemoteID != "D3" || got[1].RmtModified != "2025-11-20T23:59:59Z" {
		t.Errorf("D3 mismatch: %+v", got[1])
	}
	if got[2].RemoteID != "D5" || got[2].RmtModified != "2025-11-20T20:30:00Z" {
		t.Errorf("D5 timezone normalization mismatch: %+v", got[2])
	}

	// Verify MySQL bound formatting expands --to YYYY-MM-DD to end of day.
	toT, ok, err := ParseDateBound("2025-11-20", true)
	if err != nil || !ok || formatMySQLBound(toT) != "2025-11-20 23:59:59.999999" {
		t.Fatalf("unexpected MySQL --to bound: t=%v ok=%v err=%v formatted=%q", toT, ok, err, formatMySQLBound(toT))
	}
	// Verify invalid date returns an error rather than silently mis-filtering.
	if _, _, err := ParseDateBound("not-a-date", false); err == nil {
		t.Fatalf("expected error for invalid date bound")
	}
}

func TestOpenMySQLTunnelRequiresSSHHost(t *testing.T) {
	_, err := OpenMySQL("user:pass@tcp(127.0.0.1:3306)/mydb", &SSHConfig{
		Host:     "   ",
		User:     "ops",
		Password: "secret",
	})
	if err == nil || !strings.Contains(err.Error(), "--ssh-host") {
		t.Fatalf("expected --ssh-host error when tunnel enabled with empty host, got: %v", err)
	}
}

func TestMySQLIdentifierValidation(t *testing.T) {
	if err := validateMySQLPrefix("wp_"); err != nil {
		t.Fatalf("expected valid prefix wp_, got %v", err)
	}
	if q, err := validateAndQuoteMySQLTable("wp_arcxp_migration_map_post"); err != nil || q != "`wp_arcxp_migration_map_post`" {
		t.Fatalf("unexpected quoted table: q=%q err=%v", q, err)
	}
	if q, err := validateAndQuoteMySQLTable("mydb.wp_arcxp_migration_map_post"); err != nil || q != "`mydb`.`wp_arcxp_migration_map_post`" {
		t.Fatalf("unexpected quoted db.table: q=%q err=%v", q, err)
	}

	bad := []string{
		"",
		"wp_; DROP TABLE wp_posts;--",
		"wp_`posts",
		"wp posts",
		"a.b.c",
		".wp_posts",
		"wp_posts.",
	}
	for _, b := range bad {
		if err := validateMySQLPrefix(b); err == nil {
			t.Errorf("validateMySQLPrefix(%q) = nil, want error", b)
		}
		if _, err := validateAndQuoteMySQLTable(b); err == nil {
			t.Errorf("validateAndQuoteMySQLTable(%q) = nil, want error", b)
		}
	}
}
