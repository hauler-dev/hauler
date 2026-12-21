package store

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	goname "github.com/google/go-containerregistry/pkg/name"
	gcrv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	gvtypes "github.com/google/go-containerregistry/pkg/v1/types"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/rs/zerolog"

	"hauler.dev/go/hauler/v2/internal/flags"
	v1 "hauler.dev/go/hauler/v2/pkg/apis/hauler.cattle.io/v1"
	"hauler.dev/go/hauler/v2/pkg/consts"
)

// chartTestdataDir is defined in add_test.go as "../../../../testdata".

func TestExtractCmd_File(t *testing.T) {
	ctx := newTestContext(t)
	s := newTestStore(t)

	fileContent := "hello extract test"
	url := seedFileInHTTPServer(t, "extract-me.txt", fileContent)
	if err := storeFile(ctx, s, v1.File{Path: url}, defaultCliOpts(), defaultRootOpts(s.Root)); err != nil {
		t.Fatalf("storeFile: %v", err)
	}

	// the file is stored as hauler/extract-me.txt:latest and a ref matches it like store remove
	ref := "hauler/extract-me.txt:latest"

	destDir := t.TempDir()
	eo := &flags.ExtractOpts{
		Force:          true,
		StoreRootOpts:  defaultRootOpts(s.Root),
		DestinationDir: destDir,
	}

	if err := ExtractCmd(ctx, eo, s, ref, nil); err != nil {
		t.Fatalf("ExtractCmd: %v", err)
	}

	// The file mapper writes the layer using its AnnotationTitle ("extract-me.txt").
	outPath := filepath.Join(destDir, "extract-me.txt")
	data, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("expected extracted file at %s: %v", outPath, err)
	}
	if string(data) != fileContent {
		t.Errorf("content mismatch: got %q, want %q", string(data), fileContent)
	}
}

func TestExtractCmd_Chart(t *testing.T) {
	ctx := newTestContext(t)
	s := newTestStore(t)
	rso := defaultRootOpts(s.Root)
	ro := defaultCliOpts()

	o := newAddChartOpts(chartTestdataDir, "")
	if err := AddChartCmd(ctx, o, s, "rancher-cluster-templates-0.5.2.tgz", rso, ro); err != nil {
		t.Fatalf("AddChartCmd: %v", err)
	}

	// Chart stored as "hauler/rancher-cluster-templates:0.5.2".
	ref := "hauler/rancher-cluster-templates:0.5.2"

	destDir := t.TempDir()
	eo := &flags.ExtractOpts{
		Force:          true,
		StoreRootOpts:  defaultRootOpts(s.Root),
		DestinationDir: destDir,
	}

	if err := ExtractCmd(ctx, eo, s, ref, nil); err != nil {
		t.Fatalf("ExtractCmd: %v", err)
	}

	// The chart mapper writes the chart layer as a .tgz (using AnnotationTitle,
	// or "chart.tar.gz" as fallback).
	entries, err := os.ReadDir(destDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}

	found := false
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
		t.Errorf("expected a .tgz or .tar.gz in destDir, got: %v", names)
	}
}

func TestExtractCmd_NotFound(t *testing.T) {
	ctx := newTestContext(t)
	s := newTestStore(t)

	eo := &flags.ExtractOpts{
		Force:          true,
		StoreRootOpts:  defaultRootOpts(s.Root),
		DestinationDir: t.TempDir(),
	}

	err := ExtractCmd(ctx, eo, s, "hauler/nonexistent:v99", nil)
	if err == nil {
		t.Fatal("expected error for nonexistent ref, got nil")
	}
	if !strings.Contains(err.Error(), "not found in store") {
		t.Errorf("expected 'not found in store' in error, got: %v", err)
	}
}

func TestExtractCmd_OciArtifactKindImage(t *testing.T) {
	// OCI artifacts pulled from a registry via AddImage() are always labelled
	// kind=KindAnnotationImage regardless of their actual content type (file,
	// chart, etc.).  ExtractCmd must still dispatch via the manifest's
	// Config.MediaType — not the kind annotation — so extraction works correctly.
	ctx := newTestContext(t)

	// newLocalhostRegistry is required: s.AddImage uses authn.DefaultKeychain and
	// go-containerregistry auto-selects plain HTTP only for "localhost:" hosts.
	host, rOpts := newLocalhostRegistry(t)

	// Build a synthetic OCI file artifact:
	//   config.MediaType = FileLocalConfigMediaType  (triggers Files() mapper)
	//   layer.MediaType  = FileLayerMediaType
	//   layer annotation  AnnotationTitle = "oci-pulled-file.txt"
	fileContent := []byte("oci file content from registry")
	fileLayer := static.NewLayer(fileContent, gvtypes.MediaType(consts.FileLayerMediaType))
	img, err := mutate.Append(empty.Image, mutate.Addendum{
		Layer: fileLayer,
		Annotations: map[string]string{
			ocispec.AnnotationTitle: "oci-pulled-file.txt",
		},
	})
	if err != nil {
		t.Fatalf("mutate.Append: %v", err)
	}
	img = mutate.MediaType(img, gvtypes.OCIManifestSchema1)
	img = mutate.ConfigMediaType(img, gvtypes.MediaType(consts.FileLocalConfigMediaType))

	ref := host + "/oci-artifacts/myfile:v1"
	tag, err := goname.NewTag(ref, goname.Insecure)
	if err != nil {
		t.Fatalf("goname.NewTag: %v", err)
	}
	if err := remote.Write(tag, img, rOpts...); err != nil {
		t.Fatalf("remote.Write: %v", err)
	}

	// Pull into a fresh store — AddImage sets kind=KindAnnotationImage on all manifests.
	s := newTestStore(t)
	if _, err := s.AddImage(ctx, ref, "", false, "", false, "", rOpts...); err != nil {
		t.Fatalf("AddImage: %v", err)
	}

	// ExtractCmd receives the short ref (no registry prefix) as stored in AnnotationRefName.
	destDir := t.TempDir()
	eo := &flags.ExtractOpts{
		Force:          true,
		StoreRootOpts:  defaultRootOpts(s.Root),
		DestinationDir: destDir,
	}
	if err := ExtractCmd(ctx, eo, s, "oci-artifacts/myfile:v1", nil); err != nil {
		t.Fatalf("ExtractCmd: %v", err)
	}

	// Files() mapper uses AnnotationTitle → "oci-pulled-file.txt".
	outPath := filepath.Join(destDir, "oci-pulled-file.txt")
	data, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("expected extracted file at %s: %v", outPath, err)
	}
	if string(data) != string(fileContent) {
		t.Errorf("content mismatch: got %q, want %q", string(data), string(fileContent))
	}
}

