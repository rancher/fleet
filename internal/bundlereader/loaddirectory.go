package bundlereader

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/hashicorp/go-getter/v2"
	"helm.sh/helm/v4/pkg/downloader"
	helmgetter "helm.sh/helm/v4/pkg/getter"
	"helm.sh/helm/v4/pkg/registry"

	"github.com/rancher/fleet/internal/content"
	"github.com/rancher/fleet/internal/helmupdater"
	fleet "github.com/rancher/fleet/pkg/apis/fleet.cattle.io/v1alpha1"
)

const helmRepoURLRegexUIHint = "helmRepoURLRegex is empty, so Helm credentials were not forwarded; set spec.helmRepoURLRegex to allow credential forwarding"

var (
	gitHTTPSCloneMutex sync.Mutex

	// ErrNotWithinRoot is returned by CheckWithinRoot for any path that does not
	// resolve to an existing location inside the root directory.
	ErrNotWithinRoot = errors.New("path does not resolve to an existing location inside the repository directory")
)

// Getter abstracts the go-getter client for testing.
type Getter interface {
	Get(ctx context.Context, req *getter.Request) (*getter.GetResult, error)
}

// ignoreTree represents a tree of ignored paths (read from .fleetignore files), each node being a directory.
// It provides a means for ignored paths to be propagated down the tree, but not between subdirectories of a same
// directory.
type ignoreTree struct {
	path         string
	ignoredPaths []string
	children     []*ignoreTree
}

// isIgnored checks whether any path within xt matches path, and returns true if so.
func (xt *ignoreTree) isIgnored(path string, info fs.DirEntry) (bool, error) {
	steps := xt.findNode(path, false, nil)

	for _, step := range steps {
		for _, ignoredPath := range step.ignoredPaths {
			if isAllFilesInDirPattern(ignoredPath) {
				// ignores a folder
				if info.IsDir() {
					dirNameInPattern := strings.TrimSuffix(ignoredPath, "/*")
					if dirNameInPattern == filepath.Base(path) {
						return true, nil
					}
				}
			} else {
				toIgnore, err := filepath.Match(ignoredPath, filepath.Base(path))
				if err != nil {
					return false, err
				}

				if toIgnore {
					return true, nil
				}
			}
		}
	}

	return false, nil
}

func isAllFilesInDirPattern(path string) bool {
	match, _ := regexp.MatchString("^.+/\\*", path)
	return match
}

// addNode reads a `.fleetignore` file in dir's root and adds each of its entries to ignored paths for dir.
// Returns an error if a `.fleetignore` file exists for dir but reading it fails.
func (xt *ignoreTree) addNode(dir string) error {
	toIgnore, err := readFleetIgnore(dir)
	if err != nil {
		return fmt.Errorf("read .fleetignore for %s: %w", dir, err)
	}

	if len(toIgnore) == 0 {
		return nil
	}

	steps := xt.findNode(dir, true, nil)
	if steps == nil {
		return fmt.Errorf("ignore tree node not found for path %q", dir)
	}

	destNode := steps[len(steps)-1]
	destNode.ignoredPaths = append(destNode.ignoredPaths, toIgnore...)

	return nil
}

// findNode finds the right node for path, creating that node if needed and if isDir is true.
// Returns a slice representing all relevant nodes in the path to the destination, in order of traversal from the root.
// The last element of that slice is the destination node.
func (xt *ignoreTree) findNode(path string, isDir bool, nodesRoute []*ignoreTree) []*ignoreTree {
	// The path doesn't even belong in the tree. This should never happen.
	if !strings.HasPrefix(path, xt.path) {
		return nil
	}

	nodesRoute = append(nodesRoute, xt)

	if path == xt.path {
		return nodesRoute
	}

	for _, c := range xt.children {
		if steps := c.findNode(path, isDir, nodesRoute); steps != nil {
			return append(nodesRoute, steps...)
		}
	}

	if isDir {
		xt.children = append(xt.children, &ignoreTree{path: path})

		createdChild := xt.children[len(xt.children)-1]

		return append(nodesRoute, createdChild)
	}

	return append(nodesRoute, xt)
}

