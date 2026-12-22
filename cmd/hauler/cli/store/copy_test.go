package store

// copy_test.go covers CopyCmd for both registry:// and dir:// targets.

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	goname "github.com/google/go-containerregistry/pkg/name"
	gcrv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/static"
	gvtypes "github.com/google/go-containerregistry/pkg/v1/types"
	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/rs/zerolog"

	"hauler.dev/go/hauler/v2/internal/flags"
	v1 "hauler.dev/go/hauler/v2/pkg/apis/hauler.cattle.io/v1"
	"hauler.dev/go/hauler/v2/pkg/consts"
	"hauler.dev/go/hauler/v2/pkg/content"
	"hauler.dev/go/hauler/v2/pkg/store"
)

// --------------------------------------------------------------------------
// Error / guard tests
// --------------------------------------------------------------------------

// TestCopyCmd_EmptyStoreFails verifies that CopyCmd returns an error when the
// store has no index.json on disk (i.e. nothing has been added yet).
func TestCopyCmd_EmptyStoreFails(t *testing.T) {
	ctx := newTestContext(t)
	s := newTestStore(t) // freshly created — index.json not yet on disk

	o := &flags.CopyOpts{StoreRootOpts: defaultRootOpts(s.Root)}
	err := CopyCmd(ctx, o, s, "registry://127.0.0.1:5000", defaultCliOpts())
	if err == nil {
		t.Fatal("expected error for empty store, got nil")
	}
	if !strings.Contains(err.Error(), "store index not found") {
		t.Errorf("unexpected error: %v", err)
	}
}

// TestCopyCmd_DeprecatedCredentials verifies that passing Username returns the
// deprecation error before any other check.
func TestCopyCmd_DeprecatedCredentials(t *testing.T) {
	ctx := newTestContext(t)
	s := newTestStore(t)

	o := &flags.CopyOpts{
		StoreRootOpts: defaultRootOpts(s.Root),
		Username:      "user",
		Password:      "pass",
	}
	err := CopyCmd(ctx, o, s, "registry://127.0.0.1:5000", defaultCliOpts())
	if err == nil {
		t.Fatal("expected deprecation error, got nil")
	}
	if !strings.Contains(err.Error(), "deprecated") {
		t.Errorf("unexpected error: %v", err)
	}
}

// TestCopyCmd_UnknownProtocol verifies that an unrecognized scheme returns an
// error containing "detecting protocol".
func TestCopyCmd_UnknownProtocol(t *testing.T) {
	ctx := newTestContext(t)
	s := newTestStore(t)
	// Write index.json so IndexExists() passes.
	if err := s.SaveIndex(); err != nil {
		t.Fatalf("SaveIndex: %v", err)
	}

	o := &flags.CopyOpts{StoreRootOpts: defaultRootOpts(s.Root)}
	err := CopyCmd(ctx, o, s, "ftp://somehost/path", defaultCliOpts())
	if err == nil {
		t.Fatal("expected error for unknown protocol, got nil")
	}
	if !strings.Contains(err.Error(), "detecting protocol") {
		t.Errorf("unexpected error: %v", err)
	}
}

// --------------------------------------------------------------------------
// repoFromBaseRef / destination ref derivation tests (#667)
// --------------------------------------------------------------------------

