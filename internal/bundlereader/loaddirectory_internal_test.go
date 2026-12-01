package bundlereader

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMaybeAddHelmRepoURLRegexHint(t *testing.T) {
	t.Run("adds hint when credentials were stripped for empty regex", func(t *testing.T) {
		err := errors.New("unauthorized")
		got := maybeAddHelmRepoURLRegexHint(err, directory{strippedCreds: true})
		require.Error(t, got)
		require.ErrorIs(t, got, err)
		assert.Contains(t, got.Error(), helmRepoURLRegexUIHint)
	})

	t.Run("returns nil for nil error", func(t *testing.T) {
		got := maybeAddHelmRepoURLRegexHint(nil, directory{strippedCreds: true})
		assert.NoError(t, got)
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

func TestSplitForcedScheme(t *testing.T) {
	tests := []struct {
		name         string
		src          string
		wantScheme   string
		wantStripped string
	}{
		{"git:: prefix", "git::https://example.com/repo.git", "git", "https://example.com/repo.git"},
		{"ssh:: prefix", "ssh::git@example.com:org/repo", "ssh", "git@example.com:org/repo"},
		{"http:: prefix", "http::http://example.com/file.tar.gz", "http", "http://example.com/file.tar.gz"},
		{"no prefix", "https://example.com/repo.git", "", "https://example.com/repo.git"},
		{"local path", "/some/local/path", "", "/some/local/path"},
		{"unknown prefix is ignored", "foo::https://example.com", "", "foo::https://example.com"},
		{"no double colons", "https://example.com/repo", "", "https://example.com/repo"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme, stripped := splitForcedScheme(tt.src)
			assert.Equal(t, tt.wantScheme, scheme)
			assert.Equal(t, tt.wantStripped, stripped)
		})
	}
}

func TestSplitSubdir(t *testing.T) {
	tests := []struct {
		name       string
		src        string
		wantBase   string
		wantSubdir string
	}{
		{
			name:       "no subdir",
			src:        "https://host/repo.git",
			wantBase:   "https://host/repo.git",
			wantSubdir: "",
		},
		{
			name:       "subdir without query string",
			src:        "https://host/repo.git//path/to/dir",
			wantBase:   "https://host/repo.git",
			wantSubdir: "path/to/dir",
		},
		{
			name:       "subdir with query string on subdir part",
			src:        "https://host/repo.git//subdir?ref=main",
			wantBase:   "https://host/repo.git?ref=main",
			wantSubdir: "subdir",
		},
		{
			name:       "no subdir but has query string",
			src:        "https://host/repo?ref=main",
			wantBase:   "https://host/repo?ref=main",
			wantSubdir: "",
		},
		{
			name:       "git:: prefix stripped, subdir present",
			src:        "https://host/repo//charts",
			wantBase:   "https://host/repo",
			wantSubdir: "charts",
		},
		{
			name:       "scheme separator does not count as subdir marker",
			src:        "ssh://git@host/repo",
			wantBase:   "ssh://git@host/repo",
			wantSubdir: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base, subdir := splitSubdir(tt.src)
			assert.Equal(t, tt.wantBase, base, "base URL")
			assert.Equal(t, tt.wantSubdir, subdir, "subdir")
		})
	}
}

func TestParseSource_ForcedGetters(t *testing.T) {
	tests := []struct {
		name       string
		src        string
		wantScheme string
		wantURL    string
	}{
		{
			name:       "git::https URL resolves to git scheme",
			src:        "git::https://example.com/repo.git",
			wantScheme: "git",
			wantURL:    "https://example.com/repo.git",
		},
		{
			name:       "git::ssh URL resolves to git scheme",
			src:        "git::ssh://git@example.com/repo.git",
			wantScheme: "git",
			wantURL:    "ssh://git@example.com/repo.git",
		},
		{
			name:       "ssh::ssh URL resolves to git scheme",
			src:        "ssh::ssh://git@example.com/repo.git",
			wantScheme: "git",
			wantURL:    "ssh://git@example.com/repo.git",
		},
		{
			name:       "http:: prefix resolves to http scheme",
			src:        "http::https://example.com/file.tar.gz",
			wantScheme: "http",
			wantURL:    "https://example.com/file.tar.gz",
		},
		{
			name:       "git:: with SCP-style SSH normalizes to ssh:// URL",
			src:        "git::git@github.com:org/repo",
			wantScheme: "git",
			wantURL:    "ssh://git@github.com/org/repo",
		},
		{
			name:       "ssh:: with non-git user normalizes to ssh:// URL",
			src:        "ssh::alice@example.com:org/repo",
			wantScheme: "git",
			wantURL:    "ssh://alice@example.com/org/repo",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseSource(tt.src, "")
			require.NoError(t, err)
			assert.Equal(t, tt.wantScheme, got.scheme)
			assert.Equal(t, tt.wantURL, got.rawURL)
		})
	}
}

