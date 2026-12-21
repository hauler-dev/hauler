package store

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	goname "github.com/google/go-containerregistry/pkg/name"
	gv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/partial"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	gvtypes "github.com/google/go-containerregistry/pkg/v1/types"
	digest "github.com/opencontainers/go-digest"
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

// extractMatch is an artifact found by the walk... images are written to tars once every matched image resolves
type extractMatch struct {
	reference string
	desc      ocispec.Descriptor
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

	// a ref matches like store remove... a digest ref also matches its repo stored by tag when the stored digest agrees (i.e. repo@sha256:... or repo:tag@sha256:...)
	name, wantDigest, _ := strings.Cut(ref, "@")
	if _, err := digest.Parse(wantDigest); err != nil {
		wantDigest = ""
	}

	var matches []extractMatch
	if err := s.Walk(func(reference string, desc ocispec.Descriptor) error {
		if !matchesStoreRef(reference, desc, ref) && (wantDigest == "" || desc.Digest.String() != wantDigest || !matchesStoreRef(reference, desc, name)) {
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

		matches = append(matches, extractMatch{reference: reference, desc: desc})
		return nil
	}); err != nil {
		return err
	}
	// the walk order is random, so sort to list and extract matches the same way every run
	slices.SortFunc(matches, func(a, b extractMatch) int { return strings.Compare(a.reference, b.reference) })

	if len(matches) == 0 {
		return fmt.Errorf("reference [%s] not found in store (use `hauler store info` to list store contents)", ref)
	}

	l.Infof("found %d matching references:", len(matches))
	for _, m := range matches {
		l.Infof("  - [%s]", formatReference(m.reference, m.desc.Annotations[consts.KindAnnotationName]))
	}

	if !o.Force {
		ok, err := confirmPrompt(fmt.Sprintf("are you sure you want to extract [%d] artifact(s) from the store?", len(matches)))
		if err != nil {
			return err
		}
		if !ok {
			l.Infof("successfully cancelled extraction of artifacts from store")
			return nil
		}
		l.Infof("starting to extract artifacts from store...")
	}

	var images []extractMatch
	var extracted []string
	extract := func(reference string, desc ocispec.Descriptor) error {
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

		// Container images are written as tars after every match is read, so no tar is written unless every matched image resolves
		if isContainerImageManifest(m) {
			images = append(images, extractMatch{reference: reference, desc: desc})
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
	}
	for _, m := range matches {
		if err := extract(m.reference, m.desc); err != nil {
			return err
		}
	}

	// Container images are written as a docker load compatible tar with one platform
	if len(images) > 0 {
		digests, err := extractImageTars(ctx, o, s.Root, platform, images)
		if err != nil {
			return err
		}
		extracted = append(extracted, digests...)
	}
	if platform != nil && len(images) == 0 {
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

// extractImageTars resolves one platform of every matched image, then writes each to its own docker load compatible tar and returns the store digests used
func extractImageTars(ctx context.Context, o *flags.ExtractOpts, storeDir string, platform *gv1.Platform, images []extractMatch) ([]string, error) {
	l := log.FromContext(ctx)

	p, err := layout.FromPath(storeDir)
	if err != nil {
		return nil, fmt.Errorf("failed to open store [%s]: %w", storeDir, err)
	}
	root, err := p.ImageIndex()
	if err != nil {
		return nil, fmt.Errorf("failed to read store index: %w", err)
	}

	type imageTar struct {
		name string
		desc ocispec.Descriptor
		ref  goname.Reference
		img  gv1.Image
	}
	var tars []imageTar
	written := map[string]imageTar{}
	for _, m := range images {
		name := imageFullName(m.desc.Annotations[ocispec.AnnotationRefName], m.desc)
		tagRef, err := imageTarRef(name)
		if err != nil {
			return nil, fmt.Errorf("failed to parse image name [%s]: %w", name, err)
		}
		t := imageTar{name: name, desc: m.desc, ref: tagRef}
		out := filepath.Join(o.DestinationDir, imageTarName(name))
		if prev, ok := written[out]; ok {
			return nil, fmt.Errorf("images [%s@%s] and [%s@%s] both extract to [%s]... use a digest reference to select one (i.e. %s@%s)", prev.name, prev.desc.Digest, name, m.desc.Digest, out, tagRef.Context().Name(), m.desc.Digest)
		}
		written[out] = t
		tars = append(tars, t)
	}
	for i := range tars {
		img, err := resolveStoreImage(ctx, root, platform, tars[i].name, tars[i].desc)
		if err != nil {
			return nil, err
		}
		tars[i].img = img
	}

	if o.DestinationDir != "" {
		if err := os.MkdirAll(o.DestinationDir, 0o755); err != nil {
			return nil, fmt.Errorf("failed to create output directory [%s]: %w", o.DestinationDir, err)
		}
	}

	var digests []string
	for _, t := range tars {
		out := filepath.Join(o.DestinationDir, imageTarName(t.name))
		if err := writeImageTar(out, t.ref, t.img); err != nil {
			return nil, fmt.Errorf("failed to write image tar [%s]: %w", out, err)
		}
		plat := "unknown"
		if cf, err := t.img.ConfigFile(); err == nil && cf.Platform() != nil {
			plat = cf.Platform().String()
		}
		l.Infof("extracted image [%s] for platform [%s] to [%s]", t.name, plat, out)
		digests = append(digests, t.desc.Digest.String())
	}
	return digests, nil
}

// resolveStoreImage returns the image for one store entry, picking one platform from an index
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
		return nil, fmt.Errorf("image [%s] has no platform matching [%s]... available platform(s) [%s]%s", ref, want, strings.Join(available, ", "), hint)
	}
	return img, nil
}

// writeImageTar writes the tar to a temp file beside out and renames it into place, so a failed write never leaves a partial tar under the final name
func writeImageTar(out string, ref goname.Reference, img gv1.Image) error {
	// created with the same mode as extracted files (internal/mapper/filestore.go) so the umask applies
	tmp := filepath.Join(filepath.Dir(out), "."+filepath.Base(out)+".tmp")
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)

	if err := tarball.Write(ref, verifiedImage{img}, f); err != nil {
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

// verifiedImage checks the config and every layer against its digest while the tar is written, like extracted files and charts are checked
type verifiedImage struct{ gv1.Image }

func (v verifiedImage) RawConfigFile() ([]byte, error) {
	b, err := v.Image.RawConfigFile()
	if err != nil {
		return nil, err
	}
	// the manifest holds the expected digest... ggcr computes ConfigName by hashing the config itself
	m, err := v.Image.Manifest()
	if err != nil {
		return nil, err
	}
	if want, got := m.Config.Digest, digest.FromBytes(b); got.String() != want.String() {
		return nil, fmt.Errorf("digest mismatch for image config... expected [%s] but got [%s]", want, got)
	}
	return b, nil
}

func (v verifiedImage) Layers() ([]gv1.Layer, error) {
	layers, err := v.Image.Layers()
	if err != nil {
		return nil, err
	}
	verified := make([]gv1.Layer, len(layers))
	for i, l := range layers {
		verified[i] = verifiedLayer{l}
	}
	return verified, nil
}

// verifiedLayer fails the read of a layer whose content doesn't match its digest
type verifiedLayer struct{ gv1.Layer }

// Descriptor keeps the stored layer descriptor (i.e. foreign layer urls) that embedding would otherwise hide
func (l verifiedLayer) Descriptor() (*gv1.Descriptor, error) {
	return partial.Descriptor(l.Layer)
}

func (l verifiedLayer) Compressed() (io.ReadCloser, error) {
	want, err := l.Layer.Digest()
	if err != nil {
		return nil, err
	}
	rc, err := l.Layer.Compressed()
	if err != nil {
		return nil, err
	}
	return &verifyingReader{ReadCloser: rc, want: want.String(), digester: digest.Canonical.Digester()}, nil
}

// verifyingReader hashes everything read and fails at the end when the hash doesn't match want
type verifyingReader struct {
	io.ReadCloser
	want     string
	digester digest.Digester
}

func (r *verifyingReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	r.digester.Hash().Write(p[:n])
	if err == io.EOF {
		if got := r.digester.Digest().String(); got != r.want {
			return n, fmt.Errorf("digest mismatch for image layer... expected [%s] but got [%s]", r.want, got)
		}
	}
	return n, err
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
		return fmt.Errorf("image [%s] has platform [%s]... does not match --platform [%s]", ref, got, &want)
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
