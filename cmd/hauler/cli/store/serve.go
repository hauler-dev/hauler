package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/distribution/distribution/v3/configuration"
	_ "github.com/distribution/distribution/v3/registry/auth/htpasswd"
	_ "github.com/distribution/distribution/v3/registry/auth/silly"
	_ "github.com/distribution/distribution/v3/registry/auth/token"
	_ "github.com/distribution/distribution/v3/registry/storage/driver/base"
	_ "github.com/distribution/distribution/v3/registry/storage/driver/filesystem"
	_ "github.com/distribution/distribution/v3/registry/storage/driver/inmemory"
	_ "github.com/distribution/distribution/v3/registry/storage/driver/middleware/redirect"
	_ "github.com/distribution/distribution/v3/registry/storage/driver/middleware/rewrite"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"gopkg.in/yaml.v3"

	"hauler.dev/go/hauler/v2/internal/flags"
	"hauler.dev/go/hauler/v2/internal/repodata"
	"hauler.dev/go/hauler/v2/internal/server"
	gitartifact "hauler.dev/go/hauler/v2/pkg/artifacts/git"
	"hauler.dev/go/hauler/v2/pkg/audit"
	"hauler.dev/go/hauler/v2/pkg/consts"
	"hauler.dev/go/hauler/v2/pkg/log"
	"hauler.dev/go/hauler/v2/pkg/reference"
	"hauler.dev/go/hauler/v2/pkg/store"
)

func validateStoreExists(s *store.Layout) error {
	indexPath := filepath.Join(s.Root, "index.json")

	_, err := os.Stat(indexPath)
	if err == nil {
		return nil
	}

	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf(
			"no store found at [%s]\n  ↳ does the hauler store exist? (verify with `hauler store info`)",
			s.Root,
		)
	}

	return fmt.Errorf(
		"unable to access store at [%s]: %w",
		s.Root,
		err,
	)
}

// storeEmpty reports whether the store holds no artifacts at all.
func storeEmpty(s *store.Layout) (bool, error) {
	empty := true
	err := s.Walk(func(string, ocispec.Descriptor) error {
		empty = false
		return nil
	})
	return empty, err
}

// dirEmpty reports whether dir has nothing in it, counting a missing dir as empty.
func dirEmpty(dir string) bool {
	entries, err := os.ReadDir(dir)
	return errors.Is(err, fs.ErrNotExist) || (err == nil && len(entries) == 0)
}

// serverAddr returns the listen address of a fileserver or git server
func serverAddr(srv server.Server) string {
	if hs, ok := srv.(*http.Server); ok {
		return hs.Addr
	}
	return ""
}

func loadConfig(filename string) (*configuration.Configuration, error) {
	f, err := os.Open(filename)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	return configuration.Parse(f)
}

func DefaultRegistryConfig(o *flags.ServeRegistryOpts, rso *flags.StoreRootOpts, ro *flags.CliRootOpts) *configuration.Configuration {
	cfg := &configuration.Configuration{
		Version: "0.1",
		Storage: configuration.Storage{
			"cache":      configuration.Parameters{"blobdescriptor": "inmemory"},
			"filesystem": configuration.Parameters{"rootdirectory": o.RootDir},
			"maintenance": configuration.Parameters{
				"readonly": map[any]any{"enabled": o.ReadOnly},
			},
		},
	}

	if o.TLSCert != "" && o.TLSKey != "" {
		cfg.HTTP.TLS.Certificate = o.TLSCert
		cfg.HTTP.TLS.Key = o.TLSKey
	}

	if o.BasicAuth != "" {
		cfg.Auth = configuration.Auth{
			"htpasswd": configuration.Parameters{
				"realm": o.BasicAuthRealm,
				"path":  o.BasicAuth,
			},
		}
	}

	cfg.HTTP.Addr = fmt.Sprintf(":%d", o.Port)
	cfg.HTTP.Headers = http.Header{
		"X-Content-Type-Options": []string{"nosniff"},
	}

	cfg.Log.Level = configuration.Loglevel(ro.LogLevel)
	cfg.Validation.Manifests.URLs.Allow = []string{".+"}

	// configuration.Parse applies these defaults when the config comes from
	// YAML, but they are left as zero-values when the struct is built by
	// hand, as we do here. A zero Catalog.MaxEntries makes GET /v2/_catalog
	// always return an empty repository list, so set both explicitly.
	cfg.Catalog.MaxEntries = consts.DefaultRegistryCatalogMaxEntries
	cfg.Tags.MaxTags = consts.DefaultRegistryTagsMaxEntries

	return cfg
}