func TestParseSource_SchemeURLs(t *testing.T) {
	tests := []struct {
		name       string
		src        string
		wantScheme string
	}{
		{"ssh:// scheme is git", "ssh://git@example.com/repo.git", "git"},
		{"git:// scheme is git", "git://example.com/repo.git", "git"},
		{"https:// scheme without forced is http", "https://example.com/file.tar.gz", "http"},
		{"http:// scheme is http", "http://example.com/file.tar.gz", "http"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseSource(tt.src, "")
			require.NoError(t, err)
			assert.Equal(t, tt.wantScheme, got.scheme)
		})
	}
}

func TestParseSource_Shorthands(t *testing.T) {
	tests := []struct {
		name       string
		src        string
		wantScheme string
		wantOK     bool
	}{
		{
			name:       "github.com shorthand is git",
			src:        "github.com/foo/bar",
			wantScheme: "git",
			wantOK:     true,
		},
		{
			name:       "gitlab.com shorthand is git",
			src:        "gitlab.com/foo/bar",
			wantScheme: "git",
			wantOK:     true,
		},
		{
			name:       "bitbucket.org shorthand is git",
			src:        "bitbucket.org/foo/bar",
			wantScheme: "git",
			wantOK:     true,
		},
		{
			name:       "SCP SSH shorthand is git",
			src:        "git@example.com:org/repo",
			wantScheme: "git",
			wantOK:     true,
		},
		{
			name:       "SCP SSH shorthand with non-git user is git",
			src:        "alice@example.com:org/repo",
			wantScheme: "git",
			wantOK:     true,
		},
		{
			name:       "unknown host falls back to local",
			src:        "example.com/foo/bar",
			wantScheme: "local",
			wantOK:     false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseSource(tt.src, "")
			require.NoError(t, err)
			assert.Equal(t, tt.wantScheme, got.scheme)
			if tt.wantOK {
				assert.NotEmpty(t, got.rawURL)
			}
		})
	}
}

func TestParseSource_SubdirExtraction(t *testing.T) {
	tests := []struct {
		name       string
		src        string
		wantSubdir string
		wantURL    string
	}{
		{
			name:       "git::https with //subdir",
			src:        "git::https://host/repo.git//charts",
			wantSubdir: "charts",
			wantURL:    "https://host/repo.git",
		},
		{
			name:       "git::https with //subdir and ?ref=",
			src:        "git::https://host/repo.git//charts?ref=main",
			wantSubdir: "charts",
			wantURL:    "https://host/repo.git?ref=main",
		},
		{
			name:       "github.com shorthand with subpath becomes subdir",
			src:        "github.com/foo/bar/deploy",
			wantSubdir: "deploy",
		},
		{
			name:       "no subdir",
			src:        "git::https://host/repo.git",
			wantSubdir: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseSource(tt.src, "")
			require.NoError(t, err)
			assert.Equal(t, tt.wantSubdir, got.subDir, "subdir")
			if tt.wantURL != "" {
				assert.Equal(t, tt.wantURL, got.rawURL, "rawURL")
			}
		})
	}
}

func TestParseSource_EmptySource(t *testing.T) {
	got, err := parseSource("", "/my/pwd")
	require.NoError(t, err)
	assert.Equal(t, "local", got.scheme)
	assert.Equal(t, "/my/pwd", got.rawURL)
}

func TestParseSource_LocalRelativePaths(t *testing.T) {
	tests := []struct {
		name    string
		src     string
		pwd     string
		wantURL string
	}{
		{"dot resolves to pwd", ".", "/my/pwd", "/my/pwd"},
		{"relative path joined with pwd", "charts", "/my/pwd", "/my/pwd/charts"},
		{"absolute path unchanged", "/abs/path", "/my/pwd", "/abs/path"},
		{"absolute path is cleaned", "/abs/link/../path/", "/my/pwd", "/abs/path"},
		{"empty pwd leaves relative as-is", "charts", "", "charts"},
		{"empty pwd cleans relative", "./link/../charts", "", "charts"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseSource(tt.src, tt.pwd)
			require.NoError(t, err)
			assert.Equal(t, "local", got.scheme)
			assert.Equal(t, tt.wantURL, got.rawURL)
		})
	}
}

