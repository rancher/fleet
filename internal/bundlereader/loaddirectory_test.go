package bundlereader_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rancher/fleet/internal/bundlereader"
)

// fsNode represents a directory structure used to model `.fleetignore` test cases.
type fsNode struct {
	name string

	contents string   // if not a directory
	children []fsNode // non-empty only in case of a directory

	isDir bool
}

func TestGetContent(t *testing.T) {
	cases := []struct {
		name               string
		directoryStructure fsNode
		expectedFiles      map[string][]byte
		source             string
		auth               bundlereader.Auth
		expectedErr        *regexp.Regexp
	}{
		{
			name: "ensure panic doesn't occur when InsecureSkipVerify is set to false (#3782), oci url in helm.repo",
			directoryStructure: fsNode{
				name: "fleet.yaml",
				contents: `namespace: fleet-helm-oci-with-auth-example
		 helm:
		   repo: "oci://ghcr.io/fleetqa/fleet-qa-examples/fleet-test-configmap-chart"
		   version: "0.1.0"
		   values:
		     replicas: 2`,
			},
			source: "oci://foo/bar/baz",
			auth: bundlereader.Auth{
				Username: "foo",
				Password: "bar",
				// InsecureSkipVerify is false by default
			},
			expectedErr: regexp.MustCompile("(no such host|server misbehaving)"),
		},
		{
			name: "ensure panic doesn't occur when InsecureSkipVerify is set to false (#3782), oci url in helm.chart",
			directoryStructure: fsNode{
				name: "fleet.yaml",
				contents: `namespace: fleet-helm-oci-with-auth-example
		 helm:
		   chart: "oci://ghcr.io/fleetqa/fleet-qa-examples/fleet-test-configmap-chart"
		   version: "0.1.0"
		   values:
		     replicas: 2`,
			},
			source: "oci://foo/bar/baz",
			auth: bundlereader.Auth{
				Username: "foo",
				Password: "bar",
				// InsecureSkipVerify is false by default
			},
			expectedErr: regexp.MustCompile("(no such host|server misbehaving)"),
		},
		{
			name: "no .fleetignore",
			directoryStructure: fsNode{
				isDir: true,
				name:  "no-fleetignore",
				children: []fsNode{
					{
						name:     "fleet.yaml",
						contents: "foo",
					},
					{
						name:  "chart",
						isDir: true,
						children: []fsNode{
							{
								name:     "myvalues.yaml",
								contents: "bar",
							},
						},
					},
					{
						name:     "something.yaml",
						contents: "foo",
					},
				},
			},
			expectedFiles: map[string][]byte{
				"something.yaml": []byte("foo"),
			},
		},
		{
			name: "empty .fleetignore",
			directoryStructure: fsNode{
				isDir: true,
				name:  "empty-fleetignore",
				children: []fsNode{
					{
						name:     "fleet.yaml",
						contents: "foo",
					},
					{
						name:     "something.yaml",
						contents: "foo",
					},
					{
						name:     ".fleetignore",
						contents: "",
					},
				},
			},
			expectedFiles: map[string][]byte{
				"something.yaml": []byte("foo"),
			},
		},
		{
			name: "ignore lines with leading # unless escaped",
			directoryStructure: fsNode{
				isDir: true,
				name:  "comments",
				children: []fsNode{
					{
						name:     "something.yaml",
						contents: "foo",
					},
					{
						name:     "#something_else.yaml",
						contents: "bar",
					},
					{
						name:     ".fleetignore",
						contents: "#something.yaml\n\\#something_else.yaml",
					},
				},
			},
			expectedFiles: map[string][]byte{
				"something.yaml": []byte("foo"),
			},
		},
		{
			name: "simple .fleetignore",
			directoryStructure: fsNode{
				isDir: true,
				name:  "simple-fleetignore",
				children: []fsNode{
					{
						name:     "something.yaml",
						contents: "foo",
					},
					{
						name:     "something_else.yaml",
						contents: "bar",
					},
					{
						name:     ".fleetignore",
						contents: "not_here.txt\nsomething.yaml",
					},
				},
			},
			expectedFiles: map[string][]byte{
				"something_else.yaml": []byte("bar"),
			},
		},
		{
			name: "glob syntax",
			directoryStructure: fsNode{
				isDir: true,
				name:  "glob-syntax",
				children: []fsNode{
					{
						name:     "something.yaml",
						contents: "foo",
					},
					{
						name:     ".fleetignore",
						contents: "something*",
					},
				},
			},
			expectedFiles: map[string][]byte{},
		},
		{
			name: "ignore trailing spaces unless escaped",
			directoryStructure: fsNode{
				isDir: true,
				name:  "trim-space",
				children: []fsNode{
					{
						name:     "something.yaml ",
						contents: "foo",
					},
					{
						name:     "something_else.yaml  ",
						contents: "bar",
					},
					{
						name:     ".fleetignore",
						contents: "something_else.yaml\\ \\ \nsomething.yaml ",
					},
				},
			},
			expectedFiles: map[string][]byte{
				"something.yaml ": []byte("foo"),
			},
		},
		{
			name: "ignore directories",
			directoryStructure: fsNode{
				isDir: true,
				name:  "ignore-directories",
				children: []fsNode{
					{
						name:     "something.yaml",
						contents: "foo",
					},
					{
						name:     ".fleetignore",
						contents: "subdir",
					},
					{
						name:  "subdir",
						isDir: true,
						children: []fsNode{
							{
								name:     "in_dir.yaml",
								contents: "baz",
							},
						},
					},
				},
			},
			expectedFiles: map[string][]byte{
				"something.yaml": []byte("foo"),
			},
		},
		{
			name: "ignore file multiple levels below .fleetignore",
			directoryStructure: fsNode{
				isDir: true,
				name:  "ignore-file-multiple-levels",
				children: []fsNode{
					{
						name:     "something.yaml",
						contents: "foo",
					},
					{
						name:     ".fleetignore",
						contents: "in_dir.yaml",
					},
					{
						name:  "subdir",
						isDir: true,
						children: []fsNode{
							{
								name:  "subsubdir",
								isDir: true,
								children: []fsNode{
									{
										name:     "in_dir.yaml",
										contents: "bar",
									},
								},
							},
						},
					},
				},
			},
			expectedFiles: map[string][]byte{
				"something.yaml": []byte("foo"),
			},
		},
		{
			name: ".fleetignore files in neighbour dirs do not interfere with one another",
			directoryStructure: fsNode{
				isDir: true,
				name:  "multiple-files-same-level",
				children: []fsNode{
					{
						name:     "something.yaml",
						contents: "foo",
					},
					{
						name:  "subdir1",
						isDir: true,
						children: []fsNode{
							{
								name:     "in_dir.yaml",
								contents: "from dir 1",
							},
							{
								name:     ".fleetignore",
								contents: "in_dir.yaml",
							},
						},
					},
					{
						name:  "subdir2",
						isDir: true,
						children: []fsNode{
							{
								name:     "in_dir.yaml",
								contents: "from dir 2",
							},
						},
					},
				},
			},
			expectedFiles: map[string][]byte{
				"something.yaml":      []byte("foo"),
				"subdir2/in_dir.yaml": []byte("from dir 2"),
			},
		},
		{
			name: "entries from parent directories' .fleetignore files are added in lower directories",
			directoryStructure: fsNode{
				isDir: true,
				name:  "add-parent-entries",
				children: []fsNode{
					{
						name:     "something.yaml",
						contents: "foo",
					},
					{
						name:     ".fleetignore",
						contents: "ignore-always.yaml",
					},
					{
						name:  "foo",
						isDir: true,
						children: []fsNode{
							{
								name:     "ignore-always.yaml",
								contents: "will be ignored",
							},
							{
								name:     "something.yaml",
								contents: "something",
							},
						},
					},
					{
						name:  "bar",
						isDir: true,
						children: []fsNode{
							{
								name:     ".fleetignore",
								contents: "something.yaml",
							},
							{
								name:     "something.yaml",
								contents: "something",
							},
							{
								name:     "something2.yaml",
								contents: "something2",
							},
							{
								name:     "ignore-always.yaml",
								contents: "will be ignored",
							},
						},
					},
				},
			},
			expectedFiles: map[string][]byte{
				"something.yaml":      []byte("foo"),
				"foo/something.yaml":  []byte("something"),
				"bar/something2.yaml": []byte("something2"),
			},
		},
		{
			name: "root .fleetignore contains folder/* entries",
			directoryStructure: fsNode{
				isDir: true,
				name:  "root-fleetignore-all-files-in-dir",
				children: []fsNode{
					{
						name:     "something.yaml",
						contents: "foo",
					},
					{
						name:     ".fleetignore",
						contents: "foo/*\n",
					},
					{
						name:  "foo",
						isDir: true,
						children: []fsNode{
							{
								name:     "ignore-always.yaml",
								contents: "will be ignored",
							},
							{
								name:     "something.yaml",
								contents: "will be ignored",
							},
						},
					},
					{
						name:  "bar",
						isDir: true,
						children: []fsNode{
							{
								name:     "something.yaml",
								contents: "something",
							},
							{
								name:     "something2.yaml",
								contents: "something2",
							},
							{
								name:  "foo",
								isDir: true,
								children: []fsNode{
									{
										name:     "ignore.yaml",
										contents: "will be ignored",
									},
									{
										name:     "ignore2.yaml",
										contents: "will be ignored",
									},
									{
										name:     "something.yaml",
										contents: "will be ignored",
									},
								},
							},
						},
					},
				},
			},
			expectedFiles: map[string][]byte{
				"something.yaml":      []byte("foo"),
				"bar/something.yaml":  []byte("something"),
				"bar/something2.yaml": []byte("something2"),
			},
		},
		{
			name: "non root .fleetignore contains folder/* entries",
			directoryStructure: fsNode{
				isDir: true,
				name:  "non-root-fleetignore-all-files-in-dir",
				children: []fsNode{
					{
						name:     "something.yaml",
						contents: "foo",
					},
					{
						name:  "foo",
						isDir: true,
						children: []fsNode{
							{
								name:     "something1.yaml",
								contents: "something1",
							},
							{
								name:     "something2.yaml",
								contents: "something2",
							},
						},
					},
					{
						name:  "bar",
						isDir: true,
						children: []fsNode{
							{
								name:     "something.yaml",
								contents: "something",
							},
							{
								name:     "something2.yaml",
								contents: "something2",
							},
							{
								name:     ".fleetignore",
								contents: "foo/*\n",
							},
							{
								name:  "foo",
								isDir: true,
								children: []fsNode{
									{
										name:     "ignore.yaml",
										contents: "will be ignored",
									},
									{
										name:     "ignore2.yaml",
										contents: "will be ignored",
									},
									{
										name:     "something.yaml",
										contents: "will be ignored",
									},
								},
							},
						},
					},
				},
			},
			expectedFiles: map[string][]byte{
				"something.yaml":      []byte("foo"),
				"foo/something1.yaml": []byte("something1"),
				"foo/something2.yaml": []byte("something2"),
				"bar/something.yaml":  []byte("something"),
				"bar/something2.yaml": []byte("something2"),
			},
		},
		{
			name: ".fleetignore contains folder/* entry does not apply to files",
			directoryStructure: fsNode{
				isDir: true,
				name:  "fleetignore-all-files-in-dir-does-not-apply-to-files",
				children: []fsNode{
					{
						name:     "something.yaml",
						contents: "foo",
					},
					{
						name:     ".fleetignore",
						contents: "foo/*\n",
					},
					{
						name:     "foo",
						contents: "everybody was a kung-foo fighting",
					},
					{
						name:  "bar",
						isDir: true,
						children: []fsNode{
							{
								name:     "something.yaml",
								contents: "something",
							},
							{
								name:     "something2.yaml",
								contents: "something2",
							},
							{
								name:     ".fleetignore",
								contents: "foo/*\n",
							},
							{
								name:  "foo",
								isDir: true,
								children: []fsNode{
									{
										name:     "ignore.yaml",
										contents: "will be ignored",
									},
									{
										name:     "ignore2.yaml",
										contents: "will be ignored",
									},
									{
										name:     "something.yaml",
										contents: "will be ignored",
									},
								},
							},
						},
					},
				},
			},
			expectedFiles: map[string][]byte{
				"something.yaml":      []byte("foo"),
				"foo":                 []byte("everybody was a kung-foo fighting"),
				"bar/something.yaml":  []byte("something"),
				"bar/something2.yaml": []byte("something2"),
			},
		},
	}

	base := t.TempDir()

	ignoreApplyConfigs := []string{"fleet.yaml", "chart/myvalues.yaml"}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {

			root := createDirStruct(t, base, c.directoryStructure)

			if c.source == "" {
				c.source = root
			}
			files, err := bundlereader.GetContent(context.Background(), root, c.source, "", c.auth, false, ignoreApplyConfigs)
			if c.expectedErr == nil {
				require.NoError(t, err)
			} else if !c.expectedErr.Match([]byte(err.Error())) {
				assert.Failf(t, "expected error to match", "expected: %s, got: %s", c.expectedErr.String(), err.Error())
			}

			assert.Len(t, files, len(c.expectedFiles))
			for k, v := range c.expectedFiles {
				assert.Equal(t, v, files[k])
			}
		})
	}
}

