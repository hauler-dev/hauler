package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dustin/go-humanize"
	goname "github.com/google/go-containerregistry/pkg/name"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sync/errgroup"
	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/chart/common"
	commonutil "helm.sh/helm/v4/pkg/chart/common/util"
	helmchart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	"helm.sh/helm/v4/pkg/chart/v2/util"
	"helm.sh/helm/v4/pkg/engine"
	"k8s.io/apimachinery/pkg/util/yaml"

	"hauler.dev/go/hauler/v2/internal/flags"
	v1 "hauler.dev/go/hauler/v2/pkg/apis/hauler.cattle.io/v1"
	"hauler.dev/go/hauler/v2/pkg/archives"
	"hauler.dev/go/hauler/v2/pkg/artifacts/chart"
	"hauler.dev/go/hauler/v2/pkg/artifacts/directory"
	"hauler.dev/go/hauler/v2/pkg/artifacts/file"
	gitartifact "hauler.dev/go/hauler/v2/pkg/artifacts/git"
	"hauler.dev/go/hauler/v2/pkg/audit"
	"hauler.dev/go/hauler/v2/pkg/consts"
	"hauler.dev/go/hauler/v2/pkg/cosign"
	"hauler.dev/go/hauler/v2/pkg/getter"
	"hauler.dev/go/hauler/v2/pkg/log"
	"hauler.dev/go/hauler/v2/pkg/reference"
	"hauler.dev/go/hauler/v2/pkg/retry"
	"hauler.dev/go/hauler/v2/pkg/store"
)

func AddFileCmd(ctx context.Context, o *flags.AddFileOpts, s *store.Layout, reference string, ro *flags.CliRootOpts) error {
	l := log.FromContext(ctx)

	// content.OCI's per-artifact index.json write only fsyncs once per
	// indexCheckpointInterval (30s); the rest land in page cache. A single
	// `store add file` can therefore return success without its index entry
	// being durable, e.g. if a prior add against this store checkpointed
	// recently enough that this run's write falls inside the window. Force
	// one full fsync at the end so every `store add` subcommand leaves the
	// store durable, matching SyncCmd's trailing SaveIndex().
	defer func() {
		if err := s.OCI.SaveIndex(); err != nil {
			l.Warnf("failed to save index durably after adding file: %v", err)
		}
	}()

	cfg := v1.File{
		Path:                  reference,
		CaFile:                o.CaFile,
		InsecureSkipTLSVerify: o.InsecureSkipTLSVerify,
	}
	if len(o.Name) > 0 {
		cfg.Name = o.Name
	}

	l.Infof("adding file [%s] to the store", audit.SanitizeURL(reference))

	return storeFile(ctx, s, cfg, ro, o.StoreRootOpts)
}

func storeFile(ctx context.Context, s *store.Layout, fi v1.File, ro *flags.CliRootOpts, rso *flags.StoreRootOpts) error {
	start := time.Now()
	ignoreErrors := flags.ShouldIgnoreErrors(ro)

	// Never log credentials or a presigned URL's query string embedded in a remote file's URL.
	display := audit.SanitizeURL(fi.Path)

	if err := ctx.Err(); err != nil {
		log.BaseFromContext(ctx).Debugf("skipping file [%s]: %v", display, err)
		return err
	}

	copts := getter.ClientOptions{
		NameOverride:          fi.Name,
		InsecureSkipTLSVerify: fi.InsecureSkipTLSVerify,
		CAFile:                fi.CaFile,
		// Only used when Path is a local directory, which is stored as a single archive in the format its name implies.
		ArchiveFormat: archives.FormatFromName(fi.Name),
	}

	f := file.NewFile(fi.Path, file.WithClient(getter.NewClient(copts)), file.WithContext(ctx))
	ref, err := reference.NewTagged(f.Name(fi.Path), consts.DefaultTag)
	if err != nil {
		if ignoreErrors {
			log.BaseFromContext(ctx).Warnf("unable to derive a store reference for file [%s]: %v... skipping...", display, err)
			return nil
		}
		log.BaseFromContext(ctx).Errorf("unable to derive a store reference for file [%s]: %v", display, err)
		return err
	}

	log.BaseFromContext(ctx).Debugf("adding file [%s] to the store as [%s]", display, ref.Name())

	// A fresh store.ImageStats is built inside the closure per attempt, same as storeImage.
	var desc ocispec.Descriptor
	var stats *store.ImageStats
	err = retry.Operation(ctx, rso, ro, func() error {
		attemptStats := &store.ImageStats{}
		var addErr error
		desc, addErr = s.AddArtifact(store.WithImageStats(ctx, attemptStats), f, ref.Name())
		if addErr == nil {
			stats = attemptStats
		}
		return addErr
	})
	if err != nil {
		if ignoreErrors {
			log.BaseFromContext(ctx).Warnf("unable to add file [%s] to store: %v... skipping...", display, err)
			return nil
		} else if errors.Is(err, context.Canceled) {
			// Under errgroup.WithContext fail-fast (runFileJobs), one real
			// failure cancels every other in-flight file's context -- see
			// storeImage's identical branch for the full rationale.
			log.BaseFromContext(ctx).Debugf("unable to add file [%s] to store: %v", display, err)
			return err
		} else {
			log.BaseFromContext(ctx).Errorf("unable to add file [%s] to store: %v", display, err)
			return err
		}
	}

	resolvedPath := getter.StripCredentials(fi.Path)
	if !strings.HasPrefix(fi.Path, "http://") && !strings.HasPrefix(fi.Path, "https://") {
		if abs, err := filepath.Abs(fi.Path); err == nil {
			resolvedPath = abs
		}
	}

	// Preserve the original source (a URL for remote files, an absolute path for
	// local ones) so `store create manifest` can recover it later; nothing else in
	// the store retains it.
	desc.Annotations[consts.OriginalRefAnnotation] = resolvedPath
	if err := s.OCI.AddIndex(desc); err != nil {
		return err
	}

	audit.Write(ctx, ro, rso, audit.Entry{
		StoreID:           s.StoreID,
		Store:             s.Root,
		Type:              "file",
		Command:           "store add file",
		Args:              []string{audit.SanitizeURL(fi.Path)},
		Reference:         audit.SanitizeURL(resolvedPath),
		PortableReference: audit.ShortFileRef(fi.Path),
		Digest:            desc.Digest.String(),
	}, map[string]any{
		"name": fi.Name,
	})

	log.BaseFromContext(ctx).Infof("%s", formatAddedLine(ref.Name(), stats, time.Since(start)))

	return nil
}

// AddDirectoryCmd stores a local directory tree as a directory artifact that extracts back into the same tree.
func AddDirectoryCmd(ctx context.Context, o *flags.AddDirectoryOpts, s *store.Layout, path string, ro *flags.CliRootOpts) error {
	l := log.FromContext(ctx)

	defer func() {
		if err := s.OCI.SaveIndex(); err != nil {
			l.Warnf("failed to save index durably after adding directory: %v", err)
		}
	}()

	l.Infof("adding directory [%s] to the store", path)

	return storeDirectory(ctx, s, v1.Directory{Path: path, Name: o.Name}, ro, o.StoreRootOpts)
}

func storeDirectory(ctx context.Context, s *store.Layout, di v1.Directory, ro *flags.CliRootOpts, rso *flags.StoreRootOpts) error {
	start := time.Now()
	ignoreErrors := flags.ShouldIgnoreErrors(ro)

	if err := ctx.Err(); err != nil {
		log.BaseFromContext(ctx).Debugf("skipping directory [%s]: %v", di.Path, err)
		return err
	}

	d, err := directory.NewDirectory(di.Path, directory.WithClient(getter.NewClient(getter.ClientOptions{NameOverride: di.Name})), directory.WithContext(ctx))
	if err != nil {
		if ignoreErrors {
			log.BaseFromContext(ctx).Warnf("unable to add directory [%s]: %v... skipping...", di.Path, err)
			return nil
		}
		log.BaseFromContext(ctx).Errorf("unable to add directory [%s]: %v", di.Path, err)
		return err
	}

	ref, err := reference.NewTagged(d.Name(di.Path), consts.DefaultTag)
	if err != nil {
		if ignoreErrors {
			log.BaseFromContext(ctx).Warnf("unable to derive a store reference for directory [%s]: %v... skipping...", di.Path, err)
			return nil
		}
		log.BaseFromContext(ctx).Errorf("unable to derive a store reference for directory [%s]: %v", di.Path, err)
		return err
	}

	log.BaseFromContext(ctx).Debugf("adding directory [%s] to the store as [%s]", di.Path, ref.Name())

	// A fresh store.ImageStats is built inside the closure per attempt, same as storeFile.
	var desc ocispec.Descriptor
	var stats *store.ImageStats
	err = retry.Operation(ctx, rso, ro, func() error {
		attemptStats := &store.ImageStats{}
		var addErr error
		desc, addErr = s.AddArtifact(store.WithImageStats(ctx, attemptStats), d, ref.Name())
		if addErr == nil {
			stats = attemptStats
		}
		return addErr
	})
	if err != nil {
		if ignoreErrors {
			log.BaseFromContext(ctx).Warnf("unable to add directory [%s] to store: %v... skipping...", di.Path, err)
			return nil
		} else if errors.Is(err, context.Canceled) {
			// A sibling job's failure cancelled this one, see storeFile's identical branch.
			log.BaseFromContext(ctx).Debugf("unable to add directory [%s] to store: %v", di.Path, err)
			return err
		}
		log.BaseFromContext(ctx).Errorf("unable to add directory [%s] to store: %v", di.Path, err)
		return err
	}

	resolvedPath := di.Path
	if abs, err := filepath.Abs(di.Path); err == nil {
		resolvedPath = abs
	}
	desc.Annotations[consts.OriginalRefAnnotation] = resolvedPath
	if err := s.OCI.AddIndex(desc); err != nil {
		return err
	}

	audit.Write(ctx, ro, rso, audit.Entry{
		StoreID:           s.StoreID,
		Store:             s.Root,
		Type:              "directory",
		Command:           "store add directory",
		Args:              []string{audit.SanitizeURL(di.Path)},
		Reference:         audit.SanitizeURL(resolvedPath),
		PortableReference: audit.ShortFileRef(di.Path),
		Digest:            desc.Digest.String(),
	}, map[string]any{
		"name": di.Name,
	})

	log.BaseFromContext(ctx).Infof("%s", formatAddedLine(ref.Name(), stats, time.Since(start)))

	return nil
}

