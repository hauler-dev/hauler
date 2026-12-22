package store

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"hauler.dev/go/hauler/v2/internal/flags"
	"hauler.dev/go/hauler/v2/pkg/audit"
	"hauler.dev/go/hauler/v2/pkg/consts"
	"hauler.dev/go/hauler/v2/pkg/log"
	"hauler.dev/go/hauler/v2/pkg/store"
)

// artifactType derives a human-readable content type for an artifact the same way `store info`
// does: from the manifest's config media type, since AddArtifact stores every non-image-command
// artifact (files, charts) under the same "kind" annotation and can't distinguish them
func artifactType(ctx context.Context, s *store.Layout, desc ocispec.Descriptor) string {
	kind := desc.Annotations[consts.KindAnnotationName]
	switch ext, _ := consts.SigKindExt(kind); {
	case ext == ".sig":
		return "sigs"
	case ext == ".att":
		return "atts"
	case ext == ".sbom":
		return "sbom"
	case strings.HasPrefix(kind, consts.KindAnnotationReferrers):
		return "referrer"
	case desc.MediaType == consts.OCIImageIndexSchema, desc.MediaType == consts.DockerManifestListSchema2:
		return "image"
	}

	rc, err := s.Fetch(ctx, desc)
	if err != nil {
		return "image"
	}
	defer rc.Close()

	var m ocispec.Manifest
	if err := json.NewDecoder(rc).Decode(&m); err != nil {
		return "image"
	}

	switch m.Config.MediaType {
	case consts.ChartConfigMediaType:
		return "chart"
	case consts.FileLocalConfigMediaType, consts.FileHttpConfigMediaType:
		return "file"
	case consts.FileDirectoryConfigMediaType:
		return "directory"
	case consts.GitRepoConfigMediaType:
		return "git"
	default:
		return "image"
	}
}

// formatReference splits a store key of "<ref>-<kind>" into "<ref> [<kind>]", cutting at the kind itself since tags can contain dashes.
func formatReference(ref, kind string) string {
	base, ok := strings.CutSuffix(ref, "-"+kind)
	if kind == "" || !ok || base == "" {
		return ref
	}
	return fmt.Sprintf("%s [%s]", base, kind)
}

// matchesStoreRef reports whether ref is part of the store key or the full name with the registry, shared by remove and extract
func matchesStoreRef(reference string, desc ocispec.Descriptor, ref string) bool {
	registryRef := desc.Annotations[consts.ContainerdImageNameKey]
	if registryRef == "" {
		registryRef = desc.Annotations[ocispec.AnnotationRefName]
	}
	return strings.Contains(reference, ref) || strings.Contains(registryRef, ref)
}

// confirmPrompt asks a yes or no question on stdin and returns true for yes, shared by remove and extract
func confirmPrompt(question string) (bool, error) {
	fmt.Printf("  ↳ %s (yes/no) ", question)

	reader := bufio.NewReader(os.Stdin)

	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("failed to read response: [%w]... please answer 'yes' or 'no'", err)
	}

	response := strings.ToLower(strings.TrimSpace(line))

	switch response {
	case "yes", "y":
		return true, nil
	case "no", "n":
		return false, nil
	case "":
		return false, fmt.Errorf("failed to read response... please answer 'yes' or 'no'")
	default:
		return false, fmt.Errorf("invalid response [%s]... please answer 'yes' or 'no'", response)
	}
}

func RemoveCmd(ctx context.Context, o *flags.RemoveOpts, s *store.Layout, ref string, ro *flags.CliRootOpts, rso *flags.StoreRootOpts) error {
	l := log.FromContext(ctx)

	// collect matching artifacts
	type match struct {
		reference string
		desc      ocispec.Descriptor
	}
	var matches []match

	// a digest ref also matches its repo stored by tag when the stored digest agrees (i.e. repo@sha256:... or repo:tag@sha256:...)
	name, wantDigest, _ := strings.Cut(ref, "@")
	if _, err := digest.Parse(wantDigest); err != nil {
		wantDigest = ""
	}

	if err := s.Walk(func(reference string, desc ocispec.Descriptor) error {
		if !matchesStoreRef(reference, desc, ref) && (wantDigest == "" || desc.Digest.String() != wantDigest || !matchesStoreRef(reference, desc, name)) {
			return nil
		}

		matches = append(matches, match{
			reference: reference,
			desc:      desc,
		})

		return nil // continue walking
	}); err != nil {
		return err
	}
	// the walk order is random, so sort to list and remove matches the same way every run
	slices.SortFunc(matches, func(a, b match) int { return strings.Compare(a.reference, b.reference) })

	if len(matches) == 0 {
		return fmt.Errorf("reference [%s] not found in store (use `hauler store info` to list store contents)", ref)
	}

	if len(matches) >= 1 {
		l.Infof("found %d matching references:", len(matches))
		for _, m := range matches {
			l.Infof("  - [%s]", formatReference(m.reference, m.desc.Annotations[consts.KindAnnotationName]))
		}
	}

	if !o.Force {
		ok, err := confirmPrompt(fmt.Sprintf("are you sure you want to remove [%d] artifact(s) from the store?", len(matches)))
		if err != nil {
			return err
		}
		if !ok {
			l.Infof("successfully cancelled removal of artifacts from store")
			return nil
		}
		l.Infof("starting to remove artifacts from store...")
	}

	// remove artifact(s)
	for _, m := range matches {
		if err := s.RemoveArtifact(ctx, m.reference, m.desc); err != nil {
			return fmt.Errorf("failed to remove artifact [%s]: %w", formatReference(m.reference, m.desc.Annotations[consts.KindAnnotationName]), err)
		}

		cleanRef := m.desc.Annotations[consts.ContainerdImageNameKey]
		if cleanRef == "" {
			cleanRef = m.desc.Annotations[ocispec.AnnotationRefName]
		}
		audit.Write(ctx, ro, rso, audit.Entry{
			StoreID:   s.StoreID,
			Store:     s.Root,
			Type:      artifactType(ctx, s, m.desc),
			Command:   "store remove",
			Args:      []string{ref},
			Reference: cleanRef,
			Digest:    m.desc.Digest.String(),
		}, map[string]any{
			"force": o.Force,
		})

		l.Infof("successfully removed [%s] of type [%s] with digest [%s]", formatReference(m.reference, m.desc.Annotations[consts.KindAnnotationName]), m.desc.MediaType, m.desc.Digest.String())
	}

	// clean up unreferenced blobs
	l.Infof("cleaning up all unreferenced blobs...")
	removedCount, removedSize, err := s.CleanUp(ctx)
	if err != nil {
		l.Warnf("garbage collection failed: [%v]", err)
	} else if removedCount > 0 {
		l.Infof("successfully removed [%d] unreferenced blobs [freed %d bytes]", removedCount, removedSize)
	}

	return nil
}
