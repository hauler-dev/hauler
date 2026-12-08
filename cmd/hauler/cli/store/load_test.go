package store

// load_test.go covers unarchiveLayoutTo, LoadCmd, and clearDir.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/random"
	mholtarchives "github.com/mholt/archives"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/rs/zerolog"

	"hauler.dev/go/hauler/v2/internal/flags"
	v1 "hauler.dev/go/hauler/v2/pkg/apis/hauler.cattle.io/v1"
	"hauler.dev/go/hauler/v2/pkg/archives"
	"hauler.dev/go/hauler/v2/pkg/consts"
	"hauler.dev/go/hauler/v2/pkg/store"
)

// newTestHaul writes a haul of two random images, one with a legacy kind and one with only a containerd image name, and returns its path.
func newTestHaul(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	p, err := layout.Write(dir, empty.Index)
	if err != nil {
		t.Fatalf("layout.Write: %v", err)
	}
	for _, annotations := range []map[string]string{
		{consts.KindAnnotationName: "dev.cosignproject.cosign/image", consts.ImageRefKey: "hauler/legacy:latest"},
		{consts.ContainerdImageNameKey: "index.docker.io/library/containerd:latest"},
	} {
		img, err := random.Image(64*1024, 2)
		if err != nil {
			t.Fatalf("random.Image: %v", err)
		}
		if err := p.AppendImage(img, layout.WithAnnotations(annotations)); err != nil {
			t.Fatalf("AppendImage: %v", err)
		}
	}
	archivePath := filepath.Join(t.TempDir(), "haul.tar.zst")
	if err := createRootLevelArchive(dir, archivePath); err != nil {
		t.Fatalf("createRootLevelArchive: %v", err)
	}
	return archivePath
}

// createRootLevelArchive creates a tar.zst archive from dir with files placed
// at the archive root (no directory prefix), matching the layout SaveCmd
// produces via archives.ArchiveFiles.
func createRootLevelArchive(dir, outfile string) error {
	// A trailing path separator tells mholt/archives to enumerate the
	// directory's *contents* only — files land at archive root with no prefix.
	// Without the trailing slash, an empty value uses filepath.Base(dir) as
	// the archive subdirectory name instead of placing files at root.
	files, err := mholtarchives.FilesFromDisk(context.Background(), nil, map[string]string{
		dir + string(filepath.Separator): "",
	})
	if err != nil {
		return err
	}

	f, err := os.Create(outfile)
	if err != nil {
		return err
	}
	defer f.Close()

	format := mholtarchives.CompressedArchive{
		Compression: mholtarchives.Zstd{},
		Archival:    mholtarchives.Tar{},
	}
	return format.Archive(context.Background(), f, files)
}

// --------------------------------------------------------------------------
// TestUnarchiveLayoutTo
// --------------------------------------------------------------------------

