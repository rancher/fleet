package apply

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/rancher/fleet/internal/bundlereader"
	"github.com/rancher/fleet/internal/ocistorage"
	fleet "github.com/rancher/fleet/pkg/apis/fleet.cattle.io/v1alpha1"
	"github.com/rancher/wrangler/v3/pkg/schemes"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func Test_getKindNS(t *testing.T) {
	cases := []struct {
		name           string
		input          fleet.BundleResource
		expectedOutput fleet.OverwrittenResource
	}{
		{
			name: "templated contents",
			input: fleet.BundleResource{
				Name: "folder/my-cm.yaml",
				Content: `apiVersion: v1
kind: ConfigMap
metadata:
  name: Foo
  namespace: my-namespace
data:
  bar: baz
  name: {{ .Values.name }}`,
				// No encoding
			},
			expectedOutput: fleet.OverwrittenResource{
				Kind:      "ConfigMap",
				Name:      "Foo",
				Namespace: "my-namespace",
			},
		},
		{
			name: "templated name",
			input: fleet.BundleResource{
				Name: "folder/my-cm.yaml",
				Content: `apiVersion: v1
kind: ConfigMap
metadata:
  name: {{ .Values.name }}
  namespace: my-namespace
data:
  bar: baz
  name: Foo`,
				// No encoding
			},
			expectedOutput: fleet.OverwrittenResource{
				Kind:      "ConfigMap",
				Name:      "TEMPLATED",
				Namespace: "my-namespace",
			},
		},
		{
			name: "templated namespace",
			input: fleet.BundleResource{
				Name: "folder/my-cm.yaml",
				Content: `apiVersion: v1
kind: ConfigMap
metadata:
  name: Foo
  namespace: {{ .Values.namespace }}
data:
  bar: baz
  name: Foo`,
				// No encoding
			},
			expectedOutput: fleet.OverwrittenResource{
				Kind:      "ConfigMap",
				Name:      "Foo",
				Namespace: "TEMPLATED",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			or, err := getKindNS(tc.input, "my-bundle")
			if err != nil {
				t.Fatalf("expected no error, got %v", err)
			}

			if or != tc.expectedOutput {
				t.Fatalf("expected OverwrittenResource\n\t%v, got\n\t%v", tc.expectedOutput, or)
			}
		})
	}
}

func Test_newOCISecret_usesInsecureSkipTLSKey(t *testing.T) {
	bundle := &fleet.Bundle{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "bundle",
			Namespace: "fleet-local",
			UID:       types.UID("bundle-uid"),
		},
	}

	secret := newOCISecret("manifest-id", bundle, ocistorage.OCIOpts{
		Reference:       "registry.example.com/test",
		Username:        "user",
		Password:        "pass",
		AgentUsername:   "agent-user",
		AgentPassword:   "agent-pass",
		InsecureSkipTLS: true,
	})

	if got := string(secret.Data[ocistorage.OCISecretInsecureSkipTLS]); got != "true" {
		t.Fatalf("expected insecureSkipTLS=true, got %q", got)
	}

	if _, ok := secret.Data[ocistorage.OCISecretInsecure]; ok {
		t.Fatal("did not expect legacy insecure key in generated secret")
	}
}

// checkoutRootFixture lays out a repository checkout and, next to it, a
// directory standing for a secret mounted into the git job pod, with the
// ..data symlink layout Kubernetes uses for secret volumes.
type checkoutRootFixture struct {
	root    string // the repository checkout
	outside string // the mounted secret
}

const checkoutRootSecret = "SECRET-VALUE"