func TestExtractCmd_OciImageIndex_NoBinFiles(t *testing.T) {
	// Regression test: extracting an OCI image index whose platform manifests
	// carry binary layers with AnnotationTitle must yield only the named binary
	// files — no sha256:<digest>.bin metadata files.
	// Before the fix, decoding the index as an ocispec.Manifest produced an
	// empty Config.MediaType, causing FromManifest to select Default() mapper
	// which wrote config blobs and child manifests as sha256:<digest>.bin.
	ctx := newTestContext(t)
	host, rOpts := newLocalhostRegistry(t)

	buildPlatformImg := func(content []byte, title string) gcrv1.Image {
		layer := static.NewLayer(content, gvtypes.OCILayer)
		img, err := mutate.Append(empty.Image, mutate.Addendum{
			Layer: layer,
			Annotations: map[string]string{
				ocispec.AnnotationTitle: title,
			},
		})
		if err != nil {
			t.Fatalf("mutate.Append: %v", err)
		}
		img = mutate.MediaType(img, gvtypes.OCIManifestSchema1)
		img = mutate.ConfigMediaType(img, gvtypes.MediaType(ocispec.MediaTypeImageConfig))
		return img
	}

	amd64Img := buildPlatformImg([]byte("amd64 binary content"), "mybinary.linux-amd64")
	arm64Img := buildPlatformImg([]byte("arm64 binary content"), "mybinary.linux-arm64")

	idx := mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{
			Add: amd64Img,
			Descriptor: gcrv1.Descriptor{
				MediaType: gvtypes.OCIManifestSchema1,
				Platform:  &gcrv1.Platform{OS: "linux", Architecture: "amd64"},
			},
		},
		mutate.IndexAddendum{
			Add: arm64Img,
			Descriptor: gcrv1.Descriptor{
				MediaType: gvtypes.OCIManifestSchema1,
				Platform:  &gcrv1.Platform{OS: "linux", Architecture: "arm64"},
			},
		},
	)

	ref := host + "/binaries/mybinary:v1"
	tag, err := goname.NewTag(ref, goname.Insecure)
	if err != nil {
		t.Fatalf("goname.NewTag: %v", err)
	}
	if err := remote.WriteIndex(tag, idx, rOpts...); err != nil {
		t.Fatalf("remote.WriteIndex: %v", err)
	}

	s := newTestStore(t)
	if _, err := s.AddImage(ctx, ref, "", false, "", false, "", rOpts...); err != nil {
		t.Fatalf("AddImage: %v", err)
	}

	destDir := t.TempDir()
	eo := &flags.ExtractOpts{
		Force:          true,
		StoreRootOpts:  defaultRootOpts(s.Root),
		DestinationDir: destDir,
	}
	if err := ExtractCmd(ctx, eo, s, "binaries/mybinary:v1", nil); err != nil {
		t.Fatalf("ExtractCmd: %v", err)
	}

	entries, err := os.ReadDir(destDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}

	// No sha256: digest-named files should be extracted
	for _, n := range names {
		if strings.HasPrefix(n, "sha256:") {
			t.Errorf("unexpected digest-named file %q extracted (all files: %v)", n, names)
		}
	}

	// Both platform binaries must be present
	for _, want := range []string{"mybinary.linux-amd64", "mybinary.linux-arm64"} {
		found := false
		for _, n := range names {
			if n == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected binary %q not found... got: %v", want, names)
		}
	}
}

func TestExtractCmd_NestedImageIndex_NoBinFiles(t *testing.T) {
	// Regression test: extracting a nested OCI image index (outer index whose only
	// children are inner indexes, which in turn contain the platform manifests) must
	// yield only the named binary files — no sha256:<digest>.bin metadata files.
	// firstLeafManifest must descend through the outer index into the inner index to
	// find a leaf manifest so that FromManifest selects the correct Files() mapper.
	ctx := newTestContext(t)
	host, rOpts := newLocalhostRegistry(t)

	buildPlatformImg := func(content []byte, title string) gcrv1.Image {
		layer := static.NewLayer(content, gvtypes.OCILayer)
		img, err := mutate.Append(empty.Image, mutate.Addendum{
			Layer: layer,
			Annotations: map[string]string{
				ocispec.AnnotationTitle: title,
			},
		})
		if err != nil {
			t.Fatalf("mutate.Append: %v", err)
		}
		img = mutate.MediaType(img, gvtypes.OCIManifestSchema1)
		img = mutate.ConfigMediaType(img, gvtypes.MediaType(ocispec.MediaTypeImageConfig))
		return img
	}

	amd64Img := buildPlatformImg([]byte("amd64 binary content"), "mybinary.linux-amd64")
	arm64Img := buildPlatformImg([]byte("arm64 binary content"), "mybinary.linux-arm64")

	// Inner index contains the leaf platform manifests.
	innerIdx := mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{
			Add: amd64Img,
			Descriptor: gcrv1.Descriptor{
				MediaType: gvtypes.OCIManifestSchema1,
				Platform:  &gcrv1.Platform{OS: "linux", Architecture: "amd64"},
			},
		},
		mutate.IndexAddendum{
			Add: arm64Img,
			Descriptor: gcrv1.Descriptor{
				MediaType: gvtypes.OCIManifestSchema1,
				Platform:  &gcrv1.Platform{OS: "linux", Architecture: "arm64"},
			},
		},
	)

	// Outer index contains only the inner index — all children are indexes.
	outerIdx := mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{
			Add: innerIdx,
			Descriptor: gcrv1.Descriptor{
				MediaType: gvtypes.OCIImageIndex,
			},
		},
	)

	ref := host + "/binaries/nested:v1"
	tag, err := goname.NewTag(ref, goname.Insecure)
	if err != nil {
		t.Fatalf("goname.NewTag: %v", err)
	}
	if err := remote.WriteIndex(tag, outerIdx, rOpts...); err != nil {
		t.Fatalf("remote.WriteIndex: %v", err)
	}

	s := newTestStore(t)
	if _, err := s.AddImage(ctx, ref, "", false, "", false, "", rOpts...); err != nil {
		t.Fatalf("AddImage: %v", err)
	}

	destDir := t.TempDir()
	eo := &flags.ExtractOpts{
		Force:          true,
		StoreRootOpts:  defaultRootOpts(s.Root),
		DestinationDir: destDir,
	}
	if err := ExtractCmd(ctx, eo, s, "binaries/nested:v1", nil); err != nil {
		t.Fatalf("ExtractCmd: %v", err)
	}

	entries, err := os.ReadDir(destDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}

	// No sha256: digest-named files should be extracted.
	for _, n := range names {
		if strings.HasPrefix(n, "sha256:") {
			t.Errorf("unexpected digest-named file %q extracted (all files: %v)", n, names)
		}
	}

	// Both platform binaries must be present.
	for _, want := range []string{"mybinary.linux-amd64", "mybinary.linux-arm64"} {
		found := false
		for _, n := range names {
			if n == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected binary %q not found... got: %v", want, names)
		}
	}
}

func TestExtractCmd_ContainerImage_WritesTar(t *testing.T) {
	// A real container image (no AnnotationTitle on any layer) is written as a docker load compatible tar
	ctx := newTestContext(t)
	host, rOpts := newLocalhostRegistry(t)

	layer := static.NewLayer([]byte("layer content"), gvtypes.OCILayer)
	img, err := mutate.Append(empty.Image, mutate.Addendum{Layer: layer})
	if err != nil {
		t.Fatalf("mutate.Append: %v", err)
	}
	img = mutate.MediaType(img, gvtypes.OCIManifestSchema1)
	img = mutate.ConfigMediaType(img, gvtypes.MediaType(ocispec.MediaTypeImageConfig))

	ref := host + "/myapp/myimage:v1"
	tag, err := goname.NewTag(ref, goname.Insecure)
	if err != nil {
		t.Fatalf("goname.NewTag: %v", err)
	}
	if err := remote.Write(tag, img, rOpts...); err != nil {
		t.Fatalf("remote.Write: %v", err)
	}

	s := newTestStore(t)
	if _, err := s.AddImage(ctx, ref, "", false, "", false, "", rOpts...); err != nil {
		t.Fatalf("AddImage: %v", err)
	}

	destDir := t.TempDir()
	eo := &flags.ExtractOpts{
		Force:          true,
		StoreRootOpts:  defaultRootOpts(s.Root),
		DestinationDir: destDir,
	}
	if err := ExtractCmd(ctx, eo, s, "myapp/myimage:v1", nil); err != nil {
		t.Fatalf("ExtractCmd: %v", err)
	}

	assertOnlyEntries(t, destDir, imageTarName(ref))
	got, tags := loadImageTar(t, filepath.Join(destDir, imageTarName(ref)))
	assertSameImage(t, got, img)
	if len(tags) != 1 || !strings.HasSuffix(tags[0], "/myapp/myimage:v1") {
		t.Errorf("RepoTags = %v, want one tag ending in /myapp/myimage:v1", tags)
	}
}

