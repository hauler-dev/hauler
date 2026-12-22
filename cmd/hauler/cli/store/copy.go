package store

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/containerd/containerd/v2/core/remotes"
	"github.com/containerd/errdefs"
	"github.com/google/go-containerregistry/pkg/authn"
	goname "github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	gvtypes "github.com/google/go-containerregistry/pkg/v1/types"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"hauler.dev/go/hauler/v2/internal/flags"
	"hauler.dev/go/hauler/v2/internal/mapper"
	"hauler.dev/go/hauler/v2/pkg/audit"
	"hauler.dev/go/hauler/v2/pkg/consts"
	"hauler.dev/go/hauler/v2/pkg/content"
	"hauler.dev/go/hauler/v2/pkg/log"
	"hauler.dev/go/hauler/v2/pkg/reference"
	"hauler.dev/go/hauler/v2/pkg/retry"
	"hauler.dev/go/hauler/v2/pkg/store"
)

func CopyCmd(ctx context.Context, o *flags.CopyOpts, s *store.Layout, targetRef string, ro *flags.CliRootOpts) error {
	l := log.FromContext(ctx)

	if o.Username != "" || o.Password != "" {
		return fmt.Errorf("--username/--password have been deprecated, please use 'hauler login'")
	}

	if !s.IndexExists() {
		return fmt.Errorf("store index not found: run 'hauler store add/sync/load' first")
	}

	// A caller that constructs CopyOpts directly (tests, or any future programmatic use) rather than through the CLI flag parser leaves TypeFilter at its zero value, which should behave as "all" rather than matching nothing.
	if o.TypeFilter == "" {
		o.TypeFilter = "all"
	}

	ignoreErrors := flags.ShouldIgnoreErrors(ro)

	// top manifest digests that reached the target
	var copied []string

	components := strings.SplitN(targetRef, "://", 2)
	switch components[0] {
	case "directory", "dir":
		l.Debugf("identified [directory] target reference of [%s]", components[1])

		// Create destination directory if it doesn't exist
		if err := os.MkdirAll(components[1], 0755); err != nil {
			return fmt.Errorf("failed to create destination directory: %w", err)
		}

		// Images can't be extracted as files, so --type image writes them as an OCI layout instead.
		if o.TypeFilter == "image" {
			if err := copyImagesToOCILayout(ctx, s, components[1], o.Only); err != nil {
				return err
			}
			break
		}

		// For directory targets, extract files and charts (not images)
		err := s.Walk(func(reference string, desc ocispec.Descriptor) error {
			// Skip cosign sig/att/sbom artifacts — they're registry-only metadata,
			// not extractable as files or charts. SigKindExt matches both the
			// plain kind (top-level artifact) and the subject-suffixed kind
			// (per-platform artifact), so a child-subject sig is skipped too.
			kind := desc.Annotations[consts.KindAnnotationName]
			if _, ok := consts.SigKindExt(kind); ok {
				l.Debugf("skipping cosign artifact [%s] for directory target", reference)
				return nil
			}
			if strings.HasPrefix(kind, consts.KindAnnotationReferrers) {
				l.Debugf("skipping OCI referrer [%s] for directory target", reference)
				return nil
			}

			// Handle different media types
			switch desc.MediaType {
			case ocispec.MediaTypeImageIndex, consts.DockerManifestListSchema2:
				// Multi-platform index - process each child manifest
				rc, err := s.Fetch(ctx, desc)
				if err != nil {
					l.Warnf("failed to fetch index [%s]: %v", reference, err)
					return nil
				}

				var index ocispec.Index
				if err := json.NewDecoder(rc).Decode(&index); err != nil {
					if cerr := rc.Close(); cerr != nil {
						l.Warnf("failed to close index reader for [%s]: %v", reference, cerr)
					}
					l.Warnf("failed to decode index for [%s]: %v", reference, err)
					return nil
				}

				// Close rc immediately after decoding - we're done reading from it
				if cerr := rc.Close(); cerr != nil {
					l.Warnf("failed to close index reader for [%s]: %v", reference, cerr)
				}

				// Process each manifest in the index
				for _, manifestDesc := range index.Manifests {
					manifestRC, err := s.Fetch(ctx, manifestDesc)
					if err != nil {
						l.Warnf("failed to fetch child manifest: %v", err)
						continue
					}

					var m ocispec.Manifest
					if err := json.NewDecoder(manifestRC).Decode(&m); err != nil {
						manifestRC.Close()
						l.Warnf("failed to decode child manifest: %v", err)
						continue
					}
					manifestRC.Close()

					// Skip images - only extract files and charts, including files shipped with an image config (i.e. rke2 binaries)
					if isContainerImageManifest(m) {
						l.Debugf("skipping image manifest in index [%s]", reference)
						continue
					}

					if ctype := resolveCtype(desc, m.Config.MediaType); o.TypeFilter != "all" && ctype != o.TypeFilter {
						l.Debugf("skipping manifest in index [%s] (not matching --type filter)", reference)
						continue
					}

					// Create mapper and extract
					mapperStore, err := mapper.FromManifest(m, components[1])
					if err != nil {
						l.Warnf("failed to create mapper for child: %v", err)
						continue
					}

					// Note: We can't call s.Copy with manifestDesc because it's not in the nameMap
					// Instead, we need to manually push through the mapper
					if err := extractManifestContent(ctx, s, manifestDesc, m, mapperStore); err != nil {
						l.Warnf("failed to extract child: %v", err)
						continue
					}

					l.Debugf("extracted child manifest from index [%s]", reference)
					copied = append(copied, desc.Digest.String())
				}

			case ocispec.MediaTypeImageManifest, consts.DockerManifestSchema2:
				// Single-platform manifest
				rc, err := s.Fetch(ctx, desc)
				if err != nil {
					l.Warnf("failed to fetch [%s]: %v", reference, err)
					return nil
				}

				var m ocispec.Manifest
				if err := json.NewDecoder(rc).Decode(&m); err != nil {
					rc.Close()
					l.Warnf("failed to decode manifest for [%s]: %v", reference, err)
					return nil
				}

				// Skip images - only extract files and charts for directory targets, including files shipped with an image config (i.e. rke2 binaries)
				if isContainerImageManifest(m) {
					rc.Close()
					l.Debugf("skipping image [%s] for directory target", reference)
					return nil
				}

				if ctype := resolveCtype(desc, m.Config.MediaType); o.TypeFilter != "all" && ctype != o.TypeFilter {
					rc.Close()
					l.Debugf("skipping [%s] (not matching --type filter)", reference)
					return nil
				}

				// Create a mapper store based on the manifest type
				mapperStore, err := mapper.FromManifest(m, components[1])
				if err != nil {
					rc.Close()
					l.Warnf("failed to create mapper for [%s]: %v", reference, err)
					return nil
				}

				// Copy/extract the content
				_, err = s.Copy(ctx, reference, mapperStore, "")
				if err != nil {
					rc.Close()
					l.Warnf("failed to extract [%s]: %v", reference, err)
					return nil
				}
				rc.Close()

				l.Debugf("extracted [%s] to directory", reference)
				copied = append(copied, desc.Digest.String())

			default:
				l.Debugf("skipping unsupported media type [%s] for [%s]", desc.MediaType, reference)
			}

			return nil
		})
		if err != nil {
			return err
		}

	case "registry", "reg", "oci":
		l.Debugf("identified [registry] target reference of [%s]", components[1])
		registryOpts := content.RegistryOptions{
			PlainHTTP: o.PlainHTTP,
			Insecure:  o.Insecure,
		}
		// insecure wins over ca-file, so the ca file is only read when insecure is not set
		if o.CaFile != "" && !o.Insecure {
			pool, err := content.CAPool(o.CaFile)
			if err != nil {
				return err
			}
			registryOpts.RootCAs = pool
		}
		// Shared across every per-artifact RegistryTarget below to keep connections pooled.
		registryClient := content.NewRegistryHTTPClient(components[1], registryOpts)

		// Pre-build a map from base ref → image manifest digest so that sig/att/sbom
		// descriptors (which store the base image ref, not the cosign tag) can be routed
		// to the correct destination tag using the cosign tag convention.
		refDigest := make(map[string]string)
		if err := s.Walk(func(_ string, desc ocispec.Descriptor) error {
			kind := desc.Annotations[consts.KindAnnotationName]
			if kind == consts.KindAnnotationImage || kind == consts.KindAnnotationIndex {
				if baseRef := desc.Annotations[ocispec.AnnotationRefName]; baseRef != "" {
					refDigest[baseRef] = desc.Digest.String()
				}
			}
			return nil
		}); err != nil {
			return err
		}

		var fatalErr error
		err := s.Walk(func(reference string, desc ocispec.Descriptor) error {
			if fatalErr != nil {
				return nil
			}
			baseRef := desc.Annotations[ocispec.AnnotationRefName]
			if baseRef == "" {
				return nil
			} else if regexp.MustCompile(consts.FileExcludePattern).MatchString(baseRef) {
				l.Warnf("skipping file artifact [%s]: invalid filename for registry serve", baseRef)
				return nil
			}
			if o.Only != "" && !strings.Contains(baseRef, o.Only) {
				l.Debugf("skipping [%s] (not matching --only filter)", baseRef)
				return nil
			}
			if o.TypeFilter != "all" {
				ctype, err := resolveCopyCtype(ctx, s, desc)
				if err != nil {
					l.Warnf("failed to resolve content type for [%s]: %v", baseRef, err)
					return nil
				}
				if ctype != o.TypeFilter {
					l.Debugf("skipping [%s] (not matching --type filter)", baseRef)
					return nil
				}
			}

			// For sig/att/sbom descriptors, derive the cosign tag from the parent
			// image's manifest digest rather than using AnnotationRefName directly.
			destRef := baseRef
			kind := desc.Annotations[consts.KindAnnotationName]
			if ext, isSigKind := consts.SigKindExt(kind); isSigKind {
				// Prefer the subject recorded at add time -- a per-platform sig must
				// land on its own subject's tag, not the top-level index's. Old
				// archives predate the annotation and only ever hold top-level
				// artifacts, so the pre-pass map remains correct for them.
				subject := desc.Annotations[consts.SubjectDigestAnnotation]
				if subject == "" {
					subject = refDigest[baseRef]
				}
				if subject != "" {
					digestTag := strings.ReplaceAll(subject, ":", "-")
					repo := repoFromBaseRef(baseRef)
					destRef = repo + ":" + digestTag + ext
				}
			} else if strings.HasPrefix(kind, consts.KindAnnotationReferrers) {
				// OCI 1.1 referrer (cosign v3 new-bundle-format): push by manifest digest so
				// the target registry wires it up via the OCI Referrers API (subject field).
				// linkReferrer below adds the fallback tag for registries without the API.
				repo := repoFromBaseRef(baseRef)
				destRef = repo + "@" + desc.Digest.String()
			}

			toRef, err := rewriteCopyReference(destRef, baseRef, desc.Annotations[consts.ContainerdImageNameKey], components[1])
			if err != nil {
				if !ignoreErrors {
					fatalErr = fmt.Errorf("rewriting ref [%s]: %w", baseRef, err)
					return nil
				}
				l.Warnf("failed to rewrite ref [%s]: %v", baseRef, err)
				return nil
			}
			l.Infof("%s", destRef)
			// A fresh target per artifact gives each push its own in-memory status
			// tracker. Containerd's tracker keys blobs by digest only (not repo),
			// so a shared tracker would mark shared blobs as "already exists" after
			// the first image, skipping the per-repository blob link creation that
			// Docker Distribution requires for manifest validation.
			target := content.NewRegistryTarget(components[1], registryOpts, registryClient)
			var pushed ocispec.Descriptor
			if err := retry.Operation(ctx, o.StoreRootOpts, ro, func() error {
				var copyErr error
				pushed, copyErr = s.Copy(ctx, reference, target, toRef)
				return copyErr
			}); err != nil {
				if !ignoreErrors {
					fatalErr = err
				}
				return nil
			}
			l.Infof("%s: digest: %s size: %d", toRef, pushed.Digest, pushed.Size)
			copied = append(copied, desc.Digest.String())
			if strings.HasPrefix(kind, consts.KindAnnotationReferrers) {
				if err := linkReferrer(ctx, s, desc, toRef, o.PlainHTTP, registryClient); err != nil {
					if !ignoreErrors {
						fatalErr = fmt.Errorf("failed to link referrer [%s]: %w", toRef, err)
						return nil
					}
					l.Warnf("failed to link referrer [%s]: %v", toRef, err)
				}
			}
			return nil
		})
		if fatalErr != nil {
			return fatalErr
		}
		if err != nil {
			return err
		}

	default:
		return fmt.Errorf("detecting protocol from [%s]", targetRef)
	}

	// a directory target is a local path... the store log keeps only its base name
	portableTarget := targetRef
	if components[0] == "directory" || components[0] == "dir" {
		portableTarget = components[0] + "://" + filepath.Base(components[1])
	}
	audit.Write(ctx, ro, o.StoreRootOpts, audit.Entry{
		StoreID:           s.StoreID,
		Store:             s.Root,
		Command:           "store copy",
		Reference:         targetRef,
		PortableReference: portableTarget,
		Artifacts:         sortedDigests(copied),
	}, map[string]any{"type": o.TypeFilter, "only": o.Only, "plain-http": o.PlainHTTP, "insecure": o.Insecure, "ca-file": o.CaFile})

	l.Infof("copied artifacts to [%s]", components[1])
	return nil
}

