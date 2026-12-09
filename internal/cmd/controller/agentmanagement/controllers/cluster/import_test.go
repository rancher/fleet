package cluster

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rancher/wrangler/v3/pkg/generic/fake"
	"go.uber.org/mock/gomock"
	"k8s.io/apimachinery/pkg/labels"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/clientcmd"

	fleetns "github.com/rancher/fleet/internal/cmd/controller/namespace"
	"github.com/rancher/fleet/internal/config"
	fleet "github.com/rancher/fleet/pkg/apis/fleet.cattle.io/v1alpha1"
)

// localBootstrapNamespace is the bootstrap namespace the local cluster lives in
// throughout these tests; it must match the cluster objects' Namespace for the
// bootstrap namespace check to recognize them.
const localBootstrapNamespace = "fleet-local"

func TestOnConfig(t *testing.T) {
	cases := map[string]struct {
		cfg              config.Config
		handlerWithMocks func(t *testing.T) importHandler
	}{
		"no clusters, no import": {
			cfg: config.Config{
				APIServerCA:  []byte("foo"),
				APIServerURL: "https://hello.world",
				AgentTLSMode: "system-store",
			},
			handlerWithMocks: func(t *testing.T) importHandler {
				t.Helper()
				ctrl := gomock.NewController(t)

				secretsCache := fake.NewMockCacheInterface[*corev1.Secret](ctrl)

				clustersCache := fake.NewMockCacheInterface[*fleet.Cluster](ctrl)
				clustersCache.EXPECT().List("", gomock.Eq(labels.Everything())).Return(nil, nil)

				return importHandler{
					clustersCache: clustersCache,
					secretsCache:  secretsCache,
				}
			},
		},
		"no URL or CA in secret, do not trigger import when URL changes": {
			cfg: config.Config{
				APIServerCA:               []byte("foo"),
				APIServerURL:              "https://hello.new.world",
				AgentTLSMode:              "system-store",
				GarbageCollectionInterval: metav1.Duration{Duration: 10 * time.Minute},
			},
			handlerWithMocks: func(t *testing.T) importHandler {
				t.Helper()
				ctrl := gomock.NewController(t)

				secretsCache := fake.NewMockCacheInterface[*corev1.Secret](ctrl)
				secretsCache.EXPECT().Get(gomock.Any(), "my-kubeconfig-secret").Return(&corev1.Secret{}, nil)

				clustersCache := fake.NewMockCacheInterface[*fleet.Cluster](ctrl)
				clustersCache.EXPECT().List("", gomock.Eq(labels.Everything())).
					Return([]*fleet.Cluster{
						{
							ObjectMeta: metav1.ObjectMeta{
								Name:      "cluster",
								Namespace: "fleet-default",
							},
							Spec: fleet.ClusterSpec{
								KubeConfigSecret: "my-kubeconfig-secret",
							},
							Status: fleet.ClusterStatus{
								APIServerURL:              "https://hello.world",
								APIServerCAHash:           hashStatusField("foo"),
								AgentTLSMode:              "system-store",
								GarbageCollectionInterval: &metav1.Duration{Duration: 10 * time.Minute},
							},
						},
					}, nil)
				clustersController := fake.NewMockControllerInterface[*fleet.Cluster, *fleet.ClusterList](ctrl)
				clustersController.EXPECT().UpdateStatus(gomock.Any()) // import triggered

				return importHandler{
					clusters:      clustersController,
					clustersCache: clustersCache,
					secretsCache:  secretsCache,
				}
			},
		},
		"no URL or CA in secret, do not trigger import when CA changes": {
			cfg: config.Config{
				APIServerCA:               []byte("new-foo"),
				APIServerURL:              "https://hello.world",
				AgentTLSMode:              "system-store",
				GarbageCollectionInterval: metav1.Duration{Duration: 10 * time.Minute},
			},
			handlerWithMocks: func(t *testing.T) importHandler {
				t.Helper()
				ctrl := gomock.NewController(t)

				secretsCache := fake.NewMockCacheInterface[*corev1.Secret](ctrl)
				secretsCache.EXPECT().Get(gomock.Any(), "my-kubeconfig-secret").Return(&corev1.Secret{}, nil)

				clustersCache := fake.NewMockCacheInterface[*fleet.Cluster](ctrl)
				clustersCache.EXPECT().List("", gomock.Eq(labels.Everything())).
					Return([]*fleet.Cluster{
						{
							ObjectMeta: metav1.ObjectMeta{
								Name:      "cluster",
								Namespace: "fleet-default",
							},
							Spec: fleet.ClusterSpec{
								KubeConfigSecret: "my-kubeconfig-secret",
							},
							Status: fleet.ClusterStatus{
								APIServerURL:              "https://hello.world",
								APIServerCAHash:           hashStatusField("foo"),
								AgentTLSMode:              "system-store",
								GarbageCollectionInterval: &metav1.Duration{Duration: 10 * time.Minute},
							},
						},
					}, nil)
				clustersController := fake.NewMockControllerInterface[*fleet.Cluster, *fleet.ClusterList](ctrl)
				clustersController.EXPECT().UpdateStatus(gomock.Any()) // import triggered

				return importHandler{
					clusters:      clustersController,
					clustersCache: clustersCache,
					secretsCache:  secretsCache,
				}
			},
		},
		"non-ready config and no URL or CA in secret, do not trigger import when CA changes": {
			cfg: config.Config{
				APIServerURL:              "",
				AgentTLSMode:              "strict",
				GarbageCollectionInterval: metav1.Duration{Duration: 10 * time.Minute},
			},
			handlerWithMocks: func(t *testing.T) importHandler {
				t.Helper()
				ctrl := gomock.NewController(t)

				secretsCache := fake.NewMockCacheInterface[*corev1.Secret](ctrl)
				secretsCache.EXPECT().Get(gomock.Any(), "my-kubeconfig-secret").Return(&corev1.Secret{}, nil)

				clustersCache := fake.NewMockCacheInterface[*fleet.Cluster](ctrl)
				clustersCache.EXPECT().List("", gomock.Eq(labels.Everything())).
					Return([]*fleet.Cluster{
						{
							ObjectMeta: metav1.ObjectMeta{
								Name:      "cluster",
								Namespace: "fleet-default",
							},
							Spec: fleet.ClusterSpec{
								KubeConfigSecret: "my-kubeconfig-secret",
							},
							Status: fleet.ClusterStatus{
								APIServerURL:              "",
								APIServerCAHash:           "",
								AgentTLSMode:              "system-store",
								GarbageCollectionInterval: &metav1.Duration{Duration: 10 * time.Minute},
							},
						},
					}, nil)
				clustersController := fake.NewMockControllerInterface[*fleet.Cluster, *fleet.ClusterList](ctrl)
				clustersController.EXPECT().UpdateStatus(gomock.Any()).Times(0) // import not triggered

				return importHandler{
					clusters:      clustersController,
					clustersCache: clustersCache,
					secretsCache:  secretsCache,
				}
			},
		},
		"no URL or CA in secret, trigger import when agent TLS mode changes": {
			cfg: config.Config{
				APIServerCA:               []byte("foo"),
				APIServerURL:              "https://hello.world",
				AgentTLSMode:              "strict",
				GarbageCollectionInterval: metav1.Duration{Duration: 10 * time.Minute},
			},
			handlerWithMocks: func(t *testing.T) importHandler {
				t.Helper()
				ctrl := gomock.NewController(t)

				secretsCache := fake.NewMockCacheInterface[*corev1.Secret](ctrl)
				secretsCache.EXPECT().Get(gomock.Any(), "my-kubeconfig-secret").Return(&corev1.Secret{}, nil)

				clustersCache := fake.NewMockCacheInterface[*fleet.Cluster](ctrl)
				clustersCache.EXPECT().List("", gomock.Eq(labels.Everything())).
					Return([]*fleet.Cluster{
						{
							ObjectMeta: metav1.ObjectMeta{
								Name:      "cluster",
								Namespace: "fleet-default",
							},
							Spec: fleet.ClusterSpec{
								KubeConfigSecret: "my-kubeconfig-secret",
							},
							Status: fleet.ClusterStatus{
								APIServerURL:              "https://hello.world",
								APIServerCAHash:           hashStatusField("foo"),
								AgentTLSMode:              "system-store",
								GarbageCollectionInterval: &metav1.Duration{Duration: 10 * time.Minute},
							},
						},
					}, nil)
				clustersController := fake.NewMockControllerInterface[*fleet.Cluster, *fleet.ClusterList](ctrl)
				clustersController.EXPECT().UpdateStatus(gomock.Any()) // import triggered

				return importHandler{
					clusters:      clustersController,
					clustersCache: clustersCache,
					secretsCache:  secretsCache,
				}
			},
		},
		"no URL or CA in secret, trigger import when agent garbage collection interval changes": {
			cfg: config.Config{
				APIServerCA:               []byte("foo"),
				APIServerURL:              "https://hello.world",
				AgentTLSMode:              "system-store",
				GarbageCollectionInterval: metav1.Duration{Duration: 5 * time.Minute},
			},
			handlerWithMocks: func(t *testing.T) importHandler {
				t.Helper()
				ctrl := gomock.NewController(t)

				secretsCache := fake.NewMockCacheInterface[*corev1.Secret](ctrl)
				secretsCache.EXPECT().Get(gomock.Any(), "my-kubeconfig-secret").Return(&corev1.Secret{}, nil)

				clustersCache := fake.NewMockCacheInterface[*fleet.Cluster](ctrl)
				clustersCache.EXPECT().List("", gomock.Eq(labels.Everything())).
					Return([]*fleet.Cluster{
						{
							ObjectMeta: metav1.ObjectMeta{
								Name:      "cluster",
								Namespace: "fleet-default",
							},
							Spec: fleet.ClusterSpec{
								KubeConfigSecret: "my-kubeconfig-secret",
							},
							Status: fleet.ClusterStatus{
								APIServerURL:              "https://hello.world",
								APIServerCAHash:           hashStatusField("foo"),
								AgentTLSMode:              "system-store",
								GarbageCollectionInterval: &metav1.Duration{Duration: 10 * time.Minute},
							},
						},
					}, nil)
				clustersController := fake.NewMockControllerInterface[*fleet.Cluster, *fleet.ClusterList](ctrl)
				clustersController.EXPECT().UpdateStatus(gomock.Any()) // import triggered

				return importHandler{
					clusters:      clustersController,
					clustersCache: clustersCache,
					secretsCache:  secretsCache,
				}
			},
		},
		"URL and CA in secret, do not trigger import when only URL or CA changes": {
			cfg: config.Config{
				APIServerCA:               []byte("new-foo"),
				APIServerURL:              "https://hello.new.world",
				AgentTLSMode:              "system-store",
				GarbageCollectionInterval: metav1.Duration{Duration: 10 * time.Minute},
			},
			handlerWithMocks: func(t *testing.T) importHandler {
				t.Helper()
				ctrl := gomock.NewController(t)

				clustersCache := fake.NewMockCacheInterface[*fleet.Cluster](ctrl)
				clustersCache.EXPECT().List("", gomock.Eq(labels.Everything())).
					Return([]*fleet.Cluster{
						{
							ObjectMeta: metav1.ObjectMeta{
								Name:      "cluster",
								Namespace: "fleet-default",
							},
							Spec: fleet.ClusterSpec{
								KubeConfigSecret: "my-kubeconfig-secret",
							},
							Status: fleet.ClusterStatus{
								APIServerURL:              "https://hello.secret.world",
								APIServerCAHash:           hashStatusField("secret-foo"),
								AgentTLSMode:              "system-store",
								GarbageCollectionInterval: &metav1.Duration{Duration: 10 * time.Minute},
							},
						},
					}, nil)
				secretsCache := fake.NewMockCacheInterface[*corev1.Secret](ctrl)
				secretsCache.EXPECT().Get(gomock.Any(), "my-kubeconfig-secret").Return(&corev1.Secret{
					Data: map[string][]byte{
						"apiServerURL": []byte("https://hello.secret.world"),
						"apiServerCA":  []byte(hashStatusField("secret-foo")),
					},
				}, nil)

				// No UpdateStatus expected

				return importHandler{
					clustersCache: clustersCache,
					secretsCache:  secretsCache,
				}
			},
		},
		"URL and CA in secret, trigger import when agent TLS mode changes": {
			cfg: config.Config{
				APIServerCA:               []byte("foo"),
				APIServerURL:              "https://hello.world",
				AgentTLSMode:              "strict",
				GarbageCollectionInterval: metav1.Duration{Duration: 10 * time.Minute},
			},
			handlerWithMocks: func(t *testing.T) importHandler {
				t.Helper()
				ctrl := gomock.NewController(t)

				clustersCache := fake.NewMockCacheInterface[*fleet.Cluster](ctrl)
				clustersCache.EXPECT().List("", gomock.Eq(labels.Everything())).
					Return([]*fleet.Cluster{
						{
							ObjectMeta: metav1.ObjectMeta{
								Name:      "cluster",
								Namespace: "fleet-default",
							},
							Spec: fleet.ClusterSpec{
								KubeConfigSecret: "my-kubeconfig-secret",
							},
							Status: fleet.ClusterStatus{
								APIServerURL:              "https://hello.secret.world",
								APIServerCAHash:           hashStatusField("secret-foo"),
								AgentTLSMode:              "system-store",
								GarbageCollectionInterval: &metav1.Duration{Duration: 10 * time.Minute},
							},
						},
					}, nil)
				secretsCache := fake.NewMockCacheInterface[*corev1.Secret](ctrl)
				secretsCache.EXPECT().Get(gomock.Any(), "my-kubeconfig-secret").Return(&corev1.Secret{
					Data: map[string][]byte{
						"apiServerURL": []byte("https://hello.secret.world"),
						"apiServerCA":  []byte(hashStatusField("secret-foo")),
					},
				}, nil)

				clustersController := fake.NewMockControllerInterface[*fleet.Cluster, *fleet.ClusterList](ctrl)
				clustersController.EXPECT().UpdateStatus(gomock.Any()) // import triggered

				return importHandler{
					clusters:      clustersController,
					clustersCache: clustersCache,
					secretsCache:  secretsCache,
				}
			},
		},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			ih := c.handlerWithMocks(t)

			err := ih.onConfig(&c.cfg)
			if err != nil {
				t.Errorf("unexpected error: expected nil, got %v", err)
			}

		})
	}
}