func TestExtractCmd_ContainerImageIndex_WritesTar(t *testing.T) {
	// A real multi-arch container image index is written as a tar holding only the selected platform
	ctx := newTestContext(t)
	host, rOpts := newLocalhostRegistry(t)

	buildPlatformImg := func(content []byte) gcrv1.Image {
		layer := static.NewLayer(content, gvtypes.OCILayer)
		img, err := mutate.Append(empty.Image, mutate.Addendum{Layer: layer})
		if err != nil {
			t.Fatalf("mutate.Append: %v", err)
		}
		img = mutate.MediaType(img, gvtypes.OCIManifestSchema1)
		img = mutate.ConfigMediaType(img, gvtypes.MediaType(ocispec.MediaTypeImageConfig))
		return img
	}

	amd64Img := buildPlatformImg([]byte("amd64 content"))
	arm64Img := buildPlatformImg([]byte("arm64 content"))
	idx := mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{
			Add: amd64Img,
			Descriptor: gcrv1.Descriptor{
				MediaType: gvtypes.OCIManifestSchema1,
				Platform:  &gcrv1.Platform{OS: "linux", Architecture: "amd64"},
			},
		},
		mutate.IndexAddendum{
			Add: arm64Img,
			Descriptor: gcrv1.Descriptor{
				MediaType: gvtypes.OCIManifestSchema1,
				Platform:  &gcrv1.Platform{OS: "linux", Architecture: "arm64"},
			},
		},
	)

	ref := host + "/myapp/multiarch:v1"
	tag, err := goname.NewTag(ref, goname.Insecure)
	if err != nil {
		t.Fatalf("goname.NewTag: %v", err)
	}
	if err := remote.WriteIndex(tag, idx, rOpts...); err != nil {
		t.Fatalf("remote.WriteIndex: %v", err)
	}

	s := newTestStore(t)
	if _, err := s.AddImage(ctx, ref, "", false, "", false, "", rOpts...); err != nil {
		t.Fatalf("AddImage: %v", err)
	}

	t.Run("explicit platform", func(t *testing.T) {
		destDir := t.TempDir()
		eo := &flags.ExtractOpts{Force: true, StoreRootOpts: defaultRootOpts(s.Root), DestinationDir: destDir, Platform: "linux/arm64"}
		if err := ExtractCmd(ctx, eo, s, "myapp/multiarch:v1", nil); err != nil {
			t.Fatalf("ExtractCmd: %v", err)
		}
		assertOnlyEntries(t, destDir, imageTarName(ref))
		got, _ := loadImageTar(t, filepath.Join(destDir, imageTarName(ref)))
		assertSameImage(t, got, arm64Img)
	})

	t.Run("defaults to host arch", func(t *testing.T) {
		want := amd64Img
		if runtime.GOARCH == "arm64" {
			want = arm64Img
		} else if runtime.GOARCH != "amd64" {
			t.Skipf("no test platform for [%s]", runtime.GOARCH)
		}
		destDir := t.TempDir()
		eo := &flags.ExtractOpts{Force: true, StoreRootOpts: defaultRootOpts(s.Root), DestinationDir: destDir}
		if err := ExtractCmd(ctx, eo, s, "myapp/multiarch:v1", nil); err != nil {
			t.Fatalf("ExtractCmd: %v", err)
		}
		got, _ := loadImageTar(t, filepath.Join(destDir, imageTarName(ref)))
		assertSameImage(t, got, want)
	})

	t.Run("no matching platform fails", func(t *testing.T) {
		destDir := t.TempDir()
		eo := &flags.ExtractOpts{Force: true, StoreRootOpts: defaultRootOpts(s.Root), DestinationDir: destDir, Platform: "linux/s390x"}
		err := ExtractCmd(ctx, eo, s, "myapp/multiarch:v1", nil)
		if err == nil || !strings.Contains(err.Error(), "linux/amd64, linux/arm64") {
			t.Fatalf("expected an error listing available platforms, got %v", err)
		}
		assertOnlyEntries(t, destDir)
	})

	t.Run("platform without os or arch fails", func(t *testing.T) {
		for _, p := range []string{"linux", "/arm64", "linux/"} {
			destDir := t.TempDir()
			eo := &flags.ExtractOpts{Force: true, StoreRootOpts: defaultRootOpts(s.Root), DestinationDir: destDir, Platform: p}
			if err := ExtractCmd(ctx, eo, s, "myapp/multiarch:v1", nil); err == nil || !strings.Contains(err.Error(), "expected os/arch") {
				t.Errorf("--platform [%s]: expected an os/arch error, got %v", p, err)
			}
			assertOnlyEntries(t, destDir)
		}
	})
}

func TestExtractCmd_ContainerImage_PlatformMismatchFails(t *testing.T) {
	ctx := newTestContext(t)
	host, rOpts := newLocalhostRegistry(t)

	img, err := mutate.ConfigFile(empty.Image, &gcrv1.ConfigFile{OS: "linux", Architecture: "amd64"})
	if err != nil {
		t.Fatalf("mutate.ConfigFile: %v", err)
	}
	ref := host + "/myapp/amd64only:v1"
	tag, err := goname.NewTag(ref, goname.Insecure)
	if err != nil {
		t.Fatalf("goname.NewTag: %v", err)
	}
	if err := remote.Write(tag, img, rOpts...); err != nil {
		t.Fatalf("remote.Write: %v", err)
	}
	s := newTestStore(t)
	if _, err := s.AddImage(ctx, ref, "", false, "", false, "", rOpts...); err != nil {
		t.Fatalf("AddImage: %v", err)
	}

	destDir := t.TempDir()
	eo := &flags.ExtractOpts{Force: true, StoreRootOpts: defaultRootOpts(s.Root), DestinationDir: destDir, Platform: "linux/arm64"}
	if err := ExtractCmd(ctx, eo, s, "myapp/amd64only:v1", nil); err == nil || !strings.Contains(err.Error(), "does not match --platform") {
		t.Fatalf("expected a platform mismatch error, got %v", err)
	}
	assertOnlyEntries(t, destDir)

	eo.Platform = "linux"
	if err := ExtractCmd(ctx, eo, s, "myapp/amd64only:v1", nil); err == nil || !strings.Contains(err.Error(), "expected os/arch") {
		t.Fatalf("expected an os/arch error, got %v", err)
	}
	assertOnlyEntries(t, destDir)

	eo.Platform = "linux/amd64"
	if err := ExtractCmd(ctx, eo, s, "myapp/amd64only:v1", nil); err != nil {
		t.Fatalf("ExtractCmd with matching platform: %v", err)
	}
	assertOnlyEntries(t, destDir, imageTarName(ref))
}

