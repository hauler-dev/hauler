package chart

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/helmpath"
	repo "helm.sh/helm/v4/pkg/repo/v1"
)

// useHelmRepos points helm at temp dirs holding the given repositories, so the machine's own never leak into the test.
func useHelmRepos(t *testing.T, entries ...*repo.Entry) {
	t.Helper()
	repoConfig, repoCache, contentCache := settings.RepositoryConfig, settings.RepositoryCache, settings.ContentCache
	settings.RepositoryConfig, settings.RepositoryCache, settings.ContentCache = filepath.Join(t.TempDir(), "repositories.yaml"), t.TempDir(), t.TempDir()
	t.Cleanup(func() {
		settings.RepositoryConfig, settings.RepositoryCache, settings.ContentCache = repoConfig, repoCache, contentCache
	})
	repos := repo.NewFile()
	repos.Update(entries...)
	if err := repos.WriteFile(settings.RepositoryConfig, 0o600); err != nil {
		t.Fatalf("writing repositories file: %v", err)
	}
}

// writeRepoIndex caches index as the helm repo index of name.
func writeRepoIndex(t *testing.T, name, index string) {
	t.Helper()
	path := filepath.Join(settings.RepositoryCache, helmpath.CacheIndexFile(name))
	if err := os.WriteFile(path, []byte(index), 0o600); err != nil {
		t.Fatalf("writing repo index: %v", err)
	}
}

// A chart fetched by url must not depend on an unrelated helm repo that has no cached index, while a
// configured repo that does have one must keep supplying its credentials.
func TestNewChartIgnoresReposWithoutCachedIndex(t *testing.T) {
	archive, err := os.ReadFile("../../../testdata/rancher-cluster-templates-0.5.2.tgz")
	if err != nil {
		t.Fatalf("reading chart archive: %v", err)
	}
	const chartPath = "/rancher-cluster-templates-0.5.2.tgz"

	for _, tc := range []struct {
		name     string
		chart    string // appended to the server url when it is a path
		withRepo bool   // pass the server as --repo
		auth     bool   // the archive needs the credentials of the configured repo
	}{
		{name: "repo url", chart: "rancher-cluster-templates", withRepo: true},
		{name: "chart url", chart: chartPath},
		{name: "repo url with configured credentials", chart: "rancher-cluster-templates", withRepo: true, auth: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var srv *httptest.Server
			index := func() string {
				return "apiVersion: v1\nentries:\n  rancher-cluster-templates:\n  - apiVersion: v1\n    name: rancher-cluster-templates\n    version: 0.5.2\n    urls:\n    - " + srv.URL + chartPath + "\n"
			}
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/index.yaml":
					w.Write([]byte(index()))
				case chartPath:
					if user, pass, _ := r.BasicAuth(); tc.auth && (user != "user" || pass != "password") {
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					w.Write(archive)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			entries := []*repo.Entry{{Name: "stale", URL: "https://stale.invalid/charts"}}
			if tc.auth {
				entries = append(entries, &repo.Entry{Name: "private", URL: srv.URL, Username: "user", Password: "password"})
			}
			useHelmRepos(t, entries...)
			if tc.auth {
				writeRepoIndex(t, "private", index())
			}
			before, err := os.ReadFile(settings.RepositoryConfig)
			if err != nil {
				t.Fatalf("reading repositories file: %v", err)
			}

			name, opts := tc.chart, &action.ChartPathOptions{Version: "0.5.2"}
			if tc.withRepo {
				opts.RepoURL = srv.URL
			} else {
				name = srv.URL + tc.chart
			}
			if _, err := NewChart(name, opts); err != nil {
				t.Fatalf("NewChart: %v", err)
			}

			after, err := os.ReadFile(settings.RepositoryConfig)
			if err != nil || string(after) != string(before) {
				t.Fatalf("helm's own repositories file was changed (err %v)", err)
			}
		})
	}
}