// rawManifest lets go-containerregistry put a manifest from the store byte for byte.
type rawManifest struct {
	raw       []byte
	mediaType string
}

func (m rawManifest) RawManifest() ([]byte, error) { return m.raw, nil }
func (m rawManifest) MediaType() (gvtypes.MediaType, error) {
	return gvtypes.MediaType(m.mediaType), nil
}

// linkReferrer puts a pushed referrer's manifest again through go-containerregistry, which adds it to the subject's sha256-<hex> fallback tag on registries without the referrers API so clients like cosign can find it.
func linkReferrer(ctx context.Context, s *store.Layout, desc ocispec.Descriptor, toRef string, plainHTTP bool, client *http.Client) error {
	rc, err := s.Fetch(ctx, desc)
	if err != nil {
		return err
	}
	raw, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		return err
	}

	var nameOpts []goname.Option
	if plainHTTP {
		nameOpts = append(nameOpts, goname.Insecure)
	}
	ref, err := goname.ParseReference(toRef, nameOpts...)
	if err != nil {
		return err
	}
	return remote.Put(ref, rawManifest{raw: raw, mediaType: desc.MediaType}, remote.WithContext(ctx), remote.WithTransport(client.Transport), remote.WithAuthFromKeychain(authn.DefaultKeychain))
}

