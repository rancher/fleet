package bundlereader

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/go-containerregistry/pkg/name"
	"helm.sh/helm/v4/pkg/downloader"
	helmgetter "helm.sh/helm/v4/pkg/getter"
	"helm.sh/helm/v4/pkg/registry"

	"github.com/rancher/fleet/internal/content"
	"github.com/rancher/fleet/internal/helmupdater"
	"github.com/rancher/fleet/internal/helmversion"
	"github.com/rancher/fleet/internal/httputils"
	fleet "github.com/rancher/fleet/pkg/apis/fleet.cattle.io/v1alpha1"
	orasauth "oras.land/oras-go/v2/registry/remote/auth"
)

const helmRepoURLRegexUIHint = "helmRepoURLRegex is empty, so Helm credentials were not forwarded; set spec.helmRepoURLRegex to allow credential forwarding"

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

// GetContent uses fetchToDir (and Helm for OCI) to read the files from directories and servers.
func GetContent(ctx context.Context, base, source, version string, auth Auth, disableDepsUpdate bool, ignoreApplyConfigs []string) (map[string][]byte, error) {
	return getContent(ctx, base, source, version, auth, disableDepsUpdate, ignoreApplyConfigs, "")
}

// getContent is GetContent with an optional checkoutRoot. If set, the local
// ("file://") dependencies Helm packages into a chart must stay within the
// checkout for content read in place from it, or within the fetched content
// otherwise, see checkLocalDependencies.
func getContent(ctx context.Context, base, source, version string, auth Auth, disableDepsUpdate bool, ignoreApplyConfigs []string, checkoutRoot string) (map[string][]byte, error) {
	temp, err := os.MkdirTemp("", "fleet")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(temp)

	orgSource := source

	// OCI registries are handled via Helm; the downloaded chart is then read locally.
	if strings.HasPrefix(source, ociURLPrefix) {
		// When version is both provided via argument and as part of the OCI URI, Helm's ChartDownloader will verify they match exactly
		// For versions with SemVer build metadata ("+suffix"), the tag will differ from the original version string, due to the "+" character not allowed in the URI
		// Helm replaces that with "_", so we need to account for that specific corner case here
		// Workaround: when OCI URLs include a digest, the chart uses it for retrieving instead of the tag
		//             providing the version makes helm validate it against the tag, but fails for versions with build metadata
		//             by validating ourselves then dropping the version, we skip that faulty validation.
		downloadVersion := version
		if tag, digest := getTagDigestFromOCIURL(source); digest != "" {
			if tag == "" || helmversion.FromTag(tag) == version {
				downloadVersion = ""
			}
		}

		source, err = downloadOCIChart(source, downloadVersion, temp, auth)
		if err != nil {
			return nil, fmt.Errorf("downloading OCI chart from %q: %w", redactURL(orgSource), err)
		}
	}

	temp = filepath.Join(temp, "content")

	base, err = filepath.Abs(base)
	if err != nil {
		return nil, err
	}

	if err := fetchToDir(ctx, temp, source, base, auth); err != nil {
		return nil, fmt.Errorf("retrieving file from %q: %w", redactURL(orgSource), err)
	}

	files := map[string][]byte{}

	// dereference link if possible
	// A local directory is linked rather than copied, and read in place.
	// Anything else, such as a download, an extracted archive or a copied
	// subdirectory, is a copy in temp.
	depRoot := temp
	if dest, err := os.Readlink(temp); err == nil {
		temp = dest
		depRoot = checkoutRoot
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

		// Symlinks are allowed as long as their fully-resolved target stays
		// within the bundle root. This permits legitimate intra-bundle symlinks
		// (e.g. a chart with values.yaml -> defaults.yaml, or symlinks created
		// by extractTar from a tar archive) while rejecting symlinks that point
		// outside (e.g. to /etc/passwd or ../../secret). filepath.EvalSymlinks
		// resolves the full chain, so chained escapes are also caught.
		if info.Type()&os.ModeSymlink != 0 {
			resolved, err := filepath.EvalSymlinks(path)
			if err != nil {
				return fmt.Errorf("GetContent: resolving symlink %q: %w", name, err)
			}
			if !pathWithinDir(filepath.Clean(temp), resolved) {
				return fmt.Errorf("GetContent: symlink %q: target escapes bundle directory", name)
			}
			// Target is within bundle; fall through to os.ReadFile which follows the link.
		}

		//nolint:gosec // G304: path is from WalkDir over a downloaded temp directory
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}

		files[name] = content
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to read %s relative to %s: %w", redactURL(orgSource), base, err)
	}

	return files, nil
}

