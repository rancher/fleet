package bundlereader

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/go-getter/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockGetter is a test double for the Getter interface that allows
// controlling timing to test synchronization behavior.
type mockGetter struct {
	inGet     chan struct{} // signals when Get is entered
	canFinish chan struct{} // signals when Get can return
}

func newMockGetter() *mockGetter {
	return &mockGetter{
		inGet:     make(chan struct{}, 1),
		canFinish: make(chan struct{}),
	}
}

func (g *mockGetter) Get(ctx context.Context, req *getter.Request) (*getter.GetResult, error) {
	g.inGet <- struct{}{} // signal that we're inside Get
	<-g.canFinish         // wait for permission to finish
	return &getter.GetResult{}, nil
}

func TestGetMutexForGitHTTPS(t *testing.T) {
	mg := newMockGetter()
	ctx := context.Background()

	// Auth with CABundle triggers mutex acquisition for git::https:// URLs
	auth := Auth{CABundle: []byte("test-ca-bundle")}

	// Request that will be detected as git::https://
	req := &getter.Request{Src: "git::https://example.com/repo.git"}

	var wg sync.WaitGroup
	wg.Add(2)

	// Start first call
	go func() {
		defer wg.Done()
		_ = get(ctx, mg, req, auth)
	}()

	// Wait for first call to enter Get (it now holds the mutex)
	<-mg.inGet

	// Start second call
	secondEntered := make(chan struct{})
	go func() {
		defer wg.Done()
		close(secondEntered) // signal that goroutine started
		_ = get(ctx, mg, req, auth)
	}()

	// Wait for second goroutine to start
	<-secondEntered

	// Give second goroutine time to potentially enter Get (if mutex wasn't working)
	time.Sleep(50 * time.Millisecond)

	// Verify second call hasn't entered Get yet (should be blocked on mutex)
	select {
	case <-mg.inGet:
		t.Fatal("second call entered Get while first still running - mutex not working!")
	default:
		// Good - second call is blocked as expected
	}

	// Let first call finish
	mg.canFinish <- struct{}{}

	// Now second call should enter Get
	select {
	case <-mg.inGet:
		// Good - second call entered after first finished
	case <-time.After(1 * time.Second):
		t.Fatal("second call never entered Get after first finished")
	}

	// Let second call finish
	mg.canFinish <- struct{}{}

	// Wait for both goroutines to complete
	wg.Wait()
}

func TestGetNoMutexForNonGitHTTPS(t *testing.T) {
	ctx := context.Background()

	// Auth without CABundle or InsecureSkipVerify - no mutex needed
	auth := Auth{}

	// Regular HTTP request (not git::https://)
	req := &getter.Request{Src: "https://example.com/file.tar.gz"}

	// Create two mock getters to track concurrent access
	var concurrentCalls int
	var mu sync.Mutex
	var maxConcurrent int

	concurrentGetter := &concurrencyTrackingGetter{
		onGet: func() {
			mu.Lock()
			concurrentCalls++
			if concurrentCalls > maxConcurrent {
				maxConcurrent = concurrentCalls
			}
			mu.Unlock()

			time.Sleep(50 * time.Millisecond)

			mu.Lock()
			concurrentCalls--
			mu.Unlock()
		},
	}

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		_ = get(ctx, concurrentGetter, req, auth)
	}()

	go func() {
		defer wg.Done()
		_ = get(ctx, concurrentGetter, req, auth)
	}()

	wg.Wait()

	// Without mutex protection, both calls should run concurrently
	assert.Equal(t, 2, maxConcurrent, "expected concurrent execution when mutex is not needed")
}

// concurrencyTrackingGetter tracks concurrent calls to Get
type concurrencyTrackingGetter struct {
	onGet func()
}

func (g *concurrencyTrackingGetter) Get(ctx context.Context, req *getter.Request) (*getter.GetResult, error) {
	if g.onGet != nil {
		g.onGet()
	}
	return &getter.GetResult{}, nil
}

