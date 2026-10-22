package bundlereader

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/rancher/fleet/internal/helmversion"
	fleet "github.com/rancher/fleet/pkg/apis/fleet.cattle.io/v1alpha1"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"

	"github.com/rancher/wrangler/v3/pkg/data"

	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/yaml"
)

const ociURLPrefix = "oci://"

// readResources reads and downloads all resources from the bundle. Resources
// can be downloaded and are spread across multiple directories.
func readResources(ctx context.Context, spec *fleet.BundleSpec, compress bool, base, root, checkoutRoot string, auth Auth, helmRepoURLRegex, bundleFile string) ([]fleet.BundleResource, error) {
	directories, err := addDirectory(base, ".", ".")
	if err != nil {
		return nil, err
	}

	var chartDirs []*fleet.HelmOptions

	if spec.Helm != nil && (spec.Helm.Chart != "" || spec.Helm.Repo != "") {
		if strings.HasPrefix(spec.Helm.Chart, ociURLPrefix) {
			log.Log.Info(fmt.Sprintf("helm.chart contains an OCI URL %q; use helm.repo instead (helm.chart for OCI URLs is deprecated)", spec.Helm.Chart))
		}
		if err := parseValuesFiles(base, root, spec.Helm); err != nil {
			return nil, err
		}
		chartDirs = append(chartDirs, spec.Helm)
	}

	for _, target := range spec.Targets {
		if target.Helm != nil {
			if strings.HasPrefix(target.Helm.Chart, ociURLPrefix) {
				log.Log.Info(fmt.Sprintf("helm.chart contains an OCI URL %q in target customization %q; use helm.repo instead (helm.chart for OCI URLs is deprecated)", target.Helm.Chart, target.Name))
			}
			err := parseValuesFiles(base, root, target.Helm)
			if err != nil {
				return nil, err
			}
			if target.Helm.Chart != "" || target.Helm.Repo != "" {
				chartDirs = append(chartDirs, target.Helm)
			}
		}
	}

	if err := checkLocalCharts(checkoutRoot, base, chartDirs); err != nil {
		return nil, err
	}

	directories, err = addRemoteCharts(ctx, directories, base, chartDirs, auth, helmRepoURLRegex)
	if err != nil {
		return nil, fmt.Errorf("failed to add directory for chart: %w", err)
	}

	// helm chart dependency update is enabled by default
	disableDepsUpdate := false
	if spec.Helm != nil {
		disableDepsUpdate = spec.Helm.DisableDependencyUpdate
	}

	loadOpts := loadOpts{
		compress:           compress,
		disableDepsUpdate:  disableDepsUpdate,
		ignoreApplyConfigs: ignoreApplyConfigs(bundleFile, spec.Helm, spec.Targets...),
		checkoutRoot:       checkoutRoot,
	}
	resources, err := loadDirectories(ctx, loadOpts, directories...)
	if err != nil {
		return nil, err
	}

	// flatten map to slice
	var result []fleet.BundleResource
	for _, r := range resources {
		result = append(result, r...)
	}

	sort.Slice(result, func(i, j int) bool {
		return result[i].Name < result[j].Name
	})

	return result, nil
}

type loadOpts struct {
	compress           bool
	disableDepsUpdate  bool
	ignoreApplyConfigs []string
	// checkoutRoot, if set, is the directory that local sources must stay in.
	checkoutRoot string
}

// ignoreApplyConfigs returns a list of config files that should not be added to the
// bundle's resources. Their contents are converted into deployment options.
// This includes:
// * bundle file (typically named fleet.yaml, but may be arbitrarily named when user-driven bundle scan is used)
// * spec.Helm.ValuesFiles
// * spec.Targets[].Helm.ValuesFiles
func ignoreApplyConfigs(bundleFile string, spec *fleet.HelmOptions, targets ...fleet.BundleTarget) []string {
	ignore := []string{"fleet.yaml", bundleFile}

	// Values files may be referenced from `fleet.yaml` files either with their file name
	// alone, or with a directory prefix, for instance for a chart directory.
	// Values files must be ignored in both cases, and determining which of the filename or full path will be needed
	// depends on where the `fleet.yaml` file lives relatively to the values file(s) which it references.
	if spec != nil {
		ignore = append(ignore, spec.ValuesFiles...)

		for _, vf := range spec.ValuesFiles {
			ignore = append(ignore, filepath.Base(vf))
		}
	}

	for _, target := range targets {
		if target.Helm == nil {
			continue
		}

		ignore = append(ignore, target.Helm.ValuesFiles...)

		for _, vf := range target.Helm.ValuesFiles {
			ignore = append(ignore, filepath.Base(vf))
		}
	}

	return ignore
}

