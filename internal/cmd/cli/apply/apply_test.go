package apply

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
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/rancher/fleet/internal/bundlereader"
	"github.com/rancher/fleet/internal/ocistorage"
	fleet "github.com/rancher/fleet/pkg/apis/fleet.cattle.io/v1alpha1"
	"github.com/rancher/wrangler/v3/pkg/schemes"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestNewBundleConfinesValuesToCheckout(t *testing.T) {
	for _, test := range []struct {
		name       string
		checkout   bool
		gitFile    bool
		symlink    bool
		submodule  bool
		outerRepo  bool
		valuesFile string
		wantError  bool
	}{
		{name: "outside checkout", checkout: true, valuesFile: "../../../outside.yaml", wantError: true},
		{name: "shared checkout values", checkout: true, valuesFile: "../../values.yaml"},
		{name: "checkout pointer cannot widen root", gitFile: true, valuesFile: "../../../outside.yaml", wantError: true},
		{name: "shared worktree values", gitFile: true, valuesFile: "../../values.yaml"},
		{name: "symlinked bundle", checkout: true, symlink: true, valuesFile: "../../values.yaml"},
		{name: "no checkout marker uses working directory", valuesFile: "../../values.yaml"},
		{name: "bundle-only values", valuesFile: "values.yaml"},
		{name: "submodule uses enclosing checkout", checkout: true, submodule: true, valuesFile: "../../values.yaml"},
		{name: "enclosing repository cannot widen root", checkout: true, outerRepo: true, valuesFile: "../../../outside.yaml", wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			parent := t.TempDir()
			root := filepath.Join(parent, "repo")
			base := filepath.Join(root, "charts", "chart1")
			require.NoError(t, os.MkdirAll(base, 0755))
			if test.checkout {
				require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0755))
			}
			if test.gitFile {
				require.NoError(t, os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: "+parent+"\n"), 0644))
			}
			if test.submodule {
				require.NoError(t, os.WriteFile(filepath.Join(root, "charts", ".git"), []byte("gitdir: ../.git/modules/charts\n"), 0644))
			}
			if test.outerRepo {
				require.NoError(t, os.Mkdir(filepath.Join(parent, ".git"), 0755))
			}
			require.NoError(t, os.WriteFile(filepath.Join(parent, "outside.yaml"), []byte("private: outside"), 0644))
			require.NoError(t, os.WriteFile(filepath.Join(root, "values.yaml"), []byte("shared: allowed"), 0644))
			require.NoError(t, os.WriteFile(filepath.Join(base, "values.yaml"), []byte("shared: allowed"), 0644))
			require.NoError(t, os.Mkdir(filepath.Join(base, "chart"), 0755))
			require.NoError(t, os.WriteFile(filepath.Join(base, "chart", "Chart.yaml"), []byte("apiVersion: v2\nname: test\nversion: 0.1.0\n"), 0644))
			config := fmt.Sprintf("helm:\n  chart: ./chart\n  valuesFiles: [%q]\ntargetCustomizations:\n- name: test\n  helm:\n    valuesFiles: [%q]\n", test.valuesFile, test.valuesFile)
			require.NoError(t, os.WriteFile(filepath.Join(base, "fleet.yaml"), []byte(config), 0644))
			if test.symlink {
				alias := filepath.Join(parent, "alias")
				require.NoError(t, os.Symlink(base, alias))
				base = alias
			}
			for _, cwd := range []string{root, parent, string(filepath.Separator)} {
				t.Run(cwd, func(t *testing.T) {
					t.Chdir(cwd)
					relativeBase, err := filepath.Rel(cwd, base)
					require.NoError(t, err)
					bundle, _, err := newBundle(context.Background(), "test", relativeBase, Options{})
					if test.wantError {
						require.ErrorContains(t, err, "escapes repository directory")
						require.Nil(t, bundle)
					} else {
						require.NoError(t, err)
						require.Equal(t, "allowed", bundle.Spec.Helm.Values.Data["shared"])
						require.Equal(t, "allowed", bundle.Spec.Targets[0].Helm.Values.Data["shared"])
					}
				})
			}
		})
	}
}

func TestNewBundleRejectsTargetMetadata(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, "bundle")
	require.NoError(t, os.Mkdir(base, 0755))
	require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".git", "values.yaml"), []byte("private: metadata"), 0644))
	require.NoError(t, os.Symlink(".git", filepath.Join(root, "alias")))
	config := "targetCustomizations:\n- name: test\n  helm:\n    valuesFiles: [../alias/values.yaml]\n"
	require.NoError(t, os.WriteFile(filepath.Join(base, "fleet.yaml"), []byte(config), 0644))

	bundle, _, err := newBundle(context.Background(), "test", base, Options{})
	require.ErrorContains(t, err, "Git metadata")
	require.Nil(t, bundle)
}