func TestNeedsGitSSLEnvVars(t *testing.T) {
	tests := []struct {
		name     string
		src      string
		expected bool
	}{
		{
			name:     "git https needs env vars",
			src:      "git::https://github.com/example/repo.git",
			expected: true,
		},
		{
			name:     "regular https does not need env vars",
			src:      "https://example.com/file.tar.gz",
			expected: false,
		},
		{
			name:     "git ssh does not need env vars",
			src:      "git::ssh://git@github.com/example/repo.git",
			expected: false,
		},
		{
			name:     "github.com shorthand needs env vars",
			src:      "github.com/foo/bar",
			expected: true,
		},
		{
			name:     "gitlab.com shorthand needs env vars",
			src:      "gitlab.com/foo/bar",
			expected: true,
		},
		{
			name:     "bitbucket.org shorthand needs env vars",
			src:      "bitbucket.org/foo/bar",
			expected: true,
		},
		{
			name:     "unknown domain without protocol does not need env vars",
			src:      "example.com/foo/bar",
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &getter.Request{Src: tt.src}
			result := needsGitSSLEnvVars(req)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestMaybeAddHelmRepoURLRegexHint(t *testing.T) {
	t.Run("returns nil for nil error", func(t *testing.T) {
		got := maybeAddHelmRepoURLRegexHint(nil, directory{})
		require.NoError(t, got)
	})

	t.Run("adds hint when credentials were stripped for empty regex", func(t *testing.T) {
		err := errors.New("unauthorized")
		got := maybeAddHelmRepoURLRegexHint(err, directory{strippedCreds: true})
		require.Error(t, got)
		require.ErrorIs(t, got, err)
		assert.Contains(t, got.Error(), helmRepoURLRegexUIHint)
	})

	t.Run("keeps original error when marker is not set", func(t *testing.T) {
		err := errors.New("unauthorized")
		got := maybeAddHelmRepoURLRegexHint(err, directory{strippedCreds: false})
		assert.Equal(t, err, got)
	})

	t.Run("keeps context cancellation errors unchanged", func(t *testing.T) {
		got := maybeAddHelmRepoURLRegexHint(context.Canceled, directory{strippedCreds: true})
		assert.Equal(t, context.Canceled, got)
	})

	t.Run("keeps context deadline errors unchanged", func(t *testing.T) {
		got := maybeAddHelmRepoURLRegexHint(context.DeadlineExceeded, directory{strippedCreds: true})
		assert.Equal(t, context.DeadlineExceeded, got)
	})
}

func TestCheckWithinRoot(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "repo")
	outside := filepath.Join(tmp, "outside")
	require.NoError(t, os.MkdirAll(filepath.Join(root, "app"), 0o750))
	require.NoError(t, os.MkdirAll(outside, 0o750))
	// Symlinks committed to the repository, pointing out of it, to an
	// existing and to a missing location.
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "evil")))
	require.NoError(t, os.Symlink(filepath.Join(outside, "missing"), filepath.Join(root, "evil-missing")))
	// A symlink staying inside the repository.
	require.NoError(t, os.Symlink(filepath.Join(root, "app"), filepath.Join(root, "alias")))
	// The root itself reached through a symlink.
	rootLink := filepath.Join(tmp, "repo-link")
	require.NoError(t, os.Symlink(root, rootLink))

	tests := []struct {
		name    string
		root    string
		path    string
		wantErr bool
	}{
		{name: "root itself", root: root, path: root},
		{name: "subdirectory", root: root, path: filepath.Join(root, "app")},
		{name: "symlink inside root", root: root, path: filepath.Join(root, "alias")},
		{name: "root through symlink", root: rootLink, path: filepath.Join(rootLink, "app")},
		{name: "dotdot escape", root: root, path: filepath.Join(root, "..", "outside"), wantErr: true},
		{name: "absolute outside", root: root, path: outside, wantErr: true},
		{name: "symlink to existing outside", root: root, path: filepath.Join(root, "evil"), wantErr: true},
		{name: "symlink to missing outside", root: root, path: filepath.Join(root, "evil-missing"), wantErr: true},
		{name: "missing path outside", root: root, path: filepath.Join(outside, "missing"), wantErr: true},
		{name: "missing path inside", root: root, path: filepath.Join(root, "missing"), wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckWithinRoot(tc.root, tc.path)
			if !tc.wantErr {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrNotWithinRoot)
			// The error must not reveal anything about what lies outside.
			assert.Equal(t, fmt.Sprintf("%q: %v", tc.path, ErrNotWithinRoot), err.Error())
		})
	}

	t.Run("relative paths resolve against the working directory", func(t *testing.T) {
		t.Chdir(root)
		require.NoError(t, CheckWithinRoot(root, "app"))
		require.ErrorIs(t, CheckWithinRoot(root, "../outside"), ErrNotWithinRoot)
	})
}