func newCheckoutRootFixture(t *testing.T) checkoutRootFixture {
	t.Helper()
	if err := schemes.Register(fleet.AddToScheme); err != nil {
		t.Fatal(err)
	}

	tmp := t.TempDir()
	f := checkoutRootFixture{
		root:    filepath.Join(tmp, "repo"),
		outside: filepath.Join(tmp, "outside"),
	}
	mkdir := func(dir string) {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, data string) {
		mkdir(filepath.Dir(path))
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	symlink := func(target, link string) {
		mkdir(filepath.Dir(link))
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	configMap := func(name string) string {
		return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + name + "\n"
	}

	write(filepath.Join(f.outside, "..data", "token"), checkoutRootSecret)
	symlink(filepath.Join("..data", "token"), filepath.Join(f.outside, "token"))

	write(filepath.Join(f.root, "simple", "cm.yaml"), configMap("simple"))
	// Symlinks committed to the repository, pointing out of it.
	symlink(f.outside, filepath.Join(f.root, "evil"))
	symlink(f.outside, filepath.Join(f.root, "glob", "ext"))
	write(filepath.Join(f.root, "glob", "ok", "cm.yaml"), configMap("ok"))
	// Local Helm chart sources in fleet.yaml.
	write(filepath.Join(f.root, "charts", "local", "cm.yaml"), configMap("chart"))
	write(filepath.Join(f.root, "chart-outside", "fleet.yaml"), "helm:\n  chart: "+f.outside+"\n")
	write(filepath.Join(f.root, "target-chart-outside", "fleet.yaml"),
		"targetCustomizations:\n- name: all\n  helm:\n    chart: "+f.outside+"\n")
	write(filepath.Join(f.root, "chart-inside", "fleet.yaml"), "helm:\n  chart: "+filepath.Join(f.root, "charts", "local")+"\n")
	// Charts with local ("file://") dependencies, which Helm packages into
	// charts/ while following symlinks.
	chartWithDep := func(dir, repository string) {
		write(filepath.Join(f.root, dir, "Chart.yaml"),
			"apiVersion: v2\nname: app\nversion: 0.1.0\ndependencies:\n- name: dep\n  version: 0.1.0\n  repository: "+repository+"\n")
	}
	depChart := func(dir string) {
		write(filepath.Join(dir, "Chart.yaml"), "apiVersion: v2\nname: dep\nversion: 0.1.0\n")
	}
	chartWithDep("dep-inside", "file://../.dep-inside")
	depChart(filepath.Join(f.root, ".dep-inside"))
	write(filepath.Join(f.root, ".dep-inside", "templates", "cm.yaml"), configMap("dep"))
	// A file in the dependency links to the secret.
	chartWithDep("dep-file-link", "file://../.dep-file-link")
	depChart(filepath.Join(f.root, ".dep-file-link"))
	symlink(filepath.Join(f.outside, "token"), filepath.Join(f.root, ".dep-file-link", "templates", "token.txt"))
	// A directory in the dependency links to the secret's directory.
	chartWithDep("dep-dir-link", "file://../.dep-dir-link")
	depChart(filepath.Join(f.root, ".dep-dir-link"))
	symlink(f.outside, filepath.Join(f.root, ".dep-dir-link", "templates"))
	// A directory in the dependency links to a directory inside the
	// repository, which links to the secret.
	chartWithDep("dep-chained-link", "file://../.dep-chained-link")
	depChart(filepath.Join(f.root, ".dep-chained-link"))
	symlink(filepath.Join(f.root, ".linked"), filepath.Join(f.root, ".dep-chained-link", "templates"))
	symlink(filepath.Join(f.outside, "token"), filepath.Join(f.root, ".linked", "token.txt"))
	// The dependency itself is outside, given as an absolute path.
	outsideChart := filepath.Join(filepath.Dir(f.root), "outside-chart")
	depChart(outsideChart)
	write(filepath.Join(outsideChart, "templates", "secret.txt"), checkoutRootSecret)
	chartWithDep("dep-absolute-outside", "file://"+outsideChart)

	// Charts whose files link outside, which Helm would read when loading
	// the chart to check its dependencies.
	symlink(filepath.Join(f.outside, "token"), filepath.Join(f.root, "chart-yaml-link", "Chart.yaml"))
	write(filepath.Join(f.root, "chart-templates-link", "Chart.yaml"), "apiVersion: v2\nname: app\nversion: 0.1.0\n")
	symlink(f.outside, filepath.Join(f.root, "chart-templates-link", "templates"))

	// An implicit fleet.yaml that is a symlink to a file outside.
	write(filepath.Join(f.root, "implicit", "cm.yaml"), configMap("implicit"))
	symlink(filepath.Join(f.outside, "token"), filepath.Join(f.root, "implicit", "fleet.yaml"))
	// An implicit fleet.yml linking to a valid fleet.yaml outside, whose
	// values would otherwise end up in the bundle.
	outsideFleetYAML := filepath.Join(filepath.Dir(f.root), "outside-fleetyaml", "config.yaml")
	write(outsideFleetYAML, "helm:\n  values:\n    leaked: "+checkoutRootSecret+"\n")
	write(filepath.Join(f.root, "implicit-map", "cm.yaml"), configMap("implicit-map"))
	symlink(outsideFleetYAML, filepath.Join(f.root, "implicit-map", "fleet.yml"))
	// The same, in a subdirectory found by the recursive walk.
	write(filepath.Join(f.root, "nested", "sub", "cm.yaml"), configMap("nested"))
	symlink(outsideFleetYAML, filepath.Join(f.root, "nested", "sub", "fleet.yaml"))
	// An implicit fleet.yaml linking to a file inside the checkout.
	write(filepath.Join(f.root, ".shared", "fleet.yaml"), "helm:\n  values:\n    shared: inside-value\n")
	write(filepath.Join(f.root, "implicit-inside", "cm.yaml"), configMap("implicit-inside"))
	symlink(filepath.Join(f.root, ".shared", "fleet.yaml"), filepath.Join(f.root, "implicit-inside", "fleet.yaml"))

	t.Chdir(f.root)
	return f
}

type createBundlesFunc func(context.Context, client.Client, record.EventRecorder, string, []string, Options) error

func (f checkoutRootFixture) apply(t *testing.T, createBundles createBundlesFunc, dir string, checkoutRoot string) (string, error) {
	t.Helper()
	output := &bytes.Buffer{}
	err := createBundles(context.Background(), nil, nil, "repo", []string{dir}, Options{
		Output:              output,
		DrivenScanSeparator: ":",
		CheckoutRoot:        checkoutRoot,
	})
	return output.String(), err
}

func assertNoSecret(t *testing.T, output string, err error) {
	t.Helper()
	if strings.Contains(output, checkoutRootSecret) || (err != nil && strings.Contains(err.Error(), checkoutRootSecret)) {
		t.Fatalf("secret leaked: err %v, output %q", err, output)
	}
}

// TestCreateBundlesCheckoutRoot checks that, with a checkout root set, bundle
// directories, options files and local chart sources must stay inside it, so
// that a GitRepo cannot make the git job read files such as mounted secrets.
func TestCreateBundlesCheckoutRoot(t *testing.T) {
	f := newCheckoutRootFixture(t)

	type testCase struct {
		name          string
		createBundles createBundlesFunc
		dir           string
	}
	rejected := []testCase{
		{"driven: relative base escapes", CreateBundlesDriven, "../outside"},
		{"driven: absolute base outside", CreateBundlesDriven, f.outside},
		{"driven: symlinked base", CreateBundlesDriven, "evil"},
		{"driven: options file escapes", CreateBundlesDriven, "simple:../../outside/token"},
		{"driven: options file through symlink", CreateBundlesDriven, "simple:../evil/token"},
		{"driven: helm.chart outside", CreateBundlesDriven, "chart-outside"},
		{"driven: targetCustomizations helm.chart outside", CreateBundlesDriven, "target-chart-outside"},
		{"recursive: relative path escapes", CreateBundles, "../outside"},
		{"recursive: symlinked literal path", CreateBundles, "evil"},
		{"recursive: helm.chart outside", CreateBundles, "chart-outside"},
		{"recursive: targetCustomizations helm.chart outside", CreateBundles, "target-chart-outside"},
	}
	for _, dir := range []string{"dep-file-link", "dep-dir-link", "dep-chained-link", "dep-absolute-outside"} {
		rejected = append(rejected,
			testCase{"driven: Helm dependency " + dir, CreateBundlesDriven, dir},
			testCase{"recursive: Helm dependency " + dir, CreateBundles, dir},
		)
	}
	for _, dir := range []string{"chart-yaml-link", "chart-templates-link"} {
		rejected = append(rejected,
			testCase{"driven: chart file linking outside, " + dir, CreateBundlesDriven, dir},
			testCase{"recursive: chart file linking outside, " + dir, CreateBundles, dir},
		)
	}
	for _, dir := range []string{"implicit", "implicit-map"} {
		rejected = append(rejected,
			testCase{"driven: implicit fleet.yaml linking outside, " + dir, CreateBundlesDriven, dir},
			testCase{"recursive: implicit fleet.yaml linking outside, " + dir, CreateBundles, dir},
		)
	}
	rejected = append(rejected,
		testCase{"recursive: implicit fleet.yaml linking outside in a subdirectory", CreateBundles, "nested"})
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			output, err := f.apply(t, tc.createBundles, tc.dir, f.root)
			if !errors.Is(err, bundlereader.ErrNotWithinRoot) {
				t.Fatalf("expected path to be rejected, got %v", err)
			}
			assertNoSecret(t, output, err)
		})
	}

	accepted := []struct {
		name          string
		createBundles createBundlesFunc
		dir           string
		want          string // expected in the output
	}{
		{"driven: relative base", CreateBundlesDriven, "simple", "name: repo-simple"},
		{"driven: absolute base inside the checkout", CreateBundlesDriven, filepath.Join(f.root, "simple"), "name: simple"},
		{"driven: helm.chart inside the checkout", CreateBundlesDriven, "chart-inside", "name: repo-chart-inside"},
		{"recursive: relative path", CreateBundles, "simple", "name: repo-simple"},
		{"recursive: helm.chart inside the checkout", CreateBundles, "chart-inside", "name: repo-chart-inside"},
		// The glob also matches glob/ext, which links outside and is skipped.
		{"recursive: glob matching a symlink outside", CreateBundles, "glob/*", "name: repo-glob-ok"},
		{"driven: Helm dependency inside the checkout", CreateBundlesDriven, "dep-inside", "charts/dep-0.1.0.tgz"},
		{"recursive: Helm dependency inside the checkout", CreateBundles, "dep-inside", "charts/dep-0.1.0.tgz"},
		{"driven: implicit fleet.yaml linking inside", CreateBundlesDriven, "implicit-inside", "inside-value"},
		{"recursive: implicit fleet.yaml linking inside", CreateBundles, "implicit-inside", "inside-value"},
	}
	for _, tc := range accepted {
		t.Run(tc.name, func(t *testing.T) {
			output, err := f.apply(t, tc.createBundles, tc.dir, f.root)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !strings.Contains(output, tc.want) {
				t.Fatalf("expected %q in output, got %q", tc.want, output)
			}
			assertNoSecret(t, output, err)
		})
	}

	t.Run("without a checkout root, paths are not restricted", func(t *testing.T) {
		for _, dir := range []string{"../outside", "chart-outside"} {
			output, err := f.apply(t, CreateBundlesDriven, dir, "")
			if err != nil {
				t.Fatalf("%s: unexpected error: %v", dir, err)
			}
			if !strings.Contains(output, checkoutRootSecret) {
				t.Fatalf("%s: expected the directory to be read, got %q", dir, output)
			}
		}
	})
}