type failFirstBundleClient struct {
	client.Client
}

func (c *failFirstBundleClient) Create(ctx context.Context, object client.Object, options ...client.CreateOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if bundle, ok := object.(*fleet.Bundle); ok && bundle.Name == "repo-first" {
		return errors.New("failed to write first bundle")
	}
	return c.Client.Create(ctx, object, options...)
}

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

func TestCreateBundlesWritesSuccessfulBundlesAfterReadError(t *testing.T) {
	if err := schemes.Register(fleet.AddToScheme); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	t.Chdir(root)
	for _, name := range []string{"first", "last"} {
		dir := filepath.Join(root, name)
		if err := os.Mkdir(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "configmap.yaml"), []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: "+name+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "fleet.yaml"), []byte("namespace: default\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	invalidDir := filepath.Join(root, "invalid")
	if err := os.Mkdir(invalidDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(invalidDir, "fleet.yaml"), []byte("helm: ["), 0o600); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name          string
		createBundles func(context.Context, client.Client, record.EventRecorder, string, []string, Options) error
	}{
		{name: "recursive scan", createBundles: CreateBundles},
		{name: "driven scan", createBundles: CreateBundlesDriven},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			output := &bytes.Buffer{}
			err := test.createBundles(context.Background(), nil, nil, "repo", []string{"first", "invalid", "last"}, Options{
				Output:                       output,
				BundleCreationMaxConcurrency: 1,
				DrivenScanSeparator:          ":",
			})
			if err == nil {
				t.Fatal("expected invalid bundle to return an error")
			}
			if !strings.Contains(err.Error(), "failed to process bundle") {
				t.Fatalf("expected error for invalid bundle, got %v", err)
			}
			if !strings.Contains(err.Error(), "invalid:") {
				t.Fatalf("expected error to identify the invalid bundle path, got %v", err)
			}
			if got := output.String(); !strings.Contains(got, "name: repo-first") || !strings.Contains(got, "name: repo-last") {
				t.Fatalf("expected output to include valid bundles, got %q", got)
			}
		})
	}
}