// TestUnarchiveLayoutTo verifies that unarchiveLayoutTo correctly extracts a
// haul archive into a destination OCI layout, backfills missing annotations,
// and propagates the ContainerdImageNameKey → ImageRefKey mapping.
func TestUnarchiveLayoutTo(t *testing.T) {
	ctx := newTestContext(t)
	testHaulArchive := newTestHaul(t)
	destDir := t.TempDir()
	tempDir := t.TempDir()

	if err := unarchiveLayoutTo(ctx, testHaulArchive, destDir, tempDir, defaultRootOpts(destDir), defaultCliOpts(), false); err != nil {
		t.Fatalf("unarchiveLayoutTo: %v", err)
	}

	s, err := store.NewLayout(destDir)
	if err != nil {
		t.Fatalf("store.NewLayout(destDir): %v", err)
	}

	if count := countArtifactsInStore(t, s); count == 0 {
		t.Fatal("expected at least one descriptor in dest store after unarchiveLayoutTo")
	}

	// Every top-level descriptor must carry KindAnnotationName.
	// Descriptors that were loaded with ContainerdImageNameKey must also have
	// ImageRefKey set (the backfill logic in unarchiveLayoutTo ensures this).
	if err := s.OCI.Walk(func(_ string, desc ocispec.Descriptor) error {
		if desc.Annotations[consts.KindAnnotationName] == "" {
			t.Errorf("descriptor %s missing KindAnnotationName", desc.Digest)
		}
		if _, hasContainerd := desc.Annotations[consts.ContainerdImageNameKey]; hasContainerd {
			if desc.Annotations[consts.ImageRefKey] == "" {
				t.Errorf("descriptor %s has %s but missing %s",
					desc.Digest, consts.ContainerdImageNameKey, consts.ImageRefKey)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("Walk: %v", err)
	}
}

// TestUnarchiveLayoutTo_MergesAuditLog checks a haul's audit.log survives
// the load and merges into (not overwrites) whatever dest already has.
func TestUnarchiveLayoutTo_MergesAuditLog(t *testing.T) {
	srcDir := t.TempDir()
	srcLayout, err := store.NewLayout(srcDir)
	if err != nil {
		t.Fatalf("store.NewLayout(srcDir): %v", err)
	}
	// NewLayout doesn't write index.json until something forces a save --
	// unarchiveLayoutTo requires one to exist in the archive.
	if err := srcLayout.OCI.SaveIndex(); err != nil {
		t.Fatalf("SaveIndex(srcDir): %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "audit.log"), []byte(`{"command":"from-haul"}`+"\n"), 0o644); err != nil {
		t.Fatalf("seed source audit.log: %v", err)
	}

	archivePath := filepath.Join(t.TempDir(), "haul.tar.zst")
	if err := createRootLevelArchive(srcDir, archivePath); err != nil {
		t.Fatalf("createRootLevelArchive: %v", err)
	}

	destDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(destDir, "audit.log"), []byte(`{"command":"already-here"}`+"\n"), 0o644); err != nil {
		t.Fatalf("seed dest audit.log: %v", err)
	}

	ctx := newTestContext(t)
	if err := unarchiveLayoutTo(ctx, archivePath, destDir, t.TempDir(), defaultRootOpts(destDir), defaultCliOpts(), false); err != nil {
		t.Fatalf("unarchiveLayoutTo: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(destDir, "audit.log"))
	if err != nil {
		t.Fatalf("ReadFile dest audit.log: %v", err)
	}
	if !strings.Contains(string(data), "already-here") || !strings.Contains(string(data), "from-haul") {
		t.Fatalf("expected both entries preserved after load, got: %s", data)
	}
}

// --------------------------------------------------------------------------
// TestLoadCmd_LocalFile
// --------------------------------------------------------------------------

// TestLoadCmd_LocalFile verifies that LoadCmd loads one or more local haul
// archives into the destination store.
func TestLoadCmd_LocalFile(t *testing.T) {
	ctx := newTestContext(t)
	testHaulArchive := newTestHaul(t)

	t.Run("single archive", func(t *testing.T) {
		destDir := t.TempDir()
		s, err := store.NewLayout(destDir)
		if err != nil {
			t.Fatalf("store.NewLayout: %v", err)
		}
		o := &flags.LoadOpts{
			StoreRootOpts: defaultRootOpts(destDir),
			FileName:      []string{testHaulArchive},
		}
		if err := LoadCmd(ctx, o, s, defaultRootOpts(destDir), defaultCliOpts()); err != nil {
			t.Fatalf("LoadCmd: %v", err)
		}
		// re-open: LoadCmd writes through its own content.OCI instance, so s's
		// in-memory index predates the load.
		s, err = store.NewLayout(destDir)
		if err != nil {
			t.Fatalf("store.NewLayout (post-load): %v", err)
		}
		if countArtifactsInStore(t, s) == 0 {
			t.Error("expected artifacts in store after LoadCmd")
		}
	})

	t.Run("two archives", func(t *testing.T) {
		// Loading the same archive twice must be idempotent: duplicate blobs are
		// silently discarded by the OCI pusher. The descriptor count after two
		// loads must equal the count after a single load.
		singleDir := t.TempDir()
		singlePreLoad, err := store.NewLayout(singleDir)
		if err != nil {
			t.Fatalf("store.NewLayout single (pre-load): %v", err)
		}
		singleOpts := &flags.LoadOpts{
			StoreRootOpts: defaultRootOpts(singleDir),
			FileName:      []string{testHaulArchive},
		}
		if err := LoadCmd(ctx, singleOpts, singlePreLoad, defaultRootOpts(singleDir), defaultCliOpts()); err != nil {
			t.Fatalf("LoadCmd single: %v", err)
		}
		singleStore, err := store.NewLayout(singleDir)
		if err != nil {
			t.Fatalf("store.NewLayout single: %v", err)
		}
		singleCount := countArtifactsInStore(t, singleStore)

		doubleDir := t.TempDir()
		doublePreLoad, err := store.NewLayout(doubleDir)
		if err != nil {
			t.Fatalf("store.NewLayout double (pre-load): %v", err)
		}
		doubleOpts := &flags.LoadOpts{
			StoreRootOpts: defaultRootOpts(doubleDir),
			FileName:      []string{testHaulArchive, testHaulArchive},
		}
		if err := LoadCmd(ctx, doubleOpts, doublePreLoad, defaultRootOpts(doubleDir), defaultCliOpts()); err != nil {
			t.Fatalf("LoadCmd double: %v", err)
		}
		doubleStore, err := store.NewLayout(doubleDir)
		if err != nil {
			t.Fatalf("store.NewLayout double: %v", err)
		}
		doubleCount := countArtifactsInStore(t, doubleStore)

		if doubleCount != singleCount {
			t.Errorf("loading the same archive twice: got %d descriptors, want %d (same as single load)",
				doubleCount, singleCount)
		}
	})
}

// --------------------------------------------------------------------------
// TestLoadCmd_RemoteArchive
// --------------------------------------------------------------------------

// TestLoadCmd_RemoteArchive verifies that LoadCmd can fetch and load a haul
// archive served over HTTP.
func TestLoadCmd_RemoteArchive(t *testing.T) {
	ctx := newTestContext(t)

	archiveData, err := os.ReadFile(newTestHaul(t))
	if err != nil {
		t.Fatalf("read test archive: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Write(archiveData) //nolint:errcheck
	}))
	t.Cleanup(srv.Close)

	destDir := t.TempDir()
	remoteURL := srv.URL + "/haul.tar.zst"

	preLoad, err := store.NewLayout(destDir)
	if err != nil {
		t.Fatalf("store.NewLayout (pre-load): %v", err)
	}
	o := &flags.LoadOpts{
		StoreRootOpts: defaultRootOpts(destDir),
		FileName:      []string{remoteURL},
	}

	if err := LoadCmd(ctx, o, preLoad, defaultRootOpts(destDir), defaultCliOpts()); err != nil {
		t.Fatalf("LoadCmd remote: %v", err)
	}

	s, err := store.NewLayout(destDir)
	if err != nil {
		t.Fatalf("store.NewLayout: %v", err)
	}
	if countArtifactsInStore(t, s) == 0 {
		t.Error("expected artifacts in store after remote LoadCmd")
	}
}

// --------------------------------------------------------------------------
// TestUnarchiveLayoutTo_AnnotationBackfill
// --------------------------------------------------------------------------

// TestUnarchiveLayoutTo_AnnotationBackfill crafts a haul archive whose
// index.json entries are missing KindAnnotationName, then verifies that
// unarchiveLayoutTo backfills every entry with KindAnnotationImage.
func TestUnarchiveLayoutTo_AnnotationBackfill(t *testing.T) {
	ctx := newTestContext(t)

	// Step 1: Extract the test haul to obtain a valid OCI layout on disk.
	extractDir := t.TempDir()
	if err := archives.Unarchive(ctx, newTestHaul(t), extractDir); err != nil {
		t.Fatalf("Unarchive: %v", err)
	}

	// Step 2: Read index.json and strip KindAnnotationName from every descriptor.
	indexPath := filepath.Join(extractDir, "index.json")
	data, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatalf("read index.json: %v", err)
	}

	var idx ocispec.Index
	if err := json.Unmarshal(data, &idx); err != nil {
		t.Fatalf("unmarshal index.json: %v", err)
	}
	if len(idx.Manifests) == 0 {
		t.Fatal("expected manifests in the test haul")
	}
	for i := range idx.Manifests {
		delete(idx.Manifests[i].Annotations, consts.KindAnnotationName)
	}

	out, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		t.Fatalf("marshal stripped index.json: %v", err)
	}
	if err := os.WriteFile(indexPath, out, 0644); err != nil {
		t.Fatalf("write stripped index.json: %v", err)
	}

	// Step 3: Re-archive with files at the archive root (no subdir prefix) so
	// the layout matches what unarchiveLayoutTo expects after extraction.
	strippedArchive := filepath.Join(t.TempDir(), "stripped.tar.zst")
	if err := createRootLevelArchive(extractDir, strippedArchive); err != nil {
		t.Fatalf("createRootLevelArchive: %v", err)
	}

	// Step 4: Load the stripped archive.
	destDir := t.TempDir()
	tempDir := t.TempDir()
	if err := unarchiveLayoutTo(ctx, strippedArchive, destDir, tempDir, defaultRootOpts(destDir), defaultCliOpts(), false); err != nil {
		t.Fatalf("unarchiveLayoutTo stripped: %v", err)
	}

	// Step 5: Every descriptor in the dest store must now have
	// KindAnnotationName set to KindAnnotationImage (the backfill default).
	s, err := store.NewLayout(destDir)
	if err != nil {
		t.Fatalf("store.NewLayout(destDir): %v", err)
	}

	if err := s.OCI.Walk(func(_ string, desc ocispec.Descriptor) error {
		kind := desc.Annotations[consts.KindAnnotationName]
		if kind == "" {
			t.Errorf("descriptor %s missing KindAnnotationName after backfill", desc.Digest)
		} else if kind != consts.KindAnnotationImage {
			t.Errorf("descriptor %s: expected backfilled kind=%q, got %q",
				desc.Digest, consts.KindAnnotationImage, kind)
		}
		return nil
	}); err != nil {
		t.Fatalf("Walk: %v", err)
	}
}

// --------------------------------------------------------------------------
// TestUnarchiveLayoutTo_LegacyKindMigration
// --------------------------------------------------------------------------

// TestUnarchiveLayoutTo_LegacyKindMigration crafts a haul archive whose
// index.json contains old dev.cosignproject.cosign kind values, then verifies
// that unarchiveLayoutTo translates them to dev.hauler equivalents.
func TestUnarchiveLayoutTo_LegacyKindMigration(t *testing.T) {
	ctx := newTestContext(t)

	// Step 1: Extract the test haul to obtain a valid OCI layout on disk.
	extractDir := t.TempDir()
	if err := archives.Unarchive(ctx, newTestHaul(t), extractDir); err != nil {
		t.Fatalf("Unarchive: %v", err)
	}

	// Step 2: Read index.json and inject old dev.cosignproject.cosign kind values.
	indexPath := filepath.Join(extractDir, "index.json")
	data, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatalf("read index.json: %v", err)
	}

	var idx ocispec.Index
	if err := json.Unmarshal(data, &idx); err != nil {
		t.Fatalf("unmarshal index.json: %v", err)
	}
	if len(idx.Manifests) == 0 {
		t.Fatal("expected manifests in the test haul")
	}

	// Replace all kind annotations with old-prefix equivalents so we can verify
	// that unarchiveLayoutTo normalizes them to the new dev.hauler prefix.
	const legacyPrefix = "dev.cosignproject.cosign"
	const newPrefix = "dev.hauler"
	for i := range idx.Manifests {
		if idx.Manifests[i].Annotations == nil {
			idx.Manifests[i].Annotations = make(map[string]string)
		}
		kind := idx.Manifests[i].Annotations[consts.KindAnnotationName]
		if kind == "" {
			kind = consts.KindAnnotationImage
		}
		// Rewrite dev.hauler/* → dev.cosignproject.cosign/* to simulate legacy archive.
		if strings.HasPrefix(kind, newPrefix) {
			kind = legacyPrefix + kind[len(newPrefix):]
		}
		idx.Manifests[i].Annotations[consts.KindAnnotationName] = kind
	}

	out, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		t.Fatalf("marshal legacy index.json: %v", err)
	}
	if err := os.WriteFile(indexPath, out, 0644); err != nil {
		t.Fatalf("write legacy index.json: %v", err)
	}

	// Step 3: Re-archive with files at the archive root (no subdir prefix).
	legacyArchive := filepath.Join(t.TempDir(), "legacy.tar.zst")
	if err := createRootLevelArchive(extractDir, legacyArchive); err != nil {
		t.Fatalf("createRootLevelArchive: %v", err)
	}

	// Step 4: Load the legacy archive.
	destDir := t.TempDir()
	tempDir := t.TempDir()
	if err := unarchiveLayoutTo(ctx, legacyArchive, destDir, tempDir, defaultRootOpts(destDir), defaultCliOpts(), false); err != nil {
		t.Fatalf("unarchiveLayoutTo legacy: %v", err)
	}

	// Step 5: Every descriptor in the dest store must now have a dev.hauler kind.
	s, err := store.NewLayout(destDir)
	if err != nil {
		t.Fatalf("store.NewLayout(destDir): %v", err)
	}

	if err := s.OCI.Walk(func(_ string, desc ocispec.Descriptor) error {
		kind := desc.Annotations[consts.KindAnnotationName]
		if strings.HasPrefix(kind, legacyPrefix) {
			t.Errorf("descriptor %s still has legacy kind %q... expected dev.hauler prefix",
				desc.Digest, kind)
		}
		if !strings.HasPrefix(kind, newPrefix) {
			t.Errorf("descriptor %s has unexpected kind %q... expected dev.hauler prefix",
				desc.Digest, kind)
		}
		return nil
	}); err != nil {
		t.Fatalf("Walk: %v", err)
	}
}