// AddGitCmd stores a git repository directory the same way AddFileCmd stores a directory, just tagged with consts.GitRepoConfigMediaType so `store serve git` can find it later.
func AddGitCmd(ctx context.Context, o *flags.AddGitOpts, s *store.Layout, path string, ro *flags.CliRootOpts) error {
	l := log.FromContext(ctx)

	defer func() {
		if err := s.OCI.SaveIndex(); err != nil {
			l.Warnf("failed to save index durably after adding git repository: %v", err)
		}
	}()

	start := time.Now()
	ignoreErrors := flags.ShouldIgnoreErrors(ro)

	// Never log or store credentials embedded in a clone URL.
	display := audit.SanitizeURL(path)

	if gitartifact.IsGitURL(path) {
		l.Infof("cloning [%s]", display)
	} else if gitartifact.IsNonBareRepo(path) {
		l.Infof("mirroring local working copy [%s] into a bare repository", display)
	}

	copts := getter.ClientOptions{
		NameOverride:          o.Name,
		InsecureSkipTLSVerify: o.InsecureSkipTLSVerify,
		CAFile:                o.CaFile,
	}

	g := gitartifact.NewGit(path,
		gitartifact.WithClient(getter.NewClient(copts)),
		gitartifact.WithContext(ctx),
		gitartifact.WithUsername(o.Username),
		gitartifact.WithPassword(o.Password),
		gitartifact.WithCertFile(o.CertFile),
		gitartifact.WithKeyFile(o.KeyFile),
		gitartifact.WithCaFile(o.CaFile),
		gitartifact.WithInsecureSkipTLSVerify(o.InsecureSkipTLSVerify),
		gitartifact.WithSSHKey(o.SSHKey),
	)
	defer func() {
		if err := g.Close(); err != nil {
			l.Warnf("failed to clean up git clone: %v", err)
		}
	}()

	if err := gitartifact.ValidateName(g.Name(path)); err != nil {
		if ignoreErrors {
			l.Warnf("unable to add git repository [%s]: %v... skipping...", display, err)
			return nil
		}
		return err
	}

	ref, err := reference.NewTagged(g.Name(path), consts.DefaultTag)
	if err != nil {
		if ignoreErrors {
			l.Warnf("unable to derive a store reference for git repository [%s]: %v... skipping...", display, err)
			return nil
		}
		return err
	}

	l.Infof("adding git repository [%s] to the store", display)

	// A fresh store.ImageStats is built inside the closure per attempt, same as storeFile.
	var desc ocispec.Descriptor
	var stats *store.ImageStats
	err = retry.Operation(ctx, o.StoreRootOpts, ro, func() error {
		attemptStats := &store.ImageStats{}
		var addErr error
		desc, addErr = s.AddArtifact(store.WithImageStats(ctx, attemptStats), g, ref.Name())
		if addErr == nil {
			stats = attemptStats
		}
		return addErr
	})
	if err != nil {
		if ignoreErrors {
			l.Warnf("unable to add git repository [%s] to store: %v... skipping...", display, err)
			return nil
		}
		return err
	}

	resolvedPath := display
	if !gitartifact.IsGitURL(path) {
		if abs, err := filepath.Abs(path); err == nil {
			resolvedPath = abs
		}
	}
	desc.Annotations[consts.OriginalRefAnnotation] = resolvedPath
	if err := s.OCI.AddIndex(desc); err != nil {
		return err
	}

	audit.Write(ctx, ro, o.StoreRootOpts, audit.Entry{
		StoreID:           s.StoreID,
		Store:             s.Root,
		Type:              "git",
		Command:           "store add git",
		Args:              []string{audit.SanitizeURL(path)},
		Reference:         audit.SanitizeURL(resolvedPath),
		PortableReference: audit.ShortFileRef(path),
		Digest:            desc.Digest.String(),
	}, nil)

	l.Infof("%s", formatAddedLine(ref.Name(), stats, time.Since(start)))

	return nil
}

func AddImageCmd(ctx context.Context, o *flags.AddImageOpts, s *store.Layout, reference string, rso *flags.StoreRootOpts, ro *flags.CliRootOpts) error {
	l := log.FromContext(ctx)

	// AddImage's per-artifact AddIndex calls (base image, then one per
	// discovered cosign signature/attestation/SBOM/referrer) funnel through
	// content.OCI's 30-second durable checkpoint, so only the very first
	// call on a fresh store is fsync'd "for free" -- every call after that,
	// including the final one, may land only in page cache. Force one full
	// fsync at the end so `store add image` always ends durable, matching
	// SyncCmd's trailing SaveIndex(). Blobs are unaffected: writeBlobOnce
	// always fsyncs; only index.json entries are at risk.
	defer func() {
		if err := s.OCI.SaveIndex(); err != nil {
			l.Warnf("failed to save index durably after adding image: %v", err)
		}
	}()

	cfg := v1.Image{
		Name:                         reference,
		Key:                          o.Key,
		Tlog:                         o.Tlog,
		CertIdentity:                 o.CertIdentity,
		CertIdentityRegexp:           o.CertIdentityRegexp,
		CertOidcIssuer:               o.CertOidcIssuer,
		CertOidcIssuerRegexp:         o.CertOidcIssuerRegexp,
		CertGithubWorkflowRepository: o.CertGithubWorkflowRepository,
		Platform:                     o.Platform,
		Rewrite:                      o.Rewrite,
		ExcludeExtras:                o.ExcludeExtras,
		Local:                        o.Local,
		CaFile:                       o.CaFile,
		InsecureSkipTLSVerify:        o.InsecureSkipTLSVerify,
	}

	if o.Local {
		if o.Key != "" || o.CertIdentity != "" || o.CertIdentityRegexp != "" {
			return fmt.Errorf("--local cannot be combined with cosign verification flags (--key, --certificate-identity, --certificate-identity-regexp): signatures are not available from the Docker daemon")
		}
		if o.Platform != "" {
			l.Warnf("--platform is ignored when --local is set: the Docker daemon stores only the host platform image")
		}
		l.Infof("adding image [%s] from local Docker daemon to the store", cfg.Name)
		return storeLocalImage(ctx, s, cfg, rso, ro, o.Rewrite)
	}

	pinnedDigest, err := verifyAddImage(ctx, o, cfg.Name, rso, ro)
	if err != nil {
		// Semantics and log shape mirror store sync's per-job rule; see
		// logVerifyFailure's doc.
		if propagate := logVerifyFailure(l, cfg.Name, err, flags.ShouldIgnoreErrors(ro)); propagate {
			return err
		}
	}

	l.Infof("adding image [%s] to the store", cfg.Name)

	// verified is true only when verification was both requested and
	// succeeded: err is nil on success and non-nil on a failure that fell
	// through to here under --ignore-errors, so err == nil already rules out
	// the failed-but-stored-anyway case without checking ignoreErrors again.
	verified := err == nil && !addImageVerifyConfig(o).Empty()
	return storeImage(ctx, s, cfg, o.Platform, o.ExcludeExtras, rso, ro, o.Rewrite, pinnedDigest, verified)
}

// addImageVerifyConfig collapses o's verification flags into a cosign.Config,
// which is empty exactly when the invocation asked for no verification.
//
// The branch mirrors the key-then-keyless precedence `store add image` has
// always applied rather than forwarding whatever flags happen to be set: a key
// wins and the identity flags are ignored. cosign.Config.validate rejects that
// pairing outright, so building the Config from the raw flags would turn an
// invocation that works today into a hard error. imageJob.verifyConfig makes
// the same choice for `store sync`.
func addImageVerifyConfig(o *flags.AddImageOpts) cosign.Config {
	switch {
	case o.Key != "":
		return cosign.Config{Key: o.Key, Tlog: o.Tlog, InsecureSkipTLSVerify: o.InsecureSkipTLSVerify, CaFile: o.CaFile}
	case o.CertIdentityRegexp != "" || o.CertIdentity != "":
		return cosign.Config{
			CertIdentity:                 o.CertIdentity,
			CertIdentityRegexp:           o.CertIdentityRegexp,
			CertOidcIssuer:               o.CertOidcIssuer,
			CertOidcIssuerRegexp:         o.CertOidcIssuerRegexp,
			CertGithubWorkflowRepository: o.CertGithubWorkflowRepository,
			InsecureSkipTLSVerify:        o.InsecureSkipTLSVerify,
			CaFile:                       o.CaFile,
		}
	default:
		return cosign.Config{}
	}
}