func TestGetContentOCI(t *testing.T) {
	cases := []struct {
		name    string
		source  string
		version string

		result      []string
		expectedErr string
	}{
		// Note: These tests rely on external hosts and DNS resolution.
		// We could just test the helm registry client is initialized
		// correctly, however for now these tests document different
		// scenarios nicely.
		{
			name:   "OCI URL without version",
			source: "oci://ghcr.io/rancher/fleet-test-configmap-chart",
			result: []string{
				"fleet-test-configmap-chart/Chart.yaml",
				"fleet-test-configmap-chart/values.yaml",
				"fleet-test-configmap-chart/templates/configmap.yaml",
			},
		},
		{
			name:    "OCI URL with version",
			source:  "oci://ghcr.io/rancher/fleet-test-configmap-chart",
			version: "0.1.0",
			result: []string{
				"fleet-test-configmap-chart/Chart.yaml",
				"fleet-test-configmap-chart/values.yaml",
				"fleet-test-configmap-chart/templates/configmap.yaml",
			},
		},
		{
			name:    "OCI URL with version including build metadata",
			source:  "oci://ghcr.io/rancher/fleet-test-configmap-chart",
			version: "0.1.0+up0.1.0",
			result: []string{
				"fleet-test-configmap-chart/Chart.yaml",
				"fleet-test-configmap-chart/values.yaml",
				"fleet-test-configmap-chart/templates/configmap.yaml",
			},
		},
		{
			name:    "Full OCI URL including digest",
			source:  "oci://ghcr.io/rancher/fleet-test-configmap-chart:0.1.0_up0.1.0@sha256:530f09d34b7dc8982fcab67e1420a3acff82b766189875bad0305b820d8c3a8c",
			version: "0.1.0+up0.1.0",
			result: []string{
				"fleet-test-configmap-chart/Chart.yaml",
				"fleet-test-configmap-chart/values.yaml",
				"fleet-test-configmap-chart/templates/configmap.yaml",
			},
		},
		{
			// NOTE: this test the specific case of a OCI URL for a version with build metadata, and no digest
			// This case is not fully supported by Helm at the moment (see helm/helm#32992) so this test covers that.
			// When this tests starts failing, it means that Helm has fixed the issue.
			// Then we can change this test to expect success and re-evaluate the workaround introduced by https://github.com/rancher/fleet/pull/6247
			name:        "Helm support for OCI with build metadata still incomplete",
			source:      "oci://ghcr.io/rancher/fleet-test-configmap-chart:0.1.0_up0.1.0",
			version:     "0.1.0+up0.1.0",
			expectedErr: "helm chart download: chart reference and version mismatch",
		},
		{
			name:        "OCI URL with invalid version",
			source:      "oci://ghcr.io/rancher/fleet-test-configmap-chart",
			version:     "latest",
			expectedErr: "helm chart download: improper constraint: \"latest\"",
		},
		{
			name:        "Full OCI URL with invalid version",
			source:      "oci://ghcr.io/rancher/fleet-test-configmap-chart:0.1.0_up0.1.0@sha256:530f09d34b7dc8982fcab67e1420a3acff82b766189875bad0305b820d8c3a8c",
			version:     "9.9.9",
			expectedErr: "helm chart download: chart reference and version mismatch: 9.9.9 is not 0.1.0_up0.1.0",
		},
		{
			name:        "Non-existing OCI URL without version",
			source:      "oci://non-existing-hostname/charts/chart",
			expectedErr: "dial tcp: lookup non-existing-hostname",
		},
		{
			name:        "Non-existing OCI URL with invalid version",
			source:      "oci://non-existing-hostname/charts/chart",
			version:     "latest",
			expectedErr: "dial tcp: lookup non-existing-hostname",
		},
		{
			name:        "OCI URL which includes version too",
			source:      "oci://ghcr.io/rancher/fleet-test-configmap-chart:1234.0",
			version:     "1.0",
			expectedErr: "chart reference and version mismatch: 1.0 is not 1234.0",
		},
		{
			name:        "Non-existing OCI URL with valid semver",
			source:      "oci://non-existing-hostname/charts/chart",
			version:     "1.0",
			expectedErr: "helm chart download: failed to perform",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			base := t.TempDir()
			result, err := bundlereader.GetContent(context.Background(), base, c.source, c.version, bundlereader.Auth{}, false, []string{})
			if c.expectedErr == "" {
				require.NoError(t, err)
				for k := range result {
					assert.Contains(t, c.result, k)
				}
			} else {
				assert.ErrorContains(t, err, c.expectedErr, c.name)
			}
		})
	}
}