// --------------------------------------------------------------------------
// TestLoadCmd_ContainerdHaulRoundTripsNonImageContent
// --------------------------------------------------------------------------

// TestLoadCmd_ContainerdHaulRoundTripsNonImageContent verifies that loading a
// --containerd haul recovers the file artifact that was filtered out of
// index.json, by preferring the hauler-index.json sidecar over the filtered
// index.
func TestLoadCmd_ContainerdHaulRoundTripsNonImageContent(t *testing.T) {
	ctx := newTestContext(t)
	host, _ := newLocalhostRegistry(t)
	seedImage(t, host, "test/roundtrip", "v1")

	// Source store: one image + one file artifact. AddArtifact (used by
	// storeFile) tags the file dev.hauler/image like every non-image
	// artifact, but never sets ContainerdImageNameKey -- writeContainerdIndexes
	// drops it on that missing annotation, so it's absent from index.json and
	// only recoverable from the hauler-index.json sidecar.
	src := newTestStore(t)
	if _, err := src.AddImage(ctx, host+"/test/roundtrip:v1", "", false, "", false, ""); err != nil {
		t.Fatalf("AddImage: %v", err)
	}
	url := seedFileInHTTPServer(t, "roundtrip.txt", "file-content")
	if err := storeFile(ctx, src, v1.File{Path: url}, defaultCliOpts(), defaultRootOpts(src.Root)); err != nil {
		t.Fatalf("storeFile: %v", err)
	}

	archivePath := filepath.Join(t.TempDir(), "haul.tar.zst")
	so := newSaveOpts(src.Root, archivePath)
	so.ContainerdCompatibility = true
	if err := SaveCmd(ctx, so, src, defaultRootOpts(src.Root), defaultCliOpts()); err != nil {
		t.Fatalf("SaveCmd: %v", err)
	}

	// Inspect the archive directly (mirrors TestSaveCmd_ContainerdCompatibility):
	// the file descriptor must be genuinely absent from the filtered index.json
	// and present only in the sidecar. Without this, the test can't distinguish
	// "the sidecar rescued a dropped artifact" from "nothing was ever dropped"
	// -- see Step D in the task-8 report for what that false-positive looks like.
	archiveInspectDir := t.TempDir()
	if err := archives.Unarchive(ctx, archivePath, archiveInspectDir); err != nil {
		t.Fatalf("Unarchive (inspection): %v", err)
	}
	assertNoDescriptorReferences(t, filepath.Join(archiveInspectDir, "index.json"), "roundtrip.txt")
	assertDescriptorReferences(t, filepath.Join(archiveInspectDir, consts.HaulerIndexFile), "roundtrip.txt")

	dest := newTestStore(t)
	lo := &flags.LoadOpts{StoreRootOpts: defaultRootOpts(dest.Root), FileName: []string{archivePath}}
	if err := LoadCmd(ctx, lo, dest, defaultRootOpts(dest.Root), defaultCliOpts()); err != nil {
		t.Fatalf("LoadCmd: %v", err)
	}

	assertArtifactInStore(t, dest, "test/roundtrip")
	assertArtifactInStore(t, dest, "roundtrip.txt")
}