// readFleetIgnore reads a possible .fleetignore file within path and returns its entries as a slice of strings.
// If no .fleetignore exists, then an empty slice and a nil error are returned.
// If an error happens while opening an existing .fleetignore file, that error is returned along with an empty slice.
func readFleetIgnore(path string) ([]string, error) {
	file, err := os.Open(filepath.Join(path, ".fleetignore"))
	if err != nil {
		// No ignored paths to add if no .fleetignore exists.
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	defer file.Close()

	scanner := bufio.NewScanner(file)
	scanner.Split(bufio.ScanLines)

	var ignored []string

	trailingSpaceRegex := regexp.MustCompile(`([^\\])\s+$`)

	for scanner.Scan() {
		path := scanner.Text()

		// Trim trailing spaces unless escaped.
		path = trailingSpaceRegex.ReplaceAllString(path, "$1")

		// Ignore empty lines and comments (although they should not match any file).
		if path == "" || strings.HasPrefix(path, "#") {
			continue
		}

		ignored = append(ignored, path)
	}

	return ignored, nil
}

func loadDirectory(ctx context.Context, opts loadOpts, dir directory) ([]fleet.BundleResource, error) {
	var resources []fleet.BundleResource

	// Local sources, such as a helm.chart path in fleet.yaml, must not read
	// files outside the repository checkout.
	if err := checkLocalSource(opts.checkoutRoot, dir.base, dir.source); err != nil {
		return nil, err
	}

	files, err := getContent(ctx, dir.base, dir.source, dir.version, dir.auth, opts.disableDepsUpdate, opts.ignoreApplyConfigs, opts.checkoutRoot)
	if err != nil {
		return nil, maybeAddHelmRepoURLRegexHint(err, dir)
	}

	for name, data := range files {
		r := fleet.BundleResource{Name: name}
		if opts.compress || !utf8.Valid(data) {
			content, err := content.Base64GZ(data)
			if err != nil {
				return nil, fmt.Errorf("decoding compressed base64 data: %w", err)
			}
			r.Content = content
			r.Encoding = "base64+gz"
		} else {
			r.Content = string(data)
		}
		if dir.prefix != "" {
			r.Name = filepath.Join(dir.prefix, name)
		}
		resources = append(resources, r)
	}

	return resources, nil
}

func maybeAddHelmRepoURLRegexHint(err error, dir directory) error {
	if err == nil {
		return nil
	}
	if !dir.strippedCreds {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("%w: %s", err, helmRepoURLRegexUIHint)
}

// GetContent uses go-getter (and Helm for OCI) to read the files from directories and servers.
func GetContent(ctx context.Context, base, source, version string, auth Auth, disableDepsUpdate bool, ignoreApplyConfigs []string) (map[string][]byte, error) {
	return getContent(ctx, base, source, version, auth, disableDepsUpdate, ignoreApplyConfigs, "")
}

// getContent is GetContent with an optional checkoutRoot. If set, the local
// ("file://") dependencies Helm packages into a chart must stay within the
// checkout for content read in place from it, or within the fetched content
// otherwise, see checkLocalDependencies. Symlinked files must resolve to the
// same place.
func getContent(ctx context.Context, base, source, version string, auth Auth, disableDepsUpdate bool, ignoreApplyConfigs []string, checkoutRoot string) (map[string][]byte, error) { //nolint:gocyclo // the checkout root checks are kept inline to keep the backport close to the original fix
	temp, err := os.MkdirTemp("", "fleet")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(temp)

	orgSource := source

	// With a checkout root, a requested subdirectory ("//subdir") is not left
	// to go-getter: when copying it, go-getter follows a symlink at the
	// subdirectory itself and expands globs. The source is fetched whole, and
	// the subdirectory is resolved and checked below.
	var subDir string
	if checkoutRoot != "" {
		source, subDir = getter.SourceDirSubdir(source)
	}

	// go-getter does not support downloading OCI registry based files yet
	// until this is implemented we use Helm to download charts from OCI based registries
	// and provide the downloaded file to go-getter locally
	if strings.HasPrefix(source, ociURLPrefix) {
		source, err = downloadOCIChart(source, version, temp, auth)
		if err != nil {
			return nil, fmt.Errorf("downloading OCI chart from %q: %w", orgSource, err)
		}
	}

	temp = filepath.Join(temp, "content")

	base, err = filepath.Abs(base)
	if err != nil {
		return nil, err
	}

	if auth.SSHPrivateKey != nil {
		if !strings.ContainsAny(source, "?") {
			source += "?"
		} else {
			source += "&"
		}
		source += fmt.Sprintf("sshkey=%s", base64.StdEncoding.EncodeToString(auth.SSHPrivateKey))
	}

	customGetters := []getter.Getter{}
	for _, g := range getter.Getters {
		// Only keep Git and File getters; replace HTTP(S) with our
		// customized one and drop all other protocols (hg, smb)
		switch g.(type) {
		case *getter.HttpGetter:
			continue
		case *getter.GitGetter, *getter.FileGetter:
			customGetters = append(customGetters, g)
		}
	}

	httpGetter := newHttpGetter(auth)
	// X-Terraform-Get headers and terraform-get meta tags point to another
	// source, which can be a local path outside the checkout.
	httpGetter.XTerraformGetDisabled = checkoutRoot != ""
	customGetters = append(customGetters, httpGetter)

	client := &getter.Client{
		Getters: customGetters,
	}

	req := &getter.Request{
		Src:     source,
		Dst:     temp,
		Pwd:     base,
		GetMode: getter.ModeDir,
	}

	if err := get(ctx, client, req, auth); err != nil {
		return nil, fmt.Errorf("retrieving file from %q: %w", source, err)
	}

	files := map[string][]byte{}

	// dereference link if possible
	// A local directory is linked rather than copied, and read in place.
	// Anything else, such as a download or an extracted archive, is a copy
	// in temp.
	depRoot := temp
	if dest, err := os.Readlink(temp); err == nil {
		temp = dest
		depRoot = checkoutRoot
		if checkoutRoot != "" {
			// The link target is the source as written, which may contain
			// "link/..". Walk the directory it resolves to, so that what is
			// read is what was checked.
			if temp, err = filepath.EvalSymlinks(dest); err != nil || CheckWithinRoot(checkoutRoot, temp) != nil {
				return nil, errInvalidSource(orgSource)
			}
		}
	}
	if subDir != "" {
		// Like go-getter, the subdirectory may be a glob matching a single
		// path. It must resolve within depRoot. Reject it before globbing if
		// it leaves the content, so that the error does not reveal whether
		// something exists outside.
		if !pathWithinDir(temp, filepath.Join(temp, subDir)) {
			return nil, errInvalidSource(orgSource)
		}
		match, err := getter.SubdirGlob(temp, subDir)
		if err != nil {
			return nil, fmt.Errorf("retrieving file from %q: %w", orgSource, err)
		}
		if temp, err = filepath.EvalSymlinks(match); err != nil || CheckWithinRoot(depRoot, temp) != nil {
			return nil, errInvalidSource(orgSource)
		}
	}

	ignoredPaths := ignoreTree{path: temp}

	err = filepath.WalkDir(temp, func(path string, info fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		name, err := filepath.Rel(temp, path)
		if err != nil {
			return err
		}

		ignore, err := ignoredPaths.isIgnored(path, info)
		if err != nil {
			return err
		}

		// ignore files containing only fleet apply config
		if slices.Contains(ignoreApplyConfigs, name) {
			return nil
		}

		if info.IsDir() {
			// If the folder is a helm chart and dependency updates are not disabled,
			// try to update possible dependencies.
			if !disableDepsUpdate && helmupdater.ChartYAMLExists(path) {
				var checkLocalDeps func([]string) error
				if checkoutRoot != "" {
					// Helm loads the chart following symlinks, before the
					// walk below checks its files. Check them first.
					if err := checkTreeWithinRoot(depRoot, path); err != nil {
						return fmt.Errorf("chart %q: %w", name, err)
					}
					checkLocalDeps = checkLocalDependencies(depRoot, path)
				}
				if err = helmupdater.UpdateHelmDependencies(path, checkLocalDeps); err != nil {
					return fmt.Errorf("updating helm dependencies: %w", err)
				}
			}
			// Skip .fleetignore'd and hidden directories
			if ignore || strings.HasPrefix(filepath.Base(path), ".") {
				return filepath.SkipDir
			}

			return ignoredPaths.addNode(path)
		}

		if ignore {
			return nil
		}

		// Skip hidden files
		if strings.HasPrefix(filepath.Base(name), ".") {
			return nil
		}

		// With a checkout root, a symlinked file must resolve within the
		// checkout for content read in place from it, or within the fetched
		// content otherwise, so that the bundle cannot include files such as
		// secrets mounted into the git job pod.
		if checkoutRoot != "" && info.Type()&os.ModeSymlink != 0 {
			if err := CheckWithinRoot(depRoot, path); err != nil {
				return fmt.Errorf("symlink %q: %w", name, ErrNotWithinRoot)
			}
		}

		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}

		files[name] = content
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to read %s relative to %s: %w", orgSource, base, err)
	}

	return files, nil
}

// downloadOCIChart uses Helm to download charts from OCI based registries
func downloadOCIChart(name, version, path string, auth Auth) (string, error) {
	var requiresLogin = auth.Username != "" && auth.Password != ""

	url, err := url.Parse(name)
	if err != nil {
		return "", err
	}

	temp, err := os.MkdirTemp("", "creds")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(temp)

	tmpGetter := newHttpGetter(auth)
	clientOptions := []registry.ClientOption{
		registry.ClientOptCredentialsFile(filepath.Join(temp, "creds.json")),
		registry.ClientOptHTTPClient(tmpGetter.Client),
	}
	if auth.BasicHTTP {
		clientOptions = append(clientOptions, registry.ClientOptPlainHTTP())
	}
	registryClient, err := registry.NewClient(clientOptions...)
	if err != nil {
		return "", err
	}

	// Helm does not support direct authentication for private OCI registries when a chart is downloaded
	// so it is necessary to login before via Helm which stores the registry token in a configuration
	// file on the system
	addr := url.Hostname()
	if requiresLogin {
		if port := url.Port(); port != "" {
			addr = fmt.Sprintf("%s:%s", addr, port)
		}

		err = registryClient.Login(
			addr,
			registry.LoginOptInsecure(auth.InsecureSkipVerify),
			registry.LoginOptBasicAuth(auth.Username, auth.Password),
		)
		if err != nil {
			return "", err
		}
	}

	getterOptions := []helmgetter.Option{}
	if auth.Username != "" && auth.Password != "" {
		getterOptions = append(getterOptions, helmgetter.WithBasicAuth(auth.Username, auth.Password))
	}
	getterOptions = append(getterOptions, helmgetter.WithInsecureSkipVerifyTLS(auth.InsecureSkipVerify))

	c := downloader.ChartDownloader{
		Verify:       downloader.VerifyNever,
		ContentCache: path, // Required in Helm v4
		Getters: helmgetter.Providers{
			helmgetter.Provider{
				Schemes: []string{registry.OCIScheme},
				New: func(options ...helmgetter.Option) (helmgetter.Getter, error) {
					return helmgetter.NewOCIGetter(helmgetter.WithRegistryClient(registryClient))
				},
			},
		},
		RegistryClient: registryClient,
		Options:        getterOptions,
	}

	saved, _, err := c.DownloadTo(name, version, path)
	if err != nil {
		return "", fmt.Errorf("helm chart download: %w", err)
	}

	// Logout to remove the token configuration file from the system again
	if requiresLogin {
		err = registryClient.Logout(addr)
		if err != nil {
			return "", err
		}
	}

	return saved, nil
}

// CheckWithinRoot returns an error unless p is root or lies below it, both
// before and after resolving symlinks. Relative paths are resolved against
// the working directory. The lexical check runs first so that paths outside
// root are rejected without touching them. A path that escapes root and a
// path that cannot be resolved get the same error, so that the result never
// reveals whether something outside root exists.
func CheckWithinRoot(root, p string) error {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return fmt.Errorf("resolving root %q: %w", root, err)
	}
	resolvedRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return fmt.Errorf("resolving root %q: %w", root, err)
	}
	notWithinRoot := fmt.Errorf("%q: %w", p, ErrNotWithinRoot)
	absPath, err := filepath.Abs(p)
	if err != nil || !pathWithinDir(absRoot, absPath) {
		return notWithinRoot
	}
	resolvedPath, err := filepath.EvalSymlinks(absPath)
	if err != nil || !pathWithinDir(resolvedRoot, resolvedPath) {
		return notWithinRoot
	}
	return nil
}