func getTagDigestFromOCIURL(source string) (tag string, digest string) {
	source = strings.TrimPrefix(source, ociURLPrefix) // drop OCI scheme
	source, digest, _ = strings.CutLast(source, "@sha256:")
	if ref, err := name.NewTag(source, name.WithDefaultTag("")); err == nil {
		tag = ref.TagStr()
	}
	return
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
	httpClient := getHTTPClientForHelmRegistry(auth)
	authorizer := orasauth.Client{Client: httpClient}
	authorizer.SetUserAgent(httputils.UserAgent())

	clientOptions := []registry.ClientOption{
		registry.ClientOptCredentialsFile(filepath.Join(temp, "creds.json")),
		registry.ClientOptHTTPClient(httpClient),
		registry.ClientOptAuthorizer(authorizer),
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
	if requiresLogin {
		err = registryClient.Login(
			registryLoginHost(url),
			registry.LoginOptInsecure(auth.InsecureSkipVerify),
			registry.LoginOptBasicAuth(auth.Username, auth.Password),
		)
		if err != nil {
			return "", err
		}
	}

	getterOptions := []helmgetter.Option{
		helmgetter.WithUserAgent(httputils.UserAgent()),
	}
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
		err = registryClient.Logout(registryLoginHost(url))
		if err != nil {
			return "", err
		}
	}

	return saved, nil
}

// safeJoinSubDir joins base and sub, returning an error if sub is absolute or
// escapes base (e.g., due to ".." components).
func safeJoinSubDir(base, sub string) (string, error) {
	cleanSub := filepath.Clean(filepath.FromSlash(sub))
	if filepath.IsAbs(cleanSub) {
		return "", fmt.Errorf("subdir must be relative, got %q", sub)
	}
	if cleanSub == "." {
		return base, nil
	}
	joined := filepath.Join(base, cleanSub)
	rel, err := filepath.Rel(base, joined)
	if err != nil {
		return "", err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("subdir %q escapes base directory", sub)
	}
	return joined, nil
}