// descriptorReferences reads an OCI index at indexPath and reports whether
// any top-level manifest's annotation values contain refSubstring.
func descriptorReferences(t *testing.T, indexPath, refSubstring string) bool {
	t.Helper()
	data, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatalf("read %s: %v", indexPath, err)
	}
	var idx ocispec.Index
	if err := json.Unmarshal(data, &idx); err != nil {
		t.Fatalf("unmarshal %s: %v", indexPath, err)
	}
	for _, d := range idx.Manifests {
		for _, v := range d.Annotations {
			if strings.Contains(v, refSubstring) {
				return true
			}
		}
	}
	return false
}

// assertNoDescriptorReferences fails if any manifest in the index at
// indexPath has an annotation value containing refSubstring.
func assertNoDescriptorReferences(t *testing.T, indexPath, refSubstring string) {
	t.Helper()
	if descriptorReferences(t, indexPath, refSubstring) {
		t.Errorf("expected no descriptor in %s to reference %q, but found one", indexPath, refSubstring)
	}
}

// assertDescriptorReferences fails unless some manifest in the index at
// indexPath has an annotation value containing refSubstring.
func assertDescriptorReferences(t *testing.T, indexPath, refSubstring string) {
	t.Helper()
	if !descriptorReferences(t, indexPath, refSubstring) {
		t.Errorf("expected a descriptor in %s to reference %q, found none", indexPath, refSubstring)
	}
}