func TestImageTarName(t *testing.T) {
	hex := strings.Repeat("a", 64)
	tests := map[string]string{
		"ghcr.io/hauler-dev/library/busybox:stable":           "ghcr_io_hauler_dev_library_busybox_stable.tar",
		"docker.io/library/busybox:latest":                    "docker_io_library_busybox_latest.tar",
		"ghcr.io/hauler-dev/distroless/base@sha256:" + hex:    "ghcr_io_hauler_dev_distroless_base_sha256_" + hex + ".tar",
		"custom-registry.io/custom-path/nginx:1.25-alpine":    "custom_registry_io_custom_path_nginx_1_25_alpine.tar",
		"ghcr.io/hauler-dev/kubewarden/audit-scanner:v1.35.0": "ghcr_io_hauler_dev_kubewarden_audit_scanner_v1_35_0.tar",
		"localhost:5000/myapp/myimage:v1":                     "localhost_5000_myapp_myimage_v1.tar",
	}
	for ref, want := range tests {
		if got := imageTarName(ref); got != want {
			t.Errorf("imageTarName(%q) = %q, want %q", ref, got, want)
		}
	}
}

// pushTestImage writes a single-platform image with the given config to ref and returns it
func pushTestImage(t *testing.T, ref string, cfg *gcrv1.ConfigFile, rOpts []remote.Option) gcrv1.Image {
	t.Helper()
	img, err := mutate.ConfigFile(empty.Image, cfg)
	if err != nil {
		t.Fatalf("mutate.ConfigFile: %v", err)
	}
	tag, err := goname.NewTag(ref, goname.Insecure)
	if err != nil {
		t.Fatalf("goname.NewTag: %v", err)
	}
	if err := remote.Write(tag, img, rOpts...); err != nil {
		t.Fatalf("remote.Write: %v", err)
	}
	return img
}

func TestExtractCmd_ImagesWithSameNameInDifferentRepos(t *testing.T) {
	// a ref matches every stored ref containing it, like store remove, and each match writes its own tar
	ctx := newTestContext(t)
	host, rOpts := newLocalhostRegistry(t)
	s := newTestStore(t)
	refs := []string{host + "/one/app:v1", host + "/xone/app:v1", host + "/one/app:v1-alpine", host + "/team/one/app:v1"}
	for _, ref := range refs {
		pushTestImage(t, ref, &gcrv1.ConfigFile{OS: "linux", Architecture: "amd64"}, rOpts)
		if _, err := s.AddImage(ctx, ref, "", false, "", false, "", rOpts...); err != nil {
			t.Fatalf("AddImage: %v", err)
		}
	}

	destDir := t.TempDir()
	eo := &flags.ExtractOpts{Force: true, StoreRootOpts: defaultRootOpts(s.Root), DestinationDir: destDir}
	if err := ExtractCmd(ctx, eo, s, "one/app:v1", nil); err != nil {
		t.Fatalf("ExtractCmd: %v", err)
	}
	want := []string{imageTarName(refs[0]), imageTarName(refs[1]), imageTarName(refs[2]), imageTarName(refs[3])}
	slices.Sort(want)
	assertOnlyEntries(t, destDir, want...)

	// no tar is written when any match fails to resolve
	destDir = t.TempDir()
	eo = &flags.ExtractOpts{Force: true, StoreRootOpts: defaultRootOpts(s.Root), DestinationDir: destDir, Platform: "linux/arm64"}
	if err := ExtractCmd(ctx, eo, s, "one/app:v1", nil); err == nil || !strings.Contains(err.Error(), "does not match --platform") {
		t.Fatalf("expected a platform mismatch error, got %v", err)
	}
	assertOnlyEntries(t, destDir)
}

func TestExtractCmd_MatchesLikeRemove(t *testing.T) {
	// a ref matches the store key or the full name with the registry, so another registry or a tagless ref behave like store remove
	ctx := newTestContext(t)
	host, rOpts := newLocalhostRegistry(t)
	s := newTestStore(t)
	refs := []string{host + "/match/app:v1", host + "/match/app:v2"}
	for _, ref := range refs {
		pushTestImage(t, ref, &gcrv1.ConfigFile{OS: "linux", Architecture: "amd64"}, rOpts)
		if _, err := s.AddImage(ctx, ref, "", false, "", false, "", rOpts...); err != nil {
			t.Fatalf("AddImage: %v", err)
		}
	}

	tests := []struct {
		ref  string
		want []string
	}{
		{ref: host + "/match/app:v1", want: []string{imageTarName(refs[0])}},
		{ref: "match/app:v2", want: []string{imageTarName(refs[1])}},
		{ref: "match/app", want: []string{imageTarName(refs[0]), imageTarName(refs[1])}},
		{ref: "other.example.com/match/app:v1"},
	}
	for _, tt := range tests {
		t.Run(tt.ref, func(t *testing.T) {
			destDir := t.TempDir()
			eo := &flags.ExtractOpts{Force: true, StoreRootOpts: defaultRootOpts(s.Root), DestinationDir: destDir}
			err := ExtractCmd(ctx, eo, s, tt.ref, nil)
			if tt.want == nil {
				if err == nil || !strings.Contains(err.Error(), "not found in store") {
					t.Fatalf("expected not found, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("ExtractCmd: %v", err)
			}
			slices.Sort(tt.want)
			assertOnlyEntries(t, destDir, tt.want...)
		})
	}
}

// withStdin feeds input to os.Stdin for the confirmation prompt
func withStdin(t *testing.T, input string) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	if _, err := w.WriteString(input); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	w.Close()
	orig := os.Stdin
	os.Stdin = r
	t.Cleanup(func() {
		os.Stdin = orig
		r.Close()
	})
}

func TestExtractCmd_Confirmation(t *testing.T) {
	// without --force extract asks before writing anything, like store remove
	ctx := newTestContext(t)
	s := newTestStore(t)
	url := seedFileInHTTPServer(t, "confirm-me.txt", "confirm content")
	if err := storeFile(ctx, s, v1.File{Path: url}, defaultCliOpts(), defaultRootOpts(s.Root)); err != nil {
		t.Fatalf("storeFile: %v", err)
	}

	tests := []struct {
		input   string
		written bool
		wantErr string
	}{
		{input: "yes\n", written: true},
		{input: "y\n", written: true},
		{input: "no\n"},
		{input: "", wantErr: "failed to read response"},
		{input: "maybe\n", wantErr: "invalid response [maybe]"},
	}
	for _, tt := range tests {
		t.Run(strings.TrimSpace(tt.input), func(t *testing.T) {
			withStdin(t, tt.input)
			destDir := t.TempDir()
			eo := &flags.ExtractOpts{StoreRootOpts: defaultRootOpts(s.Root), DestinationDir: destDir}
			err := ExtractCmd(ctx, eo, s, "confirm-me.txt", nil)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tt.wantErr, err)
				}
			} else if err != nil {
				t.Fatalf("ExtractCmd: %v", err)
			}
			if tt.written {
				assertOnlyEntries(t, destDir, "confirm-me.txt")
			} else {
				assertOnlyEntries(t, destDir)
			}
		})
	}
}

