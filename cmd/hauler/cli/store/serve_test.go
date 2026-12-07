package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"hauler.dev/go/hauler/v2/internal/flags"
	v1 "hauler.dev/go/hauler/v2/pkg/apis/hauler.cattle.io/v1"
	gitartifact "hauler.dev/go/hauler/v2/pkg/artifacts/git"
	"hauler.dev/go/hauler/v2/pkg/consts"
)

// writeIndexJSON writes a minimal valid OCI index.json to dir so that
// validateStoreExists can find it. NewLayout only writes index.json on
// SaveIndex, which is triggered by adding content — so tests that need a
// "valid store on disk" must create the file themselves.
func writeIndexJSON(t *testing.T, dir string) {
	t.Helper()
	const minimal = `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[]}`
	if err := os.WriteFile(filepath.Join(dir, "index.json"), []byte(minimal), 0o644); err != nil {
		t.Fatalf("writeIndexJSON: %v", err)
	}
}

func TestValidateStoreExists(t *testing.T) {
	t.Run("valid store", func(t *testing.T) {
		s := newTestStore(t)
		writeIndexJSON(t, s.Root)
		if err := validateStoreExists(s); err != nil {
			t.Errorf("validateStoreExists on valid store: %v", err)
		}
	})

	t.Run("missing index.json", func(t *testing.T) {
		s := newTestStore(t)
		err := validateStoreExists(s)
		if err == nil {
			t.Fatal("expected error for missing index.json, got nil")
		}
		if !strings.Contains(err.Error(), "no store found") {
			t.Errorf("expected 'no store found' in error, got: %v", err)
		}
	})

	t.Run("nonexistent directory", func(t *testing.T) {
		s := newTestStore(t)
		// Point the layout root at a path that does not exist.
		s.Root = filepath.Join(t.TempDir(), "does-not-exist", "nested")
		err := validateStoreExists(s)
		if err == nil {
			t.Fatal("expected error for nonexistent dir, got nil")
		}
	})
}

func TestDefaultRegistryConfig(t *testing.T) {
	rootDir := t.TempDir()
	o := &flags.ServeRegistryOpts{
		Port:    consts.DefaultRegistryPort,
		RootDir: rootDir,
	}
	rso := defaultRootOpts(rootDir)
	ro := defaultCliOpts()

	cfg := DefaultRegistryConfig(o, rso, ro)
	if cfg == nil {
		t.Fatal("DefaultRegistryConfig returned nil")
	}

	// Port
	wantAddr := ":5000"
	if cfg.HTTP.Addr != wantAddr {
		t.Errorf("HTTP.Addr = %q, want %q", cfg.HTTP.Addr, wantAddr)
	}

	// No TLS by default.
	if cfg.HTTP.TLS.Certificate != "" || cfg.HTTP.TLS.Key != "" {
		t.Errorf("expected no TLS cert/key by default, got cert=%q key=%q",
			cfg.HTTP.TLS.Certificate, cfg.HTTP.TLS.Key)
	}

	// Log level matches ro.LogLevel.
	if string(cfg.Log.Level) != ro.LogLevel {
		t.Errorf("Log.Level = %q, want %q", cfg.Log.Level, ro.LogLevel)
	}

	// Storage rootdirectory.
	fsParams := cfg.Storage["filesystem"]
	if fsParams == nil {
		t.Fatal("storage.filesystem not set")
	}
	if fsParams["rootdirectory"] != rootDir {
		t.Errorf("storage.filesystem.rootdirectory = %v, want %q", fsParams["rootdirectory"], rootDir)
	}

	// URL allow rules.
	if len(cfg.Validation.Manifests.URLs.Allow) == 0 {
		t.Error("Validation.Manifests.URLs.Allow is empty, want at least one rule")
	}

	// Catalog/Tags entry caps. configuration.Parse applies these defaults
	// when a config is loaded from YAML, but a hand-built Configuration (as
	// produced here) leaves them at the zero value unless set explicitly.
	// A zero Catalog.MaxEntries makes GET /v2/_catalog always return an
	// empty repository list, regardless of what's actually stored.
	if cfg.Catalog.MaxEntries != consts.DefaultRegistryCatalogMaxEntries {
		t.Errorf("Catalog.MaxEntries = %d, want %d", cfg.Catalog.MaxEntries, consts.DefaultRegistryCatalogMaxEntries)
	}
	if cfg.Tags.MaxTags != consts.DefaultRegistryTagsMaxEntries {
		t.Errorf("Tags.MaxTags = %d, want %d", cfg.Tags.MaxTags, consts.DefaultRegistryTagsMaxEntries)
	}
}