// --------------------------------------------------------------------------
// TestClearDir
// --------------------------------------------------------------------------

// TestClearDir verifies that clearDir removes all entries from a directory
// without removing the directory itself.
func TestClearDir(t *testing.T) {
	dir := t.TempDir()

	for _, name := range []string{"a.txt", "b.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "subdir"), 0755); err != nil {
		t.Fatalf("mkdir subdir: %v", err)
	}

	if err := clearDir(dir); err != nil {
		t.Fatalf("clearDir: %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir after clearDir: %v", err)
	}
	if len(entries) != 0 {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Errorf("clearDir: expected empty dir, found: %s", strings.Join(names, ", "))
	}
}

// serveRedundantChunks splits the test haul into redundant chunks, serves them over HTTP except where unreachable reports true, and returns every chunk URL.
func serveRedundantChunks(t *testing.T, unreachable func(name string) bool) []string {
	t.Helper()
	data, err := os.ReadFile(newTestHaul(t))
	if err != nil {
		t.Fatalf("read test archive: %v", err)
	}
	archivePath := filepath.Join(t.TempDir(), "haul.tar.zst")
	if err := os.WriteFile(archivePath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	chunks, err := archives.SplitArchiveRedundant(context.Background(), archivePath, int64(len(data)/4+100), 50)
	if err != nil {
		t.Fatalf("SplitArchiveRedundant: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := filepath.Base(r.URL.Path)
		if unreachable != nil && unreachable(name) {
			http.NotFound(w, r)
			return
		}
		http.ServeFile(w, r, filepath.Join(filepath.Dir(archivePath), name))
	}))
	t.Cleanup(srv.Close)

	urls := make([]string, 0, len(chunks))
	for _, c := range chunks {
		urls = append(urls, srv.URL+"/"+filepath.Base(c))
	}
	return urls
}