func TestCreateBundlesReturnsReadErrorWhenAllBundlesFail(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	for _, name := range []string{"invalid-a", "invalid-b"} {
		if err := os.Mkdir(name, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(name, "fleet.yaml"), []byte("helm: ["), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	tests := map[string]func(context.Context, client.Client, record.EventRecorder, string, []string, Options) error{
		"recursive scan": CreateBundles,
		"driven scan":    CreateBundlesDriven,
	}
	for name, createBundles := range tests {
		t.Run(name, func(t *testing.T) {
			err := createBundles(context.Background(), nil, nil, "repo", []string{"invalid-a", "invalid-b"}, Options{Output: &bytes.Buffer{}, DrivenScanSeparator: ":"})
			if err == nil || strings.Count(err.Error(), "failed to process bundle") != 2 {
				t.Fatalf("expected bundle read error, got %v", err)
			}
			if !strings.Contains(err.Error(), "invalid-a:") || !strings.Contains(err.Error(), "invalid-b:") {
				t.Fatalf("expected error to identify both invalid bundle paths, got %v", err)
			}
		})
	}
}

func TestCreateBundlesDrivenReturnsOneCancellationError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := CreateBundlesDriven(ctx, nil, nil, "repo", []string{"first", "last"}, Options{
		Output:              &bytes.Buffer{},
		DrivenScanSeparator: ":",
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context cancellation error, got %v", err)
	}
	if strings.Count(err.Error(), context.Canceled.Error()) != 1 {
		t.Fatalf("expected one cancellation error, got %v", err)
	}
}

func TestCreateBundlesWritesOtherBundlesAfterWriteError(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := fleet.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	t.Chdir(root)
	for _, name := range []string{"first", "last"} {
		if err := os.Mkdir(name, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(name, "configmap.yaml"), []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: "+name+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(name, "fleet.yaml"), []byte("namespace: default\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	tests := map[string]func(context.Context, client.Client, record.EventRecorder, string, []string, Options) error{
		"recursive scan": CreateBundles,
		"driven scan":    CreateBundlesDriven,
	}
	for name, createBundles := range tests {
		t.Run(name, func(t *testing.T) {
			kubeClient := &failFirstBundleClient{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
			err := createBundles(context.Background(), kubeClient, nil, "repo", []string{"first", "last"}, Options{
				Namespace:                    "fleet-local",
				BundleCreationMaxConcurrency: 1,
				DrivenScanSeparator:          ":",
			})
			if err == nil || !strings.Contains(err.Error(), "failed to write first bundle") {
				t.Fatalf("expected bundle write error, got %v", err)
			}
			if !strings.Contains(err.Error(), "repo-first:") {
				t.Fatalf("expected error to identify the failing bundle name, got %v", err)
			}
			lastBundle := &fleet.Bundle{}
			if err := kubeClient.Get(context.Background(), client.ObjectKey{Name: "repo-last", Namespace: "fleet-local"}, lastBundle); err != nil {
				t.Fatalf("expected last bundle to be written, got %v", err)
			}
		})
	}
}

func TestCreateBundlesContinuesAfterWalkError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("cannot restrict directory permissions when running as root")
	}
	if err := schemes.Register(fleet.AddToScheme); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	t.Chdir(root)
	if err := os.MkdirAll(filepath.Join("scan", "ignored"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("scan", "ignored", "configmap.yaml"), []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: ignored\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("scan", "ignored", "fleet.yaml"), []byte("namespace: default\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir("last", 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("last", "configmap.yaml"), []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: last\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("last", "fleet.yaml"), []byte("namespace: default\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	blockedDir := filepath.Join(root, "scan", "blocked")
	if err := os.Mkdir(blockedDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blockedDir, "fleet.yaml"), []byte("namespace: default\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(blockedDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(blockedDir, 0o750) })

	output := &bytes.Buffer{}
	err := CreateBundles(context.Background(), nil, nil, "repo", []string{"scan", "last"}, Options{
		Output:                       output,
		BundleCreationMaxConcurrency: 1,
	})
	if err == nil || !strings.Contains(err.Error(), "failed walking path") {
		t.Fatalf("expected a walk error for the blocked directory, got %v", err)
	}
	if got := output.String(); !strings.Contains(got, "name: repo-last") {
		t.Fatalf("expected output to include bundle from the path after the walk error, got %q with error %v", got, err)
	}
	if strings.Contains(output.String(), "name: repo-scan-ignored") {
		t.Fatalf("did not expect output from the directory walk that failed, got %q", output.String())
	}
}

func writeBundleDir(t *testing.T, dir, configMapName, fleetYAML string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "configmap.yaml"), []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: "+configMapName+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fleet.yaml"), []byte(fleetYAML), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCreateBundlesRejectsBundleOwnedByAnotherGitRepo(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := fleet.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	t.Chdir(root)
	writeBundleDir(t, "prod", "prod", "name: collision-demo\nhelm:\n  values:\n    replicas: 1\ntargets:\n- clusterName: cluster-a\n")
	writeBundleDir(t, "dev", "dev", "name: collision-demo\ntargets:\n- clusterName: cluster-b\n")
	writeBundleDir(t, "prod-update", "prod", "name: collision-demo\ntargets:\n- clusterName: cluster-c\n")
	writeBundleDir(t, "spoof", "dev", "name: collision-demo\nlabels:\n  "+fleet.RepoLabel+": app-prod\ntargets:\n- clusterName: cluster-b\n")

	tests := map[string]func(context.Context, client.Client, record.EventRecorder, string, []string, Options) error{
		"recursive scan": CreateBundles,
		"driven scan":    CreateBundlesDriven,
	}
	for name, createBundles := range tests {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			kubeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			apply := func(repo string, labels map[string]string, dir string) error {
				return createBundles(ctx, kubeClient, nil, repo, []string{dir}, Options{
					Namespace:           "fleet-default",
					Labels:              labels,
					DrivenScanSeparator: ":",
				})
			}
			key := client.ObjectKey{Name: "collision-demo", Namespace: "fleet-default"}

			if err := apply("app-prod", map[string]string{fleet.RepoLabel: "app-prod"}, "prod"); err != nil {
				t.Fatalf("expected first GitRepo to create the bundle, got %v", err)
			}
			original := &fleet.Bundle{}
			if err := kubeClient.Get(ctx, key, original); err != nil {
				t.Fatal(err)
			}

			err := apply("app-dev", map[string]string{fleet.RepoLabel: "app-dev"}, "dev")
			if err == nil {
				t.Fatal("expected bundle owned by another GitRepo to be rejected")
			}
			for _, s := range []string{`"collision-demo"`, `"app-prod"`, `"app-dev"`} {
				if !strings.Contains(err.Error(), s) {
					t.Fatalf("expected error to contain %s, got %v", s, err)
				}
			}

			err = apply("app-dev", map[string]string{fleet.RepoLabel: "app-dev"}, "spoof")
			if err == nil || !strings.Contains(err.Error(), `cannot be overwritten by GitRepo "app-dev"`) {
				t.Fatalf("expected GitRepo label to override fleet.yaml labels and the bundle to be rejected, got %v", err)
			}

			err = apply("manual", nil, "dev")
			if err == nil || !strings.Contains(err.Error(), `"app-prod"`) {
				t.Fatalf("expected bundle without GitRepo label to be rejected, got %v", err)
			}

			current := &fleet.Bundle{}
			if err := kubeClient.Get(ctx, key, current); err != nil {
				t.Fatal(err)
			}
			if current.ResourceVersion != original.ResourceVersion {
				t.Fatalf("expected rejected collisions to leave the bundle unchanged, got %+v", current)
			}
			if err := kubeClient.Get(ctx, key, &corev1.Secret{}); err != nil {
				t.Fatalf("expected values secret of the existing bundle to be kept, got %v", err)
			}

			if err := apply("app-prod", map[string]string{fleet.RepoLabel: "app-prod"}, "prod-update"); err != nil {
				t.Fatalf("expected owning GitRepo to update the bundle, got %v", err)
			}
			if err := kubeClient.Get(ctx, key, current); err != nil {
				t.Fatal(err)
			}
			if got := current.Spec.Targets; len(got) != 1 || got[0].ClusterName != "cluster-c" {
				t.Fatalf("expected owning GitRepo update to change targets, got %+v", got)
			}
			if err := kubeClient.Get(ctx, key, &corev1.Secret{}); !apierrors.IsNotFound(err) {
				t.Fatalf("expected values secret to be deleted once the owning GitRepo removes the values, got %v", err)
			}
		})
	}
}

func TestCreateBundlesAdoptsBundleWithoutGitRepo(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := fleet.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	t.Chdir(root)
	writeBundleDir(t, "dev", "dev", "name: collision-demo\ntargets:\n- clusterName: cluster-b\n")

	ctx := context.Background()
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&fleet.Bundle{
		ObjectMeta: metav1.ObjectMeta{Name: "collision-demo", Namespace: "fleet-default"},
	}).Build()
	if err := CreateBundles(ctx, kubeClient, nil, "app-dev", []string{"dev"}, Options{
		Namespace: "fleet-default",
		Labels:    map[string]string{fleet.RepoLabel: "app-dev"},
	}); err != nil {
		t.Fatalf("expected bundle without GitRepo label to be adopted, got %v", err)
	}

	bundle := &fleet.Bundle{}
	if err := kubeClient.Get(ctx, client.ObjectKey{Name: "collision-demo", Namespace: "fleet-default"}, bundle); err != nil {
		t.Fatal(err)
	}
	if bundle.Labels[fleet.RepoLabel] != "app-dev" {
		t.Fatalf("expected adopted bundle to belong to GitRepo app-dev, got labels %v", bundle.Labels)
	}
	if got := bundle.Spec.Targets; len(got) != 1 || got[0].ClusterName != "cluster-b" {
		t.Fatalf("expected adopted bundle to use targets of GitRepo app-dev, got %+v", got)
	}
}

// TestCreateBundlesKeepsValuesSecretOnConcurrentCollision covers a bundle created by another GitRepo after the initial
// ownership check, which must not delete the values secret of that bundle.
func TestCreateBundlesKeepsValuesSecretOnConcurrentCollision(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := fleet.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	t.Chdir(root)
	writeBundleDir(t, "dev", "dev", "name: collision-demo\ntargets:\n- clusterName: cluster-b\n")

	ctx := context.Background()
	key := client.ObjectKey{Name: "collision-demo", Namespace: "fleet-default"}
	hideBundle := true
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&fleet.Bundle{ObjectMeta: metav1.ObjectMeta{
			Name:      key.Name,
			Namespace: key.Namespace,
			Labels:    map[string]string{fleet.RepoLabel: "app-prod"},
		}},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      key.Name,
				Namespace: key.Namespace,
				Labels:    map[string]string{fleet.RepoLabel: "app-prod"},
			},
			Data: map[string][]byte{"values.yaml": []byte(`{"replicas":1}`)},
		},
	).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*fleet.Bundle); ok && k == key && hideBundle {
				hideBundle = false
				return apierrors.NewNotFound(fleet.SchemeGroupVersion.WithResource("bundles").GroupResource(), k.Name)
			}
			return c.Get(ctx, k, obj, opts...)
		},
	}).Build()

	err := CreateBundles(ctx, kubeClient, nil, "app-dev", []string{"dev"}, Options{
		Namespace: "fleet-default",
		Labels:    map[string]string{fleet.RepoLabel: "app-dev"},
	})
	if err == nil || !strings.Contains(err.Error(), `"app-prod"`) {
		t.Fatalf("expected bundle owned by another GitRepo to be rejected, got %v", err)
	}
	if err := kubeClient.Get(ctx, key, &corev1.Secret{}); err != nil {
		t.Fatalf("expected values secret of the existing bundle to be kept, got %v", err)
	}
}