func TestSafeJoinSubDir(t *testing.T) {
	tests := []struct {
		name    string
		base    string
		sub     string
		want    string
		wantErr bool
	}{
		{"normal subdir", "/base", "charts", "/base/charts", false},
		{"nested subdir", "/base", "a/b/c", "/base/a/b/c", false},
		{"dot returns base", "/base", ".", "/base", false},
		{"absolute path rejected", "/base", "/etc/passwd", "", true},
		{"single traversal rejected", "/base", "../etc", "", true},
		{"deep traversal rejected", "/base", "charts/../../etc", "", true},
		{"traversal in nested path", "/base", "a/../../../etc", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := safeJoinSubDir(tt.base, tt.sub)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestSafeJoin(t *testing.T) {
	tests := []struct {
		name    string
		base    string
		input   string
		want    string
		wantErr bool
	}{
		{"plain file", "/base", "file.txt", "/base/file.txt", false},
		{"nested path", "/base", "sub/dir/file.txt", "/base/sub/dir/file.txt", false},
		// Traversal attempts are neutralised by prepending "/" before filepath.Clean,
		// placing the result safely inside base rather than rejecting it.
		{"path traversal sanitised", "/base", "../etc/passwd", "/base/etc/passwd", false},
		{"deep traversal sanitised", "/base", "sub/../../etc/passwd", "/base/etc/passwd", false},
		// An absolute path inside an archive is rewritten safely within base.
		{"absolute treated as relative", "/base", "/etc/passwd", "/base/etc/passwd", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := safeJoin(tt.base, tt.input)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

func TestExtractQueryParams(t *testing.T) {
	keyBytes := []byte("fake-ssh-key")
	keyB64 := base64.RawURLEncoding.EncodeToString(keyBytes)

	tests := []struct {
		name         string
		rawURL       string
		wantRef      string
		wantKey      []byte
		wantDepth    int
		wantErr      bool
		wantRawQuery string // if non-empty, u.RawQuery must equal this after extraction
	}{
		{
			name:    "no params",
			rawURL:  "https://host/repo.git",
			wantRef: "",
		},
		{
			name:    "ref only",
			rawURL:  "https://host/repo.git?ref=main",
			wantRef: "main",
		},
		{
			name:      "depth only",
			rawURL:    "https://host/repo.git?depth=5",
			wantDepth: 5,
		},
		{
			name:    "sshkey only",
			rawURL:  "https://host/repo.git?sshkey=" + keyB64,
			wantKey: keyBytes,
		},
		{
			name:      "all params",
			rawURL:    "https://host/repo.git?ref=v1.0&depth=3&sshkey=" + keyB64,
			wantRef:   "v1.0",
			wantDepth: 3,
			wantKey:   keyBytes,
		},
		{
			name:    "invalid sshkey base64 returns error",
			rawURL:  "https://host/repo.git?sshkey=!!!invalid!!!",
			wantErr: true,
		},
		{
			// Non-Fleet params must survive with their original encoding and
			// ordering; url.Values.Encode() would reorder and re-encode them.
			name:         "non-Fleet params preserve original encoding and ordering",
			rawURL:       "https://host/repo.git?token=ab+cd%2Fef&ref=main&extra=1%202",
			wantRef:      "main",
			wantRawQuery: "token=ab+cd%2Fef&extra=1%202",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u, err := url.Parse(tt.rawURL)
			require.NoError(t, err)

			ref, key, depth, err := extractQueryParams(u)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantRef, ref, "ref")
			assert.Equal(t, tt.wantKey, key, "sshKey")
			assert.Equal(t, tt.wantDepth, depth, "depth")
			// Fleet params must be stripped from the URL.
			assert.Empty(t, u.Query().Get("ref"))
			assert.Empty(t, u.Query().Get("sshkey"))
			assert.Empty(t, u.Query().Get("depth"))
			if tt.wantRawQuery != "" {
				assert.Equal(t, tt.wantRawQuery, u.RawQuery, "rawQuery")
			}
		})
	}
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
		{name: "subdirectory escaping", root: root, source: base + "//../../outside", wantErr: true},
		{name: "subdirectory through a symlink", root: root, source: base + "//evil", wantErr: true},
		{name: "local archive with a subdirectory", root: root, source: filepath.Join(base, "pkg.tgz") + "//chart"},
		{name: "local archive outside", root: root, source: filepath.Join(outside, "pkg.tgz") + "//chart", wantErr: true},
		{name: "file:: prefix", root: root, source: "file::" + outside, wantErr: true},
		{name: "file:// URL", root: root, source: "file://" + outside, wantErr: true},
		// Remote sources are not checked.
		{name: "http source", root: root, source: "https://example.com/chart.tgz"},
		{name: "git source", root: root, source: "git::https://example.com/repo.git//chart"},
		{name: "oci source", root: root, source: "oci://example.com/chart"},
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
			assert.Equal(t, fmt.Sprintf("invalid source %q: %v", redactURL(tc.source), ErrNotWithinRoot), err.Error())
		})
	}

	t.Run("source rejected by parseSource fails with the parse error", func(t *testing.T) {
		err := checkLocalSource(root, base, "github.com/a?sshkey=secret")
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrNotWithinRoot)
		assert.Contains(t, err.Error(), "retrieving file from")
		assert.NotContains(t, err.Error(), "secret")
	})
}