// verifyAddImage pins ref to a digest and verifies that exact digest, returning
// the digest for storeImage to fetch. An invocation that asked for no
// verification returns the empty digest, which leaves storeImage resolving the
// tag as before -- there is no window to close when nothing is checked, and an
// unconditional HEAD would add a round trip to the common unsigned case.
//
// Verifying the digest rather than the tag is the point: a tag verified and
// then re-resolved by storeImage can move between the two calls, so the bytes
// stored need not be the bytes checked. resolveAndVerify closes the same window
// for `store sync`.
//
// The two post-pin failure branches (cosign.NewVerifier, v.Verify) return the
// pinned digest alongside the error rather than "": under --ignore-errors
// AddImageCmd stores the image anyway, and it must store the exact bytes that
// were checked even though the check failed. The pre-pin branches (a bad
// reference, or the pin itself failing) have no digest to give back.
//
// One Verifier per call, built directly rather than through a cosign.Cache:
// there is exactly one image to check, so there is nothing to share it with.
//
// Every error it returns is a *verifyError, with the same stage strings
// resolveAndVerify uses for its equivalent branches, so logVerifyFailure
// reports add.go and sync.go failures in an identical shape.
func verifyAddImage(ctx context.Context, o *flags.AddImageOpts, ref string, rso *flags.StoreRootOpts, ro *flags.CliRootOpts) (string, error) {
	l := log.FromContext(ctx)

	cfg := addImageVerifyConfig(o)
	if cfg.Empty() {
		return "", nil
	}
	// goname used in add so references such as 'add image nginx' resolve to docker hub
	r, err := goname.ParseReference(ref)
	if err != nil {
		return "", &verifyError{stage: "unable to parse image reference", err: err}
	}

	pinned, err := pinDigest(ctx, r, rso, ro, o.InsecureSkipTLSVerify, o.CaFile)
	if err != nil {
		return "", &verifyError{stage: "unable to resolve image digest", err: err}
	}

	if cfg.Keyless() {
		l.Infof("verifying keyless signature for [%s]", ref)
	}

	v, err := cosign.NewVerifier(ctx, cfg, rso, ro)
	if err != nil {
		return pinned, &verifyError{stage: "unable to configure signature verification", err: err}
	}
	defer v.Close()

	if err := v.Verify(ctx, r.Context().Digest(pinned).Name()); err != nil {
		return pinned, &verifyError{stage: "signature verification failed", err: err}
	}

	if cfg.Keyless() {
		l.Infof("✓ keyless signature verified for image [%s]", ref)
	} else {
		l.Infof("✓ signature verified for image [%s]", ref)
	}
	return pinned, nil
}

func AddChartCmd(ctx context.Context, o *flags.AddChartOpts, s *store.Layout, chartName string, rso *flags.StoreRootOpts, ro *flags.CliRootOpts) error {

	l := log.FromContext(ctx)

	// Nothing in the chart path forces an fsync: every descriptor it adds --
	// the chart, its dependencies, and each discovered image -- lands through
	// content.OCI's 30-second durable checkpoint, so a whole run can return
	// success with index.json still only in page cache. This trailing
	// SaveIndex is what makes the run durable, matching SyncCmd's.
	defer func() {
		if err := s.OCI.SaveIndex(); err != nil {
			l.Warnf("failed to save index durably after adding chart: %v", err)
		}
	}()

	l.Infof("adding chart [%s] to the store", chartName)

	// The job owns its *action.ChartPathOptions rather than the caller's, so
	// the invariant every chartJob holds -- no two jobs share a pointee --
	// is true of dependency-derived jobs and this one alike.
	chartOpts := *o.ChartOpts
	opts := *o
	opts.ChartOpts = &chartOpts

	job := chartJob{
		cfg: v1.Chart{
			Name:    chartName,
			RepoURL: o.ChartOpts.RepoURL,
			Version: o.ChartOpts.Version,
		},
		opts:    opts,
		rewrite: o.Rewrite,
	}

	return runChartJobs(ctx, s, []chartJob{job}, o.Concurrency, rso, ro, newProgressRenderer(o.NoProgress, ro.LogLevel))
}

// formatAddedLine formats the completion line logged after an artifact is added, falling back to an elapsed-only line when stats is nil or has zero layers.
func formatAddedLine(ref string, stats *store.ImageStats, elapsed time.Duration) string {
	if stats != nil {
		if layers := stats.Layers.Load(); layers > 0 {
			unit := "layer"
			if layers != 1 {
				unit = "layers"
			}
			line := fmt.Sprintf("✓ added %s (%d %s, %s, %.1fs", ref, layers, unit, humanize.Bytes(uint64(stats.Bytes.Load())), elapsed.Seconds())
			written, cached := stats.Written.Load(), stats.Cached.Load()
			switch {
			case written > 0 && cached > 0:
				line += fmt.Sprintf(", %d fetched, %d cached", written, cached)
			case cached > 0:
				line += fmt.Sprintf(", %d cached", cached)
			case written > 0:
				line += fmt.Sprintf(", %d fetched", written)
			}
			return line + ")"
		}
	}
	return fmt.Sprintf("✓ added %s (%.1fs)", ref, elapsed.Seconds())
}

func storeLocalImage(ctx context.Context, s *store.Layout, i v1.Image, rso *flags.StoreRootOpts, ro *flags.CliRootOpts, rewrite string) error {
	l := log.FromContext(ctx)

	start := time.Now()
	ignoreErrors := flags.ShouldIgnoreErrors(ro)

	l.Debugf("resolving image [%s] from local Docker daemon (rewrite=%q)", i.Name, rewrite)

	// goname used in add so references such as 'add image nginx' resolve to docker hub
	r, err := goname.ParseReference(i.Name)
	if err != nil {
		if ignoreErrors {
			l.Warnf("unable to parse image [%s]: %v... skipping...", i.Name, err)
			return nil
		}
		l.Errorf("unable to parse image [%s]: %v", i.Name, err)
		return err
	}

	// Prevents rewrite from removing original source (not rewritten) if present in store
	restoreSource := func() error { return nil }
	if rewrite != "" {
		if restoreSource, err = preserveSourceEntries(ctx, s, r.Name(), imageSourceMatcher(r)); err != nil {
			return err
		}
	}

	localDigest, err := s.AddLocalImage(ctx, r.Name())
	if err != nil {
		if ignoreErrors {
			l.Warnf("unable to add image [%s] from Docker daemon to store: %v... skipping...", r.Name(), err)
			return nil
		}
		l.Errorf("unable to add image [%s] from Docker daemon to store: %v", r.Name(), err)
		return err
	}

	if rewrite != "" {
		rawRewrite := rewrite
		rewrite = strings.TrimPrefix(rewrite, "/")
		if !strings.Contains(rewrite, ":") {
			if tag, ok := r.(goname.Tag); ok {
				rewrite = rewrite + ":" + tag.TagStr()
			} else {
				return fmt.Errorf("cannot rewrite digest reference [%s] without an explicit tag in the rewrite", r.Name())
			}
		}
		newRef, err := goname.ParseReference(rewrite)
		if err != nil {
			return fmt.Errorf("unable to parse rewrite name [%s]: %w", rewrite, err)
		}
		if err := rewriteReference(ctx, s, r, newRef, rawRewrite); err != nil {
			return err
		}
		if err := restoreSource(); err != nil {
			return err
		}
	}

	audit.Write(ctx, ro, rso, audit.Entry{
		StoreID:   s.StoreID,
		Store:     s.Root,
		Type:      "image",
		Command:   "store add image",
		Args:      []string{i.Name},
		Reference: r.Name(),
		Digest:    localDigest,
	}, map[string]any{
		"verified": false,
		"local":    true,
		"rewrite":  rewrite,
	})

	l.Infof("%s", formatAddedLine(r.Name()+" from local Docker daemon", nil, time.Since(start)))
	return nil
}

// digestRefTag recovers the tag component of a "repo:tag@sha256:..." image
// reference. go-containerregistry parses such a string as a Digest, and
// Digest.Name()/Context() drop the tag entirely with no accessor to recover
// it, so this re-derives it from the "@"-delimited left half of the original
// input string. ok is false for a plain "repo@sha256:..." ref, which has no
// tag to recover and must be left on the digest-only path unchanged.
func digestRefTag(d goname.Digest) (goname.Tag, bool) {
	left, _, found := strings.Cut(d.String(), "@")
	if !found {
		return goname.Tag{}, false
	}

	// Mirror goname.NewTag's own repo-vs-host:port disambiguation: a colon
	// only introduces a tag if it appears after the last "/" (otherwise it's
	// part of a "host:port" registry authority with no tag at all).
	colonIdx := strings.LastIndex(left, ":")
	slashIdx := strings.LastIndex(left, "/")
	if colonIdx < 0 || colonIdx < slashIdx {
		return goname.Tag{}, false
	}

	tag, err := goname.NewTag(left)
	if err != nil {
		return goname.Tag{}, false
	}
	return tag, true
}