func TestOnConfig_UnreferenceableSecret(t *testing.T) {
	// A cluster whose kubeconfig secret lives in another namespace and does
	// not accept references from the cluster's namespace must be skipped
	// during onConfig: no config change is recorded for it.
	config.Set(&config.Config{})
	cfg := config.Config{
		APIServerCA:  []byte("foo"),
		APIServerURL: "https://hello.world",
		AgentTLSMode: "system-store",
	}

	ctrl := gomock.NewController(t)
	secretsCache := fake.NewMockCacheInterface[*corev1.Secret](ctrl)
	secretsCache.EXPECT().Get("kube-system", "some-secret").Return(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "some-secret", Namespace: "kube-system"},
	}, nil)

	clustersCache := fake.NewMockCacheInterface[*fleet.Cluster](ctrl)
	clustersCache.EXPECT().List("", gomock.Eq(labels.Everything())).Return([]*fleet.Cluster{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "bad-cluster", Namespace: "fleet-default"},
			Spec: fleet.ClusterSpec{
				KubeConfigSecret:          "some-secret",
				KubeConfigSecretNamespace: "kube-system",
			},
		},
	}, nil)

	// clusters is nil: recording a config change would panic.
	ih := importHandler{clustersCache: clustersCache, secretsCache: secretsCache}
	if err := ih.onConfig(&cfg); err != nil {
		t.Errorf("unexpected error: expected nil, got %v", err)
	}
}