func TestCheckLocalSource(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "repo")
	outside := filepath.Join(tmp, "outside")
	base := filepath.Join(root, "bundle")
	require.NoError(t, os.MkdirAll(filepath.Join(base, "chart"), 0o750))
	require.NoError(t, os.MkdirAll(outside, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(base, "pkg.tgz"), nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "pkg.tgz"), nil, 0o600))
	// A symlink to a directory inside the root, and one to outside.
	require.NoError(t, os.Symlink(filepath.Join(base, "chart"), filepath.Join(root, "alias")))
	require.NoError(t, os.Symlink(outside, filepath.Join(base, "evil")))

	tests := []struct {
		name    string
		root    string
		source  string
		wantErr bool
	}{
		{name: "no root disables the check", root: "", source: outside},
		{name: "relative local source", root: root, source: "chart"},
		{name: "absolute local source inside", root: root, source: filepath.Join(base, "chart")},
		{name: "symlink inside the root", root: root, source: filepath.Join(root, "alias")},
		{name: "absolute local source outside", root: root, source: outside, wantErr: true},
		{name: "relative local source escaping", root: root, source: "../../outside", wantErr: true},
		{name: "symlink to outside", root: root, source: "evil", wantErr: true},
		{name: "subdirectory inside", root: root, source: base + "//chart"},
		{name: "local archive with a subdirectory", root: root, source: filepath.Join(base, "pkg.tgz") + "//chart"},
		{name: "local archive outside", root: root, source: filepath.Join(outside, "pkg.tgz") + "//chart", wantErr: true},
		{name: "file:: prefix", root: root, source: "file::" + outside, wantErr: true},
		{name: "file:// URL", root: root, source: "file://" + outside, wantErr: true},
		// Remote sources are not checked.
		{name: "http source", root: root, source: "https://example.com/chart.tgz"},
		{name: "git source", root: root, source: "git::https://example.com/repo.git//chart"},
		{name: "oci source", root: root, source: "oci://example.com/chart"},
		{name: "git shorthand source", root: root, source: "github.com/a/b"},
		{name: "inline checksum", root: root, source: "https://example.com/chart.tgz?checksum=sha256:abcd"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := checkLocalSource(tc.root, base, tc.source)
			if !tc.wantErr {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrNotWithinRoot)
			// The error names the source as written, and nothing else.
			assert.Equal(t, fmt.Sprintf("invalid source %q: %v", tc.source, ErrNotWithinRoot), err.Error())
		})
	}

	// go-getter would read a checksum file from anywhere. As in later
	// releases, the "file:" variant is not supported.
	t.Run("checksum files are not supported", func(t *testing.T) {
		for _, source := range []string{
			"chart?checksum=file:./SHA256SUMS",
			"https://example.com/chart.tgz?checksum=file:" + filepath.Join(outside, "SHA256SUMS"),
			"git::https://example.com/repo.git//chart?ref=v1&checksum=file:" + filepath.Join(outside, "SHA256SUMS"),
		} {
			err := checkLocalSource(root, base, source)
			require.ErrorContains(t, err, `the "file:" checksum variant is not supported`, source)
		}
		require.NoError(t, checkLocalSource("", base, "chart?checksum=file:./SHA256SUMS"), "no root disables the check")
	})
}

