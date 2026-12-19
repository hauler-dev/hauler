package mapper

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	ccontent "github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/remotes"
	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/pkg/errors"

	"hauler.dev/go/hauler/v2/pkg/content"
)

// NewMapperFileStore creates a new file store that uses mapper functions for each detected descriptor.
//
//	This extends content.OCI, and differs in that it allows much more functionality into how each descriptor is written.
func NewMapperFileStore(root string, mapper map[string]Fn) (*store, error) {
	fs, err := content.NewOCI(root)
	if err != nil {
		return nil, err
	}
	return &store{
		OCI:    fs,
		mapper: mapper,
	}, nil
}

func (s *store) Pusher(ctx context.Context, ref string) (remotes.Pusher, error) {
	var tag, hash string
	parts := strings.SplitN(ref, "@", 2)
	if len(parts) > 0 {
		tag = parts[0]
	}
	if len(parts) > 1 {
		hash = parts[1]
	}
	return &pusher{
		store:  s.OCI,
		tag:    tag,
		ref:    hash,
		mapper: s.mapper,
	}, nil
}

type store struct {
	*content.OCI
	mapper map[string]Fn
}

func (s *pusher) Push(ctx context.Context, desc ocispec.Descriptor) (ccontent.Writer, error) {
	// For manifests and indexes (which have AnnotationRefName), discard them
	// They're metadata and don't need to be extracted
	if _, ok := content.ResolveName(desc); ok {
		// Discard manifests/indexes, they're just metadata
		return content.NewIoContentWriter(&nopCloser{io.Discard}, content.WithOutputHash(desc.Digest.String())), nil
	}

	// Check if this descriptor has a mapper for its media type
	mapperFn, hasMapper := s.mapper[desc.MediaType]
	if !hasMapper {
		// Fall back to catch-all sentinel, then discard
		mapperFn, hasMapper = s.mapper[DefaultCatchAll]
	}
	if !hasMapper {
		// No mapper for this media type, discard it (config blobs, etc.)
		return content.NewIoContentWriter(&nopCloser{io.Discard}, content.WithOutputHash(desc.Digest.String())), nil
	}

	// Get the filename from the mapper function.
	// An empty filename means the mapper explicitly declined this descriptor (e.g. a
	// config blob that has no title annotation... treat it the same as no mapper.
	filename, err := mapperFn(desc)
	if err != nil {
		return nil, err
	}
	if filename == "" {
		return content.NewIoContentWriter(&nopCloser{io.Discard}, content.WithOutputHash(desc.Digest.String())), nil
	}

	// Get the destination directory and create the full path.
	// Use absolute paths so the traversal check works even when destDir is relative (e.g. ".").
	destDir, err := filepath.Abs(s.store.ResolvePath(""))
	if err != nil {
		return nil, errors.Wrap(err, "resolving destination dir")
	}
	fullFileName := filepath.Join(destDir, filename)

	// Guard against path traversal (e.g. "../"). filepath.Rel handles this
	// correctly even when destDir is "/", unlike a plain prefix check.
	rel, err := filepath.Rel(destDir, fullFileName)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("path_traversal_disallowed: %q resolves outside destination dir", filename)
	}
	// A title resolving to destDir itself would overwrite (or, for a directory, replace) the whole destination.
	if rel == "." {
		return nil, fmt.Errorf("invalid_destination: %q resolves to the destination dir itself", filename)
	}

	// Create parent directories (e.g. when filename is "subdir/file.txt")
	if err := os.MkdirAll(filepath.Dir(fullFileName), 0755); err != nil {
		return nil, errors.Wrap(err, fmt.Sprintf("creating directory for %s", fullFileName))
	}

	// Directory sourced content is a compressed tar archive, so expand it into fullFileName (verified and staged, then swapped in on Close)
	if desc.Annotations[content.AnnotationUnpack] == "true" {
		uw, err := newUnpackWriteCloser(ctx, fullFileName, desc.Digest)
		if err != nil {
			return nil, errors.Wrap(err, "preparing to unpack directory archive")
		}
		return content.NewIoContentWriter(uw, content.WithOutputHash(desc.Digest.String())), nil
	}

	// Create the file (written to a temp file beside it and renamed into place on Close once verified)
	f, err := newFileWriteCloser(fullFileName, desc.Digest)
	if err != nil {
		return nil, errors.Wrap(err, fmt.Sprintf("creating file %s", fullFileName))
	}

	w := content.NewIoContentWriter(f, content.WithOutputHash(desc.Digest.String()))
	return w, nil
}

// fileWriteCloser writes to a temp file beside path and renames it into place on Close only when the content matches its digest, so a failed extract never leaves a partial file under the final name
type fileWriteCloser struct {
	path     string
	expected digest.Digest
	digester digest.Digester
	tmp      *os.File
}

func newFileWriteCloser(path string, expected digest.Digest) (*fileWriteCloser, error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return nil, err
	}
	return &fileWriteCloser{path: path, expected: expected, digester: digest.Canonical.Digester(), tmp: tmp}, nil
}

func (f *fileWriteCloser) Write(p []byte) (int, error) {
	n, err := f.tmp.Write(p)
	if n > 0 {
		f.digester.Hash().Write(p[:n])
	}
	return n, err
}

func (f *fileWriteCloser) Close() error {
	tmpPath := f.tmp.Name()
	defer os.Remove(tmpPath)

	if err := f.tmp.Chmod(0o644); err != nil {
		f.tmp.Close()
		return err
	}
	if err := f.tmp.Sync(); err != nil {
		f.tmp.Close()
		return err
	}
	if err := f.tmp.Close(); err != nil {
		return err
	}

	// Never replace the destination with an incomplete or unverified file.
	if f.expected != "" {
		if got := f.digester.Digest(); got != f.expected {
			return fmt.Errorf("digest mismatch for [%s]... expected [%s] but got [%s]", f.path, f.expected, got)
		}
	}
	return os.Rename(tmpPath, f.path)
}

type nopCloser struct {
	io.Writer
}

func (*nopCloser) Close() error { return nil }

type pusher struct {
	store  *content.OCI
	tag    string
	ref    string
	mapper map[string]Fn
}