func TestOnConfig_KubeConfigReferenceAuthorization(t *testing.T) {
	t.Cleanup(func() { config.Set(config.DefaultConfig()) })

	cases := map[string]struct {
		secretNamespace string
		withSecret      bool
		wantEnqueue     bool
	}{
		"well-known namespace":         {secretNamespace: "fleet-default", withSecret: true, wantEnqueue: true},
		"system namespace":             {secretNamespace: config.DefaultNamespace, withSecret: true, wantEnqueue: true},
		"registration namespace":       {secretNamespace: fleetns.SystemRegistrationNamespace(config.DefaultNamespace), withSecret: true, wantEnqueue: true},
		"implicit own namespace":       {withSecret: true},
		"explicit own namespace":       {secretNamespace: "team-a", withSecret: true},
		"other namespace":              {secretNamespace: "team-b", withSecret: true},
		"generated cluster namespace":  {secretNamespace: "cluster-team-a-cluster", withSecret: true},
		"agent-initiated registration": {secretNamespace: "fleet-default"},
	}

	for _, enabled := range []bool{true, false} {
		direction := "disable compatibility"
		if enabled {
			direction = "enable compatibility"
		}
		t.Run(direction, func(t *testing.T) {
			for name, c := range cases {
				t.Run(name, func(t *testing.T) {
					cfg := config.Config{
						AllowUnlabeledKubeConfigSecretNamespaces: !enabled,
						AgentTLSMode:                             config.AgentTLSModeStrict,
					}
					config.Set(&cfg)
					deployedGeneration := int64(1)
					cluster := &fleet.Cluster{
						ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "team-a"},
						Spec: fleet.ClusterSpec{
							KubeConfigSecret:          "kubeconfig",
							KubeConfigSecretNamespace: c.secretNamespace,
							RedeployAgentGeneration:   1,
						},
						Status: fleet.ClusterStatus{
							APIServerCAHash:         hashStatusField(cfg.APIServerCA),
							AgentTLSMode:            cfg.AgentTLSMode,
							AgentDeployedGeneration: &deployedGeneration,
						},
					}
					if !c.withSecret {
						cluster.Spec.KubeConfigSecret = ""
					}

					ctrl := gomock.NewController(t)
					clustersCache := fake.NewMockCacheInterface[*fleet.Cluster](ctrl)
					clustersCache.EXPECT().List("", gomock.Eq(labels.Everything())).
						Return([]*fleet.Cluster{cluster}, nil)
					secretsCache := fake.NewMockCacheInterface[*corev1.Secret](ctrl)
					if c.withSecret {
						secretsCache.EXPECT().Get(kubeConfigSecretNamespace(cluster), "kubeconfig").
							Return(&corev1.Secret{Data: map[string][]byte{
								config.APIServerURLKey: []byte("https://cluster.example"),
							}}, nil)
					}
					clustersController := fake.NewMockControllerInterface[*fleet.Cluster, *fleet.ClusterList](ctrl)
					if c.wantEnqueue {
						clustersController.EXPECT().Enqueue(cluster.Namespace, cluster.Name)
					}
					// No UpdateStatus: API, TLS and GC settings are unchanged.
					ih := importHandler{
						clusters:      clustersController,
						clustersCache: clustersCache,
						secretsCache:  secretsCache,
					}
					cfg.AllowUnlabeledKubeConfigSecretNamespaces = enabled
					config.Set(&cfg)
					if err := ih.onConfig(&cfg); err != nil {
						t.Fatalf("unexpected config change error: %v", err)
					}
				})
			}
		})
	}
}