func ServeRegistryCmd(ctx context.Context, o *flags.ServeRegistryOpts, s *store.Layout, rso *flags.StoreRootOpts, ro *flags.CliRootOpts) error {
	l := log.FromContext(ctx)

	if err := validateStoreExists(s); err != nil {
		return err
	}

	tr := server.NewTempRegistry(ctx, o.RootDir)
	if err := tr.Start(); err != nil {
		return err
	}

	opts := &flags.CopyOpts{StoreRootOpts: rso, PlainHTTP: true}
	if err := CopyCmd(ctx, opts, s, "registry://"+tr.Registry(), withoutAudit(ro)); err != nil {
		return err
	}

	tr.Close()

	// an empty store still serves, the same as fileserver and git
	empty, err := storeEmpty(s)
	if err != nil {
		return err
	}
	if empty {
		l.Warnf("no artifacts found in the store... add some with `hauler store add` or `hauler store sync`")
	}

	cfg := DefaultRegistryConfig(o, rso, ro)
	if o.ConfigFile != "" {
		ucfg, err := loadConfig(o.ConfigFile)
		if err != nil {
			return err
		}
		cfg = ucfg
	} else if o.BasicAuth != "" {
		l.Infof("using basic auth via htpasswd file [%s] (realm [%s])", o.BasicAuth, o.BasicAuthRealm)
	}

	l.Infof("starting registry on port [%d]", o.Port)

	yamlConfig, err := yaml.Marshal(cfg)
	if err != nil {
		l.Errorf("failed to validate/output registry configuration: %v", err)
	} else {
		l.Infof("using registry configuration... \n%s", strings.TrimSpace(string(yamlConfig)))
	}

	l.Debugf("detailed registry configuration: %+v", cfg)

	r, err := server.NewRegistry(ctx, cfg)
	if err != nil {
		return err
	}

	if cfg.HTTP.Debug.Addr != "" {
		l.Infof("starting debug server on address [%s]", cfg.HTTP.Debug.Addr)
		if cfg.HTTP.Debug.Prometheus.Enabled {
			path := cfg.HTTP.Debug.Prometheus.Path
			if path == "" {
				path = "/metrics"
			}
			l.Infof("providing prometheus metrics on [%s]", path)
		}
	}
	server.ConfigureDebugServer(cfg)

	audit.Write(ctx, ro, rso, audit.Entry{
		StoreID:   s.StoreID,
		Store:     s.Root,
		Command:   "store serve registry",
		Reference: cfg.HTTP.Addr,
	}, map[string]any{"config": o.ConfigFile, "basic-auth": o.BasicAuth != "", "tls": cfg.HTTP.TLS.Certificate != ""})

	if err = r.ListenAndServe(); err != nil {
		return err
	}

	return nil
}

func ServeFilesCmd(ctx context.Context, o *flags.ServeFilesOpts, s *store.Layout, ro *flags.CliRootOpts) error {
	l := log.FromContext(ctx)

	if err := validateStoreExists(s); err != nil {
		return err
	}

	opts := &flags.CopyOpts{StoreRootOpts: &flags.StoreRootOpts{}}
	if err := CopyCmd(ctx, opts, s, "directory://"+o.RootDir, withoutAudit(ro)); err != nil {
		return err
	}

	// an empty store still serves, the same as registry and git
	if dirEmpty(o.RootDir) {
		l.Warnf("no files, charts, or directories found in the store... add some with `hauler store add` or `hauler store sync`")
	}

	if o.GenerateRepodata {
		if err := prepareRepodata(ctx, s, o.RootDir); err != nil {
			return err
		}
	}

	f, err := server.NewFile(ctx, *o)
	if err != nil {
		return err
	}

	if o.BasicAuth != "" {
		l.Infof("using basic auth via htpasswd file [%s] (realm [%s])", o.BasicAuth, o.BasicAuthRealm)
	}

	audit.Write(ctx, ro, o.StoreRootOpts, audit.Entry{
		StoreID:   s.StoreID,
		Store:     s.Root,
		Command:   "store serve fileserver",
		Reference: serverAddr(f),
	}, map[string]any{"basic-auth": o.BasicAuth != "", "tls": o.TLSCert != "" && o.TLSKey != "", "generate-repodata": o.GenerateRepodata})

	if o.TLSCert != "" && o.TLSKey != "" {
		l.Infof("starting file server with tls on port [%d]", o.Port)
		if err := f.ListenAndServeTLS(o.TLSCert, o.TLSKey); err != nil {
			return err
		}
	} else {
		l.Infof("starting file server on port [%d]", o.Port)
		if err := f.ListenAndServe(); err != nil {
			return err
		}
	}

	return nil
}