// a remote redundant chunk set with one unreachable chunk still loads, repaired from parity, instead of failing on the download.
func TestLoadCmd_RemoteRedundantChunks_OneUnreachable(t *testing.T) {
	ctx := newTestContext(t)
	urls := serveRedundantChunks(t, func(name string) bool { return name == "haul.tar.zst.002" })

	destDir := t.TempDir()
	s, err := store.NewLayout(destDir)
	if err != nil {
		t.Fatal(err)
	}
	o := &flags.LoadOpts{StoreRootOpts: defaultRootOpts(destDir), FileName: urls}
	if err := LoadCmd(ctx, o, s, defaultRootOpts(destDir), defaultCliOpts()); err != nil {
		t.Fatalf("LoadCmd with one unreachable chunk: %v", err)
	}
	loaded, err := store.NewLayout(destDir)
	if err != nil {
		t.Fatal(err)
	}
	if countArtifactsInStore(t, loaded) == 0 {
		t.Error("expected artifacts in store after repairing the missing chunk")
	}
}

// a remote chunk set where nothing can be downloaded still fails instead of silently loading nothing.
func TestLoadCmd_RemoteChunks_AllUnreachable(t *testing.T) {
	ctx := newTestContext(t)
	urls := serveRedundantChunks(t, func(string) bool { return true })

	destDir := t.TempDir()
	s, err := store.NewLayout(destDir)
	if err != nil {
		t.Fatal(err)
	}
	o := &flags.LoadOpts{StoreRootOpts: defaultRootOpts(destDir), FileName: urls}
	if err := LoadCmd(ctx, o, s, defaultRootOpts(destDir), defaultCliOpts()); err == nil {
		t.Fatal("expected LoadCmd to fail when no chunk could be downloaded, got nil")
	}
}