func TestCheckKubeConfigSecretReference(t *testing.T) {
	labeled := func(ns, from string) *corev1.Secret {
		s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "kubeconfig", Namespace: ns}}
		if from != "" {
			s.Labels = map[string]string{fleet.KubeConfigReferenceableFromLabel: from}
		}
		return s
	}

	cases := map[string]struct {
		clusterNamespace string
		secretNamespace  string
		secret           *corev1.Secret
		allowUnlabeled   bool
		wantErr          bool
	}{
		"empty field uses the cluster's namespace": {
			clusterNamespace: "fleet-default",
			secret:           labeled("fleet-default", ""),
		},
		"explicit own namespace": {
			clusterNamespace: "my-workspace",
			secretNamespace:  "my-workspace",
			secret:           labeled("my-workspace", ""),
		},
		"own namespace without secret": {
			clusterNamespace: "my-workspace",
			secretNamespace:  "my-workspace",
		},
		"other namespace, label names cluster namespace": {
			clusterNamespace: "team-a",
			secretNamespace:  "fleet-default",
			secret:           labeled("fleet-default", "team-a"),
		},
		"other namespace, unlabeled": {
			clusterNamespace: "team-a",
			secretNamespace:  "fleet-default",
			secret:           labeled("fleet-default", ""),
			wantErr:          true,
		},
		"other namespace, label names a different namespace": {
			clusterNamespace: "team-b",
			secretNamespace:  "fleet-default",
			secret:           labeled("fleet-default", "team-a"),
			wantErr:          true,
		},
		"other namespace, missing secret": {
			clusterNamespace: "team-a",
			secretNamespace:  "fleet-default",
			wantErr:          true,
		},
		"management kubeconfig from a workspace namespace": {
			clusterNamespace: "my-workspace",
			secretNamespace:  "fleet-local",
			secret:           labeled("fleet-local", ""),
			wantErr:          true,
		},
		"management kubeconfig from a namespace named like a generated cluster namespace": {
			clusterNamespace: "cluster-workspace",
			secretNamespace:  "fleet-local",
			secret:           labeled("fleet-local", ""),
			wantErr:          true,
		},
		"management kubeconfig from fleet-default": {
			clusterNamespace: "fleet-default",
			secretNamespace:  "fleet-local",
			secret:           labeled("fleet-local", ""),
			wantErr:          true,
		},
		"generated cluster namespace, unlabeled": {
			clusterNamespace: "fleet-default",
			secretNamespace:  "cluster-fleet-default-my-cluster-abc123",
			secret:           labeled("cluster-fleet-default-my-cluster-abc123", ""),
			wantErr:          true,
		},
		"allowUnlabeled: fleet-default from a workspace namespace": {
			clusterNamespace: "team-a",
			secretNamespace:  "fleet-default",
			secret:           labeled("fleet-default", ""),
			allowUnlabeled:   true,
		},
		"allowUnlabeled: label names cluster namespace": {
			clusterNamespace: "team-a",
			secretNamespace:  "fleet-default",
			secret:           labeled("fleet-default", "team-a"),
			allowUnlabeled:   true,
		},
		"allowUnlabeled: label names a different namespace": {
			clusterNamespace: "team-b",
			secretNamespace:  "fleet-default",
			secret:           labeled("fleet-default", "team-a"),
			allowUnlabeled:   true,
			wantErr:          true,
		},
		"allowUnlabeled: empty label": {
			clusterNamespace: "team-a",
			secretNamespace:  "fleet-default",
			secret: &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
				Name:      "kubeconfig",
				Namespace: "fleet-default",
				Labels:    map[string]string{fleet.KubeConfigReferenceableFromLabel: ""},
			}},
			allowUnlabeled: true,
		},
		"allowUnlabeled: fleet-local from a workspace namespace": {
			clusterNamespace: "team-a",
			secretNamespace:  "fleet-local",
			secret:           labeled("fleet-local", ""),
			allowUnlabeled:   true,
		},
		"allowUnlabeled: system namespaces": {
			clusterNamespace: "team-a",
			secretNamespace:  config.DefaultNamespace,
			allowUnlabeled:   true,
		},
		"allowUnlabeled: legacy system namespace": {
			clusterNamespace: "team-a",
			secretNamespace:  config.LegacyDefaultNamespace,
			allowUnlabeled:   true,
		},
		"allowUnlabeled: registration namespace": {
			clusterNamespace: "team-a",
			secretNamespace:  fleetns.SystemRegistrationNamespace(config.DefaultNamespace),
			allowUnlabeled:   true,
		},
		"allowUnlabeled: generated cluster namespace stays unaccepted": {
			clusterNamespace: "fleet-default",
			secretNamespace:  "cluster-fleet-default-my-cluster-abc123",
			secret:           labeled("cluster-fleet-default-my-cluster-abc123", ""),
			allowUnlabeled:   true,
			wantErr:          true,
		},
		"allowUnlabeled: kube-system stays unaccepted": {
			clusterNamespace: "fleet-default",
			secretNamespace:  "kube-system",
			secret:           labeled("kube-system", ""),
			allowUnlabeled:   true,
			wantErr:          true,
		},
		"allowUnlabeled: arbitrary namespace stays unaccepted": {
			clusterNamespace: "fleet-default",
			secretNamespace:  "tenant-a-secrets",
			allowUnlabeled:   true,
			wantErr:          true,
		},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			config.Set(&config.Config{AllowUnlabeledKubeConfigSecretNamespaces: c.allowUnlabeled})
			cluster := &fleet.Cluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: c.clusterNamespace},
				Spec: fleet.ClusterSpec{
					KubeConfigSecret:          "kubeconfig",
					KubeConfigSecretNamespace: c.secretNamespace,
				},
			}

			err := checkKubeConfigSecretReference(cluster, c.secret)
			if !c.wantErr {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if !errors.Is(err, errKubeConfigSecretReference) {
				t.Fatalf("expected errKubeConfigSecretReference, got %v", err)
			}
			for _, want := range []string{c.secretNamespace + "/kubeconfig", c.clusterNamespace + "/test-cluster"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("expected error %q to name %q", err.Error(), want)
				}
			}
		})
	}
}