func ServeGitCmd(ctx context.Context, o *flags.ServeGitOpts, s *store.Layout, ro *flags.CliRootOpts) error {
	l := log.FromContext(ctx)

	if err := validateStoreExists(s); err != nil {
		return err
	}

	repos, err := extractGitRepos(ctx, s, o.RootDir, ro)
	if err != nil {
		return err
	}
	// an empty store still serves, the same as registry and fileserver
	if len(repos) == 0 {
		l.Warnf("no git repositories found in the store... add some with `hauler store add` or `hauler store sync`")
	} else {
		l.Infof("found [%d] git repository(s) in the store", len(repos))
	}

	g, err := server.NewGit(ctx, *o, repos)
	if err != nil {
		return err
	}

	if o.BasicAuth != "" {
		l.Infof("using basic auth via htpasswd file [%s] (realm [%s])", o.BasicAuth, o.BasicAuthRealm)
	}

	audit.Write(ctx, ro, o.StoreRootOpts, audit.Entry{
		StoreID:   s.StoreID,
		Store:     s.Root,
		Command:   "store serve git",
		Reference: serverAddr(g),
	}, map[string]any{"basic-auth": o.BasicAuth != "", "tls": o.TLSCert != "" && o.TLSKey != ""})

	if o.TLSCert != "" && o.TLSKey != "" {
		l.Infof("starting git server with tls on port [%d]", o.Port)
		if err := g.ListenAndServeTLS(o.TLSCert, o.TLSKey); err != nil {
			return err
		}
	} else {
		l.Infof("starting git server on port [%d]", o.Port)
		if err := g.ListenAndServe(); err != nil {
			return err
		}
	}

	return nil
}

// extractGitRepos extracts every git artifact into rootDir through the same directory copy fileserver uses, and returns the name -> directory map NewGit needs to serve them.
func extractGitRepos(ctx context.Context, s *store.Layout, rootDir string, ro *flags.CliRootOpts) (map[string]string, error) {
	if err := CopyCmd(ctx, &flags.CopyOpts{StoreRootOpts: &flags.StoreRootOpts{}, TypeFilter: "git"}, s, "directory://"+rootDir, withoutAudit(ro)); err != nil {
		return nil, err
	}

	repos := map[string]string{}
	err := s.Walk(func(_ string, desc ocispec.Descriptor) error {
		// Walk yields synthetic composite keys too (e.g. "<ref>-<kind>" for cosign referrer bookkeeping), so skip anything without a proper ref name, same as CreateManifestCmd.
		refName, ok := desc.Annotations[ocispec.AnnotationRefName]
		if !ok {
			return nil
		}
		if kind := desc.Annotations[consts.KindAnnotationName]; kind != "" {
			if _, isCosignArtifact := consts.SigKindExt(kind); isCosignArtifact || strings.HasPrefix(kind, consts.KindAnnotationReferrers) {
				return nil
			}
		}

		rc, err := s.Fetch(ctx, desc)
		if err != nil {
			return nil
		}
		defer rc.Close()

		var m ocispec.Manifest
		if err := json.NewDecoder(rc).Decode(&m); err != nil || m.Config.MediaType != consts.GitRepoConfigMediaType || len(m.Layers) == 0 {
			return nil
		}

		ref, err := reference.ParseReference(refName)
		if err != nil {
			return nil
		}
		name := strings.TrimPrefix(ref.Context().RepositoryStr(), consts.DefaultNamespace+"/")
		// A store loaded from elsewhere can carry any name, and it becomes a URL path, so never serve one that resolves outside rootDir.
		if err := gitartifact.ValidateName(name); err != nil {
			log.FromContext(ctx).Warnf("skipping git repository [%s]: %v", refName, err)
			return nil
		}

		// The directory copy extracts each repo under its layer title, which `store add git` sets to the same name.
		repos[name] = filepath.Join(rootDir, m.Layers[0].Annotations[ocispec.AnnotationTitle])
		return nil
	})

	return repos, err
}

