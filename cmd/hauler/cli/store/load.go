package store

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"hauler.dev/go/hauler/v2/internal/flags"
	"hauler.dev/go/hauler/v2/pkg/archives"
	"hauler.dev/go/hauler/v2/pkg/audit"
	"hauler.dev/go/hauler/v2/pkg/consts"
	"hauler.dev/go/hauler/v2/pkg/content"
	"hauler.dev/go/hauler/v2/pkg/getter"
	"hauler.dev/go/hauler/v2/pkg/log"
	"hauler.dev/go/hauler/v2/pkg/retry"
	"hauler.dev/go/hauler/v2/pkg/store"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// matches the old <base>_NNN.<ext> chunk naming of haul_0.tar.zst
// used only to print a hint when a load fails on a file shaped like a stale chunk
var legacyChunkRe = regexp.MustCompile(`_\d+\.`)

// extracts the contents of an archived oci layout to an existing oci layout
func LoadCmd(ctx context.Context, o *flags.LoadOpts, s *store.Layout, rso *flags.StoreRootOpts, ro *flags.CliRootOpts) error {
	l := log.FromContext(ctx)

	// rso.TempOverride is already resolved (flag or HAULER_TEMP_DIR) by Store().
	tempOverride := rso.TempOverride

	tempDir, err := os.MkdirTemp(tempOverride, consts.DefaultHaulerTempDirName)
	if err != nil {
		return err
	}
	defer os.RemoveAll(tempDir)

	// kept separate from tempDir since that gets wiped after every haul
	// below — remote chunks need to stick around until the whole set lands
	stageDir, err := os.MkdirTemp(tempOverride, consts.DefaultHaulerTempDirName)
	if err != nil {
		return err
	}
	defer os.RemoveAll(stageDir)

	fileNames, remoteOrigin, err := stageRemoteChunks(ctx, o.FileName, stageDir, rso, ro)
	if err != nil {
		return err
	}

	l.Debugf("using temporary directory at [%s]", tempDir)

	for _, fileName := range fileNames {
		resolved := resolveHaulPath(fileName)
		wasRemote := strings.HasPrefix(fileName, "http://") || strings.HasPrefix(fileName, "https://") || remoteOrigin[fileName]
		l.Infof("loading haul [%s] to [%s]", audit.SanitizeURL(resolved), o.StoreDir)
		err := unarchiveLayoutTo(ctx, resolved, o.StoreDir, tempDir, rso, ro, wasRemote)
		if err != nil {
			return err
		}

		audit.Write(ctx, ro, rso, audit.Entry{
			StoreID:   s.StoreID,
			Store:     s.Root,
			Command:   "store load",
			Reference: audit.SanitizeURL(resolved),
			HaulID:    audit.HaulID(tempDir),
		}, nil)

		clearDir(tempDir)
	}

	return nil
}

// stageRemoteChunks pre-downloads any remote URL that looks chunk-shaped
// into stageDir before the main load loop starts. That's what makes
// `store load -f url1 -f url2 ...` work for a remote chunk set — they all
// land on disk together, so JoinChunks can just find them once it runs.
// Non-chunk URLs are left alone and go through unarchiveLayoutTo's normal
// single-file download instead.
//
// Only one path per chunk set gets added to the returned list, so the main
// loop doesn't process the same haul twice. remoteOrigin tracks which of
// those returned paths actually came from a download, since the caller
// needs that later to pick the right wording for a failure hint.
func stageRemoteChunks(ctx context.Context, fileNames []string, stageDir string, rso *flags.StoreRootOpts, ro *flags.CliRootOpts) ([]string, map[string]bool, error) {
	added := map[string]bool{}
	remoteOrigin := map[string]bool{}
	var result []string

	// A chunk that fails to download is skipped rather than fatal, so a redundant set can still be repaired from parity... a set with no chunks at all still errors.
	failed := map[string]error{}

	for _, fn := range fileNames {
		if !strings.HasPrefix(fn, "http://") && !strings.HasPrefix(fn, "https://") {
			result = append(result, fn)
			continue
		}

		parsedURL, err := url.Parse(fn)
		if err != nil {
			return nil, nil, err
		}
		if _, ok := archives.ChunkGroupKey(filepath.Base(parsedURL.Path)); !ok {
			result = append(result, fn)
			continue
		}

		local, err := downloadHaul(ctx, fn, stageDir, rso, ro)
		if err != nil {
			log.FromContext(ctx).Warnf("failed to download chunk [%s]: %v... continuing...", audit.SanitizeURL(fn), err)
			key, _ := archives.ChunkGroupKey(filepath.Base(parsedURL.Path))
			if _, seen := failed[key]; !seen {
				failed[key] = err
			}
			continue
		}
		remoteOrigin[local] = true

		key, _ := archives.ChunkGroupKey(filepath.Base(local))
		if !added[key] {
			result = append(result, local)
			added[key] = true
		}
	}

	for key, err := range failed {
		if !added[key] {
			return nil, nil, err
		}
	}

	return result, remoteOrigin, nil
}