// directory represents a directory to load resources from. The directory can
// be created from an external Helm chart, or a local path.
// One bundle can consist of multiple directories.
type directory struct {
	// prefix is the generated top level dir of the chart, e.g. '.chart/1234'
	prefix string
	// base is the directory on disk to load the files from
	base string
	// source is the chart URL to download the chart from
	source string
	// version is the version of the chart
	version string
	// auth is the auth to use for the chart URL
	auth Auth
	// indicates auth was stripped because helmRepoURLRegex was empty
	strippedCreds bool
}

func addDirectory(base, customDir, defaultDir string) ([]directory, error) {
	var directories []directory
	if customDir == "" {
		if _, err := os.Stat(filepath.Join(base, defaultDir)); os.IsNotExist(err) {
			return directories, nil
		} else if err != nil {
			return directories, err
		}
		customDir = defaultDir
	}

	return []directory{{
		prefix: defaultDir,
		base:   base,
		source: customDir,
	}}, nil
}

func parseValuesFiles(base, root string, chart *fleet.HelmOptions) (err error) {
	if len(chart.ValuesFiles) != 0 {
		valuesMap, err := generateValues(base, root, chart)
		if err != nil {
			return err
		}

		if len(valuesMap.Data) != 0 {
			chart.Values = valuesMap
		}
	}

	return nil
}

// generateValues merges the chart's values files into its values. Values files
// are resolved relative to base and must stay within root, the directory the
// repository was cloned to. root may be empty, in which case base is used.
func generateValues(base, root string, chart *fleet.HelmOptions) (valuesMap *fleet.GenericMap, err error) {
	valuesMap = &fleet.GenericMap{}
	if chart.Values != nil {
		valuesMap = chart.Values
	}
	resolvedBase, err := resolveDir(base)
	if err != nil {
		return nil, fmt.Errorf("resolving values base %q: %w", base, err)
	}
	resolvedRoot := resolvedBase
	if root != "" {
		r, err := resolveDir(root)
		if err != nil {
			return nil, fmt.Errorf("resolving values root %q: %w", root, err)
		}
		if pathWithinDir(r, resolvedBase) {
			resolvedRoot = r
		}
	}
	for _, value := range chart.ValuesFiles {
		cleanValue := filepath.Clean(filepath.FromSlash(value))
		if filepath.IsAbs(cleanValue) {
			return nil, fmt.Errorf("invalid values file %q: path must be relative", value)
		}
		valuesPath := filepath.Join(resolvedBase, cleanValue)
		if !pathWithinDir(resolvedRoot, valuesPath) {
			return nil, fmt.Errorf("invalid values file %q: path escapes repository directory", value)
		}
		resolvedValuesPath, err := resolveValuesFile(resolvedRoot, resolvedBase, cleanValue)
		if err != nil {
			return nil, fmt.Errorf("resolving values file %q: %w", valuesPath, err)
		}
		if !pathWithinDir(resolvedRoot, resolvedValuesPath) {
			return nil, fmt.Errorf("invalid values file %q: target escapes repository directory", value)
		}
		valuesByte, err := os.ReadFile(resolvedValuesPath)
		if err != nil {
			return nil, fmt.Errorf("reading values file %q: %w", resolvedValuesPath, err)
		}
		tmpDataOpt := &fleet.GenericMap{}
		err = yaml.Unmarshal(valuesByte, tmpDataOpt)
		if err != nil {
			return nil, fmt.Errorf("reading values file %q: %w", resolvedValuesPath, err)
		}
		valuesMap = mergeGenericMap(valuesMap, tmpDataOpt)
	}

	return valuesMap, nil
}

// resolveValuesFile resolves rel against the canonical base, checking each
// traversed component, including intermediate symlink targets which
// EvalSymlinks would hide. Components must not be Git metadata and must stay
// within root; ancestors of root are allowed so absolute targets and ".." can
// be followed back into it. Ancestors of base are not checked for metadata.
func resolveValuesFile(root, base, rel string) (string, error) {
	resolved := base
	pending := strings.Split(rel, string(os.PathSeparator))
	links := 0
	for len(pending) > 0 {
		component := pending[0]
		pending = pending[1:]
		switch {
		case component == "" || component == ".":
			continue
		case component == "..":
			resolved = filepath.Dir(resolved)
			continue
		case strings.EqualFold(component, ".git"):
			return "", errors.New("path references Git metadata")
		}
		next := filepath.Join(resolved, component)
		if !pathWithinDir(root, next) && !pathWithinDir(next, root) {
			return "", errors.New("path escapes repository directory")
		}
		info, err := os.Lstat(next)
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			if len(pending) > 0 && !info.IsDir() {
				return "", fmt.Errorf("%q is not a directory", next)
			}
			resolved = next
			continue
		}
		links++
		if links > 255 {
			return "", errors.New("too many symlinks")
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", err
		}
		if filepath.IsAbs(target) {
			volume := filepath.VolumeName(target)
			resolved = volume + string(os.PathSeparator)
			target = target[len(volume):]
		}
		pending = append(strings.Split(target, string(os.PathSeparator)), pending...)
	}
	return resolved, nil
}