// resolveCopyCtype classifies desc the same way `store info` does, fetching and decoding its manifest unless the kind annotation alone already identifies a sig/att/sbom/referrer (KindAnnotationName's "image"/"imageIndex" values are set generically by AddArtifact for any top-level artifact, not just real images, so they can't be trusted to skip the fetch the way a sig/att/sbom/referrer kind can).
func resolveCopyCtype(ctx context.Context, s *store.Layout, desc ocispec.Descriptor) (string, error) {
	if ctype := resolveCtype(desc, ""); ctype != "image" {
		return ctype, nil
	}

	rc, err := s.Fetch(ctx, desc)
	if err != nil {
		return "", err
	}
	defer rc.Close()

	var m ocispec.Manifest
	if err := json.NewDecoder(rc).Decode(&m); err != nil {
		return "", err
	}

	return resolveCtype(desc, m.Config.MediaType), nil
}

// A dotted first segment is ambiguous after the store strips the source host, so keep it only when the full stored image name confirms it.
func rewriteCopyReference(destRef, baseRef, qualifiedRef, targetRegistry string) (string, error) {
	first, _, hasPath := strings.Cut(baseRef, "/")
	if hasPath && (first == "localhost" || strings.Contains(first, ".")) && !strings.Contains(first, ":") {
		if ref, err := reference.ParseReference(qualifiedRef); err == nil &&
			ref.Context().RegistryStr() != "" && ref.Context().RepositoryStr() == repoFromBaseRef(baseRef) {
			// Give the parser an unambiguous host slot; it is replaced, not contacted.
			destRef = "store.invalid/" + destRef
		}
	}
	return content.RewriteRefToRegistry(destRef, targetRegistry)
}