// go-getter reads an absolute local source as written. Through "link/..",
// the operating system follows the link and goes to the parent of its target,
// so such a source is rejected if that leaves the root.
func TestCheckLocalSourceAbsoluteThroughSymlinkParent(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "repo")
	outside := filepath.Join(tmp, "outside")
	base := filepath.Join(root, "app")
	require.NoError(t, os.MkdirAll(filepath.Join(outside, "anchor"), 0o750))
	require.NoError(t, os.MkdirAll(filepath.Join(outside, "secretdir"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secretdir", "hidden-name.yaml"), []byte("a: b"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "secretdir"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(root, "secretdir", "inside.yaml"), []byte("c: d"), 0o600))
	require.NoError(t, os.MkdirAll(base, 0o750))
	require.NoError(t, os.Symlink(filepath.Join(outside, "anchor"), filepath.Join(root, "evil")))
	require.NoError(t, os.Symlink(filepath.Join(root, "app"), filepath.Join(root, "alias")))

	source := root + "/evil/../secretdir"
	err := checkLocalSource(root, base, source)
	require.ErrorIs(t, err, ErrNotWithinRoot)
	assert.Equal(t, fmt.Sprintf("invalid source %q: %v", source, ErrNotWithinRoot), err.Error())

	// Through a link staying inside the root, the source is accepted.
	require.NoError(t, checkLocalSource(root, base, root+"/alias/../secretdir"))
}

// With a checkout root, a symlinked file in a bundle read in place must
// resolve within the checkout.
func TestGetContentCheckoutRootSymlinkedFiles(t *testing.T) {
	const secret = "SECRET-VALUE"
	tmp := t.TempDir()
	root := filepath.Join(tmp, "repo")
	outside := filepath.Join(tmp, "outside")
	require.NoError(t, os.MkdirAll(outside, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "token"), []byte(secret), 0o600))
	inside := filepath.Join(root, "inside")
	require.NoError(t, os.MkdirAll(inside, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(root, "shared.yaml"), []byte("a: b"), 0o600))
	require.NoError(t, os.Symlink(filepath.Join(root, "shared.yaml"), filepath.Join(inside, "cm.yaml")))
	leaky := filepath.Join(root, "leaky")
	require.NoError(t, os.MkdirAll(leaky, 0o750))
	require.NoError(t, os.Symlink(filepath.Join(outside, "token"), filepath.Join(leaky, "token.yaml")))

	files, err := getContent(t.Context(), inside, ".", "", Auth{}, true, nil, root)
	require.NoError(t, err)
	assert.Equal(t, "a: b", string(files["cm.yaml"]))

	_, err = getContent(t.Context(), leaky, ".", "", Auth{}, true, nil, root)
	require.ErrorIs(t, err, ErrNotWithinRoot)
	assert.NotContains(t, err.Error(), secret)

	// Without a checkout root, the behaviour is unchanged.
	files, err = getContent(t.Context(), leaky, ".", "", Auth{}, true, nil, "")
	require.NoError(t, err)
	assert.Equal(t, secret, string(files["token.yaml"]))

	// The same applies to a subdirectory.
	files, err = getContent(t.Context(), root, ".//inside", "", Auth{}, true, nil, root)
	require.NoError(t, err)
	assert.Equal(t, "a: b", string(files["cm.yaml"]))
	_, err = getContent(t.Context(), root, ".//leaky", "", Auth{}, true, nil, root)
	require.ErrorIs(t, err, ErrNotWithinRoot)
}

// TestGetContentCheckoutRootSubdir checks that, with a checkout root, a
// requested subdirectory ("//subdir") must resolve within the fetched
// content, or within the checkout for content read in place from it. go-getter
// would follow a symlink at the subdirectory itself when copying it.
func TestGetContentCheckoutRootSubdir(t *testing.T) {
	const secret = "SECRET-VALUE"
	tmp := t.TempDir()
	root := filepath.Join(tmp, "repo")
	outside := filepath.Join(tmp, "outside")
	require.NoError(t, os.MkdirAll(outside, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "token"), []byte(secret), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "inside"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(root, "inside", "cm.yaml"), []byte("a: b"), 0o600))
	// A directory named like a glob matching the symlink below.
	require.NoError(t, os.MkdirAll(filepath.Join(root, "[l]ink"), 0o750))
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "link")))
	require.NoError(t, os.Symlink(filepath.Join(root, "inside"), filepath.Join(root, "alias")))

	read := func(t *testing.T, base, source, checkoutRoot string) (map[string][]byte, error) {
		t.Helper()
		files, err := getContent(t.Context(), base, source, "", Auth{}, true, nil, checkoutRoot)
		if err != nil {
			assert.NotContains(t, err.Error(), secret)
		}
		for name, data := range files {
			assert.NotContains(t, string(data), secret, "file %s", name)
		}
		return files, err
	}

	for name, source := range map[string]string{
		"symlink to outside":         ".//link",
		"glob matching that symlink": ".//[l]ink",
		"escaping":                   ".//../outside",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := read(t, root, source, root)
			require.ErrorIs(t, err, ErrNotWithinRoot)
		})
	}

	t.Run("symlink inside the checkout", func(t *testing.T) {
		files, err := read(t, root, ".//alias", root)
		require.NoError(t, err)
		assert.Equal(t, "a: b", string(files["cm.yaml"]))
	})

	t.Run("glob", func(t *testing.T) {
		files, err := read(t, root, ".//ins*", root)
		require.NoError(t, err)
		assert.Equal(t, "a: b", string(files["cm.yaml"]))
	})

	t.Run("git repository with a symlinked subdirectory", func(t *testing.T) {
		if _, err := exec.LookPath("git"); err != nil {
			t.Skip("git not available")
		}
		repo := filepath.Join(tmp, "gitrepo")
		require.NoError(t, os.MkdirAll(repo, 0o750))
		require.NoError(t, os.Symlink(outside, filepath.Join(repo, "link")))
		for _, args := range [][]string{
			{"init", "-q"},
			{"add", "link"},
			{"-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-q", "-m", "link"},
		} {
			cmd := exec.CommandContext(t.Context(), "git", args...)
			cmd.Dir = repo
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, string(out))
		}
		_, err := read(t, root, "git::file://"+repo+"//link", root)
		require.ErrorIs(t, err, ErrNotWithinRoot)
	})

	t.Run("without a checkout root, go-getter handles the subdirectory", func(t *testing.T) {
		files, err := getContent(t.Context(), root, ".//inside", "", Auth{}, true, nil, "")
		require.NoError(t, err)
		assert.Equal(t, "a: b", string(files["cm.yaml"]))
	})
}