// resolveDir returns the absolute path of dir with symlinks resolved.
func resolveDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

func mergeGenericMap(first, second *fleet.GenericMap) *fleet.GenericMap {
	result := &fleet.GenericMap{Data: make(map[string]any)}
	result.Data = data.MergeMaps(first.Data, second.Data)
	return result
}

// checkLocalCharts returns an error if a chart without a repository is a local
// path outside root. addRemoteCharts treats such a chart as part of the
// bundle if base/chart exists, and fetches it as a source otherwise. Both
// readings are checked, and they fail with the same error, so that the result
// does not reveal whether something exists outside root. An empty root
// disables the check.
func checkLocalCharts(root, base string, charts []*fleet.HelmOptions) error {
	if root == "" {
		return nil
	}
	for _, chart := range charts {
		if chart.Repo != "" || chart.Chart == "" {
			continue
		}
		inBundle := filepath.Join(base, chart.Chart)
		if _, err := os.Stat(inBundle); err == nil {
			if CheckWithinRoot(root, inBundle) != nil {
				return errInvalidSource(chart.Chart)
			}
			continue
		}
		if err := checkLocalSource(root, base, chart.Chart); err != nil {
			return err
		}
	}
	return nil
}

// addRemoteCharts gets the chart url from a helm repo server and returns a `directory` struct.
// For every chart that is not on disk, create a directory struct that contains the charts URL as path.
// This adds one directory per HelmOption.
//
// It rewrites each chart's version to its semver spelling, so that the bundle
// stores the same spelling Helm is handed when it downloads the chart. A chart
// in an OCI registry is then downloaded at the version its tags resolve to,
// which the bundle does not store: the spec keeps the version the user wrote, as
// the resources read here are what the agent deploys.
func addRemoteCharts(ctx context.Context, directories []directory, base string, charts []*fleet.HelmOptions, auth Auth, helmRepoURLRegex string) ([]directory, error) {
	warnedOnce := false
	for _, chart := range charts {
		// Users may spell build metadata the way a registry tag does, with an
		// underscore instead of a plus sign. Helm expects the semver spelling, and
		// puts the underscore back itself when it pulls a tag from a registry.
		chart.Version = helmversion.Normalize(chart.Version)

		if _, err := os.Stat(filepath.Join(base, chart.Chart)); os.IsNotExist(err) || chart.Repo != "" {
			shouldAddAuthToRequest, err := shouldAddAuthToRequest(helmRepoURLRegex, chart.Repo, chart.Chart)
			if err != nil {
				return nil, fmt.Errorf("failed to add auth to request for %s: %w", downloadChartError(*chart), err)
			}
			auth := auth // loop-scoped variable
			strippedCredentialsForEmptyRegex := false
			if !shouldAddAuthToRequest {
				hasCredentials := auth.Username != "" || auth.Password != "" || len(auth.SSHPrivateKey) > 0
				if helmRepoURLRegex == "" && hasCredentials {
					strippedCredentialsForEmptyRegex = true
				} else if helmRepoURLRegex != "" && hasCredentials {
					// A non-empty regex that does not match this chart's URL also
					// strips credentials, but silently: the resulting download
					// failure is a registry-side 401 that looks like an
					// authentication problem. Say why credentials were dropped.
					log.Log.Info(fmt.Sprintf(
						"helmRepoURLRegex %q does not match chart %s: Helm credentials will not be forwarded to this repository",
						helmRepoURLRegex, downloadChartError(*chart)))
				}
				if !warnedOnce && strippedCredentialsForEmptyRegex {
					log.Log.Info("helmRepoURLRegex is empty: Helm credentials will not be forwarded to any repository; set spec.helmRepoURLRegex to enable credential forwarding")
					warnedOnce = true
				}
				// Only clear credentials; preserve transport settings (BasicHTTP, CABundle, InsecureSkipVerify)
				auth.Username = ""
				auth.Password = ""
				auth.SSHPrivateKey = nil
			}

			chartURL, err := ChartURL(ctx, *chart, auth)
			if err != nil {
				return nil, fmt.Errorf("failed to resolve URL of %s: %w", downloadChartError(*chart), err)
			}

			version := ociChartVersion(ctx, chartURL, chart.Version, auth)

			directories = append(directories, directory{
				prefix:        checksum(chart),
				base:          base,
				source:        chartURL,
				auth:          auth,
				version:       version,
				strippedCreds: strippedCredentialsForEmptyRegex,
			})
		}
	}
	return directories, nil
}

