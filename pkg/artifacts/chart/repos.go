package chart

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"helm.sh/helm/v4/pkg/cli"
	"helm.sh/helm/v4/pkg/helmpath"
	repo "helm.sh/helm/v4/pkg/repo/v1"
)

// withoutUncachedRepos returns settings whose repositories file leaves out the repos that have no cached index,
// and a func that removes the temp file behind it. To fetch a chart by url, helm looks for the url in the index of
// every configured repo and fails on the first one missing, even when that repo has nothing to do with the chart.
// The other repos are kept because they can hold the credentials or tls files of the chart's repo.
func withoutUncachedRepos(settings *cli.EnvSettings) (*cli.EnvSettings, func(), error) {
	noop := func() {}
	repos, err := repo.LoadFile(settings.RepositoryConfig)
	if err != nil {
		// a missing file means no repos, and helm reports any other error itself
		return settings, noop, nil
	}

	cached := repo.NewFile()
	for _, entry := range repos.Repositories {
		_, err := os.Stat(filepath.Join(settings.RepositoryCache, helmpath.CacheIndexFile(entry.Name)))
		if !errors.Is(err, fs.ErrNotExist) {
			cached.Repositories = append(cached.Repositories, entry)
		}
	}
	if len(cached.Repositories) == len(repos.Repositories) {
		return settings, noop, nil
	}

	dir, err := os.MkdirTemp("", "hauler-helm-")
	if err != nil {
		return nil, noop, fmt.Errorf("creating temp dir for helm repositories: %w", err)
	}
	cleanup := func() { os.RemoveAll(dir) }
	filtered := *settings
	filtered.RepositoryConfig = filepath.Join(dir, "repositories.yaml")
	// the file can hold repo passwords
	if err := cached.WriteFile(filtered.RepositoryConfig, 0o600); err != nil {
		cleanup()
		return nil, noop, fmt.Errorf("writing helm repositories: %w", err)
	}
	return &filtered, cleanup, nil
}
