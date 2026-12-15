package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSingleSiteDefaultRegistry(t *testing.T) {
	reg, err := LoadSiteRegistry("")
	if err != nil {
		t.Fatalf("LoadSiteRegistry: %v", err)
	}
	if reg.IsMultisite() {
		t.Fatalf("expected single-site mode by default")
	}
	all := reg.All()
	if len(all) != 1 || all[0].BlogID != 1 || all[0].Slug != "main" {
		t.Fatalf("unexpected default single site: %+v", all)
	}

	// Single-site maps every Arc website onto blog 1 while keeping the website slug.
	if id, slug := reg.SiteForWebsite("mwnmexico"); id != 1 || slug != "mwnmexico" {
		t.Fatalf("SiteForWebsite single-site = (%d, %q)", id, slug)
	}
	if id, slug := reg.SiteForWebsite(""); id != 1 || slug != "main" {
		t.Fatalf("SiteForWebsite empty = (%d, %q)", id, slug)
	}
}

func TestMultisiteJSONRegistryAndBatches(t *testing.T) {
	dir := t.TempDir()
	sitesPath := filepath.Join(dir, "sites.json")
	raw := `[
		{"blog_id": 1, "slug": "root", "name": "Root Network", "prod_domain": "www.example.com", "batch": "batch1"},
		{"blog_id": 2, "slug": "pilot-site", "name": "Pilot Site", "prod_domain": "pilot.example.com", "batch": "pilot"},
		{"blog_id": 3, "slug": "news-cl", "name": "News Chile", "prod_domain": "cl.example.com", "batch": "batch1"},
		{"blog_id": 4, "slug": "tech", "name": "Tech Vertical", "prod_domain": "tech.example.com", "batch": "batch2"}
	]`
	if err := os.WriteFile(sitesPath, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}

	reg, err := LoadSiteRegistry(sitesPath)
	if err != nil {
		t.Fatalf("LoadSiteRegistry: %v", err)
	}
	if !reg.IsMultisite() || len(reg.All()) != 4 {
		t.Fatalf("expected 4-site multisite registry, got multisite=%v len=%d", reg.IsMultisite(), len(reg.All()))
	}

	pilot, err := reg.ResolveTargets("", "pilot")
	if err != nil || len(pilot) != 1 || pilot[0].BlogID != 2 || pilot[0].Slug != "pilot-site" {
		t.Fatalf("unexpected pilot resolution: %+v, err=%v", pilot, err)
	}

	b1, err := reg.ResolveTargets("", "batch1")
	if err != nil || len(b1) != 2 {
		t.Fatalf("expected 2 batch1 sites, got %d (err=%v)", len(b1), err)
	}

	mixed, err := reg.ResolveTargets("pilot-site,1,4,2", "")
	if err != nil || len(mixed) != 3 {
		t.Fatalf("expected 3 deduplicated sites, got %+v (err=%v)", mixed, err)
	}
	if mixed[0].BlogID != 1 || mixed[1].BlogID != 2 || mixed[2].BlogID != 4 {
		t.Fatalf("expected sorted blog IDs [1,2,4], got %+v", mixed)
	}
	if got := Slugs(mixed); len(got) != 3 || got[1] != "pilot-site" {
		t.Fatalf("Slugs = %v", got)
	}

	if _, err := reg.ResolveTargets("pilot-site", "pilot"); err == nil {
		t.Fatalf("expected error when both --site and --batch provided")
	}

	if id, slug := reg.SiteForWebsite("News-CL"); id != 3 || slug != "news-cl" {
		t.Fatalf("SiteForWebsite multisite = (%d, %q)", id, slug)
	}
	if id, slug := reg.SiteForWebsite("unknown"); id != 0 || slug != "unknown" {
		t.Fatalf("SiteForWebsite unknown = (%d, %q)", id, slug)
	}
}

func TestExampleSitesFilesLoad(t *testing.T) {
	reg, err := LoadSiteRegistry(filepath.Join("..", "..", "examples", "sites.mwn.json"))
	if err != nil {
		t.Fatalf("load sites.mwn.json: %v", err)
	}
	mwn, ok := reg.BySlug("mwn")
	if !ok || mwn.BlogID != 14 || mwn.Name != "Metro World News" {
		t.Fatalf("expected Metro World News at blog_id 14, got %+v (ok=%v)", mwn, ok)
	}
	if _, err := LoadSiteRegistry(filepath.Join("..", "..", "examples", "sites.multisite.sample.json")); err != nil {
		t.Fatalf("load sites.multisite.sample.json: %v", err)
	}
}