func TestExtractCmd_MatchesListedInOrder(t *testing.T) {
	// the store walk is unordered, so matches are sorted before they are listed and extracted
	var logBuf bytes.Buffer
	ctx := newLogCaptureContext(&logBuf)
	s := newTestStore(t)
	for _, name := range []string{"order-e.txt", "order-b.txt", "order-d.txt", "order-a.txt", "order-c.txt"} {
		url := seedFileInHTTPServer(t, name, name)
		if err := storeFile(ctx, s, v1.File{Path: url}, defaultCliOpts(), defaultRootOpts(s.Root)); err != nil {
			t.Fatalf("storeFile: %v", err)
		}
	}

	for i := 0; i < 5; i++ {
		logBuf.Reset()
		eo := &flags.ExtractOpts{Force: true, StoreRootOpts: defaultRootOpts(s.Root), DestinationDir: t.TempDir()}
		if err := ExtractCmd(ctx, eo, s, "order-", nil); err != nil {
			t.Fatalf("ExtractCmd: %v", err)
		}
		var listed []string
		for _, line := range strings.Split(logBuf.String(), "\n") {
			if _, after, ok := strings.Cut(line, `"message":"  - [`); ok {
				listed = append(listed, after)
			}
		}
		if len(listed) != 5 || !slices.IsSorted(listed) {
			t.Fatalf("matches listed out of order: %v", listed)
		}
	}
}

func TestExtractCmd_ImageTarNameCollisionFails(t *testing.T) {
	// two images whose names flatten to the same tar fail instead of one silently replacing the other
	ctx := newTestContext(t)
	host, rOpts := newLocalhostRegistry(t)
	s := newTestStore(t)
	for _, ref := range []string{host + "/a-b/lib/app:v1", host + "/a_b/lib/app:v1"} {
		pushTestImage(t, ref, &gcrv1.ConfigFile{OS: "linux", Architecture: "amd64"}, rOpts)
		if _, err := s.AddImage(ctx, ref, "", false, "", false, "", rOpts...); err != nil {
			t.Fatalf("AddImage: %v", err)
		}
	}

	destDir := t.TempDir()
	eo := &flags.ExtractOpts{Force: true, StoreRootOpts: defaultRootOpts(s.Root), DestinationDir: destDir}
	if err := ExtractCmd(ctx, eo, s, "lib/app:v1", nil); err == nil || !strings.Contains(err.Error(), "both extract to") {
		t.Fatalf("expected a tar name collision error, got %v", err)
	}
	assertOnlyEntries(t, destDir)
}

// pushTestIndex writes an index holding one image per config to ref, with platforms on the index entries only when withPlatforms is set
func pushTestIndex(t *testing.T, ref string, withPlatforms bool, rOpts []remote.Option, cfgs ...*gcrv1.ConfigFile) (gcrv1.ImageIndex, []gcrv1.Image) {
	t.Helper()
	var adds []mutate.IndexAddendum
	var imgs []gcrv1.Image
	for _, cfg := range cfgs {
		img, err := mutate.ConfigFile(empty.Image, cfg)
		if err != nil {
			t.Fatalf("mutate.ConfigFile: %v", err)
		}
		mt, err := img.MediaType()
		if err != nil {
			t.Fatalf("img.MediaType: %v", err)
		}
		add := mutate.IndexAddendum{Add: img, Descriptor: gcrv1.Descriptor{MediaType: mt}}
		if withPlatforms {
			add.Descriptor.Platform = cfg.Platform()
		}
		adds = append(adds, add)
		imgs = append(imgs, img)
	}
	idx := mutate.AppendManifests(empty.Index, adds...)
	tag, err := goname.NewTag(ref, goname.Insecure)
	if err != nil {
		t.Fatalf("goname.NewTag: %v", err)
	}
	if err := remote.WriteIndex(tag, idx, rOpts...); err != nil {
		t.Fatalf("remote.WriteIndex: %v", err)
	}
	return idx, imgs
}

func TestExtractCmd_RefStoredAsIndexAndImage(t *testing.T) {
	// a ref stored as both an index and a single platform image fails by tag, listing both digests, and extracts either one by digest
	ctx := newTestContext(t)
	host, rOpts := newLocalhostRegistry(t)
	ref := host + "/myapp/both:v1"
	s := newTestStore(t)

	// the single platform image is added first, then the tag moves to an index without that platform
	s390x := pushTestImage(t, ref, &gcrv1.ConfigFile{OS: "linux", Architecture: "s390x"}, rOpts)
	if _, err := s.AddImage(ctx, ref, "", false, "", false, "", rOpts...); err != nil {
		t.Fatalf("AddImage image: %v", err)
	}
	idx, imgs := pushTestIndex(t, ref, true, rOpts, &gcrv1.ConfigFile{OS: "linux", Architecture: "amd64"}, &gcrv1.ConfigFile{OS: "linux", Architecture: "arm64"})
	if _, err := s.AddImage(ctx, ref, "", false, "", false, "", rOpts...); err != nil {
		t.Fatalf("AddImage index: %v", err)
	}
	idxDigest, err := idx.Digest()
	if err != nil {
		t.Fatalf("idx.Digest: %v", err)
	}
	imgDigest, err := s390x.Digest()
	if err != nil {
		t.Fatalf("s390x.Digest: %v", err)
	}

	t.Run("tag fails and lists both digests", func(t *testing.T) {
		destDir := t.TempDir()
		eo := &flags.ExtractOpts{Force: true, StoreRootOpts: defaultRootOpts(s.Root), DestinationDir: destDir, Platform: "linux/s390x"}
		err := ExtractCmd(ctx, eo, s, "myapp/both:v1", nil)
		if err == nil || !strings.Contains(err.Error(), idxDigest.String()) || !strings.Contains(err.Error(), imgDigest.String()) {
			t.Fatalf("expected an error listing both digests, got %v", err)
		}
		assertOnlyEntries(t, destDir)
	})

	t.Run("index digest extracts from the index and audits its digest", func(t *testing.T) {
		ro := auditCliOpts(t)
		destDir := t.TempDir()
		eo := &flags.ExtractOpts{Force: true, StoreRootOpts: defaultRootOpts(s.Root), DestinationDir: destDir, Platform: "linux/arm64"}
		if err := ExtractCmd(ctx, eo, s, "myapp/both:v1@"+idxDigest.String(), ro); err != nil {
			t.Fatalf("ExtractCmd: %v", err)
		}
		assertOnlyEntries(t, destDir, imageTarName(ref))
		got, _ := loadImageTar(t, filepath.Join(destDir, imageTarName(ref)))
		assertSameImage(t, got, imgs[1])

		_, lines := readAuditLines(t, s.Root)
		extracts := commandLines(lines, "store extract")
		if len(extracts) == 0 || !slices.Equal(extracts[len(extracts)-1].Artifacts, []string{idxDigest.String()}) {
			t.Errorf("extract audit lines = %+v, want the index digest [%s]", extracts, idxDigest)
		}
	})

	t.Run("image digest extracts the single platform image", func(t *testing.T) {
		destDir := t.TempDir()
		eo := &flags.ExtractOpts{Force: true, StoreRootOpts: defaultRootOpts(s.Root), DestinationDir: destDir}
		if err := ExtractCmd(ctx, eo, s, "myapp/both@"+imgDigest.String(), nil); err != nil {
			t.Fatalf("ExtractCmd: %v", err)
		}
		got, _ := loadImageTar(t, filepath.Join(destDir, imageTarName(ref)))
		assertSameImage(t, got, s390x)
	})

	t.Run("index digest reports the index platforms", func(t *testing.T) {
		destDir := t.TempDir()
		eo := &flags.ExtractOpts{Force: true, StoreRootOpts: defaultRootOpts(s.Root), DestinationDir: destDir, Platform: "linux/s390x"}
		if err := ExtractCmd(ctx, eo, s, "myapp/both:v1@"+idxDigest.String(), nil); err == nil || !strings.Contains(err.Error(), "linux/amd64, linux/arm64") {
			t.Fatalf("expected an error listing the index platforms, got %v", err)
		}
		assertOnlyEntries(t, destDir)
	})
}