func TestCheckTreeWithinRoot(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "repo")
	outside := filepath.Join(tmp, "outside")
	require.NoError(t, os.MkdirAll(outside, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret"), []byte("x"), 0o600))
	mkdir := func(dir string) string {
		require.NoError(t, os.MkdirAll(dir, 0o750))
		return dir
	}

	clean := mkdir(filepath.Join(root, "clean", "templates"))
	require.NoError(t, os.WriteFile(filepath.Join(clean, "cm.yaml"), nil, 0o600))
	// A symlink to a directory inside the root, and a loop back to the tree.
	inside := mkdir(filepath.Join(root, "inside"))
	require.NoError(t, os.Symlink(filepath.Join(root, "clean"), filepath.Join(inside, "link")))
	require.NoError(t, os.Symlink(inside, filepath.Join(inside, "loop")))
	// A symlink to a file outside, two levels down.
	fileLink := mkdir(filepath.Join(root, "file-link", "a", "b"))
	require.NoError(t, os.Symlink(filepath.Join(outside, "secret"), filepath.Join(fileLink, "secret")))
	// A directory symlink inside the root leading to a symlink outside.
	chained := mkdir(filepath.Join(root, "chained"))
	via := mkdir(filepath.Join(root, "via"))
	require.NoError(t, os.Symlink(outside, filepath.Join(via, "out")))
	require.NoError(t, os.Symlink(via, filepath.Join(chained, "via")))
	// A dangling symlink.
	dangling := mkdir(filepath.Join(root, "dangling"))
	require.NoError(t, os.Symlink(filepath.Join(root, "missing"), filepath.Join(dangling, "missing")))

	tests := []struct {
		dir     string
		wantErr bool
	}{
		{dir: filepath.Join(root, "clean")},
		{dir: inside},
		{dir: outside, wantErr: true},
		{dir: filepath.Join(root, "file-link"), wantErr: true},
		{dir: chained, wantErr: true},
		{dir: dangling, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(filepath.Base(tc.dir), func(t *testing.T) {
			err := checkTreeWithinRoot(root, tc.dir)
			if tc.wantErr {
				require.ErrorIs(t, err, ErrNotWithinRoot)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// TestLoadDirectoryLocalDependencies checks that, with a checkout root set,
// the local ("file://") dependencies Helm packages into a chart must stay
// within the checkout for a chart read in place from it, and within the
// fetched content for a downloaded, extracted or copied chart.
func TestLoadDirectoryLocalDependencies(t *testing.T) {
	const secret = "SECRET-VALUE"
	tmp := t.TempDir()
	root := filepath.Join(tmp, "repo")
	outside := filepath.Join(tmp, "outside")
	write := func(path string, data []byte) {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
		require.NoError(t, os.WriteFile(path, data, 0o600))
	}
	chartYAML := func(repository string) string {
		return "apiVersion: v2\nname: app\nversion: 1.0.0\ndependencies:\n- name: common\n  version: 1.0.0\n  repository: " + repository + "\n"
	}
	const commonYAML = "apiVersion: v2\nname: common\nversion: 1.0.0\n"
	tgz := func(files map[string]string) []byte {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		for name, data := range files {
			require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(data)), Typeflag: tar.TypeReg}))
			_, err := tw.Write([]byte(data))
			require.NoError(t, err)
		}
		require.NoError(t, tw.Close())
		require.NoError(t, gz.Close())
		return buf.Bytes()
	}
	serve := func(files map[string]string) string {
		data := tgz(files)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(data)
		}))
		t.Cleanup(srv.Close)
		return srv.URL + "/app-1.0.0.tgz"
	}

	// A chart-shaped directory outside the checkout.
	write(filepath.Join(outside, "Chart.yaml"), []byte(commonYAML))
	write(filepath.Join(outside, "templates", "secret.txt"), []byte(secret))
	traversal := "file://../../../../../../../../.." + outside

	// Charts read in place from the checkout.
	write(filepath.Join(root, "common", "Chart.yaml"), []byte(commonYAML))
	write(filepath.Join(root, "in-place", "Chart.yaml"), []byte(chartYAML("file://../common")))
	write(filepath.Join(root, "in-place-outside", "Chart.yaml"), []byte(chartYAML("file://"+outside)))
	// Charts copied or extracted from the checkout.
	write(filepath.Join(root, "vendored.tgz"), tgz(map[string]string{
		"app/Chart.yaml":               chartYAML("file://./charts/common"),
		"app/charts/common/Chart.yaml": commonYAML,
	}))
	write(filepath.Join(root, "archive-outside.tgz"), tgz(map[string]string{"app/Chart.yaml": chartYAML("file://" + outside)}))
	write(filepath.Join(root, "src", "sub", "Chart.yaml"), []byte(chartYAML("file://../common")))
	write(filepath.Join(root, "src", "sub", "charts", "common", "Chart.yaml"), []byte(commonYAML))

	tests := []struct {
		name    string
		base    string
		source  string
		wantErr bool
		want    string // resource expected in the bundle
	}{
		{name: "in place, dependency in the checkout", base: filepath.Join(root, "in-place"), source: ".", want: "charts/common-1.0.0.tgz"},
		{name: "in place, dependency outside", base: filepath.Join(root, "in-place-outside"), source: ".", wantErr: true},
		{name: "downloaded, vendored ./charts dependency", base: root,
			source: serve(map[string]string{"app/Chart.yaml": chartYAML("file://./charts/common"), "app/charts/common/Chart.yaml": commonYAML}),
			want:   "app/charts/common/Chart.yaml"},
		{name: "downloaded, vendored ../ dependency", base: root,
			source: serve(map[string]string{"app/Chart.yaml": chartYAML("file://../common"), "app/charts/common/Chart.yaml": commonYAML}),
			want:   "app/charts/common/Chart.yaml"},
		{name: "downloaded, dependency in the download", base: root,
			source: serve(map[string]string{"app/Chart.yaml": chartYAML("file://../common"), "common/Chart.yaml": commonYAML}),
			want:   "app/charts/common-1.0.0.tgz"},
		{name: "downloaded, absolute dependency outside", base: root,
			source: serve(map[string]string{"app/Chart.yaml": chartYAML("file://" + outside)}), wantErr: true},
		{name: "downloaded, dependency climbing outside", base: root,
			source: serve(map[string]string{"app/Chart.yaml": chartYAML(traversal)}), wantErr: true},
		{name: "local archive, vendored dependency", base: root, source: "./vendored.tgz", want: "app/charts/common/Chart.yaml"},
		{name: "local archive subdirectory, vendored dependency", base: root, source: "./vendored.tgz//app", want: "charts/common/Chart.yaml"},
		{name: "local archive, dependency outside", base: root, source: "./archive-outside.tgz", wantErr: true},
		{name: "copied subdirectory, vendored dependency", base: root, source: "./src//sub", want: "charts/common/Chart.yaml"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resources, err := loadDirectory(t.Context(), loadOpts{checkoutRoot: root}, directory{base: tc.base, source: tc.source})
			if tc.wantErr {
				require.ErrorIs(t, err, ErrNotWithinRoot)
				assert.NotContains(t, err.Error(), secret)
				return
			}
			require.NoError(t, err)
			var names []string
			for _, r := range resources {
				names = append(names, r.Name)
			}
			assert.Contains(t, names, tc.want)
		})
	}
}