// ociChartVersion resolves version against the tags of the OCI repository
// chartURL points at, and returns the version Helm is to download.
//
// Helm asks a registry for the tag a fully specified version names, without ever
// listing the tags it has, so a version naming no build never reaches a chart
// published under one: version 109.0.1 does not reach the tag 109.0.1_up1.0.2.
// Resolving here gives a chart in a git repository the same reach a HelmOp has.
//
// Resolution is an improvement on what Helm does by itself rather than a
// requirement, so a version which cannot be resolved is returned unchanged:
// Helm then asks the registry for the tag it names, exactly as it did before
// this resolution existed. Unlike a HelmOp, whose version has to pass a strict
// semver check before any bundle deployment is created, a chart read here is
// carried in the bundle, so a tag semver only accepts loosely still deploys.
func ociChartVersion(ctx context.Context, chartURL, version string, auth Auth) string {
	if !strings.HasPrefix(chartURL, ociURLPrefix) {
		return version
	}

	resolved, err := ChartVersion(ctx, fleet.HelmOptions{Repo: chartURL, Version: version}, auth)
	if err == nil {
		return resolved
	}

	// Which of the two happened is worth telling apart: no matching tag is
	// something the user can act on, whereas tags we cannot list is a property of
	// the registry, and both used to go unmentioned.
	var noTag *NoMatchingTagError
	if errors.As(err, &noTag) {
		log.Log.Info(
			"no tag of the OCI repository holds the chart version; "+
				"asking Helm for the tag the version names",
			"repo", chartURL,
			"version", version,
		)
	} else {
		log.Log.V(1).Info(
			"could not list the tags of the OCI repository; "+
				"asking Helm for the tag the version names",
			"repo", chartURL,
			"version", version,
			"error", err,
		)
	}

	return version
}

func downloadChartError(c fleet.HelmOptions) string {
	return fmt.Sprintf(
		"repo=%s chart=%s version=%s",
		c.Repo,
		c.Chart,
		c.Version,
	)
}

func shouldAddAuthToRequest(helmRepoURLRegex, repo, chart string) (bool, error) {
	if helmRepoURLRegex == "" {
		return false, nil
	}
	// Validate the user-supplied regex before anchoring so that any error
	// message references the original pattern, not the internally-anchored one.
	if _, err := regexp.Compile(helmRepoURLRegex); err != nil {
		return false, err
	}
	// Anchor to the start of the URL to prevent bypassing the restriction
	// by embedding the trusted URL elsewhere (e.g. as a query parameter).
	// Wrap in a non-capturing group so that top-level alternation is fully
	// anchored: "^(?:a|b)" matches only at start for both alternatives,
	// whereas "^a|b" would leave "b" unanchored.
	re := regexp.MustCompile("^(?:" + helmRepoURLRegex + ")")
	if repo == "" {
		return re.MatchString(chart), nil
	}
	return re.MatchString(repo), nil
}

func checksum(helm *fleet.HelmOptions) string {
	if helm == nil {
		return "none"
	}
	return fmt.Sprintf(".chart/%x", sha256.Sum256([]byte(helm.Chart+":"+helm.Repo+":"+helm.Version)))
}

// loadDirectories loads all resources from a bundle's directories
func loadDirectories(ctx context.Context, opts loadOpts, directories ...directory) (map[string][]fleet.BundleResource, error) {
	var (
		sem    = semaphore.NewWeighted(4)
		result = map[string][]fleet.BundleResource{}
		l      = sync.Mutex{}
	)

	eg, ctx := errgroup.WithContext(ctx)

	alreadyLoaded := make(map[string]struct{})
	for _, dir := range directories {
		// Avoid loading the same directory more than once
		// We don't take auth into account because having the same source
		// with different authentication means having the same resources anyway.
		// Using a comma separator to avoid false equivalents due to combinations with empty strings.
		dirId := fmt.Sprintf("%q,%q,%q,%q", dir.prefix, dir.base, dir.source, dir.version)
		if _, ok := alreadyLoaded[dirId]; ok {
			continue
		}
		alreadyLoaded[dirId] = struct{}{}
		eg.Go(func() error {
			if err := sem.Acquire(ctx, 1); err != nil {
				return fmt.Errorf("waiting to load directory %s, %s: %w", dir.prefix, dir.base, err)
			}
			defer sem.Release(1)
			resources, err := loadDirectory(ctx, opts, dir)
			if err != nil {
				return fmt.Errorf("loading directory %s, %s: %w", dir.prefix, dir.base, err)
			}

			key := dir.prefix
			if key == "" {
				key = dir.source
			}

			l.Lock()
			result[key] = resources
			l.Unlock()
			return nil
		})
	}

	return result, eg.Wait()
}