func TestRepoFromBaseRef(t *testing.T) {
	cases := map[string]string{
		"myorg/myimage@sha256:" + strings.Repeat("a", 64):   "myorg/myimage",
		"myorg/myimage:v1.0.2":                              "myorg/myimage",
		"myorg/myimage":                                     "myorg/myimage",
		"nested/path/img@sha256:" + strings.Repeat("b", 64): "nested/path/img",
	}
	for in, want := range cases {
		if got := repoFromBaseRef(in); got != want {
			t.Errorf("repoFromBaseRef(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestDestRef_DigestOnly_Parses is a regression test for #667: destination refs
// derived for artifacts of a digest-only image must be parseable by the real
// RewriteRefToRegistry.
func TestDestRef_DigestOnly_Parses(t *testing.T) {
	imgDigest := "sha256:" + strings.Repeat("a", 64)
	refDigestHex := strings.Repeat("c", 64)
	base := "myorg/myimage@" + imgDigest // tag@digest ingests to digest-only

	repo := repoFromBaseRef(base)

	// sig/att/sbom cosign tag
	sigDest := repo + ":" + strings.ReplaceAll(imgDigest, ":", "-") + ".sig"
	if _, err := content.RewriteRefToRegistry(sigDest, "target.example.com"); err != nil {
		t.Errorf("sig destRef %q failed to rewrite: %v", sigDest, err)
	}

	// referrer by manifest digest
	refDest := repo + "@sha256:" + refDigestHex
	if _, err := content.RewriteRefToRegistry(refDest, "target.example.com"); err != nil {
		t.Errorf("referrer destRef %q failed to rewrite: %v", refDest, err)
	}
}

// --------------------------------------------------------------------------
// Registry copy tests
// --------------------------------------------------------------------------

// TestCopyCmd_Registry seeds a store with a single image, copies it to an
// in-memory target registry, and verifies the image is reachable there.
func TestCopyCmd_Registry(t *testing.T) {
	ctx := newTestContext(t)

	srcHost, _ := newLocalhostRegistry(t)
	seedImage(t, srcHost, "test/copy", "v1")

	s := newTestStore(t)
	rso := defaultRootOpts(s.Root)
	ro := defaultCliOpts()
	if err := storeImage(ctx, s, v1.Image{Name: srcHost + "/test/copy:v1"}, "", false, rso, ro, "", "", false); err != nil {
		t.Fatalf("storeImage: %v", err)
	}

	dstHost, dstOpts := newTestRegistry(t)
	o := &flags.CopyOpts{
		StoreRootOpts: defaultRootOpts(s.Root),
		PlainHTTP:     true,
	}
	if err := CopyCmd(ctx, o, s, "registry://"+dstHost, ro); err != nil {
		t.Fatalf("CopyCmd registry: %v", err)
	}

	// Verify the image is reachable in the target registry.
	dstRef, err := goname.NewTag(dstHost+"/test/copy:v1", goname.Insecure)
	if err != nil {
		t.Fatalf("goname.NewTag: %v", err)
	}
	if _, err := remote.Get(dstRef, dstOpts...); err != nil {
		t.Errorf("image not found in target registry after copy: %v", err)
	}
}

func TestRewriteCopyReference(t *testing.T) {
	const target = "mirror.example:5000/prefix"
	const digest = "sha256:" + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	cases := []struct {
		name, destination, stored, qualified, want string
	}{
		{
			"dotted repository prefix", "ghcr.io/org/app:v1", "ghcr.io/org/app:v1",
			"source.example:5000/ghcr.io/org/app:v1", target + "/ghcr.io/org/app:v1",
		},
		{
			"digest derives from same stored path", "ghcr.io/org/app@" + digest, "ghcr.io/org/app:v1",
			"source.example:5000/ghcr.io/org/app:v1", target + "/ghcr.io/org/app@" + digest,
		},
		{
			"legacy stored host without matching repository", "source.example/org/app:v1", "source.example/org/app:v1",
			"source.example/org/app:v1", target + "/org/app:v1",
		},
		{
			"legacy without qualified metadata", "source.example/org/app:v1", "source.example/org/app:v1",
			"", target + "/org/app:v1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := rewriteCopyReference(tc.destination, tc.stored, tc.qualified, target)
			if err != nil || got != tc.want {
				t.Fatalf("rewriteCopyReference returned %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestCopyCmd_RegistryPreservesDottedRepositoryPrefix(t *testing.T) {
	ctx := newTestContext(t)
	const repo = "ghcr.io/org/app"
	const tag = "v1"
	srcHost, _ := newLocalhostRegistry(t)
	seedImage(t, srcHost, repo, tag)

	s := newTestStore(t)
	rso := defaultRootOpts(s.Root)
	ro := defaultCliOpts()
	if err := storeImage(ctx, s, v1.Image{Name: srcHost + "/" + repo + ":" + tag}, "", false, rso, ro, "", "", false); err != nil {
		t.Fatalf("storeImage: %v", err)
	}

	dstHost, dstOpts := newTestRegistry(t)
	o := &flags.CopyOpts{StoreRootOpts: rso, PlainHTTP: true}
	if err := CopyCmd(ctx, o, s, "registry://"+dstHost, ro); err != nil {
		t.Fatalf("CopyCmd registry: %v", err)
	}

	dstRef, err := goname.NewTag(dstHost+"/"+repo+":"+tag, goname.Insecure)
	if err != nil {
		t.Fatalf("goname.NewTag: %v", err)
	}
	if _, err := remote.Get(dstRef, dstOpts...); err != nil {
		t.Fatalf("image not found under the preserved repository path %s: %v", dstRef, err)
	}
}

// A bad --ca-file must fail the copy, and --insecure must win by never reading it.
func TestCopyCmd_Registry_CaFile(t *testing.T) {
	ctx := newTestContext(t)

	srcHost, _ := newLocalhostRegistry(t)
	seedImage(t, srcHost, "test/copy", "v1")

	s := newTestStore(t)
	rso := defaultRootOpts(s.Root)
	ro := defaultCliOpts()
	if err := storeImage(ctx, s, v1.Image{Name: srcHost + "/test/copy:v1"}, "", false, rso, ro, "", "", false); err != nil {
		t.Fatalf("storeImage: %v", err)
	}

	dstHost, _ := newTestRegistry(t)
	o := &flags.CopyOpts{
		StoreRootOpts: defaultRootOpts(s.Root),
		PlainHTTP:     true,
		CaFile:        filepath.Join(t.TempDir(), "missing.pem"),
	}
	err := CopyCmd(ctx, o, s, "registry://"+dstHost, ro)
	if err == nil || !strings.Contains(err.Error(), "reading CA file") {
		t.Fatalf("CopyCmd with a missing ca file returned %v, want a ca file error", err)
	}

	o.Insecure = true
	if err := CopyCmd(ctx, o, s, "registry://"+dstHost, ro); err != nil {
		t.Fatalf("CopyCmd read the ca file even though insecure was set: %v", err)
	}
}

// TestCopyCmd_Registry_OnlyFilter seeds two images in distinct repos, copies
// with --only=repo1, and asserts only repo1 reaches the target.
func TestCopyCmd_Registry_OnlyFilter(t *testing.T) {
	ctx := newTestContext(t)

	srcHost, _ := newLocalhostRegistry(t)
	seedImage(t, srcHost, "myorg/repo1", "v1")
	seedImage(t, srcHost, "myorg/repo2", "v1")

	s := newTestStore(t)
	rso := defaultRootOpts(s.Root)
	ro := defaultCliOpts()
	for _, repo := range []string{"myorg/repo1:v1", "myorg/repo2:v1"} {
		if err := storeImage(ctx, s, v1.Image{Name: srcHost + "/" + repo}, "", false, rso, ro, "", "", false); err != nil {
			t.Fatalf("storeImage %s: %v", repo, err)
		}
	}

	dstHost, dstOpts := newTestRegistry(t)
	o := &flags.CopyOpts{
		StoreRootOpts: defaultRootOpts(s.Root),
		PlainHTTP:     true,
		Only:          "repo1",
	}
	if err := CopyCmd(ctx, o, s, "registry://"+dstHost, ro); err != nil {
		t.Fatalf("CopyCmd with --only: %v", err)
	}

	// repo1 must be in target.
	ref1, err := goname.NewTag(dstHost+"/myorg/repo1:v1", goname.Insecure)
	if err != nil {
		t.Fatalf("goname.NewTag repo1: %v", err)
	}
	if _, err := remote.Get(ref1, dstOpts...); err != nil {
		t.Errorf("repo1 should be in target registry but was not found: %v", err)
	}

	// repo2 must NOT be in target.
	ref2, err := goname.NewTag(dstHost+"/myorg/repo2:v1", goname.Insecure)
	if err != nil {
		t.Fatalf("goname.NewTag repo2: %v", err)
	}
	if _, err := remote.Get(ref2, dstOpts...); err == nil {
		t.Error("repo2 should NOT be in target registry after --only=repo1, but was found")
	}
}

// TestCopyCmd_Registry_TypeFilter verifies --type restricts a registry copy to just the matching content type, leaving other types out of the target.
func TestCopyCmd_Registry_TypeFilter(t *testing.T) {
	ctx := newTestContext(t)

	srcHost, _ := newLocalhostRegistry(t)
	seedImage(t, srcHost, "myorg/animage", "v1")

	s := newTestStore(t)
	rso := defaultRootOpts(s.Root)
	ro := defaultCliOpts()
	if err := storeImage(ctx, s, v1.Image{Name: srcHost + "/myorg/animage:v1"}, "", false, rso, ro, "", "", false); err != nil {
		t.Fatalf("storeImage: %v", err)
	}
	if err := AddChartCmd(ctx, newAddChartOpts(chartTestdataDir, ""), s, "rancher-cluster-templates-0.5.2.tgz", rso, ro); err != nil {
		t.Fatalf("AddChartCmd: %v", err)
	}

	dstHost, dstOpts := newTestRegistry(t)
	o := &flags.CopyOpts{
		StoreRootOpts: defaultRootOpts(s.Root),
		PlainHTTP:     true,
		TypeFilter:    "image",
	}
	if err := CopyCmd(ctx, o, s, "registry://"+dstHost, ro); err != nil {
		t.Fatalf("CopyCmd with --type image: %v", err)
	}

	imgRef, err := goname.NewTag(dstHost+"/myorg/animage:v1", goname.Insecure)
	if err != nil {
		t.Fatalf("goname.NewTag image: %v", err)
	}
	if _, err := remote.Get(imgRef, dstOpts...); err != nil {
		t.Errorf("image should be in target registry but was not found: %v", err)
	}

	chartRef, err := goname.NewTag(dstHost+"/hauler/rancher-cluster-templates:0.5.2", goname.Insecure)
	if err != nil {
		t.Fatalf("goname.NewTag chart: %v", err)
	}
	if _, err := remote.Get(chartRef, dstOpts...); err == nil {
		t.Error("chart should NOT be in target registry after --type image, but was found")
	}
}

// TestCopyCmd_Registry_SigTagDerivation seeds a base image along with cosign
// v2 signature artifacts, adds everything to the store via AddImage (which
// auto-discovers the .sig/.att/.sbom tags), then copies to a target registry
// and verifies the sig arrives at the expected sha256-<hex>.sig tag.
func TestCopyCmd_Registry_SigTagDerivation(t *testing.T) {
	ctx := newTestContext(t)

	srcHost, _ := newLocalhostRegistry(t)
	srcImg := seedImage(t, srcHost, "test/signed", "v1")
	seedCosignV2Artifacts(t, srcHost, "test/signed", srcImg)

	// AddImage discovers and stores the .sig/.att/.sbom tags automatically.
	s := newTestStore(t)
	if _, err := s.AddImage(ctx, srcHost+"/test/signed:v1", "", false, "", false, ""); err != nil {
		t.Fatalf("AddImage: %v", err)
	}

	dstHost, dstOpts := newTestRegistry(t)
	o := &flags.CopyOpts{
		StoreRootOpts: defaultRootOpts(s.Root),
		PlainHTTP:     true,
	}
	if err := CopyCmd(ctx, o, s, "registry://"+dstHost, defaultCliOpts()); err != nil {
		t.Fatalf("CopyCmd: %v", err)
	}

	// Compute the expected cosign sig tag from the image's manifest digest.
	hash, err := srcImg.Digest()
	if err != nil {
		t.Fatalf("srcImg.Digest: %v", err)
	}
	sigTag := strings.ReplaceAll(hash.String(), ":", "-") + ".sig"

	sigRef, err := goname.NewTag(dstHost+"/test/signed:"+sigTag, goname.Insecure)
	if err != nil {
		t.Fatalf("goname.NewTag sigRef: %v", err)
	}
	if _, err := remote.Get(sigRef, dstOpts...); err != nil {
		t.Errorf("sig not found at expected tag %s in target registry: %v", sigTag, err)
	}
}

// TestCopyRegistryRoutesPlatformSigs seeds a multi-arch index whose amd64
// child carries its own cosign sig distinct from the index-level sig (the
// registry.k8s.io/csi-attacher shape), stores it, copies to a second
// registry, and verifies BOTH sigs land on their own subject's cosign tag
// rather than the child sig being dropped or misrouted to the index's tag.
func TestCopyRegistryRoutesPlatformSigs(t *testing.T) {
	ctx := newTestContext(t)

	srcHost, srcOpts := newLocalhostRegistry(t)
	dstHost, dstOpts := newTestRegistry(t)
	idxDigest, childDigest := seedMultiArchWithPlatformSig(t, srcHost, "repro/multi", "v1", srcOpts...)

	s := newTestStore(t)
	rso := defaultRootOpts(s.Root)
	ro := defaultCliOpts()
	if err := storeImage(ctx, s, v1.Image{Name: srcHost + "/repro/multi:v1"}, "", false, rso, ro, "", "", false); err != nil {
		t.Fatalf("storeImage: %v", err)
	}

	o := &flags.CopyOpts{StoreRootOpts: rso, PlainHTTP: true}
	if err := CopyCmd(ctx, o, s, "registry://"+dstHost, ro); err != nil {
		t.Fatalf("CopyCmd: %v", err)
	}

	for _, d := range []gcrv1.Hash{idxDigest, childDigest} {
		sigRef, err := goname.NewTag(dstHost+"/repro/multi:"+strings.ReplaceAll(d.String(), ":", "-")+".sig", goname.Insecure)
		if err != nil {
			t.Fatalf("goname.NewTag: %v", err)
		}
		if _, err := remote.Head(sigRef, dstOpts...); err != nil {
			t.Errorf("sig for subject %s not found at destination %s: %v", d, sigRef, err)
		}
	}
}

// TestCopyRegistryOldFormatSigFallback verifies that a store entry with a
// plain sig kind and no subject annotation -- the shape an archive written
// before the subject annotation was introduced would still carry -- still
// routes via the refDigest pre-pass map rather than being dropped.
func TestCopyRegistryOldFormatSigFallback(t *testing.T) {
	ctx := newTestContext(t)

	srcHost, srcOpts := newLocalhostRegistry(t)
	dstHost, dstOpts := newTestRegistry(t)

	baseImg := seedImage(t, srcHost, "repro/old", "v1", srcOpts...)
	seedCosignV2Artifacts(t, srcHost, "repro/old", baseImg, srcOpts...)

	s := newTestStore(t)
	rso := defaultRootOpts(s.Root)
	ro := defaultCliOpts()
	if err := storeImage(ctx, s, v1.Image{Name: srcHost + "/repro/old:v1"}, "", false, rso, ro, "", "", false); err != nil {
		t.Fatalf("storeImage: %v", err)
	}

	// Simulate an old-format archive: strip the subject annotation from every
	// sig-kind entry, mimicking a store written by an older hauler.
	stripSubjectAnnotations(t, s)

	o := &flags.CopyOpts{StoreRootOpts: rso, PlainHTTP: true}
	if err := CopyCmd(ctx, o, s, "registry://"+dstHost, ro); err != nil {
		t.Fatalf("CopyCmd: %v", err)
	}

	d, err := baseImg.Digest()
	if err != nil {
		t.Fatalf("baseImg.Digest: %v", err)
	}
	sigRef, err := goname.NewTag(dstHost+"/repro/old:"+strings.ReplaceAll(d.String(), ":", "-")+".sig", goname.Insecure)
	if err != nil {
		t.Fatalf("goname.NewTag: %v", err)
	}
	if _, err := remote.Head(sigRef, dstOpts...); err != nil {
		t.Errorf("old-format sig not routed via refDigest fallback: %v", err)
	}
}

// TestCopyCmd_Registry_IgnoreErrors verifies that a push failure to a
// non-listening address is swallowed when IgnoreErrors is set.
func TestCopyCmd_Registry_IgnoreErrors(t *testing.T) {
	ctx := newTestContext(t)

	srcHost, _ := newLocalhostRegistry(t)
	seedImage(t, srcHost, "test/ignore", "v1")

	s := newTestStore(t)
	rso := defaultRootOpts(s.Root)
	ro := defaultCliOpts()
	if err := storeImage(ctx, s, v1.Image{Name: srcHost + "/test/ignore:v1"}, "", false, rso, ro, "", "", false); err != nil {
		t.Fatalf("storeImage: %v", err)
	}

	// localhost:1 is a port that is never listening.
	o := &flags.CopyOpts{
		StoreRootOpts: defaultRootOpts(s.Root),
		PlainHTTP:     true,
	}
	roIgnore := defaultCliOpts()
	roIgnore.IgnoreErrors = true
	if err := CopyCmd(ctx, o, s, "registry://localhost:1", roIgnore); err != nil {
		t.Errorf("expected no error with IgnoreErrors=true, got: %v", err)
	}
}

// TestCopyCmd_Registry_IgnoreErrors_EnvVar verifies that a push failure to a
// non-listening address is swallowed when HAULER_IGNORE_ERRORS=true is set via
// the environment alone, without --ignore-errors. This is a regression test:
// retry.Operation used to mutate the shared ro.IgnoreErrors from the env var as
// a side effect, so the ro.IgnoreErrors read immediately after it always saw
// the env var. Now that retry.Operation is a pure read via
// flags.ShouldIgnoreErrors, the check after it must not silently start
// aborting on the first failure again.
func TestCopyCmd_Registry_IgnoreErrors_EnvVar(t *testing.T) {
	ctx := newTestContext(t)

	srcHost, _ := newLocalhostRegistry(t)
	seedImage(t, srcHost, "test/ignore-env", "v1")

	s := newTestStore(t)
	rso := defaultRootOpts(s.Root)
	ro := defaultCliOpts()
	if err := storeImage(ctx, s, v1.Image{Name: srcHost + "/test/ignore-env:v1"}, "", false, rso, ro, "", "", false); err != nil {
		t.Fatalf("storeImage: %v", err)
	}

	// localhost:1 is a port that is never listening.
	o := &flags.CopyOpts{
		StoreRootOpts: defaultRootOpts(s.Root),
		PlainHTTP:     true,
	}
	roEnv := defaultCliOpts()
	t.Setenv(consts.HaulerIgnoreErrors, "true")
	if err := CopyCmd(ctx, o, s, "registry://localhost:1", roEnv); err != nil {
		t.Errorf("expected no error with HAULER_IGNORE_ERRORS=true, got: %v", err)
	}
	if roEnv.IgnoreErrors {
		t.Fatal("expected ro.IgnoreErrors to remain false: CopyCmd must not mutate ro")
	}
}

// TestCopyCmd_Registry_IgnoreErrors_EnvVar_MultipleArtifacts verifies that, with
// HAULER_IGNORE_ERRORS=true set via the environment only, a copy failure for one
// artifact does not prevent CopyCmd from continuing on to push the remaining
// artifacts to the target registry.
func TestCopyCmd_Registry_IgnoreErrors_EnvVar_MultipleArtifacts(t *testing.T) {
	ctx := newTestContext(t)

	srcHost, _ := newLocalhostRegistry(t)
	seedImage(t, srcHost, "test/ignore-env-a", "v1")
	seedImage(t, srcHost, "test/ignore-env-b", "v1")

	s := newTestStore(t)
	rso := defaultRootOpts(s.Root)
	ro := defaultCliOpts()
	for _, repo := range []string{"test/ignore-env-a:v1", "test/ignore-env-b:v1"} {
		if err := storeImage(ctx, s, v1.Image{Name: srcHost + "/" + repo}, "", false, rso, ro, "", "", false); err != nil {
			t.Fatalf("storeImage %s: %v", repo, err)
		}
	}

	// Seed an undeliverable referrer descriptor directly, per the technique used
	// in TestCopy_UndeliverableArtifact_RespectsIgnoreErrors, so that one artifact
	// fails ref-rewriting (copy.go's earlier IgnoreErrors check) while the two
	// images above should still make it to the target registry.
	desc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.Digest("sha256:not a valid digest"),
		Size:      1,
		Annotations: map[string]string{
			ocispec.AnnotationRefName:     "myorg/undeliverable",
			consts.ContainerdImageNameKey: "myorg/undeliverable",
			consts.KindAnnotationName:     consts.KindAnnotationReferrers + "/" + strings.Repeat("a", 64),
		},
	}
	if err := s.OCI.AddIndex(desc); err != nil {
		t.Fatalf("AddIndex: %v", err)
	}

	dstHost, dstOpts := newTestRegistry(t)
	o := &flags.CopyOpts{
		StoreRootOpts: defaultRootOpts(s.Root),
		PlainHTTP:     true,
	}
	roEnv := defaultCliOpts()
	t.Setenv(consts.HaulerIgnoreErrors, "true")
	if err := CopyCmd(ctx, o, s, "registry://"+dstHost, roEnv); err != nil {
		t.Fatalf("expected no error with HAULER_IGNORE_ERRORS=true, got: %v", err)
	}

	for _, repo := range []string{"test/ignore-env-a", "test/ignore-env-b"} {
		ref, err := goname.NewTag(dstHost+"/"+repo+":v1", goname.Insecure)
		if err != nil {
			t.Fatalf("goname.NewTag %s: %v", repo, err)
		}
		if _, err := remote.Get(ref, dstOpts...); err != nil {
			t.Errorf("%s should be in target registry despite unrelated undeliverable artifact, but was not found: %v", repo, err)
		}
	}
}

// TestCopy_UndeliverableArtifact_RespectsIgnoreErrors verifies that when
// CopyCmd's registry branch derives an unparseable destination ref for an
// artifact (RewriteRefToRegistry failure), the walk fails by default and
// only swallows the error when --ignore-errors is set (#667).
//
// AnnotationRefName is validated on the way into the store's index (AddIndex
// parses it), so a malformed ref name can never reach CopyCmd's walk. The
// referrer destRef, however, is derived from the descriptor's raw Digest
// field ("<repo>@<digest>"), which is never validated as a reference. Seeding
// a referrer descriptor with a Digest containing a space reproduces the
// derivation failure without needing an actually malformed AnnotationRefName.
func TestCopy_UndeliverableArtifact_RespectsIgnoreErrors(t *testing.T) {
	ctx := newTestContext(t)

	buildStore := func(t *testing.T) *store.Layout {
		s := newTestStore(t)
		desc := ocispec.Descriptor{
			MediaType: ocispec.MediaTypeImageManifest,
			Digest:    digest.Digest("sha256:not a valid digest"),
			Size:      1,
			Annotations: map[string]string{
				ocispec.AnnotationRefName:     "myorg/myimage",
				consts.ContainerdImageNameKey: "myorg/myimage",
				consts.KindAnnotationName:     consts.KindAnnotationReferrers + "/" + strings.Repeat("a", 64),
			},
		}
		if err := s.OCI.AddIndex(desc); err != nil {
			t.Fatalf("AddIndex: %v", err)
		}
		return s
	}

	dstHost, _ := newTestRegistry(t)

	t.Run("default returns error", func(t *testing.T) {
		s := buildStore(t)
		o := &flags.CopyOpts{StoreRootOpts: defaultRootOpts(s.Root), PlainHTTP: true}
		if err := CopyCmd(ctx, o, s, "registry://"+dstHost, defaultCliOpts()); err == nil {
			t.Fatal("expected error for undeliverable artifact, got nil")
		}
	})

	t.Run("ignore errors returns nil", func(t *testing.T) {
		s := buildStore(t)
		o := &flags.CopyOpts{StoreRootOpts: defaultRootOpts(s.Root), PlainHTTP: true}
		ro := defaultCliOpts()
		ro.IgnoreErrors = true
		if err := CopyCmd(ctx, o, s, "registry://"+dstHost, ro); err != nil {
			t.Errorf("expected no error with IgnoreErrors=true, got: %v", err)
		}
	})

	// Regression test: with retry.Operation no longer mutating the shared
	// ro.IgnoreErrors as a side effect, the ref-rewrite failure check earlier in
	// CopyCmd's registry walk must still honor HAULER_IGNORE_ERRORS set via the
	// environment alone, without --ignore-errors.
	t.Run("ignore errors via env var returns nil", func(t *testing.T) {
		s := buildStore(t)
		o := &flags.CopyOpts{StoreRootOpts: defaultRootOpts(s.Root), PlainHTTP: true}
		ro := defaultCliOpts()
		t.Setenv(consts.HaulerIgnoreErrors, "true")
		if err := CopyCmd(ctx, o, s, "registry://"+dstHost, ro); err != nil {
			t.Errorf("expected no error with HAULER_IGNORE_ERRORS=true, got: %v", err)
		}
		if ro.IgnoreErrors {
			t.Fatal("expected ro.IgnoreErrors to remain false: CopyCmd must not mutate ro")
		}
	})
}

// TestCopyCmd_Registry_InvalidFilenameSkipTest verifies that CopyCmd emits a
// warning and skips file artifacts whose names begin with characters invalid
// as OCI tag starts, rather than attempting to push them to the registry.
func TestCopyCmd_Registry_InvalidFilenameSkipTest(t *testing.T) {
	ctx := newTestContext(t)
	srcDir := t.TempDir()

	files := []struct {
		name    string
		content string
		valid   bool
	}{
		{".test", "dot", false},
		{"-test", "dash", false},
		{"+test", "plus", false},
		{"_test", "underscore", false},
		{"valid.txt", "valid content", true},
	}

	s := newTestStore(t)
	for _, pf := range files {
		p := filepath.Join(srcDir, pf.name)
		if err := os.WriteFile(p, []byte(pf.content), 0644); err != nil {
			t.Fatalf("WriteFile %s: %v", pf.name, err)
		}
		if err := storeFile(ctx, s, v1.File{Path: p}, defaultCliOpts(), defaultRootOpts(s.Root)); err != nil {
			t.Fatalf("storeFile %s: %v", pf.name, err)
		}
	}

	var buf bytes.Buffer
	logger := zerolog.New(&buf)
	ctx = logger.WithContext(ctx)

	dstHost, _ := newTestRegistry(t)
	o := &flags.CopyOpts{
		StoreRootOpts: defaultRootOpts(s.Root),
		PlainHTTP:     true,
	}
	if err := CopyCmd(ctx, o, s, "registry://"+dstHost, defaultCliOpts()); err != nil {
		t.Fatalf("CopyCmd: %v", err)
	}

	logs := buf.String()

	// each invalid file should have triggered a skip warning, check output to see if it contains warning string
	for _, pf := range files {
		if pf.valid {
			continue
		}
		// hauler normalizes + to - in refs
		refName := strings.ReplaceAll(pf.name, "+", "-")
		expected := fmt.Sprintf("hauler/%s:latest", refName)
		if !strings.Contains(logs, expected) || !strings.Contains(logs, "skipping file artifact") {
			t.Errorf("expected skip warning for [%s] in logs, got: %s", pf.name, logs)
		}
	}
}

// --------------------------------------------------------------------------
// Directory copy tests
// --------------------------------------------------------------------------

// TestCopyCmd_Dir_Files copies a file artifact to a directory target and
// verifies the file appears under its original basename.
func TestCopyCmd_Dir_Files(t *testing.T) {
	ctx := newTestContext(t)

	content := "hello from hauler file"
	url := seedFileInHTTPServer(t, "data.txt", content)

	s := newTestStore(t)
	if err := storeFile(ctx, s, v1.File{Path: url}, defaultCliOpts(), defaultRootOpts(s.Root)); err != nil {
		t.Fatalf("storeFile: %v", err)
	}

	destDir := t.TempDir()
	o := &flags.CopyOpts{StoreRootOpts: defaultRootOpts(s.Root)}
	if err := CopyCmd(ctx, o, s, "dir://"+destDir, defaultCliOpts()); err != nil {
		t.Fatalf("CopyCmd dir: %v", err)
	}

	outPath := filepath.Join(destDir, "data.txt")
	data, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("file not found in destDir after dir copy: %v", err)
	}
	if string(data) != content {
		t.Errorf("file content mismatch: got %q, want %q", string(data), content)
	}
}

// TestCopyCmd_Dir_SkipsImages verifies that container images are not extracted
// when copying to a directory target.
func TestCopyCmd_Dir_SkipsImages(t *testing.T) {
	ctx := newTestContext(t)

	srcHost, _ := newLocalhostRegistry(t)
	seedImage(t, srcHost, "test/imgskip", "v1")

	s := newTestStore(t)
	rso := defaultRootOpts(s.Root)
	ro := defaultCliOpts()
	if err := storeImage(ctx, s, v1.Image{Name: srcHost + "/test/imgskip:v1"}, "", false, rso, ro, "", "", false); err != nil {
		t.Fatalf("storeImage: %v", err)
	}

	destDir := t.TempDir()
	o := &flags.CopyOpts{StoreRootOpts: defaultRootOpts(s.Root)}
	if err := CopyCmd(ctx, o, s, "dir://"+destDir, ro); err != nil {
		t.Fatalf("CopyCmd dir: %v", err)
	}

	entries, err := os.ReadDir(destDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Errorf("expected empty destDir for image-only store, found: %s", strings.Join(names, ", "))
	}
}

// TestCopyCmd_Dir_ImageTypeFiles verifies files shipped with an image config and titled layers (i.e. rke2 binaries) are copied to a directory target, single-platform and multi-platform, the same as extract.
func TestCopyCmd_Dir_ImageTypeFiles(t *testing.T) {
	ctx := newTestContext(t)
	host, rOpts := newLocalhostRegistry(t)

	buildImg := func(content []byte, title string) gcrv1.Image {
		img, err := mutate.Append(empty.Image, mutate.Addendum{
			Layer:       static.NewLayer(content, gvtypes.OCILayer),
			Annotations: map[string]string{ocispec.AnnotationTitle: title},
		})
		if err != nil {
			t.Fatalf("mutate.Append: %v", err)
		}
		img = mutate.MediaType(img, gvtypes.OCIManifestSchema1)
		return mutate.ConfigMediaType(img, gvtypes.MediaType(ocispec.MediaTypeImageConfig))
	}

	single, err := goname.NewTag(host+"/rke2/single:v1.31.5-rke2r1", goname.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(single, buildImg([]byte("installer"), "install.sh"), rOpts...); err != nil {
		t.Fatalf("remote.Write: %v", err)
	}

	idx := mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{Add: buildImg([]byte("amd64"), "rke2.linux-amd64"), Descriptor: gcrv1.Descriptor{MediaType: gvtypes.OCIManifestSchema1, Platform: &gcrv1.Platform{OS: "linux", Architecture: "amd64"}}},
		mutate.IndexAddendum{Add: buildImg([]byte("arm64"), "rke2.linux-arm64"), Descriptor: gcrv1.Descriptor{MediaType: gvtypes.OCIManifestSchema1, Platform: &gcrv1.Platform{OS: "linux", Architecture: "arm64"}}},
	)
	multi, err := goname.NewTag(host+"/rke2/multi:v1.31.5-rke2r1", goname.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.WriteIndex(multi, idx, rOpts...); err != nil {
		t.Fatalf("remote.WriteIndex: %v", err)
	}

	s := newTestStore(t)
	for _, ref := range []string{single.String(), multi.String()} {
		if _, err := s.AddImage(ctx, ref, "", false, "", false, "", rOpts...); err != nil {
			t.Fatalf("AddImage %s: %v", ref, err)
		}
	}

	destDir := t.TempDir()
	if err := CopyCmd(ctx, &flags.CopyOpts{StoreRootOpts: defaultRootOpts(s.Root)}, s, "dir://"+destDir, defaultCliOpts()); err != nil {
		t.Fatalf("CopyCmd dir: %v", err)
	}

	for _, want := range []string{"install.sh", "rke2.linux-amd64", "rke2.linux-arm64"} {
		if _, err := os.Stat(filepath.Join(destDir, want)); err != nil {
			t.Errorf("expected [%s] in the directory target: %v", want, err)
		}
	}
	entries, err := os.ReadDir(destDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "sha256:") {
			t.Errorf("unexpected digest-named file [%s]", e.Name())
		}
	}
}

// TestCopyCmd_Dir_Charts copies a local Helm chart artifact to a directory
// target and verifies a .tgz file is present.
func TestCopyCmd_Dir_Charts(t *testing.T) {
	ctx := newTestContext(t)

	s := newTestStore(t)
	rso := defaultRootOpts(s.Root)
	ro := defaultCliOpts()

	o := newAddChartOpts(chartTestdataDir, "")
	if err := AddChartCmd(ctx, o, s, "rancher-cluster-templates-0.5.2.tgz", rso, ro); err != nil {
		t.Fatalf("AddChartCmd: %v", err)
	}

	destDir := t.TempDir()
	copyOpts := &flags.CopyOpts{StoreRootOpts: defaultRootOpts(s.Root)}
	if err := CopyCmd(ctx, copyOpts, s, "dir://"+destDir, ro); err != nil {
		t.Fatalf("CopyCmd dir charts: %v", err)
	}

	entries, err := os.ReadDir(destDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}

	var found bool
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tgz") || strings.HasSuffix(e.Name(), ".tar.gz") {
			found = true
			break
		}
	}
	if !found {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Errorf("no .tgz found in destDir after chart copy... found: %v", names)
	}
}

// TestCopyCmd_Dir_TypeFilter verifies --type restricts a directory copy to just the matching content type, leaving other types out of destDir.
func TestCopyCmd_Dir_TypeFilter(t *testing.T) {
	ctx := newTestContext(t)

	s := newTestStore(t)
	rso := defaultRootOpts(s.Root)
	ro := defaultCliOpts()

	if err := AddChartCmd(ctx, newAddChartOpts(chartTestdataDir, ""), s, "rancher-cluster-templates-0.5.2.tgz", rso, ro); err != nil {
		t.Fatalf("AddChartCmd: %v", err)
	}
	content := "hello from hauler file"
	url := seedFileInHTTPServer(t, "data.txt", content)
	if err := storeFile(ctx, s, v1.File{Path: url}, ro, rso); err != nil {
		t.Fatalf("storeFile: %v", err)
	}

	destDir := t.TempDir()
	o := &flags.CopyOpts{StoreRootOpts: defaultRootOpts(s.Root), TypeFilter: "file"}
	if err := CopyCmd(ctx, o, s, "dir://"+destDir, ro); err != nil {
		t.Fatalf("CopyCmd with --type file: %v", err)
	}

	if _, err := os.ReadFile(filepath.Join(destDir, "data.txt")); err != nil {
		t.Errorf("file should be in destDir after --type file, but was not found: %v", err)
	}

	entries, err := os.ReadDir(destDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tgz") || strings.HasSuffix(e.Name(), ".tar.gz") {
			t.Errorf("chart %q should NOT be in destDir after --type file, but was found", e.Name())
		}
	}
}

// TestCopyCmd_Dir_TypeImage verifies --type image on a directory target writes the store's images as an OCI layout and leaves files out.
func TestCopyCmd_Dir_TypeImage(t *testing.T) {
	ctx := newTestContext(t)

	srcHost, _ := newLocalhostRegistry(t)
	img := seedImage(t, srcHost, "test/dirimg", "v1")

	s := newTestStore(t)
	rso := defaultRootOpts(s.Root)
	ro := defaultCliOpts()
	if err := storeImage(ctx, s, v1.Image{Name: srcHost + "/test/dirimg:v1"}, "", false, rso, ro, "", "", false); err != nil {
		t.Fatalf("storeImage: %v", err)
	}
	url := seedFileInHTTPServer(t, "data.txt", "hello")
	if err := storeFile(ctx, s, v1.File{Path: url}, ro, rso); err != nil {
		t.Fatalf("storeFile: %v", err)
	}

	destDir := t.TempDir()
	o := &flags.CopyOpts{StoreRootOpts: defaultRootOpts(s.Root), TypeFilter: "image"}
	if err := CopyCmd(ctx, o, s, "dir://"+destDir, ro); err != nil {
		t.Fatalf("CopyCmd --type image: %v", err)
	}

	if _, err := os.Stat(filepath.Join(destDir, "data.txt")); err == nil {
		t.Error("data.txt should not be extracted with --type image")
	}

	dest, err := store.NewLayout(destDir)
	if err != nil {
		t.Fatalf("NewLayout(destDir): %v", err)
	}
	if n := countArtifactsInStore(t, dest); n != 1 {
		t.Errorf("expected 1 artifact in OCI layout, got %d", n)
	}
	assertArtifactInStore(t, dest, "test/dirimg:v1")

	want, err := img.Digest()
	if err != nil {
		t.Fatalf("img.Digest: %v", err)
	}
	if got := storedDigest(t, dest, "test/dirimg:v1"); got != want.String() {
		t.Errorf("digest = %s, want %s", got, want)
	}
	// Every layer blob must have been copied, not just the manifest.
	layers, err := img.Layers()
	if err != nil {
		t.Fatalf("img.Layers: %v", err)
	}
	for _, layer := range layers {
		d, err := layer.Digest()
		if err != nil {
			t.Fatalf("layer.Digest: %v", err)
		}
		if _, err := os.Stat(filepath.Join(destDir, "blobs", d.Algorithm, d.Hex)); err != nil {
			t.Errorf("layer blob %s missing: %v", d, err)
		}
	}
}