// createDirStruct generates and populates a directory structure which root is node, placing it at basePath.
func createDirStruct(t *testing.T, basePath string, node fsNode) string {
	t.Helper()
	path := filepath.Join(basePath, node.name)

	if !node.isDir {
		f, err := os.Create(path)
		require.NoError(t, err)

		_, err = io.WriteString(f, node.contents)
		require.NoError(t, err)

		return ""
	}

	err := os.Mkdir(path, 0777)
	require.NoError(t, err)

	for _, c := range node.children {
		createDirStruct(t, path, c)
	}

	return path
}

// TestGetContent_EscapingSymlinkRejected verifies that GetContent returns an
// error when the bundle directory contains a symlink whose target resolves
// outside the bundle root. Following such a symlink could allow a malicious
// repository to exfiltrate files from outside the cloned directory.
func TestGetContent_EscapingSymlinkRejected(t *testing.T) {
	// Create a file outside the bundle directory to serve as the link target.
	outsideDir := t.TempDir()
	secretFile := filepath.Join(outsideDir, "secret.txt")
	require.NoError(t, os.WriteFile(secretFile, []byte("sensitive content"), 0600))

	// Build a bundle directory that contains one legitimate file and one
	// symlink pointing to the secret file outside the bundle.
	bundleDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bundleDir, "legit.txt"), []byte("ok"), 0644))
	require.NoError(t, os.Symlink(secretFile, filepath.Join(bundleDir, "evil-link.txt")))

	_, err := bundlereader.GetContent(t.Context(), bundleDir, bundleDir, "", bundlereader.Auth{}, false, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "escapes bundle directory")

	// The secret contents must not appear in the error message.
	assert.NotContains(t, err.Error(), "sensitive content")
}

// TestGetContent_InternalSymlinkAllowed verifies that GetContent includes the
// content of files pointed to by symlinks that stay within the bundle root.
// Intra-bundle symlinks are valid in both git repositories and tar archives
// (e.g. values.yaml -> defaults.yaml) and must not be rejected.
func TestGetContent_InternalSymlinkAllowed(t *testing.T) {
	bundleDir := t.TempDir()
	realContent := []byte("real content")
	require.NoError(t, os.WriteFile(filepath.Join(bundleDir, "real.yaml"), realContent, 0644))
	// Symlink within the bundle pointing to the sibling real.yaml.
	require.NoError(t, os.Symlink(filepath.Join(bundleDir, "real.yaml"), filepath.Join(bundleDir, "link.yaml")))

	files, err := bundlereader.GetContent(t.Context(), bundleDir, bundleDir, "", bundlereader.Auth{}, false, nil)
	require.NoError(t, err)
	assert.Equal(t, realContent, files["real.yaml"])
	assert.Equal(t, realContent, files["link.yaml"], "symlink within bundle must be followed")
}