func TestDefaultRegistryConfig_WithTLS(t *testing.T) {
	rootDir := t.TempDir()
	o := &flags.ServeRegistryOpts{
		Port:    consts.DefaultRegistryPort,
		RootDir: rootDir,
		TLSCert: "/path/to/cert.pem",
		TLSKey:  "/path/to/key.pem",
	}
	rso := defaultRootOpts(rootDir)
	ro := defaultCliOpts()

	cfg := DefaultRegistryConfig(o, rso, ro)
	if cfg.HTTP.TLS.Certificate != o.TLSCert {
		t.Errorf("TLS.Certificate = %q, want %q", cfg.HTTP.TLS.Certificate, o.TLSCert)
	}
	if cfg.HTTP.TLS.Key != o.TLSKey {
		t.Errorf("TLS.Key = %q, want %q", cfg.HTTP.TLS.Key, o.TLSKey)
	}
}

func TestDefaultRegistryConfig_NoBasicAuthByDefault(t *testing.T) {
	rootDir := t.TempDir()
	o := &flags.ServeRegistryOpts{
		Port:    consts.DefaultRegistryPort,
		RootDir: rootDir,
	}
	rso := defaultRootOpts(rootDir)
	ro := defaultCliOpts()

	cfg := DefaultRegistryConfig(o, rso, ro)
	if cfg.Auth != nil {
		t.Errorf("Auth = %v, want nil when --basic-auth is not set", cfg.Auth)
	}
}

// TestDefaultRegistryConfig_WithBasicAuth verifies --basic-auth produces an auth.htpasswd config block.
func TestDefaultRegistryConfig_WithBasicAuth(t *testing.T) {
	rootDir := t.TempDir()
	o := &flags.ServeRegistryOpts{
		Port:           consts.DefaultRegistryPort,
		RootDir:        rootDir,
		BasicAuth:      "/opt/hauler/registry-htpasswd",
		BasicAuthRealm: "hauler-registry",
	}
	rso := defaultRootOpts(rootDir)
	ro := defaultCliOpts()

	cfg := DefaultRegistryConfig(o, rso, ro)

	htpasswd := cfg.Auth["htpasswd"]
	if htpasswd == nil {
		t.Fatal("Auth[\"htpasswd\"] not set")
	}
	if htpasswd["path"] != o.BasicAuth {
		t.Errorf("Auth[\"htpasswd\"][\"path\"] = %v, want %q", htpasswd["path"], o.BasicAuth)
	}
	if htpasswd["realm"] != o.BasicAuthRealm {
		t.Errorf("Auth[\"htpasswd\"][\"realm\"] = %v, want %q", htpasswd["realm"], o.BasicAuthRealm)
	}
}

func TestLoadConfig_ValidFile(t *testing.T) {
	// Write a minimal valid distribution registry config.
	cfg := `
version: 0.1
log:
  level: info
storage:
  filesystem:
    rootdirectory: /tmp/registry
  cache:
    blobdescriptor: inmemory
http:
  addr: :5000
  headers:
    X-Content-Type-Options: [nosniff]
`
	f, err := os.CreateTemp(t.TempDir(), "registry-config-*.yaml")
	if err != nil {
		t.Fatalf("create temp file: %v", err)
	}
	if _, err := f.WriteString(cfg); err != nil {
		t.Fatalf("write config: %v", err)
	}
	f.Close()

	got, err := loadConfig(f.Name())
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if got == nil {
		t.Fatal("loadConfig returned nil config")
	}
	if got.HTTP.Addr != ":5000" {
		t.Errorf("HTTP.Addr = %q, want %q", got.HTTP.Addr, ":5000")
	}
}