// storeImage fetches and stores image i. verified records whether
// verification was both requested and actually succeeded for the exact bytes
// being stored (pinnedDigest) -- callers compute it themselves rather than
// storeImage re-deriving it from i's verification fields, since under
// --ignore-errors those fields stay set even after a failed check and i alone
// can no longer distinguish "verified" from "verification requested."
func storeImage(ctx context.Context, s *store.Layout, i v1.Image, platform string, excludeExtras bool, rso *flags.StoreRootOpts, ro *flags.CliRootOpts, rewrite string, pinnedDigest string, verified bool) error {
	start := time.Now()
	ignoreErrors := flags.ShouldIgnoreErrors(ro)

	if err := ctx.Err(); err != nil {
		log.BaseFromContext(ctx).Debugf("skipping image [%s]: %v", i.Name, err)
		return err
	}

	insecureSkipTLSVerify := i.InsecureSkipTLSVerify
	caFile := i.CaFile

	log.BaseFromContext(ctx).Debugf("resolving image [%s] (verified=%t, platform=%q, excludeExtras=%t, insecureSkipTLSVerify=%t, caFile=%q, rewrite=%q, digest=%q)", i.Name, verified, platform, excludeExtras, insecureSkipTLSVerify, caFile, rewrite, pinnedDigest)

	// goname used in add so references such as 'add image nginx' resolve to docker hub
	r, err := goname.ParseReference(i.Name)
	if err != nil {
		if ignoreErrors {
			log.BaseFromContext(ctx).Warnf("unable to parse image [%s]: %v... skipping...", i.Name, err)
			return nil
		} else {
			log.BaseFromContext(ctx).Errorf("unable to parse image [%s]: %v", i.Name, err)
			return err
		}
	}

	// effectiveRef is what names the artifact in the store, everywhere below.
	// It's r itself except for "repo:tag@sha256:..." input: r parses as a
	// Digest there, and Digest.Name() silently drops the tag (see
	// digestRefTag), so without this the store would record the tag-less
	// digest form and the human-readable name the user asked for would be
	// lost. addPinnedDigest only gains a value here when the caller passed
	// none in -- resolveAndVerify/verifyAddImage already HEAD the same
	// digest ref before pinning, so an existing pin is left untouched.
	effectiveRef := r
	addPinnedDigest := pinnedDigest
	d, isDigest := r.(goname.Digest)
	if isDigest {
		if tag, ok := digestRefTag(d); ok {
			effectiveRef = tag
			if addPinnedDigest == "" {
				addPinnedDigest = d.DigestStr()
			}
		}
	}

	// A platform filter on a digest-pinned index would store only the
	// selected child while naming it by the index digest, and store copy
	// then pushes the child under its own digest -- the pinned digest is
	// never pullable from the target (#779). Only this layer can tell a
	// user-typed digest from a pin that resolveAndVerify/verifyAddImage
	// derived from a tag, and a verified tag with a platform must keep
	// working, so the check cannot move into AddImage.
	if isDigest && platform != "" {
		desc, headErr := headDescriptor(ctx, d, rso, ro, insecureSkipTLSVerify, caFile)
		switch {
		case headErr != nil && ignoreErrors:
			log.BaseFromContext(ctx).Warnf("unable to resolve digest-pinned image [%s]: %v... skipping...", i.Name, headErr)
			return nil
		case errors.Is(headErr, context.Canceled):
			log.BaseFromContext(ctx).Debugf("unable to resolve digest-pinned image [%s]: %v", i.Name, headErr)
			return headErr
		case headErr != nil:
			log.BaseFromContext(ctx).Errorf("unable to resolve digest-pinned image [%s]: %v", i.Name, headErr)
			return headErr
		}
		if desc.MediaType.IsIndex() {
			rejectErr := fmt.Errorf("platform %s cannot be applied to digest-pinned image %s: the pinned digest is a multi-platform index, and storing one platform would leave that digest unpullable. Remove the platform (flag, per-image field, or hauler.dev/platform annotation), or pin the platform-specific child digest instead", platform, i.Name)
			if ignoreErrors {
				log.BaseFromContext(ctx).Warnf("%v... skipping...", rejectErr)
				return nil
			}
			log.BaseFromContext(ctx).Errorf("%v", rejectErr)
			return rejectErr
		}
	}

	// A rewrite renames every entry under the source name, so remember what
	// was already stored there (an un-rewritten copy of this same image) and
	// put it back afterwards
	restoreSource := func() error { return nil }
	if rewrite != "" {
		if restoreSource, err = preserveSourceEntries(ctx, s, effectiveRef.Name(), imageSourceMatcher(effectiveRef)); err != nil {
			return err
		}
	}

	// fetch image along with any associated signatures and attestations.
	// A fresh store.ImageStats is built inside the closure on every attempt,
	// not once outside it, so a failed attempt's partial layer/byte counts
	// aren't left for a retry to accumulate on top of. Only a successful
	// attempt publishes its stats pointer to the outer variable, so
	// formatAddedLine below reports the attempt that actually succeeded.
	var imageDigest string
	var stats *store.ImageStats
	err = retry.Operation(ctx, rso, ro, func() error {
		attemptStats := &store.ImageStats{}
		var addErr error
		imageDigest, addErr = s.AddImage(store.WithImageStats(ctx, attemptStats), effectiveRef.Name(), platform, excludeExtras, addPinnedDigest, insecureSkipTLSVerify, caFile)
		if addErr == nil {
			stats = attemptStats
		}
		return addErr
	})
	if err != nil {
		if ignoreErrors {
			var raErr *store.RelatedArtifactError
			if errors.As(err, &raErr) {
				// The image itself already landed in the store before the
				// artifact probe failed; "unable to add image" would
				// misreport what's actually there.
				log.BaseFromContext(ctx).Warnf("image [%s] stored, but retrieving related artifacts failed: %v... continuing...", effectiveRef.Name(), err)
				return nil
			}
			log.BaseFromContext(ctx).Warnf("unable to add image [%s] to store: %v... skipping...", effectiveRef.Name(), err)
			return nil
		} else if errors.Is(err, context.Canceled) {
			// Under errgroup.WithContext fail-fast (runImageJobs), one real
			// failure cancels every other in-flight image's context. Logging
			// this at ERROR would produce N-1 alarming lines for something
			// that isn't the actual failure -- the real error is reported by
			// whichever job's storeImage call hit it first.
			log.BaseFromContext(ctx).Debugf("unable to add image [%s] to store: %v", effectiveRef.Name(), err)
			return err
		} else {
			log.BaseFromContext(ctx).Errorf("unable to add image [%s] to store: %v", effectiveRef.Name(), err)
			return err
		}
	}

	if rewrite != "" {
		rawRewrite := rewrite
		rewrite = strings.TrimPrefix(rewrite, "/")
		if !strings.Contains(rewrite, ":") {
			if tag, ok := effectiveRef.(goname.Tag); ok {
				rewrite = rewrite + ":" + tag.TagStr()
			} else {
				return fmt.Errorf("cannot rewrite digest reference [%s] without an explicit tag in the rewrite", effectiveRef.Name())
			}
		}
		// rename image name in store
		newRef, err := goname.ParseReference(rewrite)
		if err != nil {
			return fmt.Errorf("unable to parse rewrite name [%s]: %w", rewrite, err)
		}
		if err := rewriteReference(ctx, s, effectiveRef, newRef, rawRewrite); err != nil {
			return err
		}
		if err := restoreSource(); err != nil {
			return err
		}
	}

	audit.Write(ctx, ro, rso, audit.Entry{
		StoreID:   s.StoreID,
		Store:     s.Root,
		Type:      "image",
		Command:   "store add image",
		Args:      []string{i.Name},
		Reference: effectiveRef.Name(),
		Digest:    imageDigest,
	}, map[string]any{
		"verified":                               verified,
		"platform":                               platform,
		"key":                                    i.Key,
		"use-tlog-verify":                        i.Tlog,
		"certificate-identity":                   i.CertIdentity,
		"certificate-identity-regexp":            i.CertIdentityRegexp,
		"certificate-oidc-issuer":                i.CertOidcIssuer,
		"certificate-oidc-issuer-regexp":         i.CertOidcIssuerRegexp,
		"certificate-github-workflow-repository": i.CertGithubWorkflowRepository,
		"ca-file":                                i.CaFile,
		"insecure-skip-tls-verify":               i.InsecureSkipTLSVerify,
		"rewrite":                                rewrite,
		"exclude-extras":                         excludeExtras,
	})

	log.BaseFromContext(ctx).Infof("%s", formatAddedLine(effectiveRef.Name(), stats, time.Since(start)))
	return nil
}

func rewriteReference(ctx context.Context, s *store.Layout, oldRef goname.Reference, newRef goname.Reference, rawRewrite string) error {
	//TODO: improve string manipulation
	oldRefContext := oldRef.Context()
	newRefContext := newRef.Context()
	oldRepo := oldRefContext.RepositoryStr()
	newRepo := newRefContext.RepositoryStr()

	oldTag := oldRef.Identifier()
	if tag, ok := oldRef.(goname.Tag); ok {
		oldTag = tag.TagStr()
	}
	newTag := newRef.Identifier()
	if tag, ok := newRef.(goname.Tag); ok {
		newTag = tag.TagStr()
	}

	// Stores written before the #744 fix carry "index.docker.io/..." containerd
	// names; new writes are normalized to "docker.io/...". Normalize both sides
	// of the comparison so rewrite matches either vintage.
	oldRegistry := oldRefContext.RegistryStr()
	newRegistry := newRefContext.RegistryStr()
	// If user omitted a registry in the rewrite string, go-containerregistry defaults to
	// index.docker.io. Preserve the original registry when the source is non-docker.
	if newRegistry == "index.docker.io" && !strings.HasPrefix(rawRewrite, "docker.io") && !strings.HasPrefix(rawRewrite, "index.docker.io") {
		newRegistry = oldRegistry
		rewriteRepo := strings.TrimPrefix(rawRewrite, "/")
		if i := strings.LastIndex(rewriteRepo, ":"); i != -1 {
			rewriteRepo = rewriteRepo[:i]
		}
		if !strings.HasPrefix(rewriteRepo, "library/") {
			newRepo = strings.TrimPrefix(newRepo, "library/")
		}
	}
	oldTotal := oldRepo + ":" + oldTag
	newTotal := newRepo + ":" + newTag
	oldTotalReg := oldRegistry + "/" + oldTotal
	newTotalReg := newRegistry + "/" + newTotal

	log.BaseFromContext(ctx).Infof("rewriting [%s] to [%s]", oldTotalReg, newTotalReg)

	//find and update reference
	matched, err := s.OCI.UpdateAnnotations(
		imageSourceMatcher(oldRef),
		func(a map[string]string) {
			a[ocispec.AnnotationRefName] = newTotal
			a[consts.ContainerdImageNameKey] = newTotalReg
		},
	)
	if err != nil {
		return err
	}

	if matched == 0 {
		return fmt.Errorf("could not find image [%s] in store", oldRef.Name())
	}

	return nil
}

