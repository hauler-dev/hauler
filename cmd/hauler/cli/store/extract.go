package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	goname "github.com/google/go-containerregistry/pkg/name"
	gv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	gvtypes "github.com/google/go-containerregistry/pkg/v1/types"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"hauler.dev/go/hauler/v2/internal/flags"
	"hauler.dev/go/hauler/v2/internal/mapper"
	"hauler.dev/go/hauler/v2/pkg/audit"
	"hauler.dev/go/hauler/v2/pkg/consts"
	"hauler.dev/go/hauler/v2/pkg/log"
	"hauler.dev/go/hauler/v2/pkg/reference"
	"hauler.dev/go/hauler/v2/pkg/store"
)

// isIndexMediaType returns true for OCI and Docker manifest list media types.
func isIndexMediaType(mt string) bool {
	return mt == ocispec.MediaTypeImageIndex || mt == consts.DockerManifestListSchema2
}

// firstLeafManifest walks a (potentially nested) OCI index and returns the
// decoded manifest of the first non-index child. It prefers non-index children
// at each level... if all children are indexes it descends into the first one.
// Returns an error if any nested index or manifest cannot be decoded.
func firstLeafManifest(ctx context.Context, s *store.Layout, idx ocispec.Index) (ocispec.Manifest, error) {
	for {
		if len(idx.Manifests) == 0 {
			return ocispec.Manifest{}, fmt.Errorf("image index has no child manifests")
		}

		// Prefer the first non-index child... fall back to the first child (an index) if all are indexes.
		desc := idx.Manifests[0]
		for _, d := range idx.Manifests {
			if !isIndexMediaType(d.MediaType) {
				desc = d
				break
			}
		}

		rc, err := s.Fetch(ctx, desc)
		if err != nil {
			return ocispec.Manifest{}, err
		}

		if isIndexMediaType(desc.MediaType) {
			var nested ocispec.Index
			err = json.NewDecoder(rc).Decode(&nested)
			rc.Close()
			if err != nil {
				return ocispec.Manifest{}, fmt.Errorf("decoding nested index: %w", err)
			}
			idx = nested
			continue
		}

		var m ocispec.Manifest
		err = json.NewDecoder(rc).Decode(&m)
		rc.Close()
		if err != nil {
			return ocispec.Manifest{}, fmt.Errorf("decoding child manifest: %w", err)
		}
		return m, nil
	}
}

// isContainerImageManifest returns true when the manifest describes a real
// container image — i.e. an OCI/Docker image config with no AnnotationTitle on
// any layer. File artifacts distributed as OCI images always carry AnnotationTitle
// on their layers, so they are NOT considered container images by this check.
func isContainerImageManifest(m ocispec.Manifest) bool {
	switch m.Config.MediaType {
	case consts.DockerConfigJSON, ocispec.MediaTypeImageConfig:
		for _, layer := range m.Layers {
			if _, ok := layer.Annotations[ocispec.AnnotationTitle]; ok {
				return false
			}
		}
		return true
	}
	return false
}

// refMatches reports whether a stored ref is want itself or ends with it after a /, so nginx:1.25 never matches nginx:1.25-alpine
func refMatches(stored, want string) bool {
	return stored == want || strings.HasSuffix(stored, "/"+want)
}