func TestKubeConfigSecret(t *testing.T) {
	config.Set(&config.Config{})
	notFound := apierrors.NewNotFound(corev1.Resource("secrets"), "kubeconfig")
	labeled := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name:      "kubeconfig",
		Namespace: "fleet-default",
		Labels:    map[string]string{fleet.KubeConfigReferenceableFromLabel: "team-a"},
	}}

	cases := map[string]struct {
		clusterNamespace string
		secret           *corev1.Secret
		getErr           error
		allowUnlabeled   bool
		wantSecret       bool
		check            func(error) bool
	}{
		"labeled secret in other namespace is returned": {
			clusterNamespace: "team-a",
			secret:           labeled,
			wantSecret:       true,
		},
		"labeled secret is not returned to another namespace": {
			clusterNamespace: "team-b",
			secret:           labeled,
			check:            func(err error) bool { return errors.Is(err, errKubeConfigSecretReference) },
		},
		"allowUnlabeled: labeled secret is not returned to another namespace": {
			clusterNamespace: "team-b",
			secret:           labeled,
			allowUnlabeled:   true,
			check:            func(err error) bool { return errors.Is(err, errKubeConfigSecretReference) },
		},
		"missing secret in other namespace is reported like an unlabeled one": {
			clusterNamespace: "team-a",
			getErr:           notFound,
			check: func(err error) bool {
				return errors.Is(err, errKubeConfigSecretReference) && !apierrors.IsNotFound(err)
			},
		},
		"missing secret in own namespace is reported as not found": {
			clusterNamespace: "fleet-default",
			getErr:           notFound,
			check:            apierrors.IsNotFound,
		},
		"allowUnlabeled: missing secret in a well-known namespace is reported as not found": {
			clusterNamespace: "team-a",
			getErr:           notFound,
			allowUnlabeled:   true,
			check:            apierrors.IsNotFound,
		},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			config.Set(&config.Config{AllowUnlabeledKubeConfigSecretNamespaces: c.allowUnlabeled})
			ctrl := gomock.NewController(t)
			secretsCache := fake.NewMockCacheInterface[*corev1.Secret](ctrl)
			secretsCache.EXPECT().Get("fleet-default", "kubeconfig").Return(c.secret, c.getErr)

			ih := importHandler{secretsCache: secretsCache}
			got, err := ih.kubeConfigSecret(&fleet.Cluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: c.clusterNamespace},
				Spec: fleet.ClusterSpec{
					KubeConfigSecret:          "kubeconfig",
					KubeConfigSecretNamespace: "fleet-default",
				},
			})
			if c.wantSecret {
				if err != nil || got != c.secret {
					t.Fatalf("expected secret, got %v, %v", got, err)
				}
				return
			}
			if got != nil || !c.check(err) {
				t.Fatalf("unexpected result: %v, %v", got, err)
			}
		})
	}
}