func TestVideoPoolRel(t *testing.T) {
	id := "014a244a-8580-463b-9c42-85ed1080cd0b"
	cases := []struct {
		prefix, name, want string
	}{
		{"", id + ".mp4", id + "/" + id + ".mp4"},
		{"metroworldnews", id + ".thumb.jpg", "metroworldnews/" + id + "/" + id + ".thumb.jpg"},
		{"/a/b/", id + ".meta.json", "a/b/" + id + "/" + id + ".meta.json"},
		{"../escape", id + ".mp4", ""},
		{"", "../x.mp4", ""},
	}
	for _, tc := range cases {
		if got := VideoPoolRel(tc.prefix, id, tc.name); got != tc.want {
			t.Errorf("VideoPoolRel(%q, %q) = %q, want %q", tc.prefix, tc.name, got, tc.want)
		}
	}
	for _, bad := range []string{"", "..", ".hidden", "a/b", "a b", "x\x00y"} {
		if VideoPoolRel("", bad, "f.mp4") != "" {
			t.Errorf("VideoPoolRel accepted unsafe remote id %q", bad)
		}
	}
}

func TestPathTraversalRejected(t *testing.T) {
	unsafePaths := []string{
		"..",
		"../secret.mp4",
		"../../etc/passwd",
		"/../../etc/passwd",
		"pool/../../etc/passwd",
		"pool/sub/../escape.mp4",
		`..\evil.mp4`,
		`pool\..\..\evil.mp4`,
		"C:/Windows/win.ini",
		`C:\Windows\win.ini`,
		"pool/null\x00byte.mp4",
		".",
		"/",
		"",
	}
	for _, p := range unsafePaths {
		if got := SafeRelPath(p); got != "" {
			t.Errorf("SafeRelPath(%q) = %q, want empty", p, got)
		}
		if got, err := SafeJoin("/tmp/pool", p); err == nil {
			t.Errorf("SafeJoin(/tmp/pool, %q) = %q, want error", p, got)
		}
	}
	if got, err := SafeJoin("/tmp/pool", "/etc/passwd"); err == nil {
		t.Errorf("SafeJoin(/tmp/pool, /etc/passwd) = %q, want error", got)
	}
	if got, err := SafeJoin("/tmp/pool", "x/foo..bar.mp4"); err != nil || got != filepath.Join("/tmp/pool", "x", "foo..bar.mp4") {
		t.Errorf("SafeJoin legitimate double-dot filename failed: got=%q err=%v", got, err)
	}
}

func TestFromEnvDefaultsAndOverrides(t *testing.T) {
	for _, k := range []string{"ARCXP_VIDEO_DB", "ARCXP_VIDEO_CONCURRENCY", "ARCXP_VIDEO_POOL_PREFIX", "ARCXP_VIDEO_TIMEOUT_SEC", "ARCXP_VIDEO_MIN_FREE_GB"} {
		t.Setenv(k, "")
	}
	c := FromEnv()
	if c.DBPath != "videos.db" || c.Concurrency != 8 || c.TimeoutSec != 120 || c.MinFreeGB != 10 || c.PoolPrefix != "" {
		t.Fatalf("unexpected defaults: %+v", c)
	}
	if c.MySQLPostType != "video" || c.MySQLStoriesPostType != "post" {
		t.Fatalf("unexpected mysql post type defaults: %+v", c)
	}

	t.Setenv("ARCXP_VIDEO_CONCURRENCY", "3")
	t.Setenv("ARCXP_VIDEO_POOL_PREFIX", "/metroworldnews/")
	t.Setenv("ARCXP_VIDEO_MIN_FREE_GB", "0")
	t.Setenv("ARCXP_VIDEO_SSH_INSECURE_HOST_KEY", "yes")
	c = FromEnv()
	if c.Concurrency != 3 || c.PoolPrefix != "metroworldnews" || c.MinFreeGB != 0 || !c.SSHInsecureHostKey {
		t.Fatalf("env overrides not applied: %+v", c)
	}
}