// downloadHaul fetches urlStr into destDir under the --retries budget, naming it from the URL path, and returns the local path.
func downloadHaul(ctx context.Context, urlStr, destDir string, rso *flags.StoreRootOpts, ro *flags.CliRootOpts) (string, error) {
	h := getter.NewHttp(false, "")
	parsedURL, err := url.Parse(urlStr)
	if err != nil {
		return "", err
	}

	// Name the file from the URL path alone, so a presigned URL's query string never ends up in the filename and breaks chunk grouping.
	fileName := filepath.Base(parsedURL.Path)
	if fileName == "." || fileName == "/" {
		fileName = h.Name(parsedURL)
	}
	localPath := filepath.Join(destDir, fileName)

	err = retry.Operation(ctx, rso, ro, func() error {
		rc, err := h.Open(ctx, parsedURL)
		if err != nil {
			return err
		}
		defer rc.Close()

		out, err := os.Create(localPath)
		if err != nil {
			return err
		}
		defer out.Close()

		if _, err = io.Copy(out, rc); err != nil {
			// Never leave a partial download behind where it could be picked up as a complete chunk.
			out.Close()
			os.Remove(localPath)
			return err
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return localPath, nil
}

// accepts an archived OCI layout, extracts the contents to an existing OCI layout, and preserves the index
func unarchiveLayoutTo(ctx context.Context, haulPath string, dest string, tempDir string, rso *flags.StoreRootOpts, ro *flags.CliRootOpts, wasRemote bool) error {
	l := log.FromContext(ctx)

	if strings.HasPrefix(haulPath, "http://") || strings.HasPrefix(haulPath, "https://") {
		l.Debugf("detected remote archive... starting download... [%s]", audit.SanitizeURL(haulPath))
		local, err := downloadHaul(ctx, haulPath, tempDir, rso, ro)
		if err != nil {
			return err
		}
		haulPath = local
	}

	// reassemble chunk files if haulPath matches the chunk naming pattern.
	// hang onto the pre-join name for the hint below — once joined, even a
	// lone unjoinable fragment looks like a normal file (it just gets
	// copied to itself), so the hint needs the name we were actually asked
	// to load, not whatever JoinChunks renamed it to.
	preChunkPath := haulPath
	joined, err := archives.JoinChunks(ctx, haulPath, tempDir)
	if err != nil {
		return err
	}
	haulPath = joined

	if err := archives.Unarchive(ctx, haulPath, tempDir); err != nil {
		if line1, line2, ok := chunkHint(preChunkPath, wasRemote); ok {
			ignoreErrors := ro.IgnoreErrors
			if !ignoreErrors && os.Getenv(consts.HaulerIgnoreErrors) == "true" {
				ignoreErrors = true
			}
			if ignoreErrors {
				l.Warnf("%s", line1)
				l.Warnf("%s", line2)
				return nil
			}
			l.Errorf("%s", line1)
			l.Errorf("%s", line2)
		}
		return err
	}

	// A --containerd haul's index.json is filtered for containerd's importer;
	// the full index rides as the sidecar. Prefer it so non-image artifacts
	// survive the round trip. A present-but-unreadable sidecar is an error --
	// silently falling back to the filtered index would lose content.
	sidecar := filepath.Join(tempDir, consts.HaulerIndexFile)
	if _, err := os.Stat(sidecar); err == nil {
		if err := os.Rename(sidecar, filepath.Join(tempDir, ocispec.ImageIndexFile)); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	// ensure the incoming index.json has the correct annotations.
	data, err := os.ReadFile(tempDir + "/index.json")
	if err != nil {
		return (err)
	}

	var idx ocispec.Index
	if err := json.Unmarshal(data, &idx); err != nil {
		return (err)
	}

	for i := range idx.Manifests {
		if idx.Manifests[i].Annotations == nil {
			idx.Manifests[i].Annotations = make(map[string]string)
		}
		if _, exists := idx.Manifests[i].Annotations[consts.KindAnnotationName]; !exists {
			idx.Manifests[i].Annotations[consts.KindAnnotationName] = consts.KindAnnotationImage
		}
		// Translate legacy dev.cosignproject.cosign values to dev.hauler equivalents.
		kind := idx.Manifests[i].Annotations[consts.KindAnnotationName]
		idx.Manifests[i].Annotations[consts.KindAnnotationName] = consts.NormalizeLegacyKind(kind)
		if ref, ok := idx.Manifests[i].Annotations[consts.ContainerdImageNameKey]; ok {
			if slash := strings.Index(ref, "/"); slash != -1 {
				ref = ref[slash+1:]
			}
			if idx.Manifests[i].Annotations[consts.ImageRefKey] != ref {
				idx.Manifests[i].Annotations[consts.ImageRefKey] = ref
			}
		}
	}

	out, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(tempDir+"/index.json", out, 0644); err != nil {
		return err
	}

	s, err := store.NewLayout(tempDir)
	if err != nil {
		return err
	}

	ts, err := content.NewOCI(dest)
	if err != nil {
		return err
	}

	if _, err := s.CopyAll(ctx, ts, nil); err != nil {
		return err
	}

	// CopyAll only copies OCI content; the haul's audit.log sits alongside
	// it, not in it, so it has to be merged in separately.
	if err := audit.MergeStoreLog(tempDir, dest); err != nil {
		l.Warnf("failed to merge audit log from haul: %v", err)
	}

	return nil
}

// matches the <path>.NNN chunk suffix that is used to filter resolveHaulPath
// glob matches down to real chunks, so an unrelated sibling file (.sig, .bak,
// etc...) is never picked up instead of the actual first chunk
var chunkSuffixRe = regexp.MustCompile(`\.(\d{3,})$`)

// chunkHint builds a two-line hint for a load failure on a chunk-shaped
// filename, if one applies. Wording depends on where it came from: a URL
// can't just be renamed, so it points at downloading or listing every chunk
// instead; a local file gets told to rename (old naming) or go find its
// missing siblings (new naming).
func chunkHint(haulPath string, wasRemote bool) (line1, line2 string, ok bool) {
	base := filepath.Base(haulPath)
	isLegacyShaped := legacyChunkRe.MatchString(base)
	isNewShaped := chunkSuffixRe.MatchString(base)
	if !isLegacyShaped && !isNewShaped {
		return "", "", false
	}

	if wasRemote {
		return fmt.Sprintf("possibly detected an unjoined remote chunk for haul: [%s]", haulPath),
			"specify each chunk with its own --filename flag and try loading it again...",
			true
	}
	if isLegacyShaped {
		return fmt.Sprintf("possibly detected an old chunk format for haul: [%s]", haulPath),
			"attempt to rename to '<base>.<ext>.NNN' and try loading it again...",
			true
	}
	return fmt.Sprintf("possibly detected a missing chunk for haul: [%s]", haulPath),
		"ensure every chunked haul is present in the same directory and try loading it again...",
		true
}

// resolveHaulPath returns path as-is if it exists or is a URL, otherwise
// globs for chunk files matching <path>.NNN so JoinChunks can reassemble them.
func resolveHaulPath(path string) string {
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return path
	}
	if _, err := os.Stat(path); err == nil {
		return path
	}
	matches, err := filepath.Glob(path + ".*")
	if err != nil {
		return path
	}
	for _, m := range matches {
		sub := chunkSuffixRe.FindStringSubmatch(m)
		if sub == nil {
			continue
		}
		if idx, err := strconv.Atoi(sub[1]); err == nil && idx != 0 {
			return m
		}
	}
	return path
}

func clearDir(path string) error {
	entries, err := os.ReadDir(path)
	if err != nil {
		return err
	}

	for _, entry := range entries {
		err = os.RemoveAll(filepath.Join(path, entry.Name()))
		if err != nil {
			return err
		}
	}

	return nil
}
