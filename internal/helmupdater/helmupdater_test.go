package helmupdater_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/rancher/fleet/internal/helmupdater"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fsNodeSimple struct {
	name     string
	children []fsNodeSimple
	isDir    bool
}

// createDirStruct generates and populates a directory structure which root is node, placing it at basePath.
func createDirStruct(t *testing.T, basePath string, node fsNodeSimple) {
	t.Helper()
	path := filepath.Join(basePath, node.name)

	if !node.isDir {
		_, err := os.Create(path)
		require.NoError(t, err)
		return
	}

	err := os.Mkdir(path, 0777)
	require.NoError(t, err)

	for _, c := range node.children {
		createDirStruct(t, path, c)
	}
}

func TestChartYAMLExists(t *testing.T) {
	cases := []struct {
		name               string
		testDir            string
		directoryStructure fsNodeSimple
		expectedResult     bool
	}{
		{
			name:    "simple case having Chart yaml file in the root",
			testDir: "simpleok",
			directoryStructure: fsNodeSimple{
				name: "Chart.yaml",
			},
			expectedResult: true,
		},
		{
			name:    "Chart.yml file instead of Chart.yaml",
			testDir: "extensionnotyaml",
			directoryStructure: fsNodeSimple{
				name: "Chart.yml",
			},
			expectedResult: false,
		},
		{
			name:    "simple case not having Chart yaml file in the root",
			testDir: "simplenotfound",
			directoryStructure: fsNodeSimple{
				name: "whatever.foo",
			},
			expectedResult: false,
		},
		{
			name:    "Chart.yaml is located in a subdirectory",
			testDir: "subdir",
			directoryStructure: fsNodeSimple{
				isDir: true,
				children: []fsNodeSimple{
					{
						name: "Chart.yaml",
					},
				},
				name: "whatever",
			},
			expectedResult: false,
		},
	}

	base, err := os.MkdirTemp("", "test-fleet")
	require.NoError(t, err)

	defer os.RemoveAll(base)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			testDirPath := filepath.Join(base, c.testDir)
			err := os.Mkdir(testDirPath, 0777)
			require.NoError(t, err)
			defer os.RemoveAll(testDirPath)

			createDirStruct(t, testDirPath, c.directoryStructure)
			found := helmupdater.ChartYAMLExists(testDirPath)

			assert.Equal(t, c.expectedResult, found)
		})
	}
}

func TestUpdateHelmDependenciesCheckLocalDeps(t *testing.T) {
	write := func(path, data string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
		require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
	}
	errStop := errors.New("stop")

	t.Run("called with local dependencies before an update", func(t *testing.T) {
		chart := filepath.Join(t.TempDir(), "app")
		write(filepath.Join(chart, "Chart.yaml"), `apiVersion: v2
name: app
version: 0.1.0
dependencies:
- name: relative
  version: 0.1.0
  repository: file://../dep
- name: absolute
  version: 0.1.0
  repository: file:///abs/dep
- name: remote
  version: 0.1.0
  repository: https://charts.example.com
`)
		var got []string
		err := helmupdater.UpdateHelmDependencies(chart, func(localDeps []string) error {
			got = localDeps
			return errStop
		})
		require.ErrorIs(t, err, errStop)
		assert.Equal(t, []string{filepath.Join(filepath.Dir(chart), "dep"), "/abs/dep"}, got)
		assert.NoDirExists(t, filepath.Join(chart, "charts"), "no update after the check failed")
	})

	t.Run("chart API v1 with requirements.yaml", func(t *testing.T) {
		chart := filepath.Join(t.TempDir(), "app")
		write(filepath.Join(chart, "Chart.yaml"), "apiVersion: v1\nname: app\nversion: 0.1.0\n")
		write(filepath.Join(chart, "requirements.yaml"), "dependencies:\n- name: dep\n  version: 0.1.0\n  repository: file://../dep\n")
		var got []string
		err := helmupdater.UpdateHelmDependencies(chart, func(localDeps []string) error {
			got = localDeps
			return errStop
		})
		require.ErrorIs(t, err, errStop)
		assert.Equal(t, []string{filepath.Join(filepath.Dir(chart), "dep")}, got)
	})

	t.Run("not called when dependencies are met", func(t *testing.T) {
		chart := filepath.Join(t.TempDir(), "app")
		write(filepath.Join(chart, "Chart.yaml"),
			"apiVersion: v2\nname: app\nversion: 0.1.0\ndependencies:\n- name: dep\n  version: 0.1.0\n  repository: file://../missing\n")
		write(filepath.Join(chart, "charts", "dep", "Chart.yaml"), "apiVersion: v2\nname: dep\nversion: 0.1.0\n")
		err := helmupdater.UpdateHelmDependencies(chart, func([]string) error {
			t.Fatal("unexpected call")
			return nil
		})
		require.NoError(t, err)
	})

	t.Run("update proceeds when the check passes", func(t *testing.T) {
		tmp := t.TempDir()
		chart := filepath.Join(tmp, "app")
		write(filepath.Join(chart, "Chart.yaml"),
			"apiVersion: v2\nname: app\nversion: 0.1.0\ndependencies:\n- name: dep\n  version: 0.1.0\n  repository: file://../dep\n")
		write(filepath.Join(tmp, "dep", "Chart.yaml"), "apiVersion: v2\nname: dep\nversion: 0.1.0\n")
		for name, check := range map[string]func([]string) error{
			"with a check":    func([]string) error { return nil },
			"without a check": nil,
		} {
			require.NoError(t, os.RemoveAll(filepath.Join(chart, "charts")), name)
			require.NoError(t, helmupdater.UpdateHelmDependencies(chart, check), name)
			assert.FileExists(t, filepath.Join(chart, "charts", "dep-0.1.0.tgz"), name)
		}
	})
}