func ExtractCmd(ctx context.Context, o *flags.ExtractOpts, s *store.Layout, ref string, ro *flags.CliRootOpts) error {
	l := log.FromContext(ctx)

	// parsed once up front so a bad --platform fails fast
	var platform *gv1.Platform
	if o.Platform != "" {
		p, err := flags.ParsePlatform(o.Platform)
		if err != nil {
			return err
		}
		platform = p
	}

	r, err := reference.Parse(ref)
	if err != nil {
		return err
	}

	// use the repository from the context and the identifier from the reference... digests are stored as repo@sha256:...
	sep := ":"
	if _, ok := r.(goname.Digest); ok {
		sep = "@"
	}
	repo := r.Context().RepositoryStr() + sep + r.Identifier()

	// add stores a repo:tag@sha256 ref under its tag, so also match the tag form when the stored digest agrees
	tagged, taggedDigest := "", ""
	if d, ok := r.(goname.Digest); ok {
		if t, ok := digestRefTag(d); ok {
			tagged, taggedDigest = t.Context().RepositoryStr()+":"+t.TagStr(), d.DigestStr()
		}
	}

	found := false
	var imageRefs []string
	imageDescs := map[string][]ocispec.Descriptor{}
	var extracted []string
	if err := s.Walk(func(reference string, desc ocispec.Descriptor) error {
		refName := desc.Annotations[ocispec.AnnotationRefName]
		if !refMatches(refName, repo) && (tagged == "" || !refMatches(refName, tagged) || desc.Digest.String() != taggedDigest) {
			return nil
		}

		// Cosign sig/att/sbom/referrer descriptors are registry-only metadata —
		// they are never extractable to disk. Skip them silently at debug level,
		// mirroring the same guard in copy.go (directory-target path).
		kind := desc.Annotations[consts.KindAnnotationName]
		if _, ok := consts.SigKindExt(kind); ok {
			l.Debugf("skipping cosign artifact [%s] for extract", reference)
			return nil
		}
		if strings.HasPrefix(kind, consts.KindAnnotationReferrers) {
			l.Debugf("skipping OCI referrer [%s] for extract", reference)
			return nil
		}

		found = true

		rc, err := s.Fetch(ctx, desc)
		if err != nil {
			return err
		}
		defer rc.Close()

		// For image indexes, decoding the index JSON as ocispec.Manifest produces
		// an empty Config.MediaType and nil Layers — causing FromManifest to fall
		// back to Default() mapper, which writes config blobs as sha256:<digest>.bin.
		// Instead, peek at the first child manifest to get real config/layer info.
		var m ocispec.Manifest
		if desc.MediaType == ocispec.MediaTypeImageIndex || desc.MediaType == consts.DockerManifestListSchema2 {
			var idx ocispec.Index
			if err := json.NewDecoder(rc).Decode(&idx); err != nil {
				return err
			}
			if len(idx.Manifests) == 0 {
				l.Warnf("skipping [%s]: image index has no child manifests", reference)
				return nil
			}
			var err error
			m, err = firstLeafManifest(ctx, s, idx)
			if err != nil {
				return err
			}
		} else {
			if err := json.NewDecoder(rc).Decode(&m); err != nil {
				return err
			}
		}

		// Container images are written after the walk, since one ref can be stored as both an index and a single platform image
		if isContainerImageManifest(m) {
			if _, ok := imageDescs[refName]; !ok {
				imageRefs = append(imageRefs, refName)
			}
			imageDescs[refName] = append(imageDescs[refName], desc)
			return nil
		}

		mapperStore, err := mapper.FromManifest(m, o.DestinationDir)
		if err != nil {
			return err
		}

		pushedDesc, err := s.Copy(ctx, reference, mapperStore, "")
		if err != nil {
			return err
		}

		l.Infof("extracted [%s] from store with digest [%s]", pushedDesc.MediaType, pushedDesc.Digest.String())
		extracted = append(extracted, desc.Digest.String())

		return nil
	}); err != nil {
		return err
	}

	if !found {
		return fmt.Errorf("reference [%s] not found in store (hint: use `hauler store info` to list store contents)", ref)
	}

	// Container images are written as a docker load compatible tar with one platform
	if len(imageRefs) > 0 {
		p, err := layout.FromPath(s.Root)
		if err != nil {
			return fmt.Errorf("failed to open store [%s]: %w", s.Root, err)
		}
		root, err := p.ImageIndex()
		if err != nil {
			return fmt.Errorf("failed to read store index: %w", err)
		}
		written := map[string]string{}
		for _, imageRef := range imageRefs {
			desc, err := extractImageTar(ctx, o, root, platform, imageRef, imageDescs[imageRef], written)
			if err != nil {
				return err
			}
			extracted = append(extracted, desc.Digest.String())
		}
	}
	if platform != nil && len(imageRefs) == 0 {
		l.Warnf("--platform is ignored for [%s]... it only applies to container images", ref)
	}

	audit.Write(ctx, ro, o.StoreRootOpts, audit.Entry{
		StoreID:   s.StoreID,
		Store:     s.Root,
		Command:   "store extract",
		Reference: ref,
		Artifacts: sortedDigests(extracted),
	}, map[string]any{"output": o.DestinationDir, "platform": o.Platform})

	return nil
}

