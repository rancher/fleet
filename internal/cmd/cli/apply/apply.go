// Package apply creates bundle resources from gitrepo resources.
package apply

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/rancher/fleet/internal/bundlereader"
	"github.com/rancher/fleet/internal/content"
	"github.com/rancher/fleet/internal/fleetyaml"
	"github.com/rancher/fleet/internal/manifest"
	"github.com/rancher/fleet/internal/names"
	"github.com/rancher/fleet/internal/ocistorage"
	fleet "github.com/rancher/fleet/pkg/apis/fleet.cattle.io/v1alpha1"
	fleetevent "github.com/rancher/fleet/pkg/event"
	"github.com/rancher/fleet/pkg/helmvalues"

	"github.com/rancher/wrangler/v3/pkg/yaml"
	"golang.org/x/sync/semaphore"
	k8syaml "sigs.k8s.io/yaml"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

var (
	ErrNoResources = errors.New("no resources found to deploy")
)

const (
	JSONOutputEnvVar                    = "FLEET_JSON_OUTPUT"
	JobNameEnvVar                       = "JOB_NAME"
	FleetApplyConflictRetriesEnv        = "FLEET_APPLY_CONFLICT_RETRIES"
	BundleCreationMaxConcurrencyEnv     = "FLEET_BUNDLE_CREATION_MAX_CONCURRENCY"
	defaultApplyConflictRetries         = 1
	defaultBundleCreationMaxConcurrency = 4
)

type Getter interface {
	Get() (*client.Client, error)
	GetNamespace() string
}

type OCIRegistrySpec struct {
	Reference       string
	Username        string
	Password        string
	BasicHTTP       bool
	InsecureSkipTLS bool
}

type Options struct {
	Namespace                    string
	BundleFile                   string
	TargetsFile                  string
	Compress                     bool
	BundleReader                 io.Reader
	Output                       io.Writer
	ServiceAccount               string
	TargetNamespace              string
	Paused                       bool
	Labels                       map[string]string
	SyncGeneration               int64
	Auth                         bundlereader.Auth
	HelmRepoURLRegex             string
	KeepResources                bool
	DeleteNamespace              bool
	AuthByPath                   map[string]bundlereader.Auth
	CorrectDrift                 bool
	CorrectDriftForce            bool
	CorrectDriftKeepFailHistory  bool
	OCIRegistry                  OCIRegistrySpec
	OCIRegistrySecret            string
	DrivenScan                   bool
	DrivenScanSeparator          string
	JobNameEnvVar                string
	BundleCreationMaxConcurrency int
	ImagescanEnabled             bool
	// CheckoutRoot, if set, is the directory that bundle directories and
	// options files must resolve into, after following symlinks. The git job
	// sets it to the repository checkout.
	CheckoutRoot string
}

type bundleWithOpts struct {
	bundle *fleet.Bundle
	scans  []*fleet.ImageScan
	opts   *Options
}

func collectErrors(errorChan <-chan error) <-chan error {
	done := make(chan error, 1)
	go func() {
		defer close(done)
		var errs []error
		for err := range errorChan {
			if err != nil {
				errs = append(errs, err)
			}
		}
		done <- errors.Join(errs...)
	}()
	return done
}

func globDirs(baseDir string) (result []string, err error) {
	for strings.HasPrefix(baseDir, "/") {
		baseDir = baseDir[1:]
	}
	paths, err := filepath.Glob(baseDir)
	if err != nil {
		return nil, err
	}
	for _, path := range paths {
		if s, err := os.Stat(path); err == nil && s.IsDir() {
			result = append(result, path)
		}
	}
	return
}