// imageSourceMatcher matches the index entries storeImage (and
// storeLocalImage) add for oldRef before any rewrite: the image and every
// signature, attestation, and SBOM stored alongside it under the same name.
func imageSourceMatcher(oldRef goname.Reference) func(ocispec.Descriptor) bool {
	oldRefContext := oldRef.Context()
	oldTag := oldRef.Identifier()
	if tag, ok := oldRef.(goname.Tag); ok {
		oldTag = tag.TagStr()
	}
	oldTotal := oldRefContext.RepositoryStr() + ":" + oldTag
	oldTotalRegNormalized := reference.NormalizeContainerd(oldRefContext.RegistryStr() + "/" + oldTotal)

	return func(d ocispec.Descriptor) bool {
		return d.Annotations[ocispec.AnnotationRefName] == oldTotal &&
			reference.NormalizeContainerd(d.Annotations[consts.ContainerdImageNameKey]) == oldTotalRegNormalized
	}
}

// preserveSourceEntries snapshots the index entries match selects and returns
// a function that puts back any of them a rewrite has since renamed away.
func preserveSourceEntries(ctx context.Context, s *store.Layout, name string, match func(ocispec.Descriptor) bool) (func() error, error) {
	existing, err := s.OCI.Descriptors(match)
	if err != nil {
		return nil, fmt.Errorf("unable to read existing entries for [%s]: %w", name, err)
	}
	return func() error {
		if len(existing) == 0 {
			return nil
		}
		restored, err := s.OCI.AddIndexIfAbsent(existing...)
		if err != nil {
			return fmt.Errorf("unable to keep existing [%s] alongside its rewrite: %w", name, err)
		}
		if restored > 0 {
			log.BaseFromContext(ctx).Debugf("kept existing [%s] in the store alongside its rewrite (%d entries)", name, restored)
		}
		return nil
	}, nil
}

// imageregex parses image references starting with "image:" and with optional spaces or optional quotes
var imageRegex = regexp.MustCompile(`(?m)^[ \t-]*image:[ \t]*['"]?([^\s'"#]+)`)

// helmAnnotatedImage parses images references from helm chart annotations
type helmAnnotatedImage struct {
	Image string `yaml:"image"`
	Name  string `yaml:"name,omitempty"`
}

// imagesFromChartAnnotations parses image references from helm chart annotations
func imagesFromChartAnnotations(c *helmchart.Chart) ([]string, error) {
	if c == nil || c.Metadata == nil || c.Metadata.Annotations == nil {
		return nil, nil
	}

	// support multiple annotations
	keys := []string{
		"helm.sh/images",
		"images",
	}

	var out []string
	for _, k := range keys {
		raw, ok := c.Metadata.Annotations[k]
		if !ok || strings.TrimSpace(raw) == "" {
			continue
		}

		var items []helmAnnotatedImage
		if err := yaml.Unmarshal([]byte(raw), &items); err != nil {
			return nil, fmt.Errorf("failed to parse helm chart annotation %q: %w", k, err)
		}

		for _, it := range items {
			img := strings.TrimSpace(it.Image)
			if img == "" {
				continue
			}
			img = strings.TrimPrefix(img, "/")
			out = append(out, img)
		}
	}

	slices.Sort(out)
	out = slices.Compact(out)

	return out, nil
}

// imagesFromImagesLock parses image references from images lock files in the chart directory
func imagesFromImagesLock(chartDir string) ([]string, error) {
	var out []string

	for _, name := range []string{
		"images.lock",
		"images-lock.yaml",
		"images.lock.yaml",
		".images.lock.yaml",
	} {
		p := filepath.Join(chartDir, name)
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}

		matches := imageRegex.FindAllSubmatch(b, -1)
		for _, m := range matches {
			if len(m) > 1 {
				out = append(out, string(m[1]))
			}
		}
	}

	if len(out) == 0 {
		return nil, nil
	}

	for i := range out {
		out[i] = strings.TrimPrefix(out[i], "/")
	}
	slices.Sort(out)
	out = slices.Compact(out)
	return out, nil
}

func applyDefaultRegistry(img string, defaultRegistry string) (string, error) {
	img = strings.TrimSpace(strings.TrimPrefix(img, "/"))
	if img == "" || defaultRegistry == "" {
		return img, nil
	}

	ref, err := reference.Parse(img)
	if err != nil {
		return "", err
	}

	if ref.Context().RegistryStr() != "" {
		return img, nil
	}

	newRef, err := reference.Relocate(img, defaultRegistry)
	if err != nil {
		return "", err
	}

	return newRef.Name(), nil
}

// chartJob is the fully-resolved set of inputs needed to fetch and store a
// single chart; see resolveChartJobs.
type chartJob struct {
	cfg     v1.Chart
	opts    flags.AddChartOpts // held by value; ChartOpts is allocated per job
	rewrite string
	// chartPrefix is the document-level chart prefix annotation. It is retained
	// separately so dependent charts can receive the same prefix while still
	// getting a target based on their own name.
	chartPrefix string
	// imagePrefix is the document-level image prefix annotation. It is kept
	// separately because chart and discovered-image targets may use different
	// namespaces in the store.
	imagePrefix string
	parent      string // "" for a top-level chart, else the parent chart's ref
	depth       int
}

// resolveChartJobs produces one top-level chartJob per entry in charts,
// applying the Charts precedence rules against the manifest's annotations and
// the sync flags. manifestDir is the directory holding the manifest, which
// each chart's relative valuesFiles paths resolve against. It reads chart
// credentials from the environment via resolveChartCreds, so it can fail
// before any chart is fetched if a chart's usernameEnv/passwordEnv pair is
// misconfigured.
//
// The three precedence rules are not uniform. registry is CLI > annotation.
// excludeExtras is a one-way switch that any of the three sources can flip on
// and none can flip off, since a plain bool has no unset state. platform is
// CLI > per-chart > annotation. That last rule must stay identical to
// resolveImageJobs's, or a single `hauler store sync` run would pull a
// chart's discovered images for a different platform than the manifest's own
// Images section.
//
// Every job allocates its own *action.ChartPathOptions. flags.AddChartOpts
// holds that as a pointer, so copying the struct alone would leave sibling
// jobs sharing one pointee, and a per-chart RepoURL/Version write would land
// in every other chart's options.
func resolveChartJobs(o *flags.SyncOpts, annotations map[string]string, manifestDir string, charts []v1.Chart) ([]chartJob, error) {
	chartPrefix, hasChartPrefix := annotations[consts.ChartAnnotationPrefix]
	if !hasChartPrefix {
		chartPrefix = "hauler"
	}
	chartPrefix = strings.Trim(chartPrefix, "/")

	registry := o.Registry
	if registry == "" {
		registry = annotations[consts.ImageAnnotationRegistry]
	}

	jobs := make([]chartJob, 0, len(charts))
	for _, ch := range charts {
		excludeExtras := resolveBoolFlag(ch.ExcludeExtras, annotations[consts.ImageAnnotationExcludeExtras] == "true", o.ExcludeExtras, o.ExcludeExtrasChanged)

		platform := o.Platform
		if o.Platform == "" {
			if ch.Platform != "" {
				platform = ch.Platform
			} else if annotations[consts.ImageAnnotationPlatform] != "" {
				platform = annotations[consts.ImageAnnotationPlatform]
			}
		}

		var valuesFiles []string
		for _, path := range ch.ValuesFiles {
			valuesFiles = append(valuesFiles, filepath.Join(manifestDir, path))
		}

		chartUsername, chartPassword, err := resolveChartCreds(ch)
		if err != nil {
			return nil, err
		}

		rewrite := ch.Rewrite
		imagePrefix := strings.Trim(annotations[consts.ImageAnnotationPrefix], "/")
		// Keep the historical behavior when only chart-prefix is set: discovered
		// images follow the chart prefix unless an explicit image-prefix is given.
		if imagePrefix == "" {
			imagePrefix = chartPrefix
		}
		if rewrite == "" && chartPrefix != "" {
			rewrite = prefixChartRewrite(chartPrefix, ch.Name)
		}

		// caFile precedence: cli > per-chart > annotation.
		caFile := o.CaFile
		if caFile == "" {
			if ch.CaFile != "" {
				caFile = ch.CaFile
			} else if annotations[consts.ImageAnnotationCaFile] != "" {
				caFile = annotations[consts.ImageAnnotationCaFile]
			}
		}

		// insecure resolves like any other bool flag, and the transport lets it win over a ca file only when both are set
		insecureSkipTLSVerify := resolveBoolFlag(ch.InsecureSkipTLSVerify, annotations[consts.ImageAnnotationInsecureSkipTLSVerify] == "true", o.InsecureSkipTLSVerify, o.InsecureChanged)

		jobs = append(jobs, chartJob{
			cfg: ch,
			opts: flags.AddChartOpts{
				ChartOpts: &action.ChartPathOptions{
					RepoURL:               ch.RepoURL,
					Version:               ch.Version,
					Verify:                ch.Verify,
					Keyring:               ch.Keyring,
					Username:              chartUsername,
					Password:              chartPassword,
					PassCredentialsAll:    ch.PassCredentialsAll,
					CertFile:              ch.CertFile,
					KeyFile:               ch.KeyFile,
					CaFile:                caFile,
					InsecureSkipTLSVerify: insecureSkipTLSVerify,
					PlainHTTP:             ch.PlainHTTP,
				},
				AddImages:       ch.AddImages,
				AddDependencies: ch.AddDependencies,
				ExcludeExtras:   excludeExtras,
				Registry:        registry,
				Platform:        platform,
				ValuesFiles:     valuesFiles,
			},
			rewrite:     rewrite,
			chartPrefix: chartPrefix,
			imagePrefix: imagePrefix,
		})
	}

	return jobs, nil
}