func TestCheckManagementClusterTarget(t *testing.T) {
	const (
		kubeSystem      = "kube-system"
		systemNamespace = "cattle-fleet-system"
	)

	cases := map[string]struct {
		clusterNamespace string
		// remoteUID is the kube-system UID seen through the Cluster's kubeconfig;
		// the management cluster's own is "uid-management".
		remoteUID string
		localErr  error
		wantErr   bool
		// skipsLookup means the namespace alone decides and no cluster
		// identity lookup happens.
		skipsLookup bool
	}{
		"bootstrap namespace": {
			clusterNamespace: localBootstrapNamespace,
			skipsLookup:      true,
		},
		"system namespace": {
			clusterNamespace: systemNamespace,
			skipsLookup:      true,
		},
		"system registration namespace": {
			clusterNamespace: fleetns.SystemRegistrationNamespace(systemNamespace),
			skipsLookup:      true,
		},
		"workspace namespace targeting the management cluster": {
			clusterNamespace: "my-workspace",
			remoteUID:        "uid-management",
			wantErr:          true,
		},
		"fleet-default targeting the management cluster": {
			clusterNamespace: "fleet-default",
			remoteUID:        "uid-management",
			wantErr:          true,
		},
		"namespace named like a generated cluster namespace targeting the management cluster": {
			clusterNamespace: "cluster-workspace",
			remoteUID:        "uid-management",
			wantErr:          true,
		},
		"legacy system namespace targeting the management cluster": {
			clusterNamespace: config.LegacyDefaultNamespace,
			remoteUID:        "uid-management",
			wantErr:          true,
		},
		"workspace namespace targeting a downstream cluster": {
			clusterNamespace: "my-workspace",
			remoteUID:        "uid-downstream",
		},
		"identity lookup failure": {
			clusterNamespace: "my-workspace",
			localErr:         errors.New("boom"),
			wantErr:          true,
		},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			config.Set(&config.Config{Bootstrap: config.Bootstrap{Namespace: localBootstrapNamespace}})
			ctrl := gomock.NewController(t)

			nsController := fake.NewMockNonNamespacedControllerInterface[*corev1.Namespace, *corev1.NamespaceList](ctrl)
			if !c.skipsLookup {
				nsController.EXPECT().Get(kubeSystem, gomock.Any()).Return(&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{Name: kubeSystem, UID: "uid-management"},
				}, c.localErr)
			}

			kc := kubernetesfake.NewSimpleClientset(&corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: kubeSystem, UID: types.UID(c.remoteUID)},
			})

			ih := importHandler{ctx: context.Background(), systemNamespace: systemNamespace, namespaceController: nsController}
			err := ih.checkManagementClusterTarget(&fleet.Cluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: c.clusterNamespace},
			}, kc)
			if (err != nil) != c.wantErr {
				t.Fatalf("checkManagementClusterTarget error = %v, wantErr %v", err, c.wantErr)
			}
		})
	}
}