// repoFromBaseRef strips any digest and/or tag from a stored ref name, yielding
// just the repository path. AnnotationRefName never contains a registry host, so
// the only colons come from a tag or the digest algorithm separator. A digest-only
// ref (myorg/myimage@sha256:<hex>) must strip the "@sha256:<hex>" suffix rather
// than the last colon, which would otherwise land inside the digest (#667).
func repoFromBaseRef(baseRef string) string {
	repo := baseRef
	if at := strings.Index(repo, "@"); at != -1 {
		repo = repo[:at]
	}
	if colon := strings.LastIndex(repo, ":"); colon != -1 {
		repo = repo[:colon]
	}
	return repo
}

// extractManifestContent extracts a manifest's layers through a mapper target
// This is used for child manifests in indexes that aren't in the store's nameMap
func extractManifestContent(ctx context.Context, s *store.Layout, desc ocispec.Descriptor, m ocispec.Manifest, target content.Target) error {
	// Get a pusher from the target
	pusher, err := target.Pusher(ctx, "")
	if err != nil {
		return fmt.Errorf("failed to get pusher: %w", err)
	}

	// Copy config blob
	if err := copyBlobDescriptor(ctx, s, m.Config, pusher); err != nil {
		return fmt.Errorf("failed to copy config: %w", err)
	}

	// Copy each layer blob
	for _, layer := range m.Layers {
		if err := copyBlobDescriptor(ctx, s, layer, pusher); err != nil {
			return fmt.Errorf("failed to copy layer: %w", err)
		}
	}

	// Copy the manifest itself
	if err := copyBlobDescriptor(ctx, s, desc, pusher); err != nil {
		return fmt.Errorf("failed to copy manifest: %w", err)
	}

	return nil
}