// isGlobPattern reports whether path contains characters that filepath.Glob
// treats as special.
func isGlobPattern(path string) bool {
	return strings.ContainsAny(path, `*?[\`)
}

func getEffectiveMaxConcurrency(configured int) int {
	if configured <= 0 {
		return defaultBundleCreationMaxConcurrency
	}
	return configured
}

// CreateBundles creates bundles from the baseDirs, their names are prefixed with
// repoName. Depending on opts.Output the bundles are created in the cluster or
// printed to stdout, ...
func CreateBundles(ctx context.Context, client client.Client, r record.EventRecorder, repoName string, baseDirs []string, opts Options) error {
	if len(baseDirs) == 0 {
		baseDirs = []string{"."}
	}

	maxConcurrency := getEffectiveMaxConcurrency(opts.BundleCreationMaxConcurrency)

	bundlesChan := make(chan *bundleWithOpts)
	readErrorChan := make(chan error)
	readErrorsDone := collectErrors(readErrorChan)
	readSemaphore := semaphore.NewWeighted(int64(maxConcurrency))
	var readWg sync.WaitGroup
	readWg.Go(func() {
		for _, pattern := range baseDirs {
			matches, err := globDirs(pattern)
			if err != nil {
				readErrorChan <- fmt.Errorf("invalid path glob %s: %w", pattern, err)
				continue
			}
			for _, baseDir := range matches {
				// Helm credentials are matched against the path as
				// written, which cleaning below must not change.
				authBaseDir := baseDir
				if opts.CheckoutRoot != "" {
					if err := bundlereader.CheckWithinRoot(opts.CheckoutRoot, baseDir); err != nil {
						if isGlobPattern(pattern) {
							// A pattern may match a symlink pointing outside
							// the repository; reading it would read content
							// from outside the checkout. Skip that match
							// instead of failing the whole pattern; a literal
							// path was named explicitly and fails below.
							//
							// Log only the pattern: the match may name
							// something outside the repository.
							log.Log.Info("Skipping a path matched outside of the repository", "pattern", pattern)
							continue
						}
						readErrorChan <- err
						continue
					}
					// The check above treats "a/link/.." as "a". The
					// operating system would instead follow "link" and
					// then go to the parent of its target, which may be
					// outside the repository. Read the cleaned path so
					// that what is read is what was checked.
					baseDir = filepath.Clean(baseDir)
				}
				if err := filepath.WalkDir(baseDir, func(path string, entry fs.DirEntry, err error) error {
					if err != nil {
						return fmt.Errorf("failed walking path %q: %w", path, err)
					}
					if entry.IsDir() && entry.Name() == ".git" {
						return filepath.SkipDir
					}
					createBundle, e := shouldCreateBundleForThisPath(baseDir, path, entry)
					if e != nil {
						readErrorChan <- fmt.Errorf("checking for bundle in path %q: %w", path, e)
						return nil
					}
					if !createBundle {
						return nil
					}

					// needed as opts are mutated in this loop
					opts := opts
					if err := readSemaphore.Acquire(ctx, 1); err != nil {
						return err
					}
					authPath := path
					if path == baseDir {
						authPath = authBaseDir
					}
					readWg.Go(func() {
						defer readSemaphore.Release(1)
						if err := setAuthByPath(&opts, authPath); err != nil {
							readErrorChan <- fmt.Errorf("%s: %w", path, err)
							return
						}

						bundle, scans, err := bundleFromDir(ctx, repoName, path, opts)
						if err != nil {
							if errors.Is(err, ErrNoResources) {
								log.Log.Info(path, "error", err)
								return
							}
							readErrorChan <- fmt.Errorf("%s: %w", path, err)
							return
						}
						select {
						case <-ctx.Done():
							readErrorChan <- fmt.Errorf("%s: %w", path, ctx.Err())
						case bundlesChan <- &bundleWithOpts{bundle: bundle, scans: scans, opts: &opts}:
						}
					})
					return nil
				}); err != nil {
					readErrorChan <- err
				}
			}
		}
	})
	go func() {
		readWg.Wait()
		close(bundlesChan)
		close(readErrorChan)
	}()

	gitRepoBundlesMap := make(map[string]*fleet.Bundle)
	var bundlesToWrite []*bundleWithOpts
	for b := range bundlesChan {
		gitRepoBundlesMap[b.bundle.Name] = b.bundle
		bundlesToWrite = append(bundlesToWrite, b)
	}
	readErr := <-readErrorsDone

	var pruneErr error
	if opts.Output == nil && readErr == nil {
		pruneErr = pruneBundlesNotFoundInRepo(ctx, client, repoName, opts.Namespace, gitRepoBundlesMap)
	}

	writeErrorChan := make(chan error)
	writeErrorsDone := collectErrors(writeErrorChan)
	writeSemaphore := semaphore.NewWeighted(int64(maxConcurrency))
	var writeWg sync.WaitGroup
	for _, b := range bundlesToWrite {
		if err := writeSemaphore.Acquire(ctx, 1); err != nil {
			writeErrorChan <- fmt.Errorf("%s: %w", b.bundle.Name, err)
			continue
		}
		writeWg.Go(func() {
			defer writeSemaphore.Release(1)
			if err := writeBundle(ctx, client, r, b.bundle, b.scans, *b.opts); err != nil {
				writeErrorChan <- fmt.Errorf("%s: %w", b.bundle.Name, err)
			}
		})
	}

	if len(gitRepoBundlesMap) == 0 {
		close(writeErrorChan)
		if err := errors.Join(readErr, <-writeErrorsDone); err != nil {
			return err
		}
		return fmt.Errorf("no resource found at the following paths to deploy: %v", baseDirs)
	}

	writeWg.Wait()
	close(writeErrorChan)

	return errors.Join(readErr, pruneErr, <-writeErrorsDone)
}

// CreateBundlesDriven creates bundles from the given baseDirs. Those bundles' names will be prefixed with
// repoName. Depending on opts.Output the bundles are created in the cluster or
// printed to stdout, ...
// CreateBundlesDriven does not scan the given dirs recursively, it simply considers each of them
// to be the base path for a bundle.
// The given baseDirs may describe a simple path or a path and a fleet file,
// separated by a character set in opts.
// If no fleet file is provided it tries to load a fleet.yaml in the root of the dir, or will consider
// the directory as a raw content folder.
func CreateBundlesDriven(ctx context.Context, client client.Client, r record.EventRecorder, repoName string, baseDirs []string, opts Options) error {
	if len(baseDirs) == 0 {
		baseDirs = []string{"."}
	}

	maxConcurrency := getEffectiveMaxConcurrency(opts.BundleCreationMaxConcurrency)

	bundlesChan := make(chan *bundleWithOpts)
	readErrorChan := make(chan error)
	readErrorsDone := collectErrors(readErrorChan)
	readSemaphore := semaphore.NewWeighted(int64(maxConcurrency))
	var readWg sync.WaitGroup
	readWg.Go(func() {
		for _, baseDir := range baseDirs {
			opts := opts

			if err := readSemaphore.Acquire(ctx, 1); err != nil {
				readErrorChan <- fmt.Errorf("%s: %w", baseDir, err)
				return
			}
			readWg.Go(func() {
				defer readSemaphore.Release(1)
				path, fleetFile, err := getPathAndFleetYaml(baseDir, opts.DrivenScanSeparator)
				if err != nil {
					readErrorChan <- fmt.Errorf("%s: %w", baseDir, err)
					return
				}
				// Helm credentials are matched against the path as
				// written, which cleaning below must not change.
				authPath := path
				if opts.CheckoutRoot != "" {
					if err := bundlereader.CheckWithinRoot(opts.CheckoutRoot, path); err != nil {
						readErrorChan <- err
						return
					}
					if fleetFile != "" {
						if err := bundlereader.CheckWithinRoot(opts.CheckoutRoot, filepath.Join(path, fleetFile)); err != nil {
							readErrorChan <- err
							return
						}
					}
					// The check above treats "a/link/.." as "a". The
					// operating system would instead follow "link" and
					// then go to the parent of its target, which may be
					// outside the repository. Read the cleaned path so
					// that what is read is what was checked.
					path = filepath.Clean(path)
				}
				opts.BundleFile = fleetFile

				if err := setAuthByPath(&opts, authPath); err != nil {
					readErrorChan <- fmt.Errorf("%s: %w", path, err)
					return
				}

				bundle, scans, err := bundleFromDir(ctx, repoName, path, opts)
				if err != nil {
					if errors.Is(err, ErrNoResources) {
						log.Log.Info(baseDir, "error", err)
						return
					}
					readErrorChan <- fmt.Errorf("%s: %w", path, err)
					return
				}
				select {
				case <-ctx.Done():
					readErrorChan <- fmt.Errorf("%s: %w", path, ctx.Err())
				case bundlesChan <- &bundleWithOpts{bundle: bundle, scans: scans, opts: &opts}:
				}
			})
		}
	})
	go func() {
		readWg.Wait()
		close(bundlesChan)
		close(readErrorChan)
	}()

	gitRepoBundlesMap := make(map[string]*fleet.Bundle)
	var bundlesToWrite []*bundleWithOpts
	for b := range bundlesChan {
		gitRepoBundlesMap[b.bundle.Name] = b.bundle
		bundlesToWrite = append(bundlesToWrite, b)
	}
	readErr := <-readErrorsDone

	var pruneErr error
	if opts.Output == nil && readErr == nil {
		pruneErr = pruneBundlesNotFoundInRepo(ctx, client, repoName, opts.Namespace, gitRepoBundlesMap)
	}

	writeErrorChan := make(chan error)
	writeErrorsDone := collectErrors(writeErrorChan)
	writeSemaphore := semaphore.NewWeighted(int64(maxConcurrency))
	var writeWg sync.WaitGroup
	for _, b := range bundlesToWrite {
		if err := writeSemaphore.Acquire(ctx, 1); err != nil {
			writeErrorChan <- fmt.Errorf("%s: %w", b.bundle.Name, err)
			continue
		}
		writeWg.Go(func() {
			defer writeSemaphore.Release(1)
			if err := writeBundle(ctx, client, r, b.bundle, b.scans, *b.opts); err != nil {
				writeErrorChan <- fmt.Errorf("%s: %w", b.bundle.Name, err)
			}
		})
	}

	if len(gitRepoBundlesMap) == 0 {
		close(writeErrorChan)
		if err := errors.Join(readErr, <-writeErrorsDone); err != nil {
			return err
		}
		return fmt.Errorf("no resource found at the following paths to deploy: %v", baseDirs)
	}

	writeWg.Wait()
	close(writeErrorChan)

	return errors.Join(readErr, pruneErr, <-writeErrorsDone)
}

// getPathAndFleetYaml returns the path and options file from a given path.
// The path and options file should be separated by the given separator
func getPathAndFleetYaml(path, separator string) (string, string, error) {
	baseDirFleetFile := strings.Split(path, separator)
	if len(baseDirFleetFile) == 2 {
		return baseDirFleetFile[0], baseDirFleetFile[1], nil
	}

	if len(baseDirFleetFile) > 2 {
		return "", "", fmt.Errorf("invalid bundle path: %q", path)
	}

	return path, "", nil
}

// pruneBundlesNotFoundInRepo removes bundles that are not present in the repo.
func pruneBundlesNotFoundInRepo(
	ctx context.Context,
	c client.Client,
	repoName,
	ns string,
	gitRepoBundlesMap map[string]*fleet.Bundle,
) error {
	bundlesToDelete, err := bundlesNotFoundInRepo(ctx, c, repoName, ns, gitRepoBundlesMap)
	if err != nil {
		return err
	}

	populateOverwrites(bundlesToDelete, gitRepoBundlesMap)
	return deleteBundles(ctx, c, bundlesToDelete)
}

func bundlesNotFoundInRepo(
	ctx context.Context,
	c client.Client,
	repoName,
	ns string,
	gitRepoBundlesMap map[string]*fleet.Bundle,
) ([]fleet.Bundle, error) {
	filter := labels.SelectorFromSet(labels.Set{fleet.RepoLabel: repoName})
	bundleList := &fleet.BundleList{}
	if err := c.List(ctx, bundleList, &client.ListOptions{LabelSelector: filter, Namespace: ns}); err != nil {
		return nil, err
	}

	var bundlesToDelete []fleet.Bundle
	for _, bundle := range bundleList.Items {
		if _, ok := gitRepoBundlesMap[bundle.Name]; !ok {
			bundlesToDelete = append(bundlesToDelete, bundle)
		}
	}
	return bundlesToDelete, nil
}

// populateOverwrites records resource overlaps with bundles that will be deleted.
func populateOverwrites(bundlesToDelete []fleet.Bundle, gitRepoBundlesMap map[string]*fleet.Bundle) {
	for _, bundle := range bundlesToDelete {
		for _, inClusterRsc := range bundle.Spec.Resources {
			for _, grb := range gitRepoBundlesMap {
				log.Log.V(1).Info(fmt.Sprintf("gitRepo bundle: %v", grb))
				for _, grRsc := range grb.Spec.Resources {
					if inClusterRsc.Name != grRsc.Name {
						continue
					}

					ow1, err := getKindNS(grRsc, grb.Name)
					if err != nil {
						log.Log.V(1).Info(fmt.Sprintf("for bundle from git repo, failed to get kind and namespace for resource %v", grRsc))
						continue
					}
					if ow1.Kind == "" {
						continue
					}
					ow2, err := getKindNS(inClusterRsc, bundle.Name)
					if err != nil {
						log.Log.V(1).Info(fmt.Sprintf("for in-cluster bundle, failed to get kind and namespace for resource %v", inClusterRsc))
						continue
					}
					if ow2.Kind == "" {
						continue
					}

					if ow1.Kind == ow2.Kind && ow1.Name == ow2.Name && ow1.Namespace == ow2.Namespace {
						grb.Spec.Overwrites = append(grb.Spec.Overwrites, ow1)
					}
				}
			}
		}
	}
}

func deleteBundles(ctx context.Context, c client.Client, bundles []fleet.Bundle) error {
	for _, bundle := range bundles {
		log.Log.V(1).Info(fmt.Sprintf("Bundle to be deleted since it is not found in gitrepo anymore %v %v", bundle.Namespace, bundle.Name))
		if err := c.Delete(ctx, &bundle); err != nil {
			return err
		}
	}
	return nil
}

// newBundle reads bundle data from a source and returns a bundle with the
// given name, or the name from the raw source file
func newBundle(ctx context.Context, name, baseDir string, opts Options) (*fleet.Bundle, []*fleet.ImageScan, error) {
	var bundle *fleet.Bundle
	var scans []*fleet.ImageScan
	if opts.BundleReader != nil {
		if err := json.NewDecoder(opts.BundleReader).Decode(bundle); err != nil {
			return nil, nil, fmt.Errorf("decoding bundle %s: %w", name, err)
		}
	} else {
		rootDir, err := valuesRoot(baseDir)
		if err != nil {
			return nil, nil, fmt.Errorf("finding values root: %w", err)
		}
		bundle, scans, err = bundlereader.NewBundle(ctx, name, baseDir, opts.BundleFile, &bundlereader.Options{
			BundleFile:       opts.BundleFile,
			Compress:         opts.Compress,
			Labels:           opts.Labels,
			ServiceAccount:   opts.ServiceAccount,
			TargetsFile:      opts.TargetsFile,
			TargetNamespace:  opts.TargetNamespace,
			Paused:           opts.Paused,
			SyncGeneration:   opts.SyncGeneration,
			Auth:             opts.Auth,
			HelmRepoURLRegex: opts.HelmRepoURLRegex,
			KeepResources:    opts.KeepResources,
			DeleteNamespace:  opts.DeleteNamespace,
			CorrectDrift: &fleet.CorrectDrift{
				Enabled:         opts.CorrectDrift,
				Force:           opts.CorrectDriftForce,
				KeepFailHistory: opts.CorrectDriftKeepFailHistory,
			},
			ImagescanEnabled: opts.ImagescanEnabled,
			RootDir:          rootDir,
			CheckoutRoot:     opts.CheckoutRoot,
		})
		if err != nil {
			return nil, nil, err
		}
	}
	bundle.Namespace = opts.Namespace
	// The repo label identifies the GitRepo owning the bundle; labels from fleet.yaml must not override it.
	if repo, ok := opts.Labels[fleet.RepoLabel]; ok {
		if bundle.Labels == nil {
			bundle.Labels = map[string]string{}
		}
		bundle.Labels[fleet.RepoLabel] = repo
	}
	return bundle, scans, nil
}

// valuesRoot returns the nearest ancestor of baseDir with a ".git" directory.
// ".git" files of submodules and linked worktrees are passed so submodule
// bundles can share values files of the enclosing checkout, while unrelated
// enclosing repositories, such as a versioned home directory, are not.
// Without any ".git" entry, the working directory is returned if it contains
// baseDir, else baseDir.
func valuesRoot(baseDir string) (string, error) {
	base, err := filepath.Abs(baseDir)
	if err != nil {
		return "", err
	}
	base, err = filepath.EvalSymlinks(base)
	if err != nil {
		return "", err
	}
	root := ""
	for directory := base; ; directory = filepath.Dir(directory) {
		if info, err := os.Lstat(filepath.Join(directory, ".git")); err == nil {
			root = directory
			if info.IsDir() {
				return root, nil
			}
		} else if !os.IsNotExist(err) {
			return "", err
		}
		if filepath.Dir(directory) == directory {
			if root == "" {
				return cwdOrBase(base)
			}
			return root, nil
		}
	}
}

func cwdOrBase(base string) (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	if cwd, err = filepath.EvalSymlinks(cwd); err != nil {
		return "", err
	}
	if rel, err := filepath.Rel(cwd, base); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return cwd, nil
	}
	return base, nil
}

// bundleFromDir reads a specific directory and produces a bundle and image scans.
//
// name: the gitrepo name, passed to 'fleet apply' on the cli
// basedir: a directory containing a Bundle, as observed by CreateBundles or CreateBundlesDriven
func bundleFromDir(ctx context.Context, name, baseDir string, opts Options) (*fleet.Bundle, []*fleet.ImageScan, error) {
	// The bundleID is a valid helm release name, it's used as a default if a release name is not specified in helm options.
	// It's also used to create the bundle name.
	bundleID := filepath.Join(name, baseDir)
	if opts.BundleFile != "" {
		bundleID = filepath.Join(bundleID, strings.TrimSuffix(opts.BundleFile, filepath.Ext(opts.BundleFile)))
	}
	bundleID = names.HelmReleaseName(bundleID)

	bundle, scans, err := newBundle(ctx, bundleID, baseDir, opts)
	if err != nil {
		return nil, nil, err
	} else if len(bundle.Spec.Resources) == 0 {
		return nil, nil, ErrNoResources
	}
	return bundle, scans, nil
}

func writeBundle(ctx context.Context, c client.Client, r record.EventRecorder, bundle *fleet.Bundle, scans []*fleet.ImageScan, opts Options) error {
	// Early return for "offline" mode, only printing the result to stdout/file
	if opts.Output != nil {
		return printToOutput(opts.Output, bundle, scans)
	}

	// We need to exit early if the bundle is being deleted
	tmp := &fleet.Bundle{}
	exists := false
	if err := c.Get(ctx, client.ObjectKey{Name: bundle.Name, Namespace: bundle.Namespace}, tmp); err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
	} else {
		exists = true
		if tmp.DeletionTimestamp != nil {
			return fmt.Errorf("the bundle %q is being deleted, cannot create during a delete operation", bundle.Name)
		}
		// Checked before pushing to the OCI registry.
		if err := checkBundleOwner(tmp, bundle); err != nil {
			return err
		}
	}

	h, data, err := helmvalues.ExtractValues(bundle)
	if err != nil {
		return err
	}

	// If values were found in the bundle the hash is not empty, we
	// remove the values from the bundle. Also, delete any old
	// secret if the values are empty. The secret is owned by the
	// bundle, so there is none to delete if the bundle did not exist;
	// this also keeps the secret of a bundle created concurrently by
	// another GitRepo, whose ownership check rejects this write.
	if h != "" {
		helmvalues.ClearValues(bundle)
	} else if exists {
		if err := deleteSecretIfExists(ctx, c, bundle.Name, bundle.Namespace); err != nil {
			return err
		}
	}
	bundle.Spec.ValuesHash = h

	var ociOpts ocistorage.OCIOpts
	secretOCIRegistryID := client.ObjectKey{Name: opts.OCIRegistrySecret, Namespace: bundle.Namespace}
	useOCIRegistry, err := shouldStoreInOCIRegistry(ctx, c, secretOCIRegistryID, &ociOpts)
	if err != nil {
		return err
	}
	if useOCIRegistry {
		if bundle, err = saveOCIBundle(ctx, c, r, bundle, ociOpts); err != nil {
			return err
		}
	} else {
		if bundle, err = save(ctx, c, bundle); err != nil {
			return err
		}
	}

	// Saves the Helm values as a secret. The secret is owned by
	// the bundle. It will not create a secret if the values are
	// empty.
	if len(data) > 0 {
		valuesSecret := newValuesSecret(bundle, data)
		updated := valuesSecret.DeepCopy()
		_, err = controllerutil.CreateOrUpdate(ctx, c, valuesSecret, func() error {
			valuesSecret.OwnerReferences = updated.OwnerReferences
			valuesSecret.Labels = updated.Labels
			valuesSecret.Data = updated.Data
			valuesSecret.Type = updated.Type
			return nil
		})
		if err != nil {
			return err
		}
	}

	return saveImageScans(ctx, c, bundle, scans)
}

func printToOutput(w io.Writer, bundle *fleet.Bundle, scans []*fleet.ImageScan) error {
	objects := []runtime.Object{bundle}
	for _, scan := range scans {
		objects = append(objects, scan)
	}

	b, err := yaml.Export(objects...)
	if err != nil {
		return err
	}

	_, err = w.Write(b)
	return err
}

func shouldStoreInOCIRegistry(ctx context.Context, c client.Reader, ociSecretKey client.ObjectKey, ociOpts *ocistorage.OCIOpts) (bool, error) {
	if !ocistorage.OCIIsEnabled() {
		return false, nil
	}

	opts, err := ocistorage.ReadOptsFromSecret(ctx, c, ociSecretKey)
	if err != nil {
		if apierrors.IsNotFound(err) && ociSecretKey.Name == "" {
			// don't return not found errors when no secret name was specified by the user
			return false, nil
		}
		return false, err
	}
	ociOpts.Reference = opts.Reference
	ociOpts.Username = opts.Username
	ociOpts.Password = opts.Password
	ociOpts.AgentUsername = opts.AgentUsername
	ociOpts.AgentPassword = opts.AgentPassword
	ociOpts.BasicHTTP = opts.BasicHTTP
	ociOpts.InsecureSkipTLS = opts.InsecureSkipTLS
	ociOpts.CABundle = opts.CABundle

	return true, nil
}

func pushOCIManifest(ctx context.Context, bundle *fleet.Bundle, opts ocistorage.OCIOpts) (string, error) {
	manifest := manifest.FromBundle(bundle)
	manifestID, err := manifest.ID()
	if err != nil {
		return "", err
	}
	oci := ocistorage.NewOCIWrapper()
	err = oci.PushManifest(ctx, opts, manifestID, manifest)
	if err != nil {
		return "", err
	}
	return manifestID, nil
}

// checkBundleOwner prevents a bundle owned by a GitRepo from being overwritten by a bundle from another source, which
// can happen when GitRepos in the same namespace use the same explicit bundle name in fleet.yaml. Overwriting would
// transfer ownership and retarget the bundle, removing its resources from the original targets.
func checkBundleOwner(existing, incoming *fleet.Bundle) error {
	owner := existing.Labels[fleet.RepoLabel]
	if owner == "" {
		return nil
	}
	newOwner := incoming.Labels[fleet.RepoLabel]
	if owner == newOwner {
		return nil
	}
	if newOwner == "" {
		return fmt.Errorf(
			"bundle %q in namespace %q already belongs to GitRepo %q and cannot be overwritten by a bundle not belonging to that GitRepo; use a unique bundle name",
			existing.Name, existing.Namespace, owner,
		)
	}
	return fmt.Errorf(
		"bundle %q in namespace %q already belongs to GitRepo %q and cannot be overwritten by GitRepo %q; use a unique bundle name in fleet.yaml",
		existing.Name, existing.Namespace, owner, newOwner,
	)
}

func save(ctx context.Context, c client.Client, bundle *fleet.Bundle) (*fleet.Bundle, error) {
	updated := bundle.DeepCopy()
	result, err := controllerutil.CreateOrUpdate(ctx, c, bundle, func() error {
		if bundle.Spec.HelmOpOptions != nil {
			return fmt.Errorf("a helmOps bundle with name %q already exists", bundle.Name)
		}
		// We cannot update a bundle that is going to be deleted, our update would be lost
		if bundle.DeletionTimestamp != nil {
			return fmt.Errorf("the bundle %q is being deleted", bundle.Name)
		}
		if err := checkBundleOwner(bundle, updated); err != nil {
			return err
		}

		if bundle.Spec.ContentsID != "" {
			// this bundle was previously deployed to an OCI registry.
			// Delete the OCI artifact as it's no longer required.
			if err := deleteOCIManifest(ctx, c, bundle, ocistorage.OCIOpts{}); err != nil {
				// return the error, since the OCI registry is an external entity to the cluster
				// and we may encounter various types of transient errors (such as connection or access issues).
				log.Log.Info("deleting OCI artifact", "error", err)
				return err

			}
		}

		bundle.Spec = updated.Spec
		bundle.Annotations = updated.Annotations
		bundle.Labels = updated.Labels
		return nil
	})
	if err != nil {
		return nil, err
	}
	log.Log.Info(fmt.Sprintf("%s (bundle): %s/%s", result, bundle.Namespace, bundle.Name))

	return bundle, nil
}

func saveImageScans(ctx context.Context, c client.Client, bundle *fleet.Bundle, scans []*fleet.ImageScan) error {
	for _, scan := range scans {
		scan.Namespace = bundle.Namespace
		scan.Spec.GitRepoName = bundle.Labels[fleet.RepoLabel]
		updated := scan.DeepCopy()
		result, err := controllerutil.CreateOrUpdate(ctx, c, scan, func() error {
			scan.Spec = updated.Spec
			scan.Annotations = bundle.Annotations
			scan.Labels = bundle.Labels
			return nil
		})
		if err != nil {
			return err
		}
		log.Log.Info(fmt.Sprintf("%s (scan): %s/%s", result, scan.Namespace, scan.Name))
	}
	return nil
}

func saveOCIBundle(ctx context.Context, c client.Client, r record.EventRecorder, bundle *fleet.Bundle, opts ocistorage.OCIOpts) (*fleet.Bundle, error) {
	manifestID, err := pushOCIManifest(ctx, bundle, opts)
	if err != nil {
		return bundle, err
	}
	log.Log.Info(fmt.Sprintf("OCI artifact stored successfully: %s %s", bundle.Name, manifestID))

	updated := bundle.DeepCopy()
	_, err = controllerutil.CreateOrUpdate(ctx, c, bundle, func() error {
		if bundle.DeletionTimestamp != nil {
			return fmt.Errorf("the bundle %q is being deleted", bundle.Name)
		}

		if bundle.Spec.HelmOpOptions != nil {
			return fmt.Errorf("a helmOps bundle with name %q already exists", bundle.Name)
		}

		if err := checkBundleOwner(bundle, updated); err != nil {
			return err
		}

		// If the current manifestID is different from the previous one,
		// delete the previous OCI artifact
		if bundle.Spec.ContentsID != "" && bundle.Spec.ContentsID != manifestID {
			if err := deleteOCIManifest(ctx, c, bundle, opts); err != nil {
				// we log the error and continue, since the OCI registry is an external entity to the cluster
				// we may encounter various types of transient errors (such as connection or access issues).
				log.Log.Info("deleting OCI artifact", "error", err)
				sendWarningEvent(r, bundle.Namespace, bundle.Spec.ContentsID, err)
			}
		}

		bundle.Spec = updated.Spec
		bundle.Annotations = updated.Annotations
		bundle.Labels = updated.Labels

		// We don't store the resources in the bundle. Just keep the manifestID for
		// being able to access the bundle's contents later.
		bundle.Spec.Resources = nil
		bundle.Spec.ContentsID = manifestID
		return nil
	})
	if err != nil {
		return nil, err
	}

	secret := newOCISecret(manifestID, bundle, opts)
	data := secret.Data
	result, err := controllerutil.CreateOrUpdate(ctx, c, secret, func() error {
		secret.Data = data
		return nil
	})
	if err != nil {
		return nil, err
	}
	log.Log.Info(fmt.Sprintf("%s (oci secret): %s/%s", result, bundle.Namespace, bundle.Name))

	return bundle, nil
}

func deleteOCIManifest(ctx context.Context, c client.Client, bundle *fleet.Bundle, opts ocistorage.OCIOpts) error {
	if bundle.Spec.ContentsID == "" {
		return nil
	}
	secretID := client.ObjectKey{Name: bundle.Spec.ContentsID, Namespace: bundle.Namespace}
	if opts.Reference == "" {
		// we don't have the reference details, get them from the bundle's secret
		var err error
		opts, err = ocistorage.ReadOptsFromSecret(ctx, c, secretID)
		if err != nil {
			return err
		}
	}
	if err := ocistorage.NewOCIWrapper().DeleteManifest(ctx, opts, bundle.Spec.ContentsID); err != nil {
		return err
	}

	// also delete the bundle secret as it's no longer needed
	secretToDelete := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      bundle.Spec.ContentsID,
			Namespace: bundle.Namespace,
		},
	}
	if err := c.Delete(ctx, secretToDelete); err != nil {
		return err
	}

	return nil
}

// when using the OCI registry manifestID won't be empty
// In this case we need to create a secret to store the
// OCI registry reference and credentials so the fleet controller is
// able to access.
func newOCISecret(manifestID string, bundle *fleet.Bundle, opts ocistorage.OCIOpts) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      manifestID,
			Namespace: bundle.Namespace,
			Labels:    map[string]string{fleet.InternalSecretLabel: "true"},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion:         fleet.SchemeGroupVersion.String(),
					Kind:               "Bundle",
					Name:               bundle.GetName(),
					UID:                bundle.GetUID(),
					BlockOwnerDeletion: new(true),
					Controller:         new(true),
				},
			},
		},
		Data: newOCISecretData(opts),
		Type: fleet.SecretTypeOCIStorage,
	}
}

func newOCISecretData(opts ocistorage.OCIOpts) map[string][]byte {
	data := map[string][]byte{
		ocistorage.OCISecretReference:       []byte(opts.Reference),
		ocistorage.OCISecretUsername:        []byte(opts.Username),
		ocistorage.OCISecretPassword:        []byte(opts.Password),
		ocistorage.OCISecretAgentUsername:   []byte(opts.AgentUsername),
		ocistorage.OCISecretAgentPassword:   []byte(opts.AgentPassword),
		ocistorage.OCISecretBasicHTTP:       []byte(strconv.FormatBool(opts.BasicHTTP)),
		ocistorage.OCISecretInsecureSkipTLS: []byte(strconv.FormatBool(opts.InsecureSkipTLS)),
	}
	if len(opts.CABundle) > 0 {
		data[ocistorage.OCISecretCABundle] = opts.CABundle
	}
	return data
}

func newValuesSecret(bundle *fleet.Bundle, data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{
		Type: fleet.SecretTypeBundleValues,
		ObjectMeta: metav1.ObjectMeta{
			Name:      bundle.Name,
			Namespace: bundle.Namespace,
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion:         fleet.SchemeGroupVersion.String(),
					Kind:               "Bundle",
					Name:               bundle.Name,
					UID:                bundle.GetUID(),
					BlockOwnerDeletion: new(true),
					Controller:         new(true),
				},
			},
			Labels: bundle.Labels,
		},

		Data: data,
	}
}

// shouldCreateBundleForThisPath returns true if a bundle should be created for this path. This happens when:
// 1) Root path contains resources in the root directory or any subdirectory without a fleet.yaml.
// 2) Or it is a subdirectory with a fleet.yaml
func shouldCreateBundleForThisPath(baseDir, path string, entry fs.DirEntry) (bool, error) {
	isRootPath := baseDir == path
	if isRootPath {
		// always create a Bundle if fleet.yaml is found in the root path
		if !fleetyaml.FoundFleetYamlInDirectory(path) {
			// don't create a Bundle if any subdirectory with resources and without a fleet.yaml is found
			createBundleForRoot, err := hasSubDirectoryWithResourcesAndWithoutFleetYaml(path)
			if err != nil {
				return false, err
			}
			return createBundleForRoot, nil
		}
	} else {
		if !entry.IsDir() {
			return false, nil
		}
		if !fleetyaml.FoundFleetYamlInDirectory(path) {
			return false, nil
		}
	}

	return true, nil
}

// hasSubDirectoryWithResourcesAndWithoutFleetYaml returns true if this path or any of its subdirectories contains any
// resource, and it doesn't contain a fleet.yaml.
func hasSubDirectoryWithResourcesAndWithoutFleetYaml(path string) (bool, error) {
	if fleetyaml.FoundFleetYamlInDirectory(path) {
		return false, nil
	}
	files, err := os.ReadDir(path)
	if err != nil {
		return false, err
	}

	for _, file := range files {
		if !file.IsDir() {
			if ext := filepath.Ext(file.Name()); ext == ".yaml" || ext == ".yml" {
				return true, nil
			}
		} else {
			// check if this subdirectory contains resources without a fleet.yaml. If it contains a fleet.yaml a new
			// Bundle for this subdirectory will be created
			containsResources, err := hasSubDirectoryWithResourcesAndWithoutFleetYaml(filepath.Join(path, file.Name()))
			if err != nil {
				return false, err
			}
			if containsResources {
				return true, nil
			}
		}
	}

	return false, nil
}

func deleteSecretIfExists(ctx context.Context, c client.Client, name, ns string) error {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ns,
		},
	}
	if err := c.Delete(ctx, secret); err != nil && !apierrors.IsNotFound(err) {
		return err
	}

	return nil
}

func sendWarningEvent(r record.EventRecorder, namespace, artifactID string, errorToLog error) {
	jobName := os.Getenv(JobNameEnvVar)
	if jobName == "" {
		log.Log.Info(fmt.Sprintf("%q environment variable not set", JobNameEnvVar))
		return
	}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: namespace,
		},
	}
	r.Event(job, fleetevent.Warning, "FailedToDeleteOCIArtifact", fmt.Sprintf("deleting OCI artifact %q: %v", artifactID, errorToLog.Error()))
}

func setAuthByPath(opts *Options, path string) error {
	if auth, ok := opts.AuthByPath[path]; ok {
		opts.Auth = auth

		return nil
	}

	// No direct match; check for globs instead.
	var patternKeys []string
	for k := range opts.AuthByPath {
		patternKeys = append(patternKeys, k)
	}
	// Sort patterns in lexical order to work around
	// non-deterministic iteration order for Go maps.
	slices.Sort(patternKeys)

	for _, pattern := range patternKeys {
		isMatch, err := filepath.Match(pattern, path)
		if err != nil {
			return fmt.Errorf("failed to check for matches in auth paths: %w", err)
		}

		if isMatch {
			opts.Auth = opts.AuthByPath[pattern]
			break
		}
	}

	return nil
}

// getIntEnvVar reads an integer from an environment variable, returning the default if unset or invalid.
func getIntEnvVar(envVarName string, defaultValue int) (int, error) {
	s := os.Getenv(envVarName)
	if s == "" {
		return defaultValue, nil
	}

	val, err := strconv.Atoi(s)
	if err != nil {
		return defaultValue, err
	}
	return val, nil
}

func GetOnConflictRetries() (int, error) {
	return getIntEnvVar(FleetApplyConflictRetriesEnv, defaultApplyConflictRetries)
}

func GetBundleCreationMaxConcurrency() (int, error) {
	return getIntEnvVar(BundleCreationMaxConcurrencyEnv, defaultBundleCreationMaxConcurrency)
}

type k8sWithNS struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`
}

func getKindNS(br fleet.BundleResource, bundleName string) (fleet.OverwrittenResource, error) {
	var contents []byte
	var err error
	if br.Encoding == "base64+gz" {
		contents, err = content.GUnzip([]byte(br.Content))
		if err != nil {
			log.Log.V(1).Info(fmt.Sprintf("could not uncompress contents of resource %s in bundle %s; skipping overlap detection for this resource", br.Name, bundleName))
			return fleet.OverwrittenResource{}, nil //nolint:nilerr // intentionally skipping this resource
		}
	} else {
		// encoding should be empty
		contents = []byte(br.Content)
	}

	// Replace templating tags to prevent unmarshalling errors. We are not interested in the resource contents
	// beyond its kind, name and namespace.
	placeholder := "TEMPLATED"
	templating := regexp.MustCompile("{{[^}]+}}")
	c := templating.ReplaceAll(contents, []byte(placeholder))

	var rsc k8sWithNS
	err = k8syaml.Unmarshal(c, &rsc)
	if err != nil {
		return fleet.OverwrittenResource{}, fmt.Errorf("could not convert resource contents into object: %w", err)
	}

	log.Log.V(1).Info(fmt.Sprintf("contents from bundle resource: %v", string(contents)))

	or := fleet.OverwrittenResource{
		Kind:      rsc.Kind,
		Name:      rsc.Name,
		Namespace: rsc.Namespace,
	}
	log.Log.V(1).Info(fmt.Sprintf("returning overwritten resource: %v", or))
	return or, nil
}
