package store

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"hauler.dev/go/hauler/v2/internal/flags"
)

// cutFirstGet serves body, but cuts the connection halfway through the body on the first GET, like a download that dies mid transfer.
func cutFirstGet(t *testing.T, body []byte) (string, *atomic.Int32) {
	t.Helper()
	var gets atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		if gets.Add(1) == 1 {
			w.WriteHeader(http.StatusOK)
			w.Write(body[:len(body)/2]) //nolint:errcheck
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
		w.Write(body) //nolint:errcheck
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/haul.yaml", &gets
}

// A remote --filename, --image-txt, or store load download that dies mid transfer must be retried, and the retry must replace the partial file rather than append to it.
func TestRemoteDownloadsRetryCutDownload(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping: requires one RetriesInterval sleep (5s)")
	}
	ctx := newTestContext(t)
	body := bytes.Repeat([]byte("hauler "), 4096)

	downloads := map[string]func(ctx context.Context, urlStr, destDir string, rso *flags.StoreRootOpts, ro *flags.CliRootOpts) (string, error){
		"downloadToDir": func(ctx context.Context, urlStr, destDir string, rso *flags.StoreRootOpts, ro *flags.CliRootOpts) (string, error) {
			return downloadToDir(ctx, urlStr, destDir, rso, ro, false, "")
		},
		"downloadHaul": downloadHaul,
	}
	for name, download := range downloads {
		oneShot, _ := cutFirstGet(t, body)
		if _, err := download(ctx, oneShot, t.TempDir(), defaultRootOpts(t.TempDir()), defaultCliOpts()); err == nil {
			t.Fatalf("%s: control failed: a cut download succeeded with a single attempt", name)
		}

		url, gets := cutFirstGet(t, body)
		rso := defaultRootOpts(t.TempDir())
		rso.Retries = 2
		local, err := download(ctx, url, t.TempDir(), rso, defaultCliOpts())
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := gets.Load(); got != 2 {
			t.Fatalf("%s: expected 2 attempts, got %d", name, got)
		}
		got, err := os.ReadFile(local)
		if err != nil {
			t.Fatalf("%s: reading download: %v", name, err)
		}
		if !bytes.Equal(got, body) {
			t.Fatalf("%s: download is %d bytes, want %d", name, len(got), len(body))
		}
	}
}

// A chart that fails to load must be retried under --retries instead of failing on the first error.
func TestFetchChartRetriesFailedChart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping: requires one RetriesInterval sleep (5s)")
	}
	ctx := newTestContext(t)
	tgz, err := os.ReadFile(filepath.Join(chartTestdataDir, "rancher-cluster-templates-0.5.2.tgz"))
	if err != nil {
		t.Fatalf("reading test chart: %v", err)
	}

	// The chart only shows up after the first attempt has failed, like a source that comes back during the retry wait.
	repoDir := t.TempDir()
	go func() {
		time.Sleep(time.Second)
		os.WriteFile(filepath.Join(repoDir, "rancher-cluster-templates-0.5.2.tgz"), tgz, 0o600) //nolint:errcheck
	}()

	s := newTestStore(t)
	rso := defaultRootOpts(s.Root)
	rso.Retries = 2
	if err := AddChartCmd(ctx, newAddChartOpts(repoDir, ""), s, "rancher-cluster-templates-0.5.2.tgz", rso, defaultCliOpts()); err != nil {
		t.Fatalf("AddChartCmd: %v", err)
	}
	assertArtifactInStore(t, s, "rancher-cluster-templates:0.5.2")
}