func TestExtractCmd_TarModeFollowsUmask(t *testing.T) {
	// the tar gets the same mode as an extracted file, so the umask applies
	ctx := newTestContext(t)
	host, rOpts := newLocalhostRegistry(t)
	ref := host + "/myapp/mode:v1"
	pushTestImage(t, ref, &gcrv1.ConfigFile{OS: "linux", Architecture: "amd64"}, rOpts)
	s := newTestStore(t)
	if _, err := s.AddImage(ctx, ref, "", false, "", false, "", rOpts...); err != nil {
		t.Fatalf("AddImage: %v", err)
	}

	destDir := t.TempDir()
	eo := &flags.ExtractOpts{Force: true, StoreRootOpts: defaultRootOpts(s.Root), DestinationDir: destDir}
	if err := ExtractCmd(ctx, eo, s, "myapp/mode:v1", nil); err != nil {
		t.Fatalf("ExtractCmd: %v", err)
	}
	ref0 := filepath.Join(t.TempDir(), "reference")
	f, err := os.OpenFile(ref0, os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	f.Close()
	want, err := os.Stat(ref0)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	got, err := os.Stat(filepath.Join(destDir, imageTarName(ref)))
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if got.Mode().Perm() != want.Mode().Perm() {
		t.Errorf("tar mode = %v, want %v", got.Mode().Perm(), want.Mode().Perm())
	}
}

func TestExtractCmd_IndexWithoutPlatforms(t *testing.T) {
	// an index whose entries carry no platform still extracts by reading each image config
	ctx := newTestContext(t)
	host, rOpts := newLocalhostRegistry(t)
	ref := host + "/myapp/noplatform:v1"
	idx, imgs := pushTestIndex(t, ref, false, rOpts, &gcrv1.ConfigFile{OS: "linux", Architecture: "amd64"}, &gcrv1.ConfigFile{OS: "linux", Architecture: "arm64"})
	im, err := idx.IndexManifest()
	if err != nil {
		t.Fatalf("idx.IndexManifest: %v", err)
	}
	for _, d := range im.Manifests {
		if d.Platform != nil {
			t.Fatalf("test index entry has platform [%s], want none", d.Platform)
		}
	}
	s := newTestStore(t)
	if _, err := s.AddImage(ctx, ref, "", false, "", false, "", rOpts...); err != nil {
		t.Fatalf("AddImage: %v", err)
	}

	destDir := t.TempDir()
	eo := &flags.ExtractOpts{Force: true, StoreRootOpts: defaultRootOpts(s.Root), DestinationDir: destDir, Platform: "linux/arm64"}
	if err := ExtractCmd(ctx, eo, s, "myapp/noplatform:v1", nil); err != nil {
		t.Fatalf("ExtractCmd: %v", err)
	}
	got, _ := loadImageTar(t, filepath.Join(destDir, imageTarName(ref)))
	assertSameImage(t, got, imgs[1])

	eo = &flags.ExtractOpts{Force: true, StoreRootOpts: defaultRootOpts(s.Root), DestinationDir: t.TempDir(), Platform: "linux/s390x"}
	if err := ExtractCmd(ctx, eo, s, "myapp/noplatform:v1", nil); err == nil || !strings.Contains(err.Error(), "linux/amd64, linux/arm64") {
		t.Fatalf("expected an error listing the config platforms, got %v", err)
	}
}

func TestExtractCmd_FailedTarWriteLeavesNoPartialFile(t *testing.T) {
	// a tar write that fails partway keeps an existing tar untouched and leaves no temp file behind
	ctx := newTestContext(t)
	host, rOpts := newLocalhostRegistry(t)
	ref := host + "/myapp/broken:v1"
	img, err := random.Image(1024, 1)
	if err != nil {
		t.Fatalf("random.Image: %v", err)
	}
	tag, err := goname.NewTag(ref, goname.Insecure)
	if err != nil {
		t.Fatalf("goname.NewTag: %v", err)
	}
	if err := remote.Write(tag, img, rOpts...); err != nil {
		t.Fatalf("remote.Write: %v", err)
	}
	s := newTestStore(t)
	if _, err := s.AddImage(ctx, ref, "", false, "", false, "", rOpts...); err != nil {
		t.Fatalf("AddImage: %v", err)
	}
	layers, err := img.Layers()
	if err != nil {
		t.Fatalf("img.Layers: %v", err)
	}
	ld, err := layers[0].Digest()
	if err != nil {
		t.Fatalf("layer.Digest: %v", err)
	}
	if err := os.Remove(filepath.Join(s.Root, "blobs", ld.Algorithm, ld.Hex)); err != nil {
		t.Fatalf("remove layer blob: %v", err)
	}

	destDir := t.TempDir()
	out := filepath.Join(destDir, imageTarName(ref))
	if err := os.WriteFile(out, []byte("previous tar"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	eo := &flags.ExtractOpts{Force: true, StoreRootOpts: defaultRootOpts(s.Root), DestinationDir: destDir}
	if err := ExtractCmd(ctx, eo, s, "myapp/broken:v1", nil); err == nil || !strings.Contains(err.Error(), "failed to write image tar") {
		t.Fatalf("expected a tar write error, got %v", err)
	}
	assertOnlyEntries(t, destDir, imageTarName(ref))
	if data, err := os.ReadFile(out); err != nil || string(data) != "previous tar" {
		t.Errorf("existing tar = %q (%v), want it untouched", data, err)
	}
}

func TestExtractCmd_CorruptBlobFails(t *testing.T) {
	// a stored layer or config whose content no longer matches its digest fails the extract and leaves no tar, the same as files and charts
	ctx := newTestContext(t)
	host, rOpts := newLocalhostRegistry(t)
	img, err := random.Image(1024, 1)
	if err != nil {
		t.Fatalf("random.Image: %v", err)
	}
	layers, err := img.Layers()
	if err != nil {
		t.Fatalf("img.Layers: %v", err)
	}
	ld, err := layers[0].Digest()
	if err != nil {
		t.Fatalf("layer.Digest: %v", err)
	}
	cd, err := img.ConfigName()
	if err != nil {
		t.Fatalf("img.ConfigName: %v", err)
	}

	for name, blob := range map[string]gcrv1.Hash{"layer": ld, "config": cd} {
		t.Run(name, func(t *testing.T) {
			ref := host + "/myapp/corrupt-" + name + ":v1"
			tag, err := goname.NewTag(ref, goname.Insecure)
			if err != nil {
				t.Fatalf("goname.NewTag: %v", err)
			}
			if err := remote.Write(tag, img, rOpts...); err != nil {
				t.Fatalf("remote.Write: %v", err)
			}
			s := newTestStore(t)
			if _, err := s.AddImage(ctx, ref, "", false, "", false, "", rOpts...); err != nil {
				t.Fatalf("AddImage: %v", err)
			}

			// flip one byte so the blob keeps its size but not its digest
			p := filepath.Join(s.Root, "blobs", blob.Algorithm, blob.Hex)
			data, err := os.ReadFile(p)
			if err != nil {
				t.Fatalf("ReadFile: %v", err)
			}
			data[len(data)/2] ^= 0xff
			if err := os.WriteFile(p, data, 0o644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}

			destDir := t.TempDir()
			eo := &flags.ExtractOpts{Force: true, StoreRootOpts: defaultRootOpts(s.Root), DestinationDir: destDir}
			if err := ExtractCmd(ctx, eo, s, "myapp/corrupt-"+name+":v1", nil); err == nil || !strings.Contains(err.Error(), "digest mismatch for image "+name) {
				t.Fatalf("expected a %s digest mismatch error, got %v", name, err)
			}
			assertOnlyEntries(t, destDir)
		})
	}
}

func TestExtractCmd_ImageByTagAndDigest(t *testing.T) {
	// a repo:tag@sha256 ref finds the image add stored under its tag, only when the digest matches
	ctx := newTestContext(t)
	host, rOpts := newLocalhostRegistry(t)
	ref := host + "/myapp/tagpin:v1"
	img := pushTestImage(t, ref, &gcrv1.ConfigFile{OS: "linux", Architecture: "amd64"}, rOpts)
	dg, err := img.Digest()
	if err != nil {
		t.Fatalf("img.Digest: %v", err)
	}
	s := newTestStore(t)
	if _, err := s.AddImage(ctx, ref, "", false, dg.String(), false, "", rOpts...); err != nil {
		t.Fatalf("AddImage: %v", err)
	}

	destDir := t.TempDir()
	eo := &flags.ExtractOpts{Force: true, StoreRootOpts: defaultRootOpts(s.Root), DestinationDir: destDir}
	if err := ExtractCmd(ctx, eo, s, "myapp/tagpin:v1@"+dg.String(), nil); err != nil {
		t.Fatalf("ExtractCmd: %v", err)
	}
	assertOnlyEntries(t, destDir, imageTarName(ref))

	other := "sha256:" + strings.Repeat("0", 64)
	if err := ExtractCmd(ctx, eo, s, "myapp/tagpin:v1@"+other, nil); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected not found for a different digest, got %v", err)
	}
}

func TestExtractCmd_ImageByDigest(t *testing.T) {
	ctx := newTestContext(t)
	host, rOpts := newLocalhostRegistry(t)
	img := pushTestImage(t, host+"/myapp/pinned:v1", &gcrv1.ConfigFile{OS: "linux", Architecture: "amd64"}, rOpts)
	dg, err := img.Digest()
	if err != nil {
		t.Fatalf("img.Digest: %v", err)
	}
	ref := host + "/myapp/pinned@" + dg.String()
	s := newTestStore(t)
	if _, err := s.AddImage(ctx, ref, "", false, "", false, "", rOpts...); err != nil {
		t.Fatalf("AddImage: %v", err)
	}

	destDir := t.TempDir()
	eo := &flags.ExtractOpts{Force: true, StoreRootOpts: defaultRootOpts(s.Root), DestinationDir: destDir}
	if err := ExtractCmd(ctx, eo, s, "myapp/pinned@"+dg.String(), nil); err != nil {
		t.Fatalf("ExtractCmd: %v", err)
	}
	assertOnlyEntries(t, destDir, imageTarName(ref))
	got, _ := loadImageTar(t, filepath.Join(destDir, imageTarName(ref)))
	assertSameImage(t, got, img)
}

func TestExtractCmd_PlatformValidatedBeforeExtracting(t *testing.T) {
	// a bad --platform fails even when the ref is a file, and a valid one is ignored for files
	ctx := newTestContext(t)
	s := newTestStore(t)
	url := seedFileInHTTPServer(t, "platform-file.txt", "platform file content")
	if err := storeFile(ctx, s, v1.File{Path: url}, defaultCliOpts(), defaultRootOpts(s.Root)); err != nil {
		t.Fatalf("storeFile: %v", err)
	}

	for p, want := range map[string]string{
		"garbage":                 "expected os/arch",
		"linux":                   "expected os/arch",
		"linux/amd64,linux/arm64": "only one platform is supported",
	} {
		destDir := t.TempDir()
		eo := &flags.ExtractOpts{Force: true, StoreRootOpts: defaultRootOpts(s.Root), DestinationDir: destDir, Platform: p}
		if err := ExtractCmd(ctx, eo, s, "hauler/platform-file.txt:latest", nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("--platform [%s]: expected an error containing %q, got %v", p, want, err)
		}
		assertOnlyEntries(t, destDir)
	}

	destDir := t.TempDir()
	eo := &flags.ExtractOpts{Force: true, StoreRootOpts: defaultRootOpts(s.Root), DestinationDir: destDir, Platform: "linux/arm64"}
	if err := ExtractCmd(ctx, eo, s, "hauler/platform-file.txt:latest", nil); err != nil {
		t.Fatalf("ExtractCmd with --platform on a file: %v", err)
	}
	assertOnlyEntries(t, destDir, "platform-file.txt")
}

func TestExtractCmd_Arm64WithoutVariantMatchesV8(t *testing.T) {
	ctx := newTestContext(t)
	host, rOpts := newLocalhostRegistry(t)
	ref := host + "/myapp/arm64only:v1"
	pushTestImage(t, ref, &gcrv1.ConfigFile{OS: "linux", Architecture: "arm64"}, rOpts)
	s := newTestStore(t)
	if _, err := s.AddImage(ctx, ref, "", false, "", false, "", rOpts...); err != nil {
		t.Fatalf("AddImage: %v", err)
	}

	destDir := t.TempDir()
	eo := &flags.ExtractOpts{Force: true, StoreRootOpts: defaultRootOpts(s.Root), DestinationDir: destDir, Platform: "linux/arm64/v8"}
	if err := ExtractCmd(ctx, eo, s, "myapp/arm64only:v1", nil); err != nil {
		t.Fatalf("ExtractCmd: %v", err)
	}
	assertOnlyEntries(t, destDir, imageTarName(ref))
}

func TestPlatformMatches(t *testing.T) {
	tests := []struct {
		got, want gcrv1.Platform
		match     bool
	}{
		{gcrv1.Platform{OS: "linux", Architecture: "arm64"}, gcrv1.Platform{OS: "linux", Architecture: "arm64", Variant: "v8"}, true},
		{gcrv1.Platform{OS: "linux", Architecture: "arm64", Variant: "v8"}, gcrv1.Platform{OS: "linux", Architecture: "arm64"}, true},
		{gcrv1.Platform{OS: "linux", Architecture: "arm", Variant: "v6"}, gcrv1.Platform{OS: "linux", Architecture: "arm", Variant: "v7"}, false},
		{gcrv1.Platform{OS: "linux", Architecture: "amd64"}, gcrv1.Platform{OS: "linux", Architecture: "arm64"}, false},
	}
	for _, tt := range tests {
		if got := platformMatches(tt.got, tt.want); got != tt.match {
			t.Errorf("platformMatches(%s, %s) = %v, want %v", tt.got.String(), tt.want.String(), got, tt.match)
		}
	}
}

// loadImageTar reads the single image and its RepoTags back from a docker load style tar
func loadImageTar(t *testing.T, p string) (gcrv1.Image, []string) {
	t.Helper()
	opener := func() (io.ReadCloser, error) { return os.Open(p) }
	m, err := tarball.LoadManifest(opener)
	if err != nil {
		t.Fatalf("tarball.LoadManifest(%s): %v", p, err)
	}
	if len(m) != 1 {
		t.Fatalf("expected 1 image in %s, got %d", p, len(m))
	}
	img, err := tarball.Image(opener, nil)
	if err != nil {
		t.Fatalf("tarball.Image(%s): %v", p, err)
	}
	return img, m[0].RepoTags
}

// assertSameImage compares the config digest and each layer's uncompressed content, since the tar rewrites the manifest and gzips layers
func assertSameImage(t *testing.T, got, want gcrv1.Image) {
	t.Helper()
	gc, err := got.ConfigName()
	if err != nil {
		t.Fatalf("got.ConfigName: %v", err)
	}
	wc, err := want.ConfigName()
	if err != nil {
		t.Fatalf("want.ConfigName: %v", err)
	}
	if gc != wc {
		t.Errorf("config digest = %s, want %s", gc, wc)
	}
	gl, err := got.Layers()
	if err != nil {
		t.Fatalf("got.Layers: %v", err)
	}
	wl, err := want.Layers()
	if err != nil {
		t.Fatalf("want.Layers: %v", err)
	}
	if len(gl) != len(wl) {
		t.Fatalf("layer count = %d, want %d", len(gl), len(wl))
	}
	for i := range gl {
		rc, err := gl[i].Uncompressed()
		if err != nil {
			t.Fatalf("layer %d Uncompressed: %v", i, err)
		}
		gd, _, err := gcrv1.SHA256(rc)
		rc.Close()
		if err != nil {
			t.Fatalf("layer %d SHA256: %v", i, err)
		}
		wd, err := wl[i].DiffID()
		if err != nil {
			t.Fatalf("layer %d DiffID: %v", i, err)
		}
		if gd != wd {
			t.Errorf("layer %d content digest = %s, want %s", i, gd, wd)
		}
	}
}

// assertOnlyEntries fails unless dir holds exactly the named entries
func assertOnlyEntries(t *testing.T, dir string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dir, err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Errorf("entries in %s = %v, want %v", dir, names, want)
	}
}

func TestExtractCmd_SubstringMatch(t *testing.T) {
	// a ref with no tag matches the stored hauler/extract-sub.txt:latest like store remove
	ctx := newTestContext(t)
	s := newTestStore(t)

	fileContent := "substring match content"
	url := seedFileInHTTPServer(t, "extract-sub.txt", fileContent)
	if err := storeFile(ctx, s, v1.File{Path: url}, defaultCliOpts(), defaultRootOpts(s.Root)); err != nil {
		t.Fatalf("storeFile: %v", err)
	}

	destDir := t.TempDir()
	eo := &flags.ExtractOpts{
		Force:          true,
		StoreRootOpts:  defaultRootOpts(s.Root),
		DestinationDir: destDir,
	}

	if err := ExtractCmd(ctx, eo, s, "hauler/extract-sub.txt", nil); err != nil {
		t.Fatalf("ExtractCmd with no-tag ref: %v", err)
	}

	outPath := filepath.Join(destDir, "extract-sub.txt")
	data, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("expected extracted file at %s: %v", outPath, err)
	}
	if string(data) != fileContent {
		t.Errorf("content mismatch: got %q, want %q", string(data), fileContent)
	}
}