// checkLocalDependencies returns a check for the local ("file://")
// dependencies of the chart in chartDir, for helmupdater.UpdateHelmDependencies.
// Helm packages such a dependency into the chart's charts/ directory, which
// then becomes part of the bundle, and it follows symlinks while doing so.
// The dependency directory and everything reachable from it through symlinks
// must therefore be within root.
func checkLocalDependencies(root, chartDir string) func(localDeps []string) error {
	return func(localDeps []string) error {
		for _, dep := range localDeps {
			if err := checkTreeWithinRoot(root, dep); err != nil {
				return fmt.Errorf("local dependency of chart %q: %w", chartDir, err)
			}
		}
		return nil
	}
}

// checkTreeWithinRoot returns an error unless dir and everything below it,
// following symlinks, resolves to locations within root.
func checkTreeWithinRoot(root, dir string) error {
	if err := CheckWithinRoot(root, dir); err != nil {
		return err
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fmt.Errorf("%q: %w", dir, ErrNotWithinRoot)
	}

	visited := map[string]bool{}
	var walk func(dir string) error
	walk = func(dir string) error {
		if visited[dir] {
			return nil
		}
		visited[dir] = true
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			path := filepath.Join(dir, entry.Name())
			if entry.Type()&os.ModeSymlink == 0 {
				if entry.IsDir() {
					if err := walk(path); err != nil {
						return err
					}
				}
				continue
			}
			if err := CheckWithinRoot(root, path); err != nil {
				return err
			}
			target, err := filepath.EvalSymlinks(path)
			if err != nil {
				return fmt.Errorf("%q: %w", path, ErrNotWithinRoot)
			}
			info, err := os.Stat(target)
			if err != nil {
				return err
			}
			if info.IsDir() {
				if err := walk(target); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return walk(resolved)
}

// errInvalidSource is the error for a local source that is not within the
// checkout root. It only names the source as written, so that it is the same
// whatever lies outside the root.
func errInvalidSource(source string) error {
	return fmt.Errorf("invalid source %q: %w", source, ErrNotWithinRoot)
}

// checkLocalSource returns an error if source, resolved against base, is a
// local path that does not stay within root. Remote sources (git, HTTP, OCI)
// are not checked. An empty root disables the check.
func checkLocalSource(root, base, source string) error {
	if root == "" {
		return nil
	}
	// go-getter reads a checksum file given as "?checksum=file:<source>"
	// from anywhere, for remote sources too. Like the fetcher that replaces
	// go-getter in later releases, do not support that variant.
	if _, query, ok := strings.Cut(source, "?"); ok {
		values, _ := url.ParseQuery(query)
		if checksumType, _, _ := strings.Cut(values.Get("checksum"), ":"); checksumType == "file" {
			return fmt.Errorf(`invalid ?checksum= in %q: the "file:" checksum variant is not supported; provide an inline hash (e.g. sha256:<hex>)`, source)
		}
	}
	if strings.HasPrefix(source, ociURLPrefix) {
		return nil
	}
	absBase, err := filepath.Abs(base)
	if err != nil {
		return err
	}
	path, local, err := localSourcePath(source, absBase)
	if err != nil {
		return fmt.Errorf("retrieving file from %q: %w", source, err)
	}
	if !local {
		return nil
	}
	if CheckWithinRoot(root, path) != nil {
		return errInvalidSource(source)
	}
	// go-getter reads an absolute path as written, without cleaning it. The
	// check above treats "a/link/.." as "a", while the operating system
	// follows "link" and then goes to the parent of its target, which may be
	// outside the repository. Check the path as the operating system
	// resolves it too.
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || CheckWithinRoot(root, resolved) != nil {
		return errInvalidSource(source)
	}
	return nil
}

// localSourcePath reports whether go-getter, with the getters GetContent
// uses, reads source from the local filesystem. If so, it returns the local
// path, without the subdirectory ("//subdir"), which getContent checks.
func localSourcePath(source, pwd string) (path string, local bool, err error) {
	src, _ := getter.SourceDirSubdir(source)
	req := &getter.Request{Src: src, Pwd: pwd}
	for _, g := range getter.Getters {
		switch g.(type) {
		case *getter.GitGetter, *getter.FileGetter, *getter.HttpGetter:
		default:
			continue // not used by GetContent
		}
		ok, err := getter.Detect(req, g)
		if err != nil {
			return "", false, err
		}
		if !ok {
			continue
		}
		if _, isFile := g.(*getter.FileGetter); !isFile {
			return "", false, nil
		}
		u, err := url.Parse(req.Src)
		if err != nil {
			return "", false, err
		}
		path := u.Path
		if u.RawPath != "" {
			path = u.RawPath
		}
		return path, true, nil
	}
	return "", false, nil
}

// get performs the actual get operation, handling the mutex and environment variables for git-over-HTTPS operations.
func get(ctx context.Context, client Getter, req *getter.Request, auth Auth) error {
	if needsGitSSLEnvVars(req) {
		gitHTTPSCloneMutex.Lock()
		defer gitHTTPSCloneMutex.Unlock()
	}

	if auth.CABundle != nil {
		file, err := os.CreateTemp("", "cabundle-*")
		if err != nil {
			return err
		}
		defer func() {
			file.Close()
			os.Remove(file.Name()) //nolint:gosec // G703 false positive: path comes from os.CreateTemp, not user-controlled data
		}()

		if _, err := file.Write(auth.CABundle); err != nil {
			return err
		}

		os.Setenv("GIT_SSL_CAINFO", file.Name())
		defer os.Unsetenv("GIT_SSL_CAINFO")
	}

	if auth.InsecureSkipVerify {
		os.Setenv("GIT_SSL_NO_VERIFY", "true")
		defer os.Unsetenv("GIT_SSL_NO_VERIFY")
	}

	_, err := client.Get(ctx, req)
	return err
}

// needsGitSSLEnvVars checks whether the request will use git over HTTPS with custom TLS settings that require
// environment variables (and thus mutex protection).
func needsGitSSLEnvVars(req *getter.Request) bool {
	src := req.Src

	// Check for explicit git::https:// prefix
	if strings.HasPrefix(src, "git::https://") {
		return true
	}

	// Check for shorthand URLs that go-getter's {BitBucket,GitHub,GitLab}Detector will transform to git::https://
	// internally. The GitGetter.Detect() method strips the "git::" prefix when storing back to req.Src, so we need to
	// detect these patterns directly. These patterns match what go-getter's detectors recognize.
	if strings.HasPrefix(src, "github.com/") || strings.HasPrefix(src, "gitlab.com/") || strings.HasPrefix(src, "bitbucket.org/") {
		return true
	}

	return false
}

func newHttpGetter(auth Auth) *getter.HttpGetter {
	httpGetter := &getter.HttpGetter{
		Client: getHTTPClient(auth),
	}

	if auth.Username != "" && auth.Password != "" {
		header := http.Header{}
		header.Add("Authorization", "Basic "+basicAuth(auth.Username, auth.Password))
		httpGetter.Header = header
	}

	return httpGetter
}

func basicAuth(username, password string) string {
	auth := username + ":" + password
	return base64.StdEncoding.EncodeToString([]byte(auth))
}