// platformMismatchError marks a store entry with no platform matching the request, so another entry for the same ref can be tried
type platformMismatchError struct{ msg string }

func (e *platformMismatchError) Error() string { return e.msg }

// extractImageTar writes one platform of a container image ref to a docker load compatible tar and returns the store entry it used, preferring an index over a single platform image stored under the same ref
func extractImageTar(ctx context.Context, o *flags.ExtractOpts, root gv1.ImageIndex, platform *gv1.Platform, ref string, descs []ocispec.Descriptor, written map[string]string) (ocispec.Descriptor, error) {
	l := log.FromContext(ctx)

	descs = slices.Clone(descs)
	slices.SortStableFunc(descs, func(a, b ocispec.Descriptor) int {
		switch ai, bi := isIndexMediaType(a.MediaType), isIndexMediaType(b.MediaType); {
		case ai && !bi:
			return -1
		case !ai && bi:
			return 1
		}
		return 0
	})
	if len(descs) > 1 {
		l.Debugf("image [%s] is in the store [%d] times... trying the index first", ref, len(descs))
	}

	var desc ocispec.Descriptor
	var img gv1.Image
	var firstErr error
	for _, d := range descs {
		i, err := resolveStoreImage(ctx, root, platform, ref, d)
		if err == nil {
			desc, img = d, i
			break
		}
		var mismatch *platformMismatchError
		if !errors.As(err, &mismatch) {
			return d, err
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if img == nil {
		return desc, firstErr
	}

	name := imageFullName(ref, desc)
	tagRef, err := imageTarRef(name)
	if err != nil {
		return desc, fmt.Errorf("failed to parse image name [%s]: %w", name, err)
	}

	out := filepath.Join(o.DestinationDir, imageTarName(name))
	if prev, ok := written[out]; ok {
		return desc, fmt.Errorf("images [%s] and [%s] both extract to [%s]... use a more specific reference", prev, ref, out)
	}
	written[out] = ref

	if o.DestinationDir != "" {
		if err := os.MkdirAll(o.DestinationDir, 0o755); err != nil {
			return desc, fmt.Errorf("failed to create output directory [%s]: %w", o.DestinationDir, err)
		}
	}
	if err := writeImageTar(out, tagRef, img); err != nil {
		return desc, fmt.Errorf("failed to write image tar [%s]: %w", out, err)
	}

	plat := "unknown"
	if cf, err := img.ConfigFile(); err == nil && cf.Platform() != nil {
		plat = cf.Platform().String()
	}
	l.Infof("extracted image [%s] for platform [%s] to [%s]", ref, plat, out)
	return desc, nil
}

// resolveStoreImage returns the image for one store entry, picking a platform from an index, and a platformMismatchError when none fits
func resolveStoreImage(ctx context.Context, root gv1.ImageIndex, platform *gv1.Platform, ref string, desc ocispec.Descriptor) (gv1.Image, error) {
	h, err := gv1.NewHash(desc.Digest.String())
	if err != nil {
		return nil, fmt.Errorf("failed to parse digest [%s]: %w", desc.Digest, err)
	}

	if !isIndexMediaType(desc.MediaType) {
		img, err := root.Image(h)
		if err != nil {
			return nil, fmt.Errorf("failed to read image [%s]: %w", ref, err)
		}
		if platform != nil {
			if err := checkImagePlatform(img, ref, *platform); err != nil {
				return nil, err
			}
		}
		return img, nil
	}

	want, hint := platform, ""
	if want == nil {
		want = &gv1.Platform{OS: "linux", Architecture: runtime.GOARCH}
		hint = "... use --platform to select one"
		log.FromContext(ctx).Infof("no --platform for multi-platform image [%s]... defaulting to [%s]", ref, want)
	}
	idx, err := root.ImageIndex(h)
	if err != nil {
		return nil, fmt.Errorf("failed to read image index [%s]: %w", ref, err)
	}
	var available []string
	img, err := selectPlatformImage(idx, *want, &available)
	if err != nil {
		return nil, fmt.Errorf("failed to select platform for [%s]: %w", ref, err)
	}
	if img == nil {
		return nil, &platformMismatchError{fmt.Sprintf("image [%s] has no platform matching [%s]... available platform(s) [%s]%s", ref, want, strings.Join(available, ", "), hint)}
	}
	return img, nil
}

// writeImageTar writes the tar to a temp file beside out and renames it into place, so a failed write never leaves a partial tar under the final name
func writeImageTar(out string, ref goname.Reference, img gv1.Image) error {
	f, err := os.CreateTemp(filepath.Dir(out), "."+filepath.Base(out)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)

	if err := tarball.Write(ref, img, f); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(0o644); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, out)
}

// selectPlatformImage returns the first image in idx (or a nested index) matching want, or nil when none match
func selectPlatformImage(idx gv1.ImageIndex, want gv1.Platform, available *[]string) (gv1.Image, error) {
	im, err := idx.IndexManifest()
	if err != nil {
		return nil, err
	}
	for _, d := range im.Manifests {
		switch {
		case d.MediaType.IsIndex():
			nested, err := idx.ImageIndex(d.Digest)
			if err != nil {
				return nil, err
			}
			img, err := selectPlatformImage(nested, want, available)
			if err != nil || img != nil {
				return img, err
			}
		case d.MediaType.IsImage():
			plat := d.Platform
			if plat == nil {
				// the index entry has no platform, so read it from the image config like checkImagePlatform does
				plat, err = childConfigPlatform(idx, d.Digest)
				if err != nil {
					return nil, err
				}
				if plat == nil {
					continue
				}
			}
			// skip attestation manifests, which docker can't load
			if plat.OS == "unknown" && plat.Architecture == "unknown" {
				continue
			}
			*available = append(*available, plat.String())
			if platformMatches(*plat, want) {
				return idx.Image(d.Digest)
			}
		}
	}
	return nil, nil
}

// childConfigPlatform returns the platform in a child image's config, or nil when the child isn't a container image or its config has none
func childConfigPlatform(idx gv1.ImageIndex, h gv1.Hash) (*gv1.Platform, error) {
	img, err := idx.Image(h)
	if err != nil {
		return nil, err
	}
	m, err := img.Manifest()
	if err != nil {
		return nil, err
	}
	if m.Config.MediaType != gvtypes.DockerConfigJSON && m.Config.MediaType != gvtypes.OCIConfigJSON {
		return nil, nil
	}
	cf, err := img.ConfigFile()
	if err != nil {
		return nil, err
	}
	return cf.Platform(), nil
}

// checkImagePlatform fails when a single-platform image doesn't match the requested platform
func checkImagePlatform(img gv1.Image, ref string, want gv1.Platform) error {
	cf, err := img.ConfigFile()
	if err != nil {
		return fmt.Errorf("failed to read image config [%s]: %w", ref, err)
	}
	if got := cf.Platform(); got != nil && !platformMatches(*got, want) {
		return &platformMismatchError{fmt.Sprintf("image [%s] has platform [%s]... does not match --platform [%s]", ref, got, &want)}
	}
	return nil
}

// platformMatches treats arm64 with no variant as arm64/v8, since many images leave the variant unset
func platformMatches(got, want gv1.Platform) bool {
	if got.Architecture == "arm64" && got.Variant == "" {
		got.Variant = "v8"
	}
	return got.Satisfies(want)
}

// imageFullName returns the registry qualified containerd name of an image, falling back to its store ref
func imageFullName(ref string, desc ocispec.Descriptor) string {
	if n := desc.Annotations[consts.ContainerdImageNameKey]; n != "" {
		return reference.NormalizeContainerd(n)
	}
	return ref
}

// imageTarRef returns the name docker load tags the image with, keeping the tag of a repo:tag@sha256 name
func imageTarRef(name string) (goname.Reference, error) {
	r, err := goname.ParseReference(name)
	if err != nil {
		return nil, err
	}
	if d, ok := r.(goname.Digest); ok {
		if t, ok := digestRefTag(d); ok {
			return t, nil
		}
	}
	return r, nil
}

// imageTarName builds the tar filename from the full image name with every character that is not a letter or number as _ (i.e. ghcr.io/hauler-dev/library/busybox:stable becomes ghcr_io_hauler_dev_library_busybox_stable.tar)
func imageTarName(name string) string {
	return strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			return r
		}
		return '_'
	}, name) + ".tar"
}