// prefixChartRewrite turns the document-level rewrite annotation into a
// unique target for a chart. A document can contain several charts, so the
// annotation is a prefix rather than one shared replacement reference.
func prefixChartRewrite(prefix, chartName string) string {
	return prefixArtifactRewrite(prefix, chartName)
}

// prefixArtifactRewrite applies a document-level rewrite prefix to an
// artifact reference while preserving the artifact's tag or digest.
func prefixArtifactRewrite(prefix, ref string) string {
	return strings.Trim(prefix, "/") + "/" + strings.Trim(ref, "/")
}

// dedupeImageJobs collapses repeat pulls out of a chart tree's discovered
// images, keeping each (name, platform, excludeExtras) triple's first
// occurrence and the order it was first seen in. Platform and excludeExtras
// belong in the key because they change what storeImage actually fetches, not
// just how it is recorded.
//
// Precondition: every job is chart-discovered -- local is false and no
// verification field (needsPubKey, key, needsKeyless, certIdentity*, tlog) is
// set. Those fields are outside the key, so passing manifest-derived jobs here
// would silently drop a local Docker-daemon pull in favor of a same-named
// remote one, or let an unverified job displace one that would have had its
// signature checked. Chart image discovery has no syntax for either, which is
// why the key stays narrow.
func dedupeImageJobs(jobs []imageJob) []imageJob {
	type key struct {
		name          string
		platform      string
		excludeExtras bool
	}

	seen := make(map[key]struct{}, len(jobs))
	out := make([]imageJob, 0, len(jobs))
	for _, j := range jobs {
		k := key{name: j.img.Name, platform: j.platform, excludeExtras: j.excludeExtras}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, j)
	}

	return out
}

// maxChartDepth bounds how many dependency levels a chart tree is walked.
// The seen set already terminates repo-based cycles; this cap is what stops
// a graph whose every node is a *distinct* name|repo|version -- which the
// seen set cannot detect -- from walking forever. 10 is far past anything
// real: helm's own dependency trees bottom out within two or three levels.
const maxChartDepth = 10

// chartFetcher fetches one chart, returning the images and dependency charts
// it discovered. traverseChartLevels calls it concurrently.
type chartFetcher func(ctx context.Context, j chartJob) ([]imageJob, []chartJob, error)