// An absolute local source through "link/.." is read from the path it was
// checked as, not through the link.
func TestGetContentAbsoluteSourceThroughSymlinkParent(t *testing.T) {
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

	source := root + "/evil/../secretdir"
	require.NoError(t, checkLocalSource(root, base, source))

	files, err := getContent(context.Background(), base, source, "", Auth{}, true, nil, root)
	require.NoError(t, err)
	assert.Contains(t, files, "inside.yaml")
	assert.NotContains(t, files, "hidden-name.yaml")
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
		{name: "in place, dependency in the checkout", base: filepath.Join(root, "in-place"), want: "charts/common-1.0.0.tgz"},
		{name: "in place, dependency outside", base: filepath.Join(root, "in-place-outside"), wantErr: true},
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

func Test_parseTagFromOCIURL(t *testing.T) {
	tests := []struct {
		uri, expectedTag, expectedDigest string
	}{
		{uri: "registry.example.com/image/name"},
		{uri: "registry.example.com/image/name:tag", expectedTag: "tag"},
		{uri: "registry.example.com/image/name@sha256:deadbeef", expectedDigest: "deadbeef"},
		{uri: "registry.example.com/image/name:tag@sha256:deadbeef", expectedTag: "tag", expectedDigest: "deadbeef"},
		{uri: "oci://registry.example.com/name"},
		{uri: "oci://registry.example.com/name:tag", expectedTag: "tag"},
		{uri: "oci://registry.example.com/name:tag@sha256:deadbeef", expectedTag: "tag", expectedDigest: "deadbeef"},
		{uri: "oci://registry.example.com/name@sha256:deadbeef", expectedDigest: "deadbeef"},
	}
	for _, tt := range tests {
		t.Run(tt.uri, func(t *testing.T) {
			tag, digest := getTagDigestFromOCIURL(tt.uri)
			assert.Equalf(t, tt.expectedTag, tag, "parseTagFromOCIURL(%v), tag", tt.uri)
			assert.Equalf(t, tt.expectedDigest, digest, "parseTagFromOCIURL(%v), digest", tt.uri)
		})
	}
}

func TestRegistryLoginHost(t *testing.T) {
	cases := map[string]string{
		"oci://registry.example.com/charts/chart":      "registry.example.com",
		"oci://registry.example.com:5000/charts/chart": "registry.example.com:5000",
		"oci://10.0.0.5:5000/charts/chart":             "10.0.0.5:5000",
		"oci://[fd00::5]/charts/chart":                 "[fd00::5]",
		"oci://[fd00::5]:5000/charts/chart":            "[fd00::5]:5000",
		"oci://registry.example.com:/charts/chart":     "registry.example.com",
		"oci://[fd00::5]:/charts/chart":                "[fd00::5]",
	}
	for raw, want := range cases {
		t.Run(raw, func(t *testing.T) {
			u, err := url.Parse(raw)
			require.NoError(t, err)
			assert.Equal(t, want, registryLoginHost(u))
		})
	}
}
