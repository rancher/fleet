package helmupdater

import (
	"os"
	"path/filepath"
	"strings"

	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/chart"
	chartv2 "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	"helm.sh/helm/v4/pkg/cli"
	"helm.sh/helm/v4/pkg/downloader"
	"helm.sh/helm/v4/pkg/getter"
	"helm.sh/helm/v4/pkg/registry"
)

const (
	ChartYaml = "Chart.yaml"
)

// ChartYAMLExists checks if the provided path is a directory containing a `Chart.yaml` file.
// Returns true if it does, false otherwise or if an error happens when checking `<path>/Chart.yaml`.
func ChartYAMLExists(path string) bool {
	chartPath := filepath.Join(path, ChartYaml)
	if _, err := os.Stat(chartPath); err != nil {
		return false
	}
	return true
}

// localDependencyPaths returns the directories of the chart's dependencies
// whose repository is a local "file://" path, resolved the way Helm resolves
// them when it updates dependencies: relative to the chart directory at path,
// unless the path is absolute.
func localDependencyPaths(ch *chartv2.Chart, path string) ([]string, error) {
	var paths []string
	for _, dep := range ch.Metadata.Dependencies {
		if !strings.HasPrefix(dep.Repository, "file://") {
			continue
		}
		p := strings.TrimPrefix(dep.Repository, "file://")
		if strings.HasPrefix(p, "/") {
			var err error
			if p, err = filepath.Abs(p); err != nil {
				return nil, err
			}
		} else {
			p = filepath.Join(path, p)
		}
		paths = append(paths, p)
	}
	return paths, nil
}

// UpdateHelmDependencies checks if the helm chart located at the given
// directory has unmet dependencies and, if so, updates them.
//
// If checkLocalDeps is not nil, it is called before an update with the
// directories of the chart's local ("file://") dependencies, which Helm
// packages into the chart's charts/ directory. An error from it stops the
// update.
func UpdateHelmDependencies(path string, checkLocalDeps func(localDeps []string) error) error {
	// load the chart to check if there are unmet dependencies first
	chartRequested, err := loader.Load(path)
	if err != nil {
		return err
	}

	if req := chartRequested.Metadata.Dependencies; req != nil {
		// Convert []*v2.Dependency to []chart.Dependency
		deps := make([]chart.Dependency, len(req))
		for i, d := range req {
			deps[i] = d
		}
		if err := action.CheckDependencies(chartRequested, deps); err != nil {
			if checkLocalDeps != nil {
				localDeps, err := localDependencyPaths(chartRequested, path)
				if err != nil {
					return err
				}
				if err := checkLocalDeps(localDeps); err != nil {
					return err
				}
			}
			settings := cli.New()
			registryClient, err := registry.NewClient(
				registry.ClientOptDebug(settings.Debug),
				registry.ClientOptEnableCache(true),
				registry.ClientOptWriter(os.Stderr),
				registry.ClientOptCredentialsFile(settings.RegistryConfig),
			)
			if err != nil {
				return err
			}
			man := &downloader.Manager{
				Out:              os.Stdout,
				ChartPath:        path,
				Keyring:          "",
				SkipUpdate:       false,
				Getters:          getter.All(settings),
				RepositoryConfig: settings.RegistryConfig,
				RepositoryCache:  settings.RepositoryCache,
				ContentCache:     settings.ContentCache,
				Debug:            settings.Debug,
				RegistryClient:   registryClient,
			}
			if err := man.Update(); err != nil {
				return err
			}
		}
	}
	return nil
}