func TestLoadConfig_InvalidFile(t *testing.T) {
	_, err := loadConfig("/nonexistent/path/to/config.yaml")
	if err == nil {
		t.Fatal("expected error for nonexistent config file, got nil")
	}
}

// TestExtractGitRepos_SkipsUnsafeName is a regression test: a stored repo named ".." used to make serve git RemoveAll the parent of --directory.
func TestExtractGitRepos_SkipsUnsafeName(t *testing.T) {
	ctx := newTestContext(t)
	s := newTestStore(t)
	repoDir := newBareGitRepoFixture(t, "myrepo.git")

	// Bypass AddGitCmd's own name check, the way a haul built elsewhere could.
	for _, ref := range []string{"hauler/..:latest", "hauler/good:latest"} {
		if _, err := s.AddArtifact(ctx, gitartifact.NewGit(repoDir, gitartifact.WithContext(ctx)), ref); err != nil {
			t.Fatalf("AddArtifact %s: %v", ref, err)
		}
	}

	parent := t.TempDir()
	sentinel := filepath.Join(parent, "SENTINEL.txt")
	if err := os.WriteFile(sentinel, []byte("precious"), 0o644); err != nil {
		t.Fatal(err)
	}

	repos, err := extractGitRepos(ctx, s, filepath.Join(parent, "gitroot"), defaultCliOpts())
	if err != nil {
		t.Fatalf("extractGitRepos: %v", err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("parent of --directory was modified: %v", err)
	}
	if _, ok := repos[".."]; ok {
		t.Error("expected the unsafe repo to be skipped")
	}
	if _, ok := repos["good"]; !ok {
		t.Errorf("expected the valid repo to still be served, got %v", repos)
	}
}

// TestStoreEmpty verifies serve registry can tell an empty store apart from one with artifacts, so it warns only when there is nothing to serve.
func TestStoreEmpty(t *testing.T) {
	ctx := newTestContext(t)
	s := newTestStore(t)

	empty, err := storeEmpty(s)
	if err != nil {
		t.Fatalf("storeEmpty: %v", err)
	}
	if !empty {
		t.Error("expected a new store to be empty")
	}

	if _, err := s.AddArtifact(ctx, gitartifact.NewGit(newBareGitRepoFixture(t, "myrepo.git"), gitartifact.WithContext(ctx)), "hauler/myrepo:latest"); err != nil {
		t.Fatalf("AddArtifact: %v", err)
	}
	if empty, err = storeEmpty(s); err != nil || empty {
		t.Errorf("expected a store with an artifact to not be empty, got empty=%t err=%v", empty, err)
	}
}

// TestDirEmpty verifies serve fileserver warns for a missing or empty directory and not for one with content.
func TestDirEmpty(t *testing.T) {
	dir := t.TempDir()
	if !dirEmpty(filepath.Join(dir, "missing")) {
		t.Error("expected a missing directory to count as empty")
	}
	if !dirEmpty(dir) {
		t.Error("expected an empty directory to be empty")
	}
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if dirEmpty(dir) {
		t.Error("expected a directory with a file to not be empty")
	}
}

// TestPackageTitles verifies --generate-repodata finds rpm and deb files by their stored name, folders included, and ignores other files.
func TestPackageTitles(t *testing.T) {
	ctx := newTestContext(t)
	s := newTestStore(t)
	rso := defaultRootOpts(s.Root)
	ro := defaultCliOpts()

	for _, f := range []v1.File{
		{Path: seedFileInHTTPServer(t, "jq.rpm", "rpm"), Name: "el9/jq.rpm"},
		{Path: seedFileInHTTPServer(t, "jq.deb", "deb")},
		{Path: seedFileInHTTPServer(t, "notes.txt", "notes")},
	} {
		if err := storeFile(ctx, s, f, ro, rso); err != nil {
			t.Fatalf("storeFile %s: %v", f.Path, err)
		}
	}

	titles, err := packageTitles(ctx, s)
	if err != nil {
		t.Fatalf("packageTitles: %v", err)
	}
	if got, want := strings.Join(titles, ","), "el9/jq.rpm,jq.deb"; got != want {
		t.Errorf("packageTitles = %s, want %s", got, want)
	}
}

// TestPrepareRepodata verifies packages move into rpms/ and debs/ by folder, reserved and non package files stay put, emptied folders are removed, unreadable packages write no metadata, and a rerun succeeds.
func TestPrepareRepodata(t *testing.T) {
	ctx := newTestContext(t)
	s := newTestStore(t)
	rso := defaultRootOpts(s.Root)
	ro := defaultCliOpts()

	for _, f := range []v1.File{
		{Path: seedFileInHTTPServer(t, "x.rpm", "rpm"), Name: "el9/x.rpm"},
		{Path: seedFileInHTTPServer(t, "x.deb", "deb")},
		{Path: seedFileInHTTPServer(t, "y.deb", "deb"), Name: "a/b/y.deb"},
		{Path: seedFileInHTTPServer(t, "z.rpm", "rpm"), Name: "repodata/z.rpm"},
		{Path: seedFileInHTTPServer(t, "w.deb", "deb"), Name: "dists/w.deb"},
		{Path: seedFileInHTTPServer(t, "notes.txt", "notes"), Name: "el9/notes.txt"},
	} {
		if err := storeFile(ctx, s, f, ro, rso); err != nil {
			t.Fatalf("storeFile %s: %v", f.Path, err)
		}
	}

	root := t.TempDir()
	for run := 1; run <= 2; run++ {
		// serve fileserver copies the store into the directory on every start, then prepares the repodata
		if err := CopyCmd(ctx, &flags.CopyOpts{StoreRootOpts: &flags.StoreRootOpts{}}, s, "directory://"+root, withoutAudit(ro)); err != nil {
			t.Fatalf("run %d CopyCmd: %v", run, err)
		}
		if err := prepareRepodata(ctx, s, root); err != nil {
			t.Fatalf("run %d prepareRepodata: %v", run, err)
		}

		for _, p := range []string{"rpms/el9/x.rpm", "debs/x.deb", "debs/a/b/y.deb", "repodata/z.rpm", "dists/w.deb", "el9/notes.txt"} {
			if _, err := os.Stat(filepath.Join(root, p)); err != nil {
				t.Errorf("run %d: expected [%s]: %v", run, p, err)
			}
		}
		for _, p := range []string{"el9/x.rpm", "x.deb", "a", "rpms/el9/repodata", "debs/dists"} {
			if _, err := os.Stat(filepath.Join(root, p)); !os.IsNotExist(err) {
				t.Errorf("run %d: expected [%s] to be gone, got %v", run, p, err)
			}
		}
	}
}

func TestRemoveEmptyParents(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "a", "b", "c"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a", "keep.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}

	removeEmptyParents(root, filepath.Join(root, "a", "b", "c"))
	if _, err := os.Stat(filepath.Join(root, "a", "b")); !os.IsNotExist(err) {
		t.Errorf("expected a/b to be removed, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "a", "keep.txt")); err != nil {
		t.Errorf("expected a/keep.txt to stay: %v", err)
	}

	// never removes rootDir or anything outside it
	removeEmptyParents(root, root)
	removeEmptyParents(filepath.Join(root, "a"), filepath.Dir(root))
	if _, err := os.Stat(root); err != nil {
		t.Errorf("expected rootDir to stay: %v", err)
	}
}