// traverseChartLevels walks a chart dependency graph breadth-first, fetching
// each level concurrently (bounded by concurrency) before deriving the next,
// and returns every image discovered along the way plus the number of charts
// fetched.
//
// Level-by-level rather than depth-first because a level is the widest set of
// charts provably independent of each other: a dependency's inputs are not
// known until its parent has been fetched and expanded. It is also what makes
// runChartJobs' single shared temp root a requirement rather than a
// convenience -- see its doc comment.
//
// Cycles are cut by a seen set keyed on name|repoURL|version. A chart already
// scheduled is never scheduled again, which also collapses the common case of
// several siblings depending on the same subchart.
//
// Error semantics match runRemoteImageJobsWith: each level is one
// errgroup.WithContext with SetLimit(concurrency), so under --ignore-errors
// fetch returns nil and the walk continues, and otherwise the first failure
// cancels its level's derived context and surfaces verbatim.
func traverseChartLevels(ctx context.Context, jobs []chartJob, concurrency int, fetch chartFetcher) ([]imageJob, int, error) {
	if concurrency < 1 {
		concurrency = 1
	}

	var (
		mu      sync.Mutex
		images  []imageJob
		deps    []chartJob
		fetched int
		level   = jobs
		seen    = make(map[string]bool, len(jobs))
		depth   int
	)

	for _, j := range level {
		seen[chartJobKey(j)] = true
	}

	for ; len(level) > 0 && depth < maxChartDepth; depth++ {
		deps = nil

		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(concurrency)
		for _, group := range groupChartJobs(level) {
			g.Go(func() error {
				for _, j := range group {
					gotImages, gotDeps, err := fetch(gctx, j)
					if err != nil {
						return err
					}
					mu.Lock()
					images = append(images, gotImages...)
					deps = append(deps, gotDeps...)
					fetched++
					mu.Unlock()
				}
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return nil, 0, err
		}

		next := make([]chartJob, 0, len(deps))
		for _, d := range deps {
			k := chartJobKey(d)
			if seen[k] {
				continue
			}
			seen[k] = true
			next = append(next, d)
		}
		level = next
	}

	// Truncation is silent otherwise: the charts still queued in level are
	// simply dropped, and nothing downstream would show them missing.
	if depth == maxChartDepth && len(level) > 0 {
		log.FromContext(ctx).Warnf("stopping chart dependency traversal at depth [%d]... [%d] dependent chart(s) not fetched", maxChartDepth, len(level))
	}

	return images, fetched, nil
}

// chartJobKey identifies a chart for the traversal's seen set. Name alone is
// not enough: the same chart name at two versions, or from two repositories,
// is two genuinely different pulls.
func chartJobKey(j chartJob) string {
	return j.cfg.Name + "|" + j.cfg.RepoURL + "|" + j.cfg.Version
}

// groupChartJobs partitions jobs by chartJobGroupKey, keeping groups in the
// order of their first job and jobs in their original order within a group.
func groupChartJobs(jobs []chartJob) [][]chartJob {
	var groups [][]chartJob
	index := make(map[string]int, len(jobs))
	for _, j := range jobs {
		key := chartJobGroupKey(j)
		i, ok := index[key]
		if !ok {
			i = len(groups)
			index[key] = i
			groups = append(groups, nil)
		}
		groups[i] = append(groups[i], j)
	}
	return groups
}

func chartJobGroupKey(j chartJob) string {
	return path.Base(j.cfg.Name)
}

// runChartJobs stores every chart in jobs and everything the tree below them
// references: dependency charts are walked breadth-first and concurrently by
// traverseChartLevels, then every image discovered along the way is pulled in
// one deduplicated pass by the same runner `store sync`'s Images documents
// use. Bounded by concurrency in both phases.
//
// One temp root serves the whole call, and its lifetime is a hard constraint
// rather than a convenience. A file:// dependency is named by a path *inside*
// its parent's expanded directory, and BFS fetches it only after the parent's
// entire level has returned -- so a per-chart temp dir removed when fetchChart
// returns would delete that path out from under the child. Charts are capped
// at ~1MB, so holding every expansion until the call ends is cheap.
//
// Only the chart traversal runs inside log.CaptureOutput. Helm's downloader can
// still print to stdout from a transitive dependency, and debug=true routes
// that to DEBUG -- silent at the default level, which is what the per-call
// os.Stdout swap deleted from pkg/content/chart achieved. The image phase is
// outside it because the capture is scoped to what Helm prints; hauler's own
// log lines never reach it either way, since log.NewLogger binds its writer at
// construction (pkg/log/log.go).
func runChartJobs(ctx context.Context, s *store.Layout, jobs []chartJob, concurrency int, rso *flags.StoreRootOpts, ro *flags.CliRootOpts, progress *log.Renderer) error {
	if len(jobs) == 0 {
		return nil
	}
	if concurrency < 1 {
		concurrency = 1
	}

	l := log.FromContext(ctx)

	// rso.TempOverride is already resolved (flag or HAULER_TEMP_DIR) by Store().
	tempRoot, err := os.MkdirTemp(rso.TempOverride, consts.DefaultHaulerTempDirName)
	if err != nil {
		return fmt.Errorf("failed to create temp dir: %w", err)
	}
	defer os.RemoveAll(tempRoot)

	// baseLogger is the logger every job's per-chart logger is derived from --
	// see runImageJobs's identical baseLogger for the full rationale. It is
	// built before CaptureOutput swaps os.Stdout so NewLogger's color decision
	// still sees the real terminal, and the Renderer holds the real *os.File
	// either way, so progress rows keep reaching the terminal rather than the
	// capture pipe.
	baseLogger := l
	if progress != nil {
		baseLogger = log.NewLogger(progress)
		progress.Start()
		defer progress.Stop()
	}

	fetch := func(fctx context.Context, j chartJob) ([]imageJob, []chartJob, error) {
		name := chartDisplayName(j.cfg.Name)
		// Invoked from inside traverseChartLevels' errgroup goroutine, so
		// Began lands after semaphore acquisition -- see runRemoteImageJobsWith.
		if progress != nil {
			progress.Began(name)
		}
		fields := log.Fields{"chart": name}
		if j.parent != "" {
			fields["parent"] = j.parent
		}
		jctx := baseLogger.With(fields).WithContext(fctx)
		jctx = log.WithBaseLogger(jctx, baseLogger)
		images, deps, err := fetchChart(jctx, s, j, tempRoot, rso, ro)
		if progress != nil {
			progress.Finished(name)
		}
		return images, deps, err
	}

	// CaptureOutput wraps a non-nil fn error as "function execution failed:
	// %w". Carrying the walk's error out in a variable keeps the one real
	// failure reaching the caller verbatim, as runImageJobs' does.
	var (
		discovered []imageJob
		charts     int
		walkErr    error
	)
	if err := log.CaptureOutput(baseLogger, true, func() error {
		discovered, charts, walkErr = traverseChartLevels(baseLogger.WithContext(ctx), jobs, concurrency, fetch)
		return nil
	}); err != nil {
		return err
	}
	if walkErr != nil {
		return walkErr
	}

	images := dedupeImageJobs(discovered)
	if len(images) == 0 {
		return nil
	}

	baseLogger.Infof("identified %d unique image(s) across %d chart(s)", len(images), charts)

	// Chart-discovered images are always remote and never carry verification
	// inputs, so they go straight to the remote runner -- no local Docker pass
	// and no verify pass to run first.
	return runRemoteImageJobsWith(ctx, s, images, concurrency, rso, ro, progress, baseLogger)
}

// chartDisplayName is the short name used for a chart's progress row and
// "chart=" log field. A file:// dependency's job is named by a filesystem
// path into its parent's expansion, which is neither short nor stable across
// runs, so those collapse to the basename.
func chartDisplayName(name string) string {
	if strings.Contains(name, string(os.PathSeparator)) {
		return filepath.Base(name)
	}
	return name
}

// fetchChart stores one chart and reports what it references: the images
// discovered inside it when --add-images, and the dependency charts to walk
// next when --add-dependencies. It does not recurse -- traverseChartLevels
// owns the walk -- and it never writes through j.opts.ChartOpts, which is what
// lets sibling jobs run concurrently.
//
// tempRoot is runChartJobs' shared root. The chart expands into a fresh
// subdirectory of it, and both dependency branches resolve against that
// subdirectory, so it must outlive this call; see runChartJobs.
func fetchChart(ctx context.Context, s *store.Layout, j chartJob, tempRoot string, rso *flags.StoreRootOpts, ro *flags.CliRootOpts) ([]imageJob, []chartJob, error) {
	l := log.FromContext(ctx)

	start := time.Now()
	ignoreErrors := flags.ShouldIgnoreErrors(ro)
	displayName := chartDisplayName(j.cfg.Name)

	if err := ctx.Err(); err != nil {
		log.BaseFromContext(ctx).Debugf("skipping chart [%s]: %v", displayName, err)
		return nil, nil, err
	}

	log.BaseFromContext(ctx).Debugf("adding chart [%s] to the store", displayName)

	// The chart download runs under the --retries budget, same as the store write below.
	var chrt *chart.Chart
	err := retry.Operation(ctx, rso, ro, func() error {
		var fetchErr error
		chrt, fetchErr = chart.NewChart(j.cfg.Name, j.opts.ChartOpts)
		return fetchErr
	})
	if err != nil {
		return nil, nil, err
	}

	c, err := chrt.Load()
	if err != nil {
		return nil, nil, err
	}

	ref, err := reference.NewTagged(c.Name(), c.Metadata.Version)
	if err != nil {
		return nil, nil, err
	}

	restoreSource := func() error { return nil }
	if j.rewrite != "" {
		if restoreSource, err = preserveSourceEntries(ctx, s, ref.Name(), chartSourceMatcher(ref)); err != nil {
			return nil, nil, err
		}
	}

	// A fresh store.ImageStats is built inside the closure per attempt, same as storeImage.
	var chartDesc ocispec.Descriptor
	var stats *store.ImageStats
	err = retry.Operation(ctx, rso, ro, func() error {
		attemptStats := &store.ImageStats{}
		var addErr error
		chartDesc, addErr = s.AddArtifact(store.WithImageStats(ctx, attemptStats), chrt, ref.Name())
		if addErr == nil {
			stats = attemptStats
		}
		return addErr
	})
	if err != nil {
		if ignoreErrors {
			log.BaseFromContext(ctx).Warnf("unable to add chart [%s] to store: %v... skipping...", ref.Name(), err)
			return nil, nil, nil
		} else if errors.Is(err, context.Canceled) {
			// Under traverseChartLevels' fail-fast errgroup, one real failure
			// cancels every other in-flight chart's context -- see
			// storeImage's identical branch for the full rationale.
			log.BaseFromContext(ctx).Debugf("unable to add chart [%s] to store: %v", ref.Name(), err)
			return nil, nil, err
		}
		log.BaseFromContext(ctx).Errorf("unable to add chart [%s] to store: %v", ref.Name(), err)
		return nil, nil, err
	}

	// Charts have no registry-qualified annotation the way images do (via
	// ContainerdImageNameKey), and RepoURL is otherwise never persisted anywhere in
	// the store, so capture both here to maintain provenance regardless of whether
	// --rewrite is ever applied. This must happen before rewriteChartReference so its
	// retag of AnnotationRefName isn't clobbered by re-adding a pre-rewrite chartDesc.
	chartDesc.Annotations[consts.OriginalRefAnnotation] = encodeOriginalChartRef(getter.StripCredentials(j.cfg.RepoURL), ref.Name())
	if err := s.OCI.AddIndex(chartDesc); err != nil {
		return nil, nil, err
	}

	if j.rewrite != "" {
		if err := rewriteChartReference(ctx, s, ref, j.rewrite); err != nil {
			return nil, nil, err
		}
		if err := restoreSource(); err != nil {
			return nil, nil, err
		}
	}

	audit.Write(ctx, ro, rso, audit.Entry{
		StoreID:   s.StoreID,
		Store:     s.Root,
		Type:      "chart",
		Command:   "store add chart",
		Args:      []string{c.Name()},
		Reference: c.Name() + ":" + c.Metadata.Version,
		Digest:    chartDesc.Digest.String(),
	}, map[string]any{
		"repo":                     audit.SanitizeURL(j.cfg.RepoURL),
		"version":                  c.Metadata.Version,
		"rewrite":                  j.rewrite,
		"add-images":               j.opts.AddImages,
		"add-dependencies":         j.opts.AddDependencies,
		"exclude-extras":           j.opts.ExcludeExtras,
		"values":                   j.opts.ValuesFiles,
		"platform":                 j.opts.Platform,
		"registry":                 j.opts.Registry,
		"kube-version":             j.opts.KubeVersion,
		"verify":                   j.opts.ChartOpts.Verify,
		"insecure-skip-tls-verify": j.opts.ChartOpts.InsecureSkipTLSVerify,
		"ca-file":                  j.opts.ChartOpts.CaFile,
		"cert-file":                j.opts.ChartOpts.CertFile,
		"key-file":                 j.opts.ChartOpts.KeyFile,
	})

	chartPath := chrt.Path()
	chartPathInfo, err := os.Stat(chartPath)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to stat chart path '%s': %w", chartPath, err)
	}
	if !chartPathInfo.IsDir() {
		// A subdirectory per job, not <tempRoot>/<chart name>: two concurrent
		// jobs can be the same chart at different versions, and both expand
		// into a directory named for the chart.
		expandDir, err := os.MkdirTemp(tempRoot, "chart-")
		if err != nil {
			return nil, nil, fmt.Errorf("failed to create temp dir: %w", err)
		}
		l.Debugf("extracting chart archive [%s]", filepath.Base(chartPath))
		if err := util.ExpandFile(expandDir, chartPath); err != nil {
			return nil, nil, fmt.Errorf("failed to extract chart: %w", err)
		}

		// expanded chart should be in a directory matching the chart name
		expectedChartDir := filepath.Join(expandDir, c.Name())
		if _, err := os.Stat(expectedChartDir); err != nil {
			return nil, nil, fmt.Errorf("chart archive did not expand into expected directory '%s': %w", c.Name(), err)
		}
		chartPath = expectedChartDir
	}

	var imageJobs []imageJob
	if j.opts.AddImages {
		userValues := map[string]any{}

		for _, valuesFile := range j.opts.ValuesFiles {
			l.Debugf("loading values for chart [%s]", valuesFile)

			valuesContent, err := os.ReadFile(valuesFile)
			if err != nil {
				return nil, nil, fmt.Errorf("failed to read values file [%s]: %w", valuesFile, err)
			}

			vals, err := loader.LoadValues(bytes.NewReader(valuesContent))
			if err != nil {
				return nil, nil, fmt.Errorf("failed to read helm values file [%s]: %w", valuesFile, err)
			}

			userValues = loader.MergeMaps(userValues, vals)
		}

		// set helm default capabilities
		caps := common.DefaultCapabilities.Copy()

		// only parse and override if provided kube version
		if j.opts.KubeVersion != "" {
			kubeVersion, err := common.ParseKubeVersion(j.opts.KubeVersion)
			if err != nil {
				l.Warnf("invalid kube-version [%s], using default kubernetes version", j.opts.KubeVersion)
			} else {
				caps.KubeVersion = *kubeVersion
			}
		}

		// Reload a fresh chart for rendering so ProcessDependencies can safely
		// rename aliased deps / drop disabled ones without mutating the chart
		// used later by --add-dependencies.
		renderChart, err := loader.Load(chrt.Path())
		if err != nil {
			return nil, nil, fmt.Errorf("failed to reload chart for image discovery: %w", err)
		}

		// Match helm install/template: coalesce parent values into subcharts
		// (including dependency aliases) and honor conditions before rendering.
		if err := util.ProcessDependencies(renderChart, userValues); err != nil {
			return nil, nil, fmt.Errorf("failed to process chart dependencies for image discovery: %w", err)
		}

		values, err := commonutil.ToRenderValues(renderChart, userValues, common.ReleaseOptions{Namespace: "hauler"}, caps)
		if err != nil {
			return nil, nil, err
		}

		// helper for normalization and deduping slices
		normalizeUniq := func(in []string) []string {
			if len(in) == 0 {
				return nil
			}
			for i := range in {
				in[i] = strings.TrimPrefix(in[i], "/")
			}
			slices.Sort(in)
			return slices.Compact(in)
		}

		// Collect images by method so we can debug counts
		var (
			templateImages   []string
			annotationImages []string
			lockImages       []string
		)

		// parse helm chart templates and values for images
		rendered, err := engine.Render(renderChart, values)
		if err != nil {
			// charts may fail due to values so still try helm chart annotations and lock
			l.Warnf("failed to render chart [%s]: %v", c.Name(), err)
			rendered = map[string]string{}
		}

		for _, manifest := range rendered {
			matches := imageRegex.FindAllStringSubmatch(manifest, -1)
			for _, match := range matches {
				if len(match) > 1 {
					templateImages = append(templateImages, match[1])
				}
			}
		}

		// parse helm chart annotations for images
		annotationImages, err = imagesFromChartAnnotations(c)
		if err != nil {
			l.Warnf("failed to parse helm chart annotation for [%s:%s]: %v", c.Name(), c.Metadata.Version, err)
			annotationImages = nil
		}

		// parse images lock files for images
		lockImages, err = imagesFromImagesLock(chartPath)
		if err != nil {
			l.Warnf("failed to parse images lock: %v", err)
			lockImages = nil
		}

		// normalization and deduping the slices
		templateImages = normalizeUniq(templateImages)
		annotationImages = normalizeUniq(annotationImages)
		lockImages = normalizeUniq(lockImages)

		// merge all sources then final dedupe
		images := append(append(templateImages, annotationImages...), lockImages...)
		images = normalizeUniq(images)

		l.Debugf("image references identified for helm template: [%d] image(s)", len(templateImages))
		l.Debugf("image references identified for helm chart annotations: [%d] image(s)", len(annotationImages))
		l.Debugf("image references identified for helm image lock file: [%d] image(s)", len(lockImages))
		l.Debugf("successfully parsed and deduped image references: [%d] image(s)", len(images))
		l.Debugf("successfully parsed image references %v", images)

		if len(images) > 0 {
			log.BaseFromContext(ctx).Infof("identified [%d] image(s) in [%s:%s]", len(images), c.Name(), c.Metadata.Version)
		}

		for _, image := range images {
			relocated, err := applyDefaultRegistry(image, j.opts.Registry)
			if err != nil {
				if ignoreErrors {
					l.Warnf("unable to apply registry to image [%s]: %v... skipping...", image, err)
					continue
				}
				return nil, nil, fmt.Errorf("unable to apply registry to image [%s]: %w", image, err)
			}

			// Chart-discovered images inherit the chart's own TLS settings --
			// there is no separate per-discovered-image TLS knob in a chart
			// manifest, so the registry a chart's images live in is assumed
			// to share the chart repo's trust configuration.
			imageRewrite := ""
			if j.imagePrefix != "" {
				imageRewrite = prefixArtifactRewrite(j.imagePrefix, relocated)
			}
			imageJobs = append(imageJobs, imageJob{
				img: v1.Image{
					Name:                  relocated,
					CaFile:                j.opts.ChartOpts.CaFile,
					InsecureSkipTLSVerify: j.opts.ChartOpts.InsecureSkipTLSVerify,
				},
				platform:      j.opts.Platform,
				excludeExtras: j.opts.ExcludeExtras,
				rewrite:       imageRewrite,
			})
		}
	}

	var deps []chartJob
	if j.opts.AddDependencies {
		for _, dep := range c.Metadata.Dependencies {
			l.Infof("adding dependent chart [%s:%s]", dep.Name, dep.Version)

			depOpts := j.opts
			depOpts.AddDependencies = true
			// Do not rediscover images on dependency charts in isolation.
			// Parent --add-images already renders the full tree (with alias
			// overrides and conditions) after ProcessDependencies.
			depOpts.AddImages = false

			// depOpts is a struct copy, so it still points at the parent's
			// *action.ChartPathOptions; the RepoURL/Version writes below would
			// otherwise land in the parent's options -- a data race against
			// whatever sibling job is reading them. Copying the value carries
			// the parent's auth/TLS settings over without the aliasing.
			depChartOpts := *j.opts.ChartOpts
			depOpts.ChartOpts = &depChartOpts

			var depCfg v1.Chart
			if strings.HasPrefix(dep.Repository, "file://") || dep.Repository == "" {
				// A file:// subchart is already unpacked inside the parent's
				// expansion, so it is addressed by path with nothing left to
				// resolve from a repository.
				subchartPath := filepath.Join(chartPath, "charts", dep.Name)

				depCfg = v1.Chart{Name: subchartPath}
				depChartOpts.RepoURL = ""
				depChartOpts.Version = ""
			} else {
				depCfg = v1.Chart{Name: dep.Name, RepoURL: dep.Repository, Version: dep.Version}
				depChartOpts.RepoURL = dep.Repository
				depChartOpts.Version = dep.Version
			}

			depRewrite := ""
			if j.chartPrefix != "" {
				depRewrite = prefixChartRewrite(j.chartPrefix, depCfg.Name)
			}
			deps = append(deps, chartJob{
				cfg:         depCfg,
				opts:        depOpts,
				rewrite:     depRewrite,
				chartPrefix: j.chartPrefix,
				imagePrefix: j.imagePrefix,
				parent:      ref.Name(),
				depth:       j.depth + 1,
			})
		}
	}

	log.BaseFromContext(ctx).Infof("%s", formatAddedLine(ref.Name(), stats, time.Since(start)))

	return imageJobs, deps, nil
}

// rewriteChartReference retags a stored chart's index entry from ref to
// rewrite. A rewrite that omits a tag inherits ref's.
func rewriteChartReference(ctx context.Context, s *store.Layout, ref goname.Reference, rewrite string) error {
	rewrite = strings.TrimPrefix(rewrite, "/")
	rawRewrite := rewrite
	// hauler reference helper used (default registry "") because charts stored with no registry reference
	// this avoids the docker.io/library normalization behavior
	newRef, err := reference.ParseReference(rewrite)
	if err != nil {
		// error... don't continue with a bad reference
		return fmt.Errorf("unable to parse rewrite name [%s]: %w", rewrite, err)
	}

	// if rewrite omits a tag... keep the existing tag
	oldTag := chartRefTag(ref)
	if !strings.Contains(rewrite, ":") {
		rewrite = strings.Join([]string{rewrite, oldTag}, ":")
		newRef, err = reference.ParseReference(rewrite)
		if err != nil {
			return fmt.Errorf("unable to parse rewrite name [%s]: %w", rewrite, err)
		}
	}

	// rename chart name in store
	oldRepo := ref.Context().RepositoryStr()
	newRepo := newRef.Context().RepositoryStr()
	rewriteRepo := rawRewrite
	if i := strings.LastIndex(rewriteRepo, ":"); i != -1 {
		rewriteRepo = rewriteRepo[:i]
	}
	if !strings.HasPrefix(rewriteRepo, "library/") {
		newRepo = strings.TrimPrefix(newRepo, "library/")
	}
	newTag := newRef.Identifier()
	if tag, ok := newRef.(goname.Tag); ok {
		newTag = tag.TagStr()
	}

	oldTotal := oldRepo + ":" + oldTag
	newTotal := newRepo + ":" + newTag

	log.BaseFromContext(ctx).Debugf("rewriting [%s] to [%s]", oldTotal, newTotal)

	matched, err := s.OCI.UpdateAnnotations(
		chartSourceMatcher(ref),
		func(a map[string]string) {
			a[ocispec.AnnotationRefName] = newTotal
		},
	)
	if err != nil {
		return err
	}

	if matched == 0 {
		return fmt.Errorf("could not find chart [%s] in store", ref.Name())
	}

	return nil
}

// chartRefTag is ref's tag, or its identifier when ref isn't a tag.
func chartRefTag(ref goname.Reference) string {
	if tag, ok := ref.(goname.Tag); ok {
		return tag.TagStr()
	}
	return ref.Identifier()
}

// chartSourceMatcher matches the index entry fetchChart adds for ref before
// any rewrite.
func chartSourceMatcher(ref goname.Reference) func(ocispec.Descriptor) bool {
	oldTotal := ref.Context().RepositoryStr() + ":" + chartRefTag(ref)
	return func(d ocispec.Descriptor) bool {
		return d.Annotations[ocispec.AnnotationRefName] == oldTotal
	}
}

// encodeOriginalChartRef combines a chart's source repoURL with its pre-rewrite
// store "repo:tag" into a single string suitable for consts.OriginalRefAnnotation.
// Charts have no registry-qualified annotation the way images do (via
// ContainerdImageNameKey), so the repoURL has to be carried alongside the ref
// itself for `store create manifest` to recover a fully pullable chart reference.
func encodeOriginalChartRef(repoURL, total string) string {
	return repoURL + "|" + total
}