// TestCreateBundlesCheckoutRootDisclosure checks that, with a checkout root
// set, nothing about what lies outside the checkout shows up in bundles or
// errors, and that local chart archives inside it keep working.
func TestCreateBundlesCheckoutRootDisclosure(t *testing.T) {
	if err := schemes.Register(fleet.AddToScheme); err != nil {
		t.Fatal(err)
	}

	tmp := t.TempDir()
	root := filepath.Join(tmp, "repo")
	parent := filepath.Join(tmp, "parent")
	write := func(path, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Outside the checkout: a directory a repository symlink points to, and
	// next to it a directory and a fleet.yaml whose names must not leak.
	write(filepath.Join(parent, "target", "present.txt"), "x")
	write(filepath.Join(parent, "hidden-name", "cm.yaml"), "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: hidden\n")
	// If read, the chart name would show up in the error for it.
	write(filepath.Join(parent, "fleet.yaml"), "helm:\n  chart: leaked-ns\n")
	write(filepath.Join(root, "app", "cm.yaml"), "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: app\n")
	if err := os.Symlink(filepath.Join(parent, "target"), filepath.Join(root, "evil")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)

	apply := func(createBundles createBundlesFunc, dir string) (string, error) {
		output := &bytes.Buffer{}
		err := createBundles(context.Background(), nil, nil, "repo", []string{dir}, Options{
			Output:              output,
			DrivenScanSeparator: ":",
			CheckoutRoot:        root,
		})
		return output.String(), err
	}
	assertNoLeak := func(t *testing.T, output string, err error) {
		t.Helper()
		all := output
		if err != nil {
			all += err.Error()
		}
		for _, leak := range []string{"hidden-name", "leaked-ns", "TOPSECRET"} {
			if strings.Contains(all, leak) {
				t.Fatalf("%q leaked: err %v, output %q", leak, err, output)
			}
		}
	}

	// The operating system resolves "evil/.." through the symlink, to the
	// parent of its target, while the checks see the checkout root.
	for name, createBundles := range map[string]createBundlesFunc{
		"recursive": CreateBundles,
		"driven":    CreateBundlesDriven,
	} {
		t.Run(name+": link/.. is read as the checkout root", func(t *testing.T) {
			output, err := apply(createBundles, "evil/..")
			assertNoLeak(t, output, err)
		})
	}
	t.Run("recursive: glob through link/..", func(t *testing.T) {
		output, err := apply(CreateBundles, "evil/../*")
		assertNoLeak(t, output, err)
	})

	// A relative helm.chart fails the same way whether or not its target
	// exists outside the checkout.
	chartError := func(t *testing.T, createBundles createBundlesFunc, chart string) string {
		t.Helper()
		write(filepath.Join(root, "oracle", "fleet.yaml"), "helm:\n  chart: "+chart+"\n")
		output, err := apply(createBundles, "oracle")
		if !errors.Is(err, bundlereader.ErrNotWithinRoot) {
			t.Fatalf("chart %q: expected it to be rejected, got %v", chart, err)
		}
		assertNoLeak(t, output, err)
		return strings.ReplaceAll(err.Error(), chart, "CHART")
	}
	for name, createBundles := range map[string]createBundlesFunc{
		"recursive": CreateBundles,
		"driven":    CreateBundlesDriven,
	} {
		for _, pair := range [][2]string{
			{"../../parent/fleet.yaml", "../../parent/missing.yaml"},
			{"../evil/present.txt", "../evil/absent.txt"},
		} {
			t.Run(name+": helm.chart "+pair[0], func(t *testing.T) {
				if existing, missing := chartError(t, createBundles, pair[0]), chartError(t, createBundles, pair[1]); existing != missing {
					t.Fatalf("errors differ:\n%s\n%s", existing, missing)
				}
			})
		}
	}

	t.Run("credentials in an invalid chart source are redacted", func(t *testing.T) {
		write(filepath.Join(root, "redact", "fleet.yaml"), "helm:\n  chart: github.com/a?sshkey=TOPSECRET\n")
		output, err := apply(CreateBundlesDriven, "redact")
		if err == nil {
			t.Fatal("expected an error")
		}
		assertNoLeak(t, output, err)
	})

	t.Run("local chart archive with a subdirectory", func(t *testing.T) {
		writeChartArchive(t, filepath.Join(root, "charts", "pkg.tgz"), map[string]string{
			"chart/Chart.yaml":        "apiVersion: v2\nname: archived\nversion: 0.1.0\n",
			"chart/templates/cm.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: archived\n",
		})
		write(filepath.Join(root, "archive", "fleet.yaml"), "helm:\n  chart: "+filepath.Join(root, "charts", "pkg.tgz")+"//chart\n")
		output, err := apply(CreateBundlesDriven, "archive")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !strings.Contains(output, "name: archived") {
			t.Fatalf("expected the archived chart in the output, got %q", output)
		}
	})
}

// writeChartArchive writes files into a gzipped tar archive at path.
func writeChartArchive(t *testing.T, path string, files map[string]string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, data := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestCreateBundlesCheckoutRootAuthByPath checks that Helm credentials keyed
// by a path spelled with "./" or a trailing slash still apply when the path
// is cleaned for the checkout root check.
func TestCreateBundlesCheckoutRootAuthByPath(t *testing.T) {
	if err := schemes.Register(fleet.AddToScheme); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var users []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, _, _ := r.BasicAuth()
		mu.Lock()
		users = append(users, user)
		mu.Unlock()
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	root := t.TempDir()
	fleetYAML := "helm:\n  chart: " + srv.URL + "/chart.tgz\n"
	if err := os.MkdirAll(filepath.Join(root, "app"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "app", "fleet.yaml"), []byte(fleetYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)

	tests := []struct {
		name          string
		createBundles createBundlesFunc
		dir           string
		authKey       string
	}{
		{"driven: ./ prefix", CreateBundlesDriven, "./app", "./app"},
		{"driven: trailing slash", CreateBundlesDriven, "app/", "app/"},
		{"driven: ./ glob key", CreateBundlesDriven, "./app", "./*"},
		{"recursive: ./ prefix", CreateBundles, "./app", "./app"},
		{"recursive: trailing slash", CreateBundles, "app/", "app/"},
		{"recursive: ./ glob key", CreateBundles, "./app", "./*"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			users = nil
			mu.Unlock()

			err := tc.createBundles(context.Background(), nil, nil, "repo", []string{tc.dir}, Options{
				Output:              &bytes.Buffer{},
				DrivenScanSeparator: ":",
				CheckoutRoot:        root,
				HelmRepoURLRegex:    ".*",
				AuthByPath: map[string]bundlereader.Auth{
					tc.authKey: {Username: "user", Password: "pass"},
				},
			})
			// The server has no chart; only the request matters.
			if err == nil {
				t.Fatal("expected the chart download to fail")
			}

			mu.Lock()
			defer mu.Unlock()
			if len(users) == 0 {
				t.Fatalf("expected a chart download request, got error %v", err)
			}
			for _, u := range users {
				if u != "user" {
					t.Fatalf("expected the request to carry credentials for %q, got user %q", tc.authKey, u)
				}
			}
		})
	}
}