// a remote chunk set behind presigned-style URLs loads, since the query string no longer ends up in the downloaded chunk's filename.
func TestLoadCmd_RemoteChunks_PresignedURLs(t *testing.T) {
	ctx := newTestContext(t)
	urls := serveRedundantChunks(t, nil)
	for i := range urls {
		urls[i] += "?X-Amz-Signature=abc%2Fdef&X-Amz-Expires=300"
	}

	destDir := t.TempDir()
	s, err := store.NewLayout(destDir)
	if err != nil {
		t.Fatal(err)
	}
	o := &flags.LoadOpts{StoreRootOpts: defaultRootOpts(destDir), FileName: urls}
	if err := LoadCmd(ctx, o, s, defaultRootOpts(destDir), defaultCliOpts()); err != nil {
		t.Fatalf("LoadCmd with presigned-style chunk URLs: %v", err)
	}
	loaded, err := store.NewLayout(destDir)
	if err != nil {
		t.Fatal(err)
	}
	if countArtifactsInStore(t, loaded) == 0 {
		t.Error("expected artifacts in store after loading presigned chunk URLs")
	}
}

// a presigned remote haul or chunk URL's query and credentials never reach the logs, including the skipped chunk warning.
func TestLoadCmd_RemotePresigned_NoLogLeak(t *testing.T) {
	var logs bytes.Buffer
	ctx := zerolog.New(&logs).Level(zerolog.DebugLevel).WithContext(context.Background())
	ro := defaultCliOpts()
	ro.LogLevel = "debug"
	const presign = "?X-Amz-Credential=AKIA-SECRET-KEY&X-Amz-Signature=SECRET-SIGNATURE"

	archiveData, err := os.ReadFile(newTestHaul(t))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(archiveData) //nolint:errcheck
	}))
	t.Cleanup(srv.Close)
	chunkURLs := serveRedundantChunks(t, func(name string) bool { return name == "haul.tar.zst.002" })
	for i := range chunkURLs {
		chunkURLs[i] = strings.Replace(chunkURLs[i], "http://", "http://user:SECRET-TOKEN@", 1) + presign
	}

	for _, urls := range [][]string{{srv.URL + "/haul.tar.zst" + presign}, chunkURLs} {
		destDir := t.TempDir()
		s, err := store.NewLayout(destDir)
		if err != nil {
			t.Fatal(err)
		}
		o := &flags.LoadOpts{StoreRootOpts: defaultRootOpts(destDir), FileName: urls}
		if err := LoadCmd(ctx, o, s, defaultRootOpts(destDir), ro); err != nil {
			t.Fatalf("LoadCmd %v: %v", urls, err)
		}
	}

	for _, secret := range []string{"SECRET-SIGNATURE", "AKIA-SECRET-KEY", "SECRET-TOKEN"} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("logs contain %s:\n%s", secret, logs.String())
		}
	}
	if !strings.Contains(logs.String(), "failed to download chunk") {
		t.Errorf("expected the skipped chunk warning to be exercised, got:\n%s", logs.String())
	}
}