func TestImportCluster_DeployedAgentReference(t *testing.T) {
	// A Cluster whose agent is already deployed is not redeployed, but a
	// kubeconfig reference that is not accepted is still reported: the
	// returned error ends up in the Imported condition through the status
	// handler, while importCluster itself leaves the status unchanged.
	config.Set(&config.Config{})
	notFound := apierrors.NewNotFound(corev1.Resource("secrets"), "kubeconfig")

	cases := map[string]struct {
		clusterNamespace string
		emptyClientID    bool
		secret           *corev1.Secret
		getErr           error
		wantErr          bool
	}{
		"unlabeled secret in other namespace is reported": {
			clusterNamespace: "my-workspace",
			secret:           &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "kubeconfig", Namespace: "fleet-local"}},
			wantErr:          true,
		},
		"unlabeled secret in other namespace is reported without client ID": {
			clusterNamespace: "my-workspace",
			emptyClientID:    true,
			secret:           &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "kubeconfig", Namespace: "fleet-local"}},
			wantErr:          true,
		},
		"missing secret in other namespace is reported": {
			clusterNamespace: "my-workspace",
			getErr:           notFound,
			wantErr:          true,
		},
		"labeled secret in other namespace is accepted": {
			clusterNamespace: "my-workspace",
			secret: &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
				Name:      "kubeconfig",
				Namespace: "fleet-local",
				Labels:    map[string]string{fleet.KubeConfigReferenceableFromLabel: "my-workspace"},
			}},
		},
		"missing secret in own namespace is ignored, as before": {
			clusterNamespace: "fleet-local",
			getErr:           notFound,
		},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			secretsCache := fake.NewMockCacheInterface[*corev1.Secret](ctrl)
			secretsCache.EXPECT().Get("fleet-local", "kubeconfig").Return(c.secret, c.getErr)

			generation := int64(0)
			status := fleet.ClusterStatus{
				AgentMigrated:           true,
				CattleNamespaceMigrated: true,
				AgentNamespaceMigrated:  true,
				AgentDeployedGeneration: &generation,
				Agent:                   fleet.AgentStatus{Namespace: "cattle-fleet-system"},
			}
			cluster := &fleet.Cluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: c.clusterNamespace},
				Spec: fleet.ClusterSpec{
					ClientID:                  "client-id",
					KubeConfigSecret:          "kubeconfig",
					KubeConfigSecretNamespace: "fleet-local",
				},
				Status: status,
			}
			if c.emptyClientID {
				cluster.Spec.ClientID = ""
			}

			// Only secretsCache is set: any deployment attempt would panic.
			ih := importHandler{secretsCache: secretsCache}
			got, err := ih.importCluster(cluster, status)
			if c.wantErr != errors.Is(err, errKubeConfigSecretReference) {
				t.Fatalf("unexpected error: %v", err)
			}
			if !c.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, status) {
				t.Errorf("status mismatch.\nwant: %#v\ngot:  %#v", status, got)
			}
		})
	}
}