func pathWithinDir(base, path string) bool {
	rel, err := filepath.Rel(base, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

// ErrNotWithinRoot is returned by CheckWithinRoot for any path that does not
// resolve to an existing location inside the root directory.
var ErrNotWithinRoot = errors.New("path does not resolve to an existing location inside the repository directory")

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
// checkout root. It only names the source as written, redacted, so that it is
// the same whatever lies outside the root.
func errInvalidSource(source string) error {
	return fmt.Errorf("invalid source %q: %w", redactURL(source), ErrNotWithinRoot)
}

// checkLocalSource returns an error if source, resolved against base, is a
// local path that does not stay within root. Remote sources (git, HTTP, OCI)
// are not checked. An empty root disables the check.
func checkLocalSource(root, base, source string) error {
	if root == "" || strings.HasPrefix(source, ociURLPrefix) {
		return nil
	}
	absBase, err := filepath.Abs(base)
	if err != nil {
		return err
	}
	si, err := parseSource(source, absBase)
	if err != nil {
		return fmt.Errorf("retrieving file from %q: %w", redactURL(source), err)
	}
	if si.scheme != "local" {
		return nil
	}
	if CheckWithinRoot(root, si.rawURL) != nil {
		return errInvalidSource(source)
	}
	// A subdirectory of a local directory is read in place. One of a local
	// archive is taken from the extracted content, and safeJoinSubDir keeps
	// it there.
	if si.subDir != "" {
		if info, err := os.Stat(si.rawURL); err == nil && info.IsDir() {
			if CheckWithinRoot(root, filepath.Join(si.rawURL, si.subDir)) != nil {
				return errInvalidSource(source)
			}
		}
	}
	return nil
}

// fetchToDir resolves source (relative to pwd), downloads or copies it, and
// places the resulting files into dst.
func fetchToDir(ctx context.Context, dst, source, pwd string, auth Auth) error {
	si, err := parseSource(source, pwd)
	if err != nil {
		return err
	}

	// If there's a subdirectory, download into a temp directory then move the
	// subdirectory into dst.
	if si.subDir != "" {
		// For local directory sources, compose the subdir path directly without
		// a temp directory. fetchScheme would try os.Symlink(rawURL, td) which
		// fails because td already exists as a directory from os.MkdirTemp.
		if si.scheme == "local" {
			fi, err := os.Stat(si.rawURL)
			if err != nil {
				return err
			}
			if fi.IsDir() {
				src, err := safeJoinSubDir(si.rawURL, si.subDir)
				if err != nil {
					return fmt.Errorf("invalid subdir %q: %w", si.subDir, err)
				}
				if err := os.MkdirAll(dst, 0750); err != nil {
					return err
				}
				return copyDir(src, dst)
			}
			// Local file (e.g. an archive): fall through to the temp-dir path.
		}

		td, err := os.MkdirTemp("", "fleet-subdir")
		if err != nil {
			return err
		}
		defer os.RemoveAll(td)

		if err := fetchScheme(ctx, td, si.scheme, si.rawURL, auth); err != nil {
			return err
		}

		src, err := safeJoinSubDir(td, si.subDir)
		if err != nil {
			return fmt.Errorf("invalid subdir %q: %w", si.subDir, err)
		}
		if err := os.MkdirAll(dst, 0750); err != nil {
			return err
		}
		if err := copyDir(src, dst); err != nil {
			return fmt.Errorf("copying subdir %q: %w", si.subDir, err)
		}
		return nil
	}

	return fetchScheme(ctx, dst, si.scheme, si.rawURL, auth)
}

func fetchScheme(ctx context.Context, dst, scheme, rawURL string, auth Auth) error {
	switch scheme {
	case "git":
		return gitDownload(ctx, dst, rawURL, auth)
	case "http":
		return httpDownload(ctx, dst, rawURL, auth)
	case "local":
		fi, err := os.Stat(rawURL)
		if err != nil {
			return err
		}
		if fi.IsDir() {
			// Mirror go-getter's FileGetter behaviour: create a symlink at dst
			// pointing to rawURL so that WalkDir and helmupdater operate on the
			// original directory (with writes going back to the source).
			// GetContent's os.Readlink call then resolves dst to the source path.
			return os.Symlink(rawURL, dst)
		}
		// A single file (e.g. an OCI-downloaded .tgz chart) — extract into dst.
		if err := os.MkdirAll(dst, 0750); err != nil {
			return err
		}
		f, err := os.Open(rawURL)
		if err != nil {
			return err
		}
		defer f.Close()
		return extractResponse(dst, filepath.Base(rawURL), "", f)
	default:
		return fmt.Errorf("unsupported scheme %q", scheme)
	}
}

// copyDir recursively copies the content of src into dst.
func copyDir(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0750)
		}
		// Reject symlinks: following them could copy data from outside the
		// cloned tree if the repository contains malicious symlinks.
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("copyDir: symlink not supported: %s", path)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		//nolint:gosec // G304: path is derived from a go-git controlled temp directory
		srcFile, err := os.Open(path)
		if err != nil {
			return err
		}
		defer srcFile.Close()

		dstFile, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
		if err != nil {
			return err
		}
		defer dstFile.Close()
		_, err = io.Copy(dstFile, srcFile)
		return err
	})
}

// registryLoginHost returns the host, and port if any, to log in to for the
// OCI registry at u. IPv6 literals keep their brackets, e.g. "[fd00::5]:5000":
// joining u.Hostname() and u.Port() with a colon would yield "fd00::5:5000",
// which is not a valid registry host.
// A trailing colon from an empty port ("oci://host:/chart") is dropped: Helm
// matches login credentials against the request host exactly, and HTTP
// requests to "host:" are sent with host "host".
func registryLoginHost(u *url.URL) string {
	return strings.TrimSuffix(u.Host, ":")
}