// newLogCaptureContext returns a context backed by a zerolog logger that writes
// JSON log lines to buf. Use buf.String() after the call to inspect log output.
func newLogCaptureContext(buf *bytes.Buffer) context.Context {
	zl := zerolog.New(buf).With().Timestamp().Logger()
	return zl.WithContext(context.Background())
}

func TestExtractCmd_CosignArtifactsProduceNoContainerImageWarning(t *testing.T) {
	// Regression test: extracting a file ref whose store also contains cosign
	// sig/att/sbom/referrer descriptors with the same repo prefix must not emit
	// the "container images cannot be extracted" warning for those cosign descriptors.
	//
	// Before the fix, cosign manifests tripped isContainerImageManifest() and caused
	// a misleading WRN line. The fix is a kind-annotation early-return in the Walk
	// callback that mirrors the pattern in copy.go:49-58.

	var logBuf bytes.Buffer
	ctx := newLogCaptureContext(&logBuf)
	s := newTestStore(t)

	// Seed a real file artifact so ExtractCmd finds something to extract.
	fileContent := "cosign-filter test file content"
	url := seedFileInHTTPServer(t, "sigtest.txt", fileContent)
	if err := storeFile(ctx, s, v1.File{Path: url}, defaultCliOpts(), defaultRootOpts(s.Root)); err != nil {
		t.Fatalf("storeFile: %v", err)
	}

	// The file is stored under "hauler/sigtest.txt:latest". Inject fake cosign
	// sig/att/sbom/referrer descriptors sharing the same AnnotationRefName so the
	// Walk callback's strings.Contains(reference, repo) filter matches them too.
	baseRef := "hauler/sigtest.txt:latest"
	for _, kind := range []string{
		consts.KindAnnotationSigs,
		consts.KindAnnotationAtts,
		consts.KindAnnotationSboms,
		consts.KindAnnotationReferrers + "/sha256" + strings.Repeat("a", 64),
	} {
		seedStoreDescriptor(t, s, map[string]string{
			ocispec.AnnotationRefName:     baseRef,
			consts.KindAnnotationName:     kind,
			consts.ContainerdImageNameKey: "registry.example.com/" + baseRef,
		})
	}

	destDir := t.TempDir()
	eo := &flags.ExtractOpts{
		Force:          true,
		StoreRootOpts:  defaultRootOpts(s.Root),
		DestinationDir: destDir,
	}

	if err := ExtractCmd(ctx, eo, s, baseRef, nil); err != nil {
		t.Fatalf("ExtractCmd: %v", err)
	}

	// The "container images cannot be extracted" warning must NOT appear for
	// the cosign descriptors — they must be silently skipped at debug level.
	if strings.Contains(logBuf.String(), "container images cannot be extracted") {
		t.Errorf("unexpected warning in log output for cosign descriptors:\n%s", logBuf.String())
	}

	// The file artifact must still be extracted to the destination directory.
	outPath := filepath.Join(destDir, "sigtest.txt")
	data, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("expected extracted file at %s: %v", outPath, err)
	}
	if string(data) != fileContent {
		t.Errorf("content mismatch: got %q, want %q", string(data), fileContent)
	}
}