// copyBlobDescriptor copies a single descriptor blob from the store to a pusher
func copyBlobDescriptor(ctx context.Context, s *store.Layout, desc ocispec.Descriptor, pusher remotes.Pusher) (err error) {
	// Fetch the content from the store
	rc, err := s.OCI.Fetch(ctx, desc)
	if err != nil {
		return fmt.Errorf("failed to fetch blob: %w", err)
	}
	defer func() {
		if closeErr := rc.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("failed to close reader: %w", closeErr)
		}
	}()

	// Get a writer from the pusher
	writer, err := pusher.Push(ctx, desc)
	if err != nil {
		if errdefs.IsAlreadyExists(err) {
			return nil // content already present on remote
		}
		return fmt.Errorf("failed to push: %w", err)
	}
	defer func() {
		if closeErr := writer.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("failed to close writer: %w", closeErr)
		}
	}()

	// Copy the content
	n, err := io.Copy(writer, rc)
	if err != nil {
		return fmt.Errorf("failed to copy content: %w", err)
	}

	// Commit the written content
	if err := writer.Commit(ctx, n, desc.Digest); err != nil {
		return fmt.Errorf("failed to commit: %w", err)
	}

	return nil
}

// copyImagesToOCILayout copies the store's container images (not their sigs/atts/sbom/referrers) into an OCI image layout at dir.
func copyImagesToOCILayout(ctx context.Context, s *store.Layout, dir, only string) error {
	l := log.FromContext(ctx)
	target, err := content.NewOCI(dir)
	if err != nil {
		return err
	}
	if err := s.Walk(func(reference string, desc ocispec.Descriptor) error {
		baseRef := desc.Annotations[ocispec.AnnotationRefName]
		if baseRef == "" || (only != "" && !strings.Contains(baseRef, only)) {
			return nil
		}
		ctype, err := resolveCopyCtype(ctx, s, desc)
		if err != nil {
			return fmt.Errorf("resolving content type for [%s]: %w", baseRef, err)
		}
		if ctype != "image" {
			return nil
		}
		// The digest suffix tells the OCI pusher which descriptor is the root to index.
		toRef := baseRef
		if at := strings.Index(toRef, "@"); at != -1 {
			toRef = toRef[:at]
		}
		if _, err := s.Copy(ctx, reference, target, toRef+"@"+desc.Digest.String()); err != nil {
			return fmt.Errorf("copying [%s]: %w", baseRef, err)
		}
		l.Infof("%s", baseRef)
		return nil
	}); err != nil {
		return err
	}
	return target.SaveIndex()
}