// TestCreateBundlesKeepsValuesSecretWrittenConcurrently covers a concurrent apply of the same GitRepo writing values
// after this apply saved the bundle without values, which must not delete the values secret of the newer write.
func TestCreateBundlesKeepsValuesSecretWrittenConcurrently(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := fleet.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	t.Chdir(root)
	writeBundleDir(t, "prod", "prod", "name: collision-demo\ntargets:\n- clusterName: cluster-a\n")

	ctx := context.Background()
	key := client.ObjectKey{Name: "collision-demo", Namespace: "fleet-default"}
	labels := map[string]string{fleet.RepoLabel: "app-prod"}
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&fleet.Bundle{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Labels: labels}},
	).WithInterceptorFuncs(interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if err := c.Update(ctx, obj, opts...); err != nil {
				return err
			}
			if _, ok := obj.(*fleet.Bundle); !ok {
				return nil
			}
			return c.Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Labels: labels},
				Data:       map[string][]byte{"values.yaml": []byte(`{"replicas":2}`)},
			})
		},
	}).Build()

	if err := CreateBundles(ctx, kubeClient, nil, "app-prod", []string{"prod"}, Options{
		Namespace: "fleet-default",
		Labels:    labels,
	}); err != nil {
		t.Fatalf("expected owning GitRepo to update the bundle, got %v", err)
	}
	if err := kubeClient.Get(ctx, key, &corev1.Secret{}); err != nil {
		t.Fatalf("expected values secret written concurrently to be kept, got %v", err)
	}
}