// TestExtractCmd_SuffixedSigKind_Skipped confirms a subject-suffixed sig kind
// ("dev.hauler/sigs/<hex>", written for a multi-arch image's child manifest) is
// skipped the same way as the plain form. The synthetic descriptor's digest has no
// backing blob, so before the fix (an exact kind == consts.KindAnnotationSigs
// comparison that misses the suffix) ExtractCmd would try to Fetch it and fail.
func TestExtractCmd_SuffixedSigKind_Skipped(t *testing.T) {
	var logBuf bytes.Buffer
	ctx := newLogCaptureContext(&logBuf)
	s := newTestStore(t)

	fileContent := "suffixed-sig-filter test file content"
	url := seedFileInHTTPServer(t, "suffixedsig.txt", fileContent)
	if err := storeFile(ctx, s, v1.File{Path: url}, defaultCliOpts(), defaultRootOpts(s.Root)); err != nil {
		t.Fatalf("storeFile: %v", err)
	}

	baseRef := "hauler/suffixedsig.txt:latest"
	seedStoreDescriptor(t, s, map[string]string{
		ocispec.AnnotationRefName:     baseRef,
		consts.KindAnnotationName:     consts.KindAnnotationSigs + "/0123abcd",
		consts.ContainerdImageNameKey: "registry.example.com/" + baseRef,
	})

	destDir := t.TempDir()
	eo := &flags.ExtractOpts{
		Force:          true,
		StoreRootOpts:  defaultRootOpts(s.Root),
		DestinationDir: destDir,
	}

	if err := ExtractCmd(ctx, eo, s, baseRef, nil); err != nil {
		t.Fatalf("ExtractCmd: %v", err)
	}

	outPath := filepath.Join(destDir, "suffixedsig.txt")
	data, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("expected extracted file at %s: %v", outPath, err)
	}
	if string(data) != fileContent {
		t.Errorf("content mismatch: got %q, want %q", string(data), fileContent)
	}
}