// TestGetContentCheckoutRootLinkDotDot checks that a local source through
// "link/.." is read from the directory it resolves to. Walking the path as
// written would list one directory and read files from another, here a
// symlink to a file outside the checkout.
func TestGetContentCheckoutRootLinkDotDot(t *testing.T) {
	const secret = "SECRET-VALUE"
	tmp := t.TempDir()
	root := filepath.Join(tmp, "repo")
	outside := filepath.Join(tmp, "outside")
	for _, dir := range []string{filepath.Join(root, "a", "d"), filepath.Join(root, "b", "c"), filepath.Join(root, "b", "d"), outside} {
		require.NoError(t, os.MkdirAll(dir, 0o750))
	}
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret"), []byte(secret), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "b", "d", "x.yaml"), []byte("inside"), 0o600))
	require.NoError(t, os.Symlink(filepath.Join(root, "b", "c"), filepath.Join(root, "a", "link")))
	require.NoError(t, os.Symlink(filepath.Join(outside, "secret"), filepath.Join(root, "a", "d", "x.yaml")))

	for _, source := range []string{
		filepath.Join(root, "a", "link") + "/../d",
		"file://" + filepath.Join(root, "a", "link") + "/../d",
	} {
		t.Run(source, func(t *testing.T) {
			resources, err := loadDirectory(t.Context(), loadOpts{checkoutRoot: root, disableDepsUpdate: true}, directory{base: root, source: source})
			require.NoError(t, err)
			require.Len(t, resources, 1)
			assert.Equal(t, "x.yaml", resources[0].Name)
			assert.Equal(t, "inside", resources[0].Content)
		})
	}
}