func TestCreateBundlesFailsOnBundleReadError(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := fleet.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	t.Chdir(root)
	writeBundleDir(t, "dev", "dev", "name: collision-demo\ntargets:\n- clusterName: cluster-b\n")

	ctx := context.Background()
	readErr := errors.New("bundle read failed")
	failRead := true
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*fleet.Bundle); ok && failRead {
				failRead = false
				return readErr
			}
			return c.Get(ctx, k, obj, opts...)
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			t.Errorf("expected no object to be created, got %T %s", obj, obj.GetName())
			return errors.New("unexpected create")
		},
	}).Build()

	err := CreateBundles(ctx, kubeClient, nil, "app-dev", []string{"dev"}, Options{
		Namespace: "fleet-default",
		Labels:    map[string]string{fleet.RepoLabel: "app-dev"},
	})
	if !errors.Is(err, readErr) {
		t.Fatalf("expected bundle read error to be returned, got %v", err)
	}
}

func TestCreateBundlesGeneratesDistinctNamesPerGitRepo(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := fleet.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	t.Chdir(root)
	writeBundleDir(t, "app", "app", "targets:\n- clusterName: cluster-a\n")

	ctx := context.Background()
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	for _, repo := range []string{"app-prod", "app-dev"} {
		if err := CreateBundles(ctx, kubeClient, nil, repo, []string{"app"}, Options{
			Namespace: "fleet-default",
			Labels:    map[string]string{fleet.RepoLabel: repo},
		}); err != nil {
			t.Fatalf("expected GitRepo %s to create its bundle, got %v", repo, err)
		}
	}

	for _, repo := range []string{"app-prod", "app-dev"} {
		bundle := &fleet.Bundle{}
		if err := kubeClient.Get(ctx, client.ObjectKey{Name: repo + "-app", Namespace: "fleet-default"}, bundle); err != nil {
			t.Fatalf("expected bundle for GitRepo %s, got %v", repo, err)
		}
		if bundle.Labels[fleet.RepoLabel] != repo {
			t.Fatalf("expected bundle to belong to GitRepo %s, got labels %v", repo, bundle.Labels)
		}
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