// prepareRepodata moves each rpm and deb in the store from where the fileserver copy wrote it into rpms/ or debs/, keeping the folders in its name, then generates an rpm repo for each folder and an apt suite for each folder.
func prepareRepodata(ctx context.Context, s *store.Layout, rootDir string) error {
	l := log.FromContext(ctx)

	titles, err := packageTitles(ctx, s)
	if err != nil {
		return err
	}
	if len(titles) == 0 {
		l.Warnf("no rpm or deb packages found in the store... skipping repodata")
		return nil
	}

	rpmRepos := map[string]bool{}
	debSuites := map[string][]string{}
	for _, title := range titles {
		dest, repo, err := repodata.PackagePath(title)
		if err != nil {
			l.Warnf("failed to move package [%s]: %v... skipping...", title, err)
			continue
		}
		src := filepath.Join(rootDir, filepath.FromSlash(title))
		dst := filepath.Join(rootDir, filepath.FromSlash(dest))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return fmt.Errorf("failed to create directory for package [%s]: %w", title, err)
		}
		if err := os.Rename(src, dst); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				l.Warnf("failed to move package [%s]... not found in the fileserver directory... skipping...", title)
				continue
			}
			return fmt.Errorf("failed to move package [%s]: %w", title, err)
		}
		removeEmptyParents(rootDir, filepath.Dir(src))

		if repodata.PackageType(title) == "rpm" {
			rpmRepos[repo] = true
		} else if pkgDir := path.Dir(path.Clean(title)); !slices.Contains(debSuites[repo], pkgDir) {
			debSuites[repo] = append(debSuites[repo], pkgDir)
		}
	}

	for _, repo := range slices.Sorted(maps.Keys(rpmRepos)) {
		count, err := repodata.GenerateRPMRepo(ctx, filepath.Join(rootDir, filepath.FromSlash(repo)))
		if err != nil {
			return fmt.Errorf("failed to generate rpm repodata for [%s]: %w", repo, err)
		}
		if count == 0 {
			l.Warnf("no readable rpm packages in [%s]... skipping repodata...", repo)
			continue
		}
		l.Infof("generated rpm repodata for [%d] package(s) in [%s]", count, repo)
	}
	for _, suite := range slices.Sorted(maps.Keys(debSuites)) {
		count, err := repodata.GenerateDebRepo(ctx, filepath.Join(rootDir, "debs"), suite, debSuites[suite]...)
		if err != nil {
			return fmt.Errorf("failed to generate deb repodata for suite [%s]: %w", suite, err)
		}
		if count == 0 {
			l.Warnf("no readable deb packages in [debs] suite [%s]... skipping repodata...", suite)
			continue
		}
		l.Infof("generated deb repodata for [%d] package(s) in [debs] suite [%s]", count, suite)
	}

	return nil
}

// removeEmptyParents removes the folders a moved package left empty, stopping at the first one that isn't empty or at rootDir
func removeEmptyParents(rootDir, dir string) {
	for {
		rel, err := filepath.Rel(rootDir, dir)
		if err != nil || rel == "." || !filepath.IsLocal(rel) {
			return
		}
		if err := os.Remove(dir); err != nil {
			return
		}
		dir = filepath.Dir(dir)
	}
}

// packageTitles lists the rpm and deb files in the store by the path the fileserver copy writes them to, using the same type check as store info.
func packageTitles(ctx context.Context, s *store.Layout) ([]string, error) {
	titles := map[string]bool{}
	err := s.Walk(func(_ string, desc ocispec.Descriptor) error {
		if _, ok := desc.Annotations[ocispec.AnnotationRefName]; !ok {
			return nil
		}

		rc, err := s.Fetch(ctx, desc)
		if err != nil {
			return nil
		}
		defer rc.Close()

		var m ocispec.Manifest
		if err := json.NewDecoder(rc).Decode(&m); err != nil || len(m.Layers) == 0 {
			return nil
		}
		if ctype := resolveCtype(desc, m); ctype == "rpm" || ctype == "deb" {
			titles[m.Layers[0].Annotations[ocispec.AnnotationTitle]] = true
		}
		return nil
	})

	return slices.Sorted(maps.Keys(titles)), err
}