// kubeconfig with an exec credential plugin (typical for cloud cluster imports)
var validKubeconfig = []byte(`apiVersion: v1
kind: Config
clusters:
- cluster:
    server: https://127.0.0.1:6443
  name: test-cluster
contexts:
- context:
    cluster: test-cluster
    user: test-user
  name: test-context
current-context: test-context
preferences: {}
users:
- name: test-user
  user:
`)

func TestValidateRawConfig(t *testing.T) {
	testCases := []struct {
		name    string
		config  []byte
		wantErr string
	}{
		{
			name:   "valid config",
			config: validKubeconfig,
		},
		{
			name: "non-nil user auth-provider",
			config: append(validKubeconfig, []byte(`
    auth-provider:
      name: my-provider
      config:
        key1: val1`)...),
			wantErr: "auth-provider",
		},
		{
			name: "non-nil user exec",
			config: append(validKubeconfig, []byte(`
    exec:
      apiVersion: client.authentication.k8s.io/v1beta1
      command: /usr/bin/aws-iam-authenticator`)...),
			wantErr: "user exec",
		},
		{
			name: "non-empty user tokenFile",
			config: append(validKubeconfig, []byte(`
    tokenFile: /foo/bar/baz`)...),
			wantErr: "tokenFile",
		},
		{
			name: "non-empty user client-certificate",
			config: append(validKubeconfig, []byte(`
    client-certificate: /path/to/my/file.crt`)...),
			wantErr: "client-certificate",
		},
		{
			name: "non-empty user client-key",
			config: append(validKubeconfig, []byte(`
    client-key: /path/to/my/other-file.key`)...),
			wantErr: "client-key",
		},
		{
			name: "non-empty cluster certificate-authority",
			config: append(validKubeconfig, []byte(`
clusters:
- name: test-cluster
  cluster:
    certificate-authority: /path/to/a/cert.pem`)...),
			wantErr: "certificate-authority",
		},
		{
			name: "non-empty cluster proxy-url",
			config: append(validKubeconfig, []byte(`
clusters:
- name: test-cluster
  cluster:
    proxy-url: https://example.com/path`)...),
			wantErr: "proxy-url",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			clientConfig, err := clientcmd.NewClientConfigFromBytes(tc.config)
			if err != nil {
				t.Fatalf("failed to get client config from input data: %v", err)
			}

			raw, err := clientConfig.RawConfig()
			if err != nil {
				t.Fatal("failed to create raw config")
			}

			err = validateKubeConfig(raw)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatal("expected error but got nil")
				}

				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("substring %q not contained in %v", tc.wantErr, err)
				}
				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

// Only validates that the exec provider is set to nil, which ensures that sanitizeKubeConfig is actually called (other
// fields may not be as easily reachable).
func TestRestConfigFromKubeConfig_NilExecProvider(t *testing.T) {
	//nolint: gocritic // we deliberately assign to a different slice, as we build invalid config by appending to valid
	//data.
	input := append(validKubeconfig, []byte(`
    exec:
      apiVersion: client.authentication.k8s.io/v1beta1
      command: /usr/bin/aws-iam-authenticator`)...)

	cases := map[string]struct {
		data         []byte
		agentTLSMode string
		expectErr    bool
	}{
		"strict mode: ExecProvider rejected if not nil": {
			data:         input,
			agentTLSMode: config.AgentTLSModeStrict,
			expectErr:    true,
		},
		"system-store mode: ExecProvider rejected if not nil": {
			data:         input,
			agentTLSMode: config.AgentTLSModeSystemStore,
			expectErr:    true,
		},
		"invalid TLS mode returns error": {
			data:         input,
			agentTLSMode: "invalid-mode",
			expectErr:    true,
		},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			ih := &importHandler{}
			_, err := ih.restConfigFromKubeConfig(c.data, c.agentTLSMode)
			if c.expectErr {
				if err == nil {
					t.Fatal("expected error but got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}