// TestGetContentCheckoutRootXTerraformGet checks that, with a checkout root,
// an HTTP source cannot redirect go-getter to a local directory outside the
// checkout through an X-Terraform-Get header or a terraform-get meta tag.
func TestGetContentCheckoutRootXTerraformGet(t *testing.T) {
	const secret = "SECRET-VALUE"
	tmp := t.TempDir()
	root := filepath.Join(tmp, "repo")
	outside := filepath.Join(tmp, "outside")
	require.NoError(t, os.MkdirAll(root, 0o750))
	require.NoError(t, os.MkdirAll(filepath.Join(outside, "sub"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret"), []byte(secret), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "sub", "secret"), []byte(secret), 0o600))

	tests := map[string]http.HandlerFunc{
		"header": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Terraform-Get", outside)
		},
		"header with subdirectory": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Terraform-Get", outside+"//sub")
		},
		"meta tag": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`<html><head><meta name="terraform-get" content="` + outside + `"></head></html>`))
		},
	}
	for name, handler := range tests {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(handler)
			t.Cleanup(srv.Close)

			resources, err := loadDirectory(t.Context(), loadOpts{checkoutRoot: root, disableDepsUpdate: true}, directory{base: root, source: srv.URL + "/chart"})
			if err != nil {
				assert.NotContains(t, err.Error(), secret)
			}
			for _, r := range resources {
				assert.NotContains(t, r.Content, secret, "resource %s", r.Name)
			}
		})
	}
}
