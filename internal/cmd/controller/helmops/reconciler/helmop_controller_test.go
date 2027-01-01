//go:generate go tool -modfile ../../../../../gotools/mockgen/go.mod mockgen --build_flags=--mod=mod -destination=../../../../mocks/scheduler_mock.go -package=mocks github.com/reugn/go-quartz/quartz Scheduler,ScheduledJob

package reconciler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"go.uber.org/mock/gomock"

	"github.com/rancher/fleet/internal/cmd/controller/finalize"
	ctrlquartz "github.com/rancher/fleet/internal/cmd/controller/quartz"
	"github.com/rancher/fleet/internal/mocks"
	fleet "github.com/rancher/fleet/pkg/apis/fleet.cattle.io/v1alpha1"
	"github.com/rancher/wrangler/v3/pkg/genericcondition"
	"github.com/reugn/go-quartz/quartz"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	helmRepoIndex = `apiVersion: v1
entries:
  alpine:
    - created: 2016-10-06T16:23:20.499814565-06:00
      description: Deploy a basic Alpine Linux pod
      digest: 99c76e403d752c84ead610644d4b1c2f2b453a74b921f422b9dcb8a7c8b559cd
      home: https://helm.sh/helm
      name: alpine
      sources:
      - https://github.com/helm/helm
      urls:
      - https://technosophos.github.io/tscharts/alpine-0.2.0.tgz
      version: 0.2.0
    - created: 2016-10-06T16:23:20.499543808-06:00
      description: Deploy a basic Alpine Linux pod
      digest: 515c58e5f79d8b2913a10cb400ebb6fa9c77fe813287afbacf1a0b897cd78727
      home: https://helm.sh/helm
      name: alpine
      sources:
      - https://github.com/helm/helm
      urls:
      - https://technosophos.github.io/tscharts/alpine-0.1.0.tgz
      version: 0.1.0
  nginx:
    - created: 2016-10-06T16:23:20.499543808-06:00
      description: Create a basic nginx HTTP server
      digest: aaff4545f79d8b2913a10cb400ebb6fa9c77fe813287afbacf1a0b897cdffffff
      home: https://helm.sh/helm
      name: nginx
      sources:
      - https://github.com/helm/charts
      urls:
      - https://technosophos.github.io/tscharts/nginx-0.1.0.tgz
      version: 0.1.0
generated: 2016-10-06T16:23:20.499029981-06:00`
)

func createHelmServer() *httptest.Server {
	return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, helmRepoIndex)
	}))
}

func createHelmServerWithErrorHTML() *httptest.Server {
	return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `<!DOCTYPE html><html><head><meta charset=\"utf-8\"><body><p>Some irrelevant content here</p></body></html>`)
	}))
}

func getCondition(helmop *fleet.HelmOp, condType string) (genericcondition.GenericCondition, bool) {
	for _, cond := range helmop.Status.Conditions {
		if cond.Type == condType {
			return cond, true
		}
	}
	return genericcondition.GenericCondition{}, false
}

func TestReconcile_Validate(t *testing.T) {
	cases := []struct {
		name   string
		helmop fleet.HelmOp
		err    string
	}{
		{
			name: "error if Helm spec is empty",
			helmop: fleet.HelmOp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "helmop",
					Namespace: "default",
				},
				Spec: fleet.HelmOpSpec{},
			},
			err: "helm options are empty",
		},
		{
			name: "error if tarball chart with non-empty repo",
			helmop: fleet.HelmOp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "helmop",
					Namespace: "default",
				},
				Spec: fleet.HelmOpSpec{
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{
								Chart: "https://foo.bar/baz.tgz",
								Repo:  "non-empty",
							},
						},
					},
				},
			},
			err: "tarball chart with a non-empty repo field",
		},
		{
			name: "error if tarball chart with non-empty nor wildcard version",
			helmop: fleet.HelmOp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "helmop",
					Namespace: "default",
				},
				Spec: fleet.HelmOpSpec{
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{
								Chart:   "https://foo.bar/baz.tgz",
								Version: "1.2.3",
							},
						},
					},
				},
			},
			err: "tarball chart with a non-empty version field",
		},
		{
			name: "error if tarball chart with 'latest' version",
			helmop: fleet.HelmOp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "helmop",
					Namespace: "default",
				},
				Spec: fleet.HelmOpSpec{
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{
								Chart:   "https://foo.bar/baz.tgz",
								Version: "latest",
							},
						},
					},
				},
			},
			err: "tarball chart with a non-empty version field",
		},
		{
			name: "error if tarball chart with wildcard version",
			helmop: fleet.HelmOp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "helmop",
					Namespace: "default",
				},
				Spec: fleet.HelmOpSpec{
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{
								Chart:   "https://foo.bar/baz.tgz",
								Version: "*",
							},
						},
					},
				},
			},
			err: "tarball chart with a non-empty version field",
		},
		{
			name: "error if OCI repo with non-empty chart",
			helmop: fleet.HelmOp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "helmop",
					Namespace: "default",
				},
				Spec: fleet.HelmOpSpec{
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{
								Chart:   "hello",
								Repo:    "oci://foo/bar/baz",
								Version: "*",
							},
						},
					},
				},
			},
			err: "OCI repository with a non-empty chart field",
		},
		{
			name: "error if non-OCI repo with empty chart",
			helmop: fleet.HelmOp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "helmop",
					Namespace: "default",
				},
				Spec: fleet.HelmOpSpec{
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{
								Repo: "https://foo/bar/baz",
							},
						},
					},
				},
			},
			err: "non-OCI repository with an empty chart field",
		},
		{
			name: "error if non-tarball chart with empty repo",
			helmop: fleet.HelmOp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "helmop",
					Namespace: "default",
				},
				Spec: fleet.HelmOpSpec{
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{
								Chart: "foo",
							},
						},
					},
				},
			},
			err: "non-tarball chart with an empty repo field",
		},
		{
			// A HelmOp reaches the same diff.comparePatches a fleet.yaml does, but
			// never goes through bundlereader.validateFleetYAML, so these two cases
			// pin that the shared rules run here too.
			name: "error if a comparePatch name is not a valid regular expression",
			helmop: fleet.HelmOp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "helmop",
					Namespace: "default",
				},
				Spec: fleet.HelmOpSpec{
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{
								Chart: "chart",
								Repo:  "https://foo.bar",
							},
							Diff: &fleet.DiffOptions{
								ComparePatches: []fleet.ComparePatch{
									{Name: "foo["},
								},
							},
						},
					},
				},
			},
			err: `spec.diff.comparePatches[0].name: invalid regular expression "foo["`,
		},
		{
			name: "error if a comparePatch operation is not supported",
			helmop: fleet.HelmOp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "helmop",
					Namespace: "default",
				},
				Spec: fleet.HelmOpSpec{
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{
								Chart: "chart",
								Repo:  "https://foo.bar",
							},
						},
						Targets: []fleet.BundleTarget{
							{
								Name: "dev",
								BundleDeploymentOptions: fleet.BundleDeploymentOptions{
									Diff: &fleet.DiffOptions{
										ComparePatches: []fleet.ComparePatch{
											{
												Name: "my-svc",
												Operations: []fleet.Operation{
													{Op: "remove", Path: "/spec/clusterIP"},
													{Op: "bogus"},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
			err: `spec.targets[0].diff.comparePatches[0].operations[1].op: unsupported operation "bogus"`,
		},
		{
			name: "error if a comparePatch operation path is not a JSON pointer",
			helmop: fleet.HelmOp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "helmop",
					Namespace: "default",
				},
				Spec: fleet.HelmOpSpec{
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{
								Chart: "chart",
								Repo:  "https://foo.bar",
							},
							Diff: &fleet.DiffOptions{
								ComparePatches: []fleet.ComparePatch{
									{
										Name: "my-svc",
										Operations: []fleet.Operation{
											{Op: "remove", Path: "spec.clusterIP"},
										},
									},
								},
							},
						},
					},
				},
			},
			err: `spec.diff.comparePatches[0].operations[0].path: invalid JSON pointer "spec.clusterIP"`,
		},
		{
			name: "error if a comparePatch jsonPointer is not a JSON pointer",
			helmop: fleet.HelmOp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "helmop",
					Namespace: "default",
				},
				Spec: fleet.HelmOpSpec{
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{
								Chart: "chart",
								Repo:  "https://foo.bar",
							},
						},
						Targets: []fleet.BundleTarget{
							{
								Name: "dev",
								BundleDeploymentOptions: fleet.BundleDeploymentOptions{
									Diff: &fleet.DiffOptions{
										ComparePatches: []fleet.ComparePatch{
											{
												Name:         "my-svc",
												JsonPointers: []string{"spec.replicas"},
											},
										},
									},
								},
							},
						},
					},
				},
			},
			err: `spec.targets[0].diff.comparePatches[0].jsonPointers[0]: invalid JSON pointer "spec.replicas"`,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()
			scheme := runtime.NewScheme()
			utilruntime.Must(batchv1.AddToScheme(scheme))

			namespacedName := types.NamespacedName{Name: c.helmop.Name, Namespace: c.helmop.Namespace}
			client := mocks.NewMockK8sClient(mockCtrl)
			client.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(1).DoAndReturn(
				func(ctx context.Context, req types.NamespacedName, fh *fleet.HelmOp, opts ...any) error {
					fh.Name = c.helmop.Name
					fh.Namespace = c.helmop.Namespace
					fh.Spec = c.helmop.Spec

					controllerutil.AddFinalizer(fh, finalize.HelmOpFinalizer)
					return nil
				},
			)

			client.EXPECT().Get(gomock.Any(), namespacedName, matchesBundle(c.helmop.Name, c.helmop.Namespace), gomock.Any()).
				DoAndReturn(
					func(ctx context.Context, req types.NamespacedName, bundle *fleet.Bundle, opts ...any) error {
						bundle.ObjectMeta = metav1.ObjectMeta{
							Name:      c.helmop.Name,
							Namespace: c.helmop.Namespace,
						}
						bundle.Spec.HelmOpOptions = &fleet.BundleHelmOptions{
							SecretName: "foo", // prevent collision errors; the value does not matter.
						}

						return nil
					},
				).AnyTimes()

			// expected from addFinalizer
			client.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().Return(nil)
			client.EXPECT().Update(gomock.Any(), gomock.Any()).AnyTimes().Return(nil)

			statusClient := mocks.NewMockStatusWriter(mockCtrl)
			client.EXPECT().Status().Return(statusClient)
			statusClient.EXPECT().Patch(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any())

			scheduler := mocks.NewMockScheduler(mockCtrl)

			if len(c.err) > 0 {
				job := mocks.NewMockScheduledJob(mockCtrl)
				scheduler.EXPECT().GetScheduledJob(gomock.Any()).Return(job, nil)
				scheduler.EXPECT().DeleteJob(gomock.Any()).Return(nil)
			}

			r := HelmOpReconciler{
				Client:    client,
				Scheme:    scheme,
				Scheduler: scheduler,
			}

			ctx := context.TODO()

			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: namespacedName})
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("unexpected error:\r\n\twanted\r\n\t\t%q in error message,\r\n\tgot \r\n\t\t%v", c.err, err)
			}

		})
	}
}

func TestReconcile_ErrorCreatingBundleIsShownInStatus(t *testing.T) {
	t.Run("propagating error seen when getting the bundle", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()
		scheme := runtime.NewScheme()
		utilruntime.Must(batchv1.AddToScheme(scheme))
		helmop := fleet.HelmOp{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "helmop",
				Namespace: "default",
			},
		}
		namespacedName := types.NamespacedName{Name: helmop.Name, Namespace: helmop.Namespace}
		client := mocks.NewMockK8sClient(mockCtrl)
		client.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(1).DoAndReturn(
			func(ctx context.Context, req types.NamespacedName, fh *fleet.HelmOp, opts ...any) error {
				fh.Name = helmop.Name
				fh.Namespace = helmop.Namespace
				fh.Spec.Helm = &fleet.HelmOptions{
					Chart: "chart.tgz",
				}
				fh.Status = fleet.HelmOpStatus{}

				controllerutil.AddFinalizer(fh, finalize.HelmOpFinalizer)
				return nil
			},
		)

		client.EXPECT().Get(gomock.Any(), gomock.Any(), OfType(&fleet.Bundle{}), gomock.Any()).Times(1).DoAndReturn(
			func(ctx context.Context, req types.NamespacedName, bundle *fleet.Bundle, opts ...any) error {
				return errors.New("this is a test error")
			},
		)

		client.EXPECT().Get(gomock.Any(), gomock.Any(), OfType(&fleet.HelmOp{}), gomock.Any()).Times(1).DoAndReturn(
			func(ctx context.Context, req types.NamespacedName, bundle *fleet.HelmOp, opts ...any) error {
				return nil
			},
		)

		client.EXPECT().List(gomock.Any(), gomock.AssignableToTypeOf(&fleet.PolicyList{}), gomock.Any()).Return(nil)

		expectCABundleLookup(client)

		statusClient := mocks.NewMockStatusWriter(mockCtrl)
		client.EXPECT().Status().Return(statusClient).Times(1)
		statusClient.EXPECT().Patch(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Do(
			func(ctx context.Context, helmop *fleet.HelmOp, patch crclient.Patch, opts ...any) {
				c, found := getCondition(helmop, fleet.HelmOpAcceptedCondition)
				if !found {
					t.Errorf("expecting to find the %s condition and could not find it.", fleet.HelmOpAcceptedCondition)
				}
				if c.Message != "this is a test error" {
					t.Errorf("expecting message [this is a test error] in condition, got [%s]", c.Message)
				}
			},
		).Times(1)

		r := HelmOpReconciler{
			Client: client,
			Scheme: scheme,
		}

		ctx := context.TODO()

		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: namespacedName})
		if err == nil {
			t.Errorf("expecting error, got nil")
		}
		if err.Error() != "this is a test error" {
			t.Errorf("expecting error: [this is a test error], got %v", err.Error())
		}
		if res.RequeueAfter != 0 {
			t.Errorf("expecting no requeue when there's an error, but got RequeueAfter: %v", res.RequeueAfter)
		}
	})

	t.Run("propagating error from Helm registry without HTML response body", func(t *testing.T) {
		svr := createHelmServerWithErrorHTML()
		defer svr.Close()

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()
		scheme := runtime.NewScheme()
		utilruntime.Must(batchv1.AddToScheme(scheme))
		helmop := fleet.HelmOp{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "helmop",
				Namespace: "default",
			},
			Spec: fleet.HelmOpSpec{
				BundleSpec: fleet.BundleSpec{
					BundleDeploymentOptions: fleet.BundleDeploymentOptions{
						Helm: &fleet.HelmOptions{
							Repo:    svr.URL,
							Chart:   "alpine",
							Version: "0.1.0", // static version
						},
					},
				},
				InsecureSkipTLSverify: true,
			},
		}

		namespacedName := types.NamespacedName{Name: helmop.Name, Namespace: helmop.Namespace}
		client := mocks.NewMockK8sClient(mockCtrl)
		client.EXPECT().Get(gomock.Any(), gomock.Any(), OfType(&fleet.HelmOp{}), gomock.Any()).Times(1).DoAndReturn(
			func(ctx context.Context, req types.NamespacedName, fh *fleet.HelmOp, opts ...any) error {
				fh.Name = helmop.Name
				fh.Namespace = helmop.Namespace
				fh.Spec = helmop.Spec
				fh.Status = fleet.HelmOpStatus{}

				controllerutil.AddFinalizer(fh, finalize.HelmOpFinalizer)
				return nil
			},
		)

		client.EXPECT().Get(gomock.Any(), gomock.Any(), OfType(&fleet.Bundle{}), gomock.Any()).AnyTimes().DoAndReturn(
			func(ctx context.Context, req types.NamespacedName, bundle *fleet.Bundle, opts ...any) error {
				bundle.Spec.HelmOpOptions = &fleet.BundleHelmOptions{}
				return nil
			},
		)

		client.EXPECT().Get(gomock.Any(), gomock.Any(), OfType(&fleet.HelmOp{}), gomock.Any()).AnyTimes().DoAndReturn(
			func(ctx context.Context, req types.NamespacedName, helmOp *fleet.HelmOp, opts ...any) error {
				return nil
			},
		)

		// Fall-back CA bundle look-up (cattle-system/tls-ca and tls-ca-additional).
		expectCABundleLookup(client)

		statusClient := mocks.NewMockStatusWriter(mockCtrl)
		client.EXPECT().Status().Return(statusClient).Times(1)
		statusClient.EXPECT().Patch(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Do(
			func(ctx context.Context, helmop *fleet.HelmOp, patch crclient.Patch, opts ...any) {
				c, found := getCondition(helmop, fleet.HelmOpAcceptedCondition)
				if !found {
					t.Errorf("expecting to find the %s condition and could not find it.", fleet.HelmOpAcceptedCondition)
				}
				if !strings.Contains(c.Message, "404") {
					t.Errorf("expecting message to contain [404] in condition, got [%s]", c.Message)
				}
			},
		).Times(1)

		r := HelmOpReconciler{
			Client: client,
			Scheme: scheme,
		}

		ctx := context.TODO()

		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: namespacedName})
		if err == nil {
			t.Errorf("expecting error, got nil")
		}

		errRegex := "could not get a chart version.*error code: 404"
		match, rErr := regexp.MatchString(errRegex, err.Error())
		if rErr != nil {
			t.Errorf("something went wrong when compiling the regex: %v", rErr)
		}
		if !match {
			t.Errorf("expecting error matching %q, got %v", errRegex, err)
		}
		if res.RequeueAfter != 0 {
			t.Errorf("expecting no requeue when there's an error, but got RequeueAfter: %v", res.RequeueAfter)
		}
	})
}

// Validates that the HelmOps reconciler will not create a bundle if another bundle exists with the same name, for
// instance a gitOps bundle.
func TestReconcile_ErrorCreatingBundleIfBundleWithSameNameExists(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	scheme := runtime.NewScheme()
	utilruntime.Must(batchv1.AddToScheme(scheme))
	helmop := fleet.HelmOp{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-workload",
			Namespace: "default",
		},
	}
	namespacedName := types.NamespacedName{Name: helmop.Name, Namespace: helmop.Namespace}
	client := mocks.NewMockK8sClient(mockCtrl)
	client.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(1).DoAndReturn(
		func(ctx context.Context, req types.NamespacedName, fh *fleet.HelmOp, opts ...any) error {
			fh.Name = helmop.Name
			fh.Namespace = helmop.Namespace
			fh.Spec.Helm = &fleet.HelmOptions{
				Chart: "chart.tgz",
			}
			fh.Status = fleet.HelmOpStatus{}

			controllerutil.AddFinalizer(fh, finalize.HelmOpFinalizer)
			return nil
		},
	)

	client.EXPECT().Get(gomock.Any(), namespacedName, OfType(&fleet.Bundle{}), gomock.Any()).DoAndReturn(
		func(ctx context.Context, req types.NamespacedName, bundle *fleet.Bundle, opts ...any) error {
			bundle.ObjectMeta = metav1.ObjectMeta{
				Name:            "my-workload",
				Namespace:       "default",
				ResourceVersion: "1",
			}
			return nil
		},
	)
	client.EXPECT().Get(gomock.Any(), namespacedName, OfType(&fleet.HelmOp{}), gomock.Any()).Return(nil)

	client.EXPECT().List(gomock.Any(), gomock.AssignableToTypeOf(&fleet.PolicyList{}), gomock.Any()).Return(nil)
	expectCABundleLookup(client)

	expectedErrorMsg := "non-helmops bundle already exists"
	statusClient := mocks.NewMockStatusWriter(mockCtrl)
	client.EXPECT().Status().Return(statusClient).Times(1)
	statusClient.EXPECT().Patch(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Do(
		func(ctx context.Context, helmop *fleet.HelmOp, patch crclient.Patch, opts ...any) {
			c, found := getCondition(helmop, fleet.HelmOpAcceptedCondition)
			if !found {
				t.Errorf("expecting to find the %s condition and could not find it.", fleet.HelmOpAcceptedCondition)
			}
			if !strings.Contains(c.Message, expectedErrorMsg) {
				t.Errorf("expecting message [%s] in condition, got [%s]", expectedErrorMsg, c.Message)
			}
		},
	).Times(1)

	r := HelmOpReconciler{
		Client: client,
		Scheme: scheme,
	}

	ctx := context.TODO()

	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: namespacedName})
	if err == nil {
		t.Errorf("expecting error, got nil")
	}

	if err != nil && !strings.Contains(err.Error(), expectedErrorMsg) {
		t.Errorf("expecting error: [%s], got %v", expectedErrorMsg, err.Error())
	}

	if res.RequeueAfter != 0 {
		t.Errorf("expecting no requeue when there's an error, but got RequeueAfter: %v", res.RequeueAfter)
	}
}

func TestReconcile_CreatesBundleAndUpdatesStatus(t *testing.T) {
	svr1 := createHelmServer()
	defer svr1.Close()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	scheme := runtime.NewScheme()
	utilruntime.Must(batchv1.AddToScheme(scheme))
	helmop := fleet.HelmOp{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "helmop",
			Namespace: "default",
		},
	}
	namespacedName := types.NamespacedName{Name: helmop.Name, Namespace: helmop.Namespace}
	client := mocks.NewMockK8sClient(mockCtrl)
	client.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(1).DoAndReturn(
		func(ctx context.Context, req types.NamespacedName, fh *fleet.HelmOp, opts ...any) error {
			fh.Name = helmop.Name
			fh.Namespace = helmop.Namespace
			fh.Spec.InsecureSkipTLSverify = true
			fh.Spec.Helm = &fleet.HelmOptions{
				Repo:    svr1.URL,
				Chart:   "alpine",
				Version: "0.x.x",
			}
			fh.Status = fleet.HelmOpStatus{}

			controllerutil.AddFinalizer(fh, finalize.HelmOpFinalizer)
			return nil
		},
	)

	client.EXPECT().Get(gomock.Any(), namespacedName, gomock.Any(), gomock.Any()).Times(1).
		DoAndReturn(
			func(ctx context.Context, req types.NamespacedName, bundle *fleet.Bundle, opts ...any) error {
				return k8serrors.NewNotFound(schema.GroupResource{}, "Not found")
			},
		)

	client.EXPECT().Create(gomock.Any(), matchesBundle(helmop.Name, helmop.Namespace), gomock.Any()).
		DoAndReturn(
			func(ctx context.Context, bundle *fleet.Bundle, opts ...any) error {
				return nil
			},
		)

	client.EXPECT().Get(gomock.Any(), gomock.Any(), &fleet.HelmOp{}, gomock.Any()).Times(1).DoAndReturn(
		func(ctx context.Context, req types.NamespacedName, _ *fleet.HelmOp, opts ...any) error {
			return nil
		},
	)

	// Fall-back CA bundle look-up (cattle-system/tls-ca and tls-ca-additional).
	expectCABundleLookup(client)

	statusClient := mocks.NewMockStatusWriter(mockCtrl)
	client.EXPECT().Status().Return(statusClient).Times(1)
	statusClient.EXPECT().Patch(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Do(
		func(ctx context.Context, helmop *fleet.HelmOp, patch crclient.Patch, opts ...any) {
			// version in status should be the one in the spec
			if helmop.Status.Version != "0.2.0" {
				t.Errorf("expecting Status.Version == 0.2.0, got %q", helmop.Status.Version)
			}
		},
	).Times(1)

	// Note: this test case does not try to fetch the actual version from the Helm registry, because the repo field
	// is empty.

	r := HelmOpReconciler{
		Client: client,
		Scheme: scheme,
	}

	ctx := context.TODO()

	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: namespacedName})
	if err != nil {
		t.Errorf("found unexpected error %v", err)
	}
	if res.RequeueAfter != 0 {
		t.Errorf("expecting no requeue on successful reconciliation, but got RequeueAfter: %v", res.RequeueAfter)
	}
}

func TestHandleVersion_CachedStatus(t *testing.T) {
	cases := []struct {
		name      string
		requested string
		previous  string
		status    string
		expected  string
	}{
		{
			name:      "exact version with empty cached status",
			requested: "0.1.0",
			previous:  "0.1.0",
			expected:  "0.1.0",
		},
		{
			name:      "constraint with empty cached status",
			requested: "0.x.x",
			previous:  "0.1.0",
			expected:  "0.2.0",
		},
		{
			name:      "changed exact version with empty cached status",
			requested: "0.2.0",
			previous:  "0.1.0",
			expected:  "0.2.0",
		},
		{
			name:      "exact version with populated status",
			requested: "0.1.0",
			previous:  "0.1.0",
			status:    "0.1.0",
			expected:  "0.1.0",
		},
		{
			name:      "constraint with populated status",
			requested: "0.x.x",
			previous:  "0.1.0",
			status:    "0.1.0",
			expected:  "0.2.0",
		},
		{
			name:      "exact version with stale populated status",
			requested: "0.2.0",
			previous:  "0.2.0",
			status:    "0.1.0",
			expected:  "0.2.0",
		},
		{
			name:      "constraint with stale populated status",
			requested: "0.x.x",
			previous:  "0.2.0",
			status:    "0.1.0",
			expected:  "0.2.0",
		},
		{
			name:      "changed exact version with stale populated status",
			requested: "0.2.0",
			previous:  "0.1.0",
			status:    "0.0.5",
			expected:  "0.2.0",
		},
		{
			name:      "intentional downgrade with stale populated status",
			requested: "0.1.0",
			previous:  "0.2.0",
			status:    "0.0.5",
			expected:  "0.1.0",
		},
		{
			name:      "exact version with status ahead of bundle",
			requested: "0.2.0",
			previous:  "0.1.0",
			status:    "0.2.0",
			expected:  "0.2.0",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svr := createHelmServer()
			defer svr.Close()

			client := mocks.NewMockK8sClient(gomock.NewController(t))
			expectCABundleLookup(client)
			r := HelmOpReconciler{Client: client}
			helmop := &fleet.HelmOp{
				Spec: fleet.HelmOpSpec{
					InsecureSkipTLSverify: true,
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{
								Repo:    svr.URL,
								Chart:   "alpine",
								Version: tc.requested,
							},
						},
					},
				},
				Status: fleet.HelmOpStatus{Version: tc.status},
			}
			bundle := r.calculateBundle(helmop.DeepCopy())
			oldBundle := bundle.DeepCopy()
			oldBundle.Spec.Helm.Version = tc.previous

			if err := r.handleVersion(t.Context(), oldBundle, bundle, helmop); err != nil {
				t.Fatal(err)
			}
			if got := bundle.Spec.Helm.Version; got != tc.expected {
				t.Errorf("expected bundle version %q, got %q", tc.expected, got)
			}
			if got := helmop.Status.Version; got != tc.expected {
				t.Errorf("expected status version %q, got %q", tc.expected, got)
			}
		})
	}
}

func TestHandleVersion_PollingWithInconsistentCachedStatus(t *testing.T) {
	for _, version := range []string{"0.x.x", "*", ""} {
		for _, cachedVersion := range []string{"", "0.0.5"} {
			t.Run(version+"/status="+cachedVersion, func(t *testing.T) {
				// The polling job owns version resolution. This path must not need
				// credentials or a registry lookup to preserve its previous result.
				client := mocks.NewMockK8sClient(gomock.NewController(t))
				r := HelmOpReconciler{Client: client}
				helmop := &fleet.HelmOp{
					Spec: fleet.HelmOpSpec{
						PollingInterval: &metav1.Duration{Duration: time.Minute},
						BundleSpec: fleet.BundleSpec{
							BundleDeploymentOptions: fleet.BundleDeploymentOptions{
								Helm: &fleet.HelmOptions{
									Repo:    "oci://registry.invalid/charts/alpine",
									Version: version,
								},
							},
						},
					},
					Status: fleet.HelmOpStatus{Version: cachedVersion},
				}
				bundle := r.calculateBundle(helmop)
				oldBundle := bundle.DeepCopy()
				oldBundle.Spec.Helm.Version = "0.1.0"

				if err := r.handleVersion(t.Context(), oldBundle, bundle, helmop); err != nil {
					t.Fatal(err)
				}
				if got := bundle.Spec.Helm.Version; got != "0.1.0" {
					t.Errorf("expected previous bundle version 0.1.0, got %q", got)
				}
				if helmop.Status.Version != cachedVersion {
					t.Errorf("expected status version to remain untouched, got %q", helmop.Status.Version)
				}
			})
		}
	}
}

func TestReconcile_ManagePollingJobs(t *testing.T) {
	svr1 := createHelmServer()
	defer svr1.Close()

	svr2 := createHelmServer()
	defer svr2.Close()

	cases := []struct {
		name                   string
		helmOp                 fleet.HelmOp
		expectedSchedulerCalls func(*gomock.Controller, *mocks.MockScheduler, fleet.HelmOp)
		expectedError          string
	}{
		{
			name: "does not poll if the version is static",
			helmOp: fleet.HelmOp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "helmop",
					Namespace: "default",
				},
				Spec: fleet.HelmOpSpec{
					InsecureSkipTLSverify: true,
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{
								Repo:    svr1.URL,
								Chart:   "alpine",
								Version: "0.1.0", // static version
							},
						},
					},
				},
			},
			expectedSchedulerCalls: func(_ *gomock.Controller, scheduler *mocks.MockScheduler, helmop fleet.HelmOp) {
				scheduler.EXPECT().GetScheduledJob(gomock.Any()).Return(nil, quartz.ErrJobNotFound)

				// No job expected to be created nor deleted
			},
		},
		{
			name: "deletes existing polling job when the version is static",
			helmOp: fleet.HelmOp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "helmop",
					Namespace: "default",
				},
				Spec: fleet.HelmOpSpec{
					InsecureSkipTLSverify: true,
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{
								Repo:    svr1.URL,
								Chart:   "alpine",
								Version: "0.1.0", // static version
							},
						},
					},
				},
			},
			expectedSchedulerCalls: func(ctrl *gomock.Controller, scheduler *mocks.MockScheduler, helmop fleet.HelmOp) {
				job := mocks.NewMockScheduledJob(ctrl)
				scheduler.EXPECT().GetScheduledJob(gomock.Any()).Return(job, nil)
				scheduler.EXPECT().DeleteJob(gomock.Any()).Return(nil)
			},
		},
		{
			name: "does not poll if the polling interval is not set",
			helmOp: fleet.HelmOp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "helmop",
					Namespace: "default",
				},
				Spec: fleet.HelmOpSpec{
					InsecureSkipTLSverify: true,
					// polling interval not set
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{
								Repo:    svr1.URL,
								Chart:   "alpine",
								Version: "0.x.x",
							},
						},
					},
				},
			},
			expectedSchedulerCalls: func(_ *gomock.Controller, scheduler *mocks.MockScheduler, helmop fleet.HelmOp) {
				scheduler.EXPECT().GetScheduledJob(gomock.Any()).Return(nil, quartz.ErrJobNotFound)

				// No job expected to be created nor deleted
			},
		},
		{
			name: "deletes existing polling job when the polling interval is not set",
			helmOp: fleet.HelmOp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "helmop",
					Namespace: "default",
				},
				Spec: fleet.HelmOpSpec{
					InsecureSkipTLSverify: true,
					// polling interval not set
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{
								Repo:    svr1.URL,
								Chart:   "alpine",
								Version: "0.x.x",
							},
						},
					},
				},
			},
			expectedSchedulerCalls: func(ctrl *gomock.Controller, scheduler *mocks.MockScheduler, helmop fleet.HelmOp) {
				job := mocks.NewMockScheduledJob(ctrl)
				scheduler.EXPECT().GetScheduledJob(gomock.Any()).Return(job, nil)
				scheduler.EXPECT().DeleteJob(gomock.Any()).Return(nil)
			},
		},
		{
			name: "does not poll if the polling interval is set to 0",
			helmOp: fleet.HelmOp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "helmop",
					Namespace: "default",
				},
				Spec: fleet.HelmOpSpec{
					InsecureSkipTLSverify: true,
					PollingInterval:       &metav1.Duration{Duration: 0 * time.Minute},
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{
								Repo:    svr1.URL,
								Chart:   "alpine",
								Version: "0.x.x",
							},
						},
					},
				},
			},
			expectedSchedulerCalls: func(_ *gomock.Controller, scheduler *mocks.MockScheduler, helmop fleet.HelmOp) {
				scheduler.EXPECT().GetScheduledJob(gomock.Any()).Return(nil, quartz.ErrJobNotFound)

				// No job expected to be created nor deleted
			},
		},
		{
			name: "deletes existing polling job when the polling interval is set to 0",
			helmOp: fleet.HelmOp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "helmop",
					Namespace: "default",
				},
				Spec: fleet.HelmOpSpec{
					InsecureSkipTLSverify: true,
					PollingInterval:       &metav1.Duration{Duration: 0 * time.Minute},
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{
								Repo:    svr1.URL,
								Chart:   "alpine",
								Version: "0.x.x",
							},
						},
					},
				},
			},
			expectedSchedulerCalls: func(ctrl *gomock.Controller, scheduler *mocks.MockScheduler, helmop fleet.HelmOp) {
				job := mocks.NewMockScheduledJob(ctrl)
				scheduler.EXPECT().GetScheduledJob(gomock.Any()).Return(job, nil)
				scheduler.EXPECT().DeleteJob(gomock.Any()).Return(nil)
			},
		},
		{
			name: "does not poll when referencing a tarball chart",
			helmOp: fleet.HelmOp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "helmop",
					Namespace: "default",
				},
				Spec: fleet.HelmOpSpec{
					PollingInterval:       &metav1.Duration{Duration: 1 * time.Minute},
					InsecureSkipTLSverify: true,
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{
								Chart: svr1.URL + "/alpine/alpine-0.1.0.tgz",
							},
						},
					},
				},
			},
			expectedSchedulerCalls: func(_ *gomock.Controller, scheduler *mocks.MockScheduler, helmop fleet.HelmOp) {
				scheduler.EXPECT().GetScheduledJob(gomock.Any()).Return(nil, quartz.ErrJobNotFound)

				// No job expected to be created nor deleted
			},
		},
		{
			name: "deletes existing polling job when referencing a tarball chart",
			helmOp: fleet.HelmOp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "helmop",
					Namespace: "default",
				},
				Spec: fleet.HelmOpSpec{
					PollingInterval:       &metav1.Duration{Duration: 1 * time.Minute},
					InsecureSkipTLSverify: true,
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{
								Chart: svr1.URL + "/alpine/alpine-0.1.0.tgz",
							},
						},
					},
				},
			},
			expectedSchedulerCalls: func(ctrl *gomock.Controller, scheduler *mocks.MockScheduler, helmop fleet.HelmOp) {
				job := mocks.NewMockScheduledJob(ctrl)
				scheduler.EXPECT().GetScheduledJob(gomock.Any()).Return(job, nil)
				scheduler.EXPECT().DeleteJob(gomock.Any()).Return(nil)
			},
		},
		{
			name: "returns an error when failing to delete a polling job",
			helmOp: fleet.HelmOp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "helmop",
					Namespace: "default",
				},
				Spec: fleet.HelmOpSpec{
					InsecureSkipTLSverify: true,
					PollingInterval:       &metav1.Duration{Duration: 0 * time.Minute},
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{
								Repo:    svr1.URL,
								Chart:   "alpine",
								Version: "0.x.x",
							},
						},
					},
				},
			},
			expectedSchedulerCalls: func(ctrl *gomock.Controller, scheduler *mocks.MockScheduler, helmop fleet.HelmOp) {
				job := mocks.NewMockScheduledJob(ctrl)
				scheduler.EXPECT().GetScheduledJob(gomock.Any()).Return(job, nil)
				scheduler.EXPECT().DeleteJob(gomock.Any()).Return(errors.New("something happened!"))
			},
			expectedError: "something happened!",
		},
		{
			name: "returns an error when failing to schedule a new job replacing an existing one",
			helmOp: fleet.HelmOp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "helmop",
					Namespace: "default",
					UID:       "foo",
				},
				Spec: fleet.HelmOpSpec{
					InsecureSkipTLSverify: true,
					PollingInterval:       &metav1.Duration{Duration: 1 * time.Minute},
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{
								Repo:    svr1.URL,
								Chart:   "alpine",
								Version: "0.x.x",
							},
						},
					},
				},
			},
			expectedSchedulerCalls: func(ctrl *gomock.Controller, scheduler *mocks.MockScheduler, helmop fleet.HelmOp) {
				trigger := quartz.NewSimpleTrigger(2 * helmop.Spec.PollingInterval.Duration)

				job := mocks.NewMockScheduledJob(ctrl)
				job.EXPECT().Trigger().Return(trigger)
				job.EXPECT().JobDetail().Return(nil)

				scheduler.EXPECT().GetScheduledJob(gomock.Any()).Return(job, nil)
				scheduler.EXPECT().ScheduleJob(matchesJobDetailReplace(helmop), gomock.Any()).Return(errors.New("something happened!"))
			},
			expectedError: "something happened!",
		},
		{
			name: "returns an error when failing to schedule a new job with no existing one",
			helmOp: fleet.HelmOp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "helmop",
					Namespace: "default",
					UID:       "foo",
				},
				Spec: fleet.HelmOpSpec{
					InsecureSkipTLSverify: true,
					PollingInterval:       &metav1.Duration{Duration: 1 * time.Minute},
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{
								Repo:    svr1.URL,
								Chart:   "alpine",
								Version: "0.x.x",
							},
						},
					},
				},
			},
			expectedSchedulerCalls: func(ctrl *gomock.Controller, scheduler *mocks.MockScheduler, helmop fleet.HelmOp) {
				scheduler.EXPECT().GetScheduledJob(gomock.Any()).Return(nil, quartz.ErrJobNotFound)
				scheduler.EXPECT().ScheduleJob(matchesJobDetailReplace(helmop), gomock.Any()).Return(errors.New("something happened!"))
			},
			expectedError: "something happened!",
		},
		{
			name: "creates a polling job if all conditions are met",
			helmOp: fleet.HelmOp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "helmop",
					Namespace: "default",
					UID:       "foo",
				},
				Spec: fleet.HelmOpSpec{
					InsecureSkipTLSverify: true,
					PollingInterval:       &metav1.Duration{Duration: 1 * time.Minute},
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{
								Repo:    svr1.URL,
								Chart:   "alpine",
								Version: "0.x.x",
							},
						},
					},
				},
			},
			expectedSchedulerCalls: func(_ *gomock.Controller, scheduler *mocks.MockScheduler, helmop fleet.HelmOp) {
				scheduler.EXPECT().GetScheduledJob(gomock.Any()).Return(nil, quartz.ErrJobNotFound)
				scheduler.EXPECT().ScheduleJob(matchesJobDetailReplace(helmop), gomock.Any()).Return(nil)
			},
		},
		{
			name: "does not create a polling job if the same one already exists",
			helmOp: fleet.HelmOp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "helmop",
					Namespace: "default",
				},
				Spec: fleet.HelmOpSpec{
					PollingInterval:       &metav1.Duration{Duration: 1 * time.Minute},
					InsecureSkipTLSverify: true,
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{
								Repo:    svr1.URL,
								Chart:   "alpine",
								Version: "0.x.x",
							},
						},
					},
				},
			},
			expectedSchedulerCalls: func(ctrl *gomock.Controller, scheduler *mocks.MockScheduler, helmop fleet.HelmOp) {
				trigger := ctrlquartz.NewControllerTrigger(helmop.Spec.PollingInterval.Duration, 0)
				job := newHelmPollingJob(nil, nil, helmop.Namespace, helmop.Name, *helmop.Spec.Helm)

				detail := quartz.NewJobDetail(job, nil)

				scheduled := mocks.NewMockScheduledJob(ctrl)
				scheduled.EXPECT().Trigger().Return(trigger)
				scheduled.EXPECT().JobDetail().Return(detail)

				scheduler.EXPECT().GetScheduledJob(gomock.Any()).Return(scheduled, nil)
			},
		},
		{
			name: "creates a polling job if the version constraint has changed",
			helmOp: fleet.HelmOp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "helmop",
					Namespace: "default",
					UID:       "foo",
				},
				Spec: fleet.HelmOpSpec{
					PollingInterval:       &metav1.Duration{Duration: 1 * time.Minute},
					InsecureSkipTLSverify: true,
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{
								Repo:    svr1.URL,
								Chart:   "alpine",
								Version: "0.2.x",
							},
						},
					},
				},
			},
			expectedSchedulerCalls: func(ctrl *gomock.Controller, scheduler *mocks.MockScheduler, helmop fleet.HelmOp) {
				oldHelmSpec := helmop.Spec.Helm.DeepCopy()
				oldHelmSpec.Version = "0.1.x"

				trigger := ctrlquartz.NewControllerTrigger(helmop.Spec.PollingInterval.Duration, 0)
				job := newHelmPollingJob(nil, nil, helmop.Namespace, helmop.Name, *oldHelmSpec)

				detail := quartz.NewJobDetail(job, nil)

				scheduled := mocks.NewMockScheduledJob(ctrl)
				scheduled.EXPECT().Trigger().Return(trigger)
				scheduled.EXPECT().JobDetail().Return(detail)

				scheduler.EXPECT().GetScheduledJob(gomock.Any()).Return(scheduled, nil)
				scheduler.EXPECT().ScheduleJob(matchesJobDetailReplace(helmop), gomock.Any()).Return(nil)
			},
		},
		{
			name: "creates a polling job if the Helm repo has changed",
			helmOp: fleet.HelmOp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "helmop",
					Namespace: "default",
					UID:       "foo",
				},
				Spec: fleet.HelmOpSpec{
					PollingInterval:       &metav1.Duration{Duration: 1 * time.Minute},
					InsecureSkipTLSverify: true,
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{
								Repo:    svr1.URL,
								Chart:   "alpine",
								Version: "0.2.x",
							},
						},
					},
				},
			},
			expectedSchedulerCalls: func(ctrl *gomock.Controller, scheduler *mocks.MockScheduler, helmop fleet.HelmOp) {
				oldHelmSpec := helmop.Spec.Helm.DeepCopy()
				oldHelmSpec.Repo = svr2.URL

				trigger := ctrlquartz.NewControllerTrigger(helmop.Spec.PollingInterval.Duration, 0)
				job := newHelmPollingJob(nil, nil, helmop.Namespace, helmop.Name, *oldHelmSpec)

				detail := quartz.NewJobDetail(job, nil)

				scheduled := mocks.NewMockScheduledJob(ctrl)
				scheduled.EXPECT().Trigger().Return(trigger)
				scheduled.EXPECT().JobDetail().Return(detail)

				scheduler.EXPECT().GetScheduledJob(gomock.Any()).Return(scheduled, nil)
				scheduler.EXPECT().ScheduleJob(matchesJobDetailReplace(helmop), gomock.Any()).Return(nil)
			},
		},
		{
			name: "creates a polling job if the Helm chart has changed",
			helmOp: fleet.HelmOp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "helmop",
					Namespace: "default",
					UID:       "foo",
				},
				Spec: fleet.HelmOpSpec{
					PollingInterval:       &metav1.Duration{Duration: 1 * time.Minute},
					InsecureSkipTLSverify: true,
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{
								Repo:    svr1.URL,
								Chart:   "nginx",
								Version: "0.1.x",
							},
						},
					},
				},
			},
			expectedSchedulerCalls: func(ctrl *gomock.Controller, scheduler *mocks.MockScheduler, helmop fleet.HelmOp) {
				oldHelmSpec := helmop.Spec.Helm.DeepCopy()
				oldHelmSpec.Chart = "alpine"

				trigger := ctrlquartz.NewControllerTrigger(helmop.Spec.PollingInterval.Duration, 0)
				job := newHelmPollingJob(nil, nil, helmop.Namespace, helmop.Name, *oldHelmSpec)

				detail := quartz.NewJobDetail(job, nil)

				scheduled := mocks.NewMockScheduledJob(ctrl)
				scheduled.EXPECT().Trigger().Return(trigger)
				scheduled.EXPECT().JobDetail().Return(detail)

				scheduler.EXPECT().GetScheduledJob(gomock.Any()).Return(scheduled, nil)
				scheduler.EXPECT().ScheduleJob(matchesJobDetailReplace(helmop), gomock.Any()).Return(nil)
			},
		},
		{
			name: "creates a polling job if the polling interval has changed",
			helmOp: fleet.HelmOp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "helmop",
					Namespace: "default",
					UID:       "foo",
				},
				Spec: fleet.HelmOpSpec{
					PollingInterval:       &metav1.Duration{Duration: 1 * time.Minute},
					InsecureSkipTLSverify: true,
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{
								Repo:    svr1.URL,
								Chart:   "alpine",
								Version: "0.1.x",
							},
						},
					},
				},
			},
			expectedSchedulerCalls: func(ctrl *gomock.Controller, scheduler *mocks.MockScheduler, helmop fleet.HelmOp) {
				trigger := ctrlquartz.NewControllerTrigger(2*helmop.Spec.PollingInterval.Duration, 0)
				job := newHelmPollingJob(nil, nil, helmop.Namespace, helmop.Name, *helmop.Spec.Helm)

				detail := quartz.NewJobDetail(job, nil)

				scheduled := mocks.NewMockScheduledJob(ctrl)
				scheduled.EXPECT().Trigger().Return(trigger)
				scheduled.EXPECT().JobDetail().Return(detail)

				scheduler.EXPECT().GetScheduledJob(gomock.Any()).Return(scheduled, nil)
				scheduler.EXPECT().ScheduleJob(matchesJobDetailReplace(helmop), gomock.Any()).Return(nil)
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {

			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()
			namespacedName := types.NamespacedName{Name: c.helmOp.Name, Namespace: c.helmOp.Namespace}
			client := mocks.NewMockK8sClient(mockCtrl)
			scheme := runtime.NewScheme()
			scheduler := mocks.NewMockScheduler(mockCtrl)

			r := HelmOpReconciler{
				Client:    client,
				Scheme:    scheme,
				Scheduler: scheduler,
			}

			ctx := context.TODO()

			// Initial reconcile get
			client.EXPECT().Get(gomock.Any(), gomock.Any(), &fleet.HelmOp{}, gomock.Any()).DoAndReturn(
				func(ctx context.Context, req types.NamespacedName, fh *fleet.HelmOp, opts ...any) error {
					fh.Name = c.helmOp.Name
					fh.Namespace = c.helmOp.Namespace
					fh.UID = c.helmOp.UID
					fh.Spec = c.helmOp.Spec
					controllerutil.AddFinalizer(fh, finalize.HelmOpFinalizer)
					return nil
				}).AnyTimes()

			// Check to create or update the bundle
			client.EXPECT().Get(gomock.Any(), namespacedName, matchesBundle(c.helmOp.Name, c.helmOp.Namespace), gomock.Any()).DoAndReturn(
				func(ctx context.Context, req types.NamespacedName, b *fleet.Bundle, opts ...any) error {
					b.Spec.HelmOpOptions = &fleet.BundleHelmOptions{
						SecretName: "foo", // prevent collision errors; the value does not matter.
					}
					return nil
				}).AnyTimes()

			client.EXPECT().Get(gomock.Any(), namespacedName, &fleet.Bundle{}, gomock.Any()).DoAndReturn(
				func(ctx context.Context, req types.NamespacedName, b *fleet.Bundle, opts ...any) error {
					b.Spec.HelmOpOptions = &fleet.BundleHelmOptions{
						SecretName: "foo", // prevent collision errors; the value does not matter.
					}
					return nil
				}).AnyTimes()

			// Only expected in happy cases. If errors happen, only status updates are expected.
			client.EXPECT().Update(gomock.Any(), matchesBundle(c.helmOp.Name, c.helmOp.Namespace), gomock.Any()).Return(nil).AnyTimes()

			// Fall-back CA bundle look-up (cattle-system/tls-ca and tls-ca-additional).
			expectCABundleLookup(client)

			statusClient := mocks.NewMockStatusWriter(mockCtrl)
			statusClient.EXPECT().Patch(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)

			client.EXPECT().Status().Return(statusClient).Times(1)

			c.expectedSchedulerCalls(mockCtrl, scheduler, c.helmOp)

			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: namespacedName})
			if (c.expectedError == "" && err != nil) ||
				(c.expectedError != "" && (err == nil || !strings.Contains(err.Error(), c.expectedError))) {
				t.Errorf("error mismatch: want %v, got %v", c.expectedError, err)
			}

		})
	}
}

type bundleMatcher struct {
	name      string
	namespace string
}

func matchesBundle(name, namespace string) gomock.Matcher {
	return &bundleMatcher{name: name, namespace: namespace}
}

func (b *bundleMatcher) Matches(x any) bool {
	ho, ok := x.(*fleet.Bundle)
	if !ok {
		return false
	}

	return ho.Name == b.name && ho.Namespace == b.namespace
}

func (b *bundleMatcher) String() string {
	return fmt.Sprintf("matches namespace %q and name %q", b.namespace, b.name)
}

type scheduledJobMatcher struct {
	replaceExisting bool
	key             *quartz.JobKey
}

func matchesJobDetailReplace(helmop fleet.HelmOp) gomock.Matcher {
	return &scheduledJobMatcher{replaceExisting: true, key: quartz.NewJobKey(string(helmop.UID))}
}

func (s *scheduledJobMatcher) Matches(x any) bool {
	jd, ok := x.(*quartz.JobDetail)
	if !ok {
		return false
	}

	if jd.JobKey() == nil {
		return false
	}

	if jd.Options() == nil {
		return false
	}

	return jd.JobKey().Equals(s.key) && jd.Options().Replace == s.replaceExisting
}

func (s *scheduledJobMatcher) String() string {
	return fmt.Sprintf("matches replace %t and job key %s", s.replaceExisting, s.key)
}

type typeMatcher struct{ t any }

func OfType(t any) gomock.Matcher {
	return &typeMatcher{t}
}

func (tm *typeMatcher) Matches(x any) bool {
	return reflect.TypeOf(x) == reflect.TypeOf(tm.t)
}

func (tm *typeMatcher) String() string {
	return "is of type " + reflect.TypeOf(tm.t).String()
}

// expectCABundleLookup sets up narrow mock expectations for the two cattle-system
// secrets read by GetRancherCABundle (tls-ca and tls-ca-additional), returning
// NotFound for both. This avoids an overly broad matcher that would silently
// absorb unrelated Secret Gets.
func expectCABundleLookup(client *mocks.MockK8sClient) {
	client.EXPECT().List(gomock.Any(), gomock.AssignableToTypeOf(&fleet.PolicyList{}), gomock.Any()).AnyTimes().Return(nil)
	client.EXPECT().Get(
		gomock.Any(),
		types.NamespacedName{Namespace: "cattle-system", Name: "tls-ca"},
		OfType(&corev1.Secret{}),
		gomock.Any(),
	).AnyTimes().DoAndReturn(func(_ context.Context, _ types.NamespacedName, _ *corev1.Secret, _ ...any) error {
		return k8serrors.NewNotFound(schema.GroupResource{}, "tls-ca")
	})
	client.EXPECT().Get(
		gomock.Any(),
		types.NamespacedName{Namespace: "cattle-system", Name: "tls-ca-additional"},
		OfType(&corev1.Secret{}),
		gomock.Any(),
	).AnyTimes().DoAndReturn(func(_ context.Context, _ types.NamespacedName, _ *corev1.Secret, _ ...any) error {
		return k8serrors.NewNotFound(schema.GroupResource{}, "tls-ca-additional")
	})
}

// TestValidateBundleSpec covers the rules a HelmOp shares with fleet.yaml through
// its embedded BundleSpec. A HelmOp never passes through
// bundlereader.validateFleetYAML, so without these the values would only fail on
// the agent, where the failure is logged and not surfaced to the user.
func TestValidateBundleSpec(t *testing.T) {
	diffWith := func(patches ...fleet.ComparePatch) fleet.BundleDeploymentOptions {
		return fleet.BundleDeploymentOptions{
			Diff: &fleet.DiffOptions{ComparePatches: patches},
		}
	}

	cases := []struct {
		name string
		spec fleet.BundleSpec
		err  string
	}{
		{
			name: "no diff options at all",
			spec: fleet.BundleSpec{},
		},
		{
			name: "valid name and operations",
			spec: fleet.BundleSpec{
				BundleDeploymentOptions: diffWith(fleet.ComparePatch{
					Name: ".*serv.*",
					Operations: []fleet.Operation{
						{Op: "remove", Path: "/spec/clusterIP"},
						{Op: "ignore"},
					},
				}),
			},
		},
		{
			name: "valid options on a target",
			spec: fleet.BundleSpec{
				Targets: []fleet.BundleTarget{
					{Name: "dev", BundleDeploymentOptions: diffWith(fleet.ComparePatch{Name: "my-svc"})},
				},
			},
		},
		{
			name: "invalid name at the spec level",
			spec: fleet.BundleSpec{
				BundleDeploymentOptions: diffWith(fleet.ComparePatch{Name: "a(b"}),
			},
			err: `spec.diff.comparePatches[0].name: invalid regular expression "a(b"`,
		},
		{
			name: "invalid operation at the spec level",
			spec: fleet.BundleSpec{
				BundleDeploymentOptions: diffWith(fleet.ComparePatch{
					Name:       "my-svc",
					Operations: []fleet.Operation{{Op: "bogus"}},
				}),
			},
			err: `spec.diff.comparePatches[0].operations[0].op: unsupported operation "bogus", valid values are: add, ignore, remove, replace, test`,
		},
		{
			// The second target, so a walk which only looked at the first would
			// still be caught.
			name: "invalid name on the second target",
			spec: fleet.BundleSpec{
				Targets: []fleet.BundleTarget{
					{Name: "first"},
					{Name: "second", BundleDeploymentOptions: diffWith(fleet.ComparePatch{Name: "*x"})},
				},
			},
			err: `spec.targets[1].diff.comparePatches[0].name: invalid regular expression "*x"`,
		},
		{
			name: "invalid operation on a target",
			spec: fleet.BundleSpec{
				Targets: []fleet.BundleTarget{
					{
						Name: "dev",
						BundleDeploymentOptions: diffWith(fleet.ComparePatch{
							Name:       "my-svc",
							Operations: []fleet.Operation{{Op: "copy", Path: "/spec/foo"}},
						}),
					},
				},
			},
			err: `spec.targets[0].diff.comparePatches[0].operations[0].op: unsupported operation "copy"`,
		},
		{
			name: "an operation without an op",
			spec: fleet.BundleSpec{
				BundleDeploymentOptions: diffWith(fleet.ComparePatch{
					Name:       "my-svc",
					Operations: []fleet.Operation{{Path: "/spec/clusterIP"}},
				}),
			},
			err: `spec.diff.comparePatches[0].operations[0].op: unsupported operation ""`,
		},
		{
			name: "valid jsonPointers and operation paths",
			spec: fleet.BundleSpec{
				BundleDeploymentOptions: diffWith(fleet.ComparePatch{
					Name:         "my-svc",
					JsonPointers: []string{"/spec/clusterIP", "/spec/a~0b"},
					Operations: []fleet.Operation{
						{Op: "remove", Path: "/spec/externalIPs/0"},
						{Op: "ignore", Path: "ignored, and never read"},
					},
				}),
			},
		},
		{
			name: "operation path which is not a JSON pointer",
			spec: fleet.BundleSpec{
				BundleDeploymentOptions: diffWith(fleet.ComparePatch{
					Name:       "my-svc",
					Operations: []fleet.Operation{{Op: "remove", Path: "spec.clusterIP"}},
				}),
			},
			err: `spec.diff.comparePatches[0].operations[0].path: invalid JSON pointer "spec.clusterIP": must start with "/", e.g. "/spec/clusterIP"`,
		},
		{
			name: "operation without a path",
			spec: fleet.BundleSpec{
				BundleDeploymentOptions: diffWith(fleet.ComparePatch{
					Name:       "my-svc",
					Operations: []fleet.Operation{{Op: "remove"}},
				}),
			},
			err: `spec.diff.comparePatches[0].operations[0].path: invalid JSON pointer "": must not be empty`,
		},
		{
			// The second target, so a walk which only looked at the first would
			// still be caught.
			name: "operation path on the second target",
			spec: fleet.BundleSpec{
				Targets: []fleet.BundleTarget{
					{Name: "first"},
					{
						Name: "second",
						BundleDeploymentOptions: diffWith(fleet.ComparePatch{
							Name:       "my-svc",
							Operations: []fleet.Operation{{Op: "remove", Path: "spec.clusterIP"}},
						}),
					},
				},
			},
			err: `spec.targets[1].diff.comparePatches[0].operations[0].path: invalid JSON pointer "spec.clusterIP"`,
		},
		{
			name: "jsonPointer which is not a JSON pointer",
			spec: fleet.BundleSpec{
				BundleDeploymentOptions: diffWith(fleet.ComparePatch{
					Name:         "my-svc",
					JsonPointers: []string{"/spec/ok", "spec.clusterIP"},
				}),
			},
			err: `spec.diff.comparePatches[0].jsonPointers[1]: invalid JSON pointer "spec.clusterIP"`,
		},
		{
			name: "jsonPointer on the second target",
			spec: fleet.BundleSpec{
				Targets: []fleet.BundleTarget{
					{Name: "first"},
					{
						Name: "second",
						BundleDeploymentOptions: diffWith(fleet.ComparePatch{
							Name:         "my-svc",
							JsonPointers: []string{""},
						}),
					},
				},
			},
			err: `spec.targets[1].diff.comparePatches[0].jsonPointers[0]: invalid JSON pointer "": must not be empty`,
		},
		{
			name: "valid helm.preserveOnReplace",
			spec: fleet.BundleSpec{
				BundleDeploymentOptions: fleet.BundleDeploymentOptions{Helm: &fleet.HelmOptions{
					Chart: "chart",
					PreserveOnReplace: []fleet.PreserveOnReplaceRule{{
						APIVersion: "v1", Kind: "PersistentVolumeClaim",
						Paths: []fleet.PreservedPath{{Path: "/spec/volumeName"}},
					}},
				}},
			},
		},
		{
			name: "invalid helm.preserveOnReplace on the second target",
			spec: fleet.BundleSpec{
				Targets: []fleet.BundleTarget{
					{Name: "first"},
					{
						Name: "second",
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{Helm: &fleet.HelmOptions{
							PreserveOnReplace: []fleet.PreserveOnReplaceRule{{
								APIVersion: "v1", Kind: "Pod", NameRegex: "a(b",
								Paths: []fleet.PreservedPath{{Path: "/spec/nodeName"}},
							}},
						}},
					},
				},
			},
			err: `spec.targets[1].helm.preserveOnReplace[0].nameRegex: invalid regular expression "a(b"`,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := validateBundleSpec(&c.spec)

			if c.err == "" {
				if err != nil {
					t.Errorf("validateBundleSpec() unexpected error: %v", err)
				}
				return
			}

			if err == nil {
				t.Errorf("validateBundleSpec() expected error containing %q, got nil", c.err)
				return
			}
			if !strings.Contains(err.Error(), c.err) {
				t.Errorf("validateBundleSpec() error = %q, expected to contain %q", err.Error(), c.err)
			}
		})
	}
}

func TestUsesPolling(t *testing.T) {
	interval := metav1.Duration{Duration: time.Minute}

	cases := []struct {
		name     string
		helmop   fleet.HelmOp
		expected bool
	}{
		{
			name: "polls for a version constraint",
			helmop: fleet.HelmOp{
				Spec: fleet.HelmOpSpec{
					PollingInterval: &interval,
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{Chart: "alpine", Version: ">= 1.0.0"},
						},
					},
				},
			},
			expected: true,
		},
		{
			name: "does not poll for an exact version",
			helmop: fleet.HelmOp{
				Spec: fleet.HelmOpSpec{
					PollingInterval: &interval,
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{Chart: "alpine", Version: "1.0.0"},
						},
					},
				},
			},
			expected: false,
		},
		{
			name: "does not poll for an exact version with build metadata",
			helmop: fleet.HelmOp{
				Spec: fleet.HelmOpSpec{
					PollingInterval: &interval,
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{Chart: "alpine", Version: "109.0.1+up1.0.2"},
						},
					},
				},
			},
			expected: false,
		},
		{
			name: "does not poll for an exact version with build metadata spelled as a tag",
			helmop: fleet.HelmOp{
				Spec: fleet.HelmOpSpec{
					PollingInterval: &interval,
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{Chart: "alpine", Version: "109.0.1_up1.0.2"},
						},
					},
				},
			},
			expected: false,
		},
		{
			name: "does not poll for a tarball chart",
			helmop: fleet.HelmOp{
				Spec: fleet.HelmOpSpec{
					PollingInterval: &interval,
					BundleSpec: fleet.BundleSpec{
						BundleDeploymentOptions: fleet.BundleDeploymentOptions{
							Helm: &fleet.HelmOptions{Chart: "https://foo.bar/alpine.tgz"},
						},
					},
				},
			},
			expected: false,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := usesPolling(c.helmop); got != c.expected {
				t.Errorf("expected %v, got %v", c.expected, got)
			}
		})
	}
}

func TestNormalizeHelmVersions(t *testing.T) {
	spec := fleet.BundleSpec{
		BundleDeploymentOptions: fleet.BundleDeploymentOptions{
			Helm: &fleet.HelmOptions{Version: "109.0.1_up1.0.2"},
		},
		Targets: []fleet.BundleTarget{
			{BundleDeploymentOptions: fleet.BundleDeploymentOptions{
				Helm: &fleet.HelmOptions{Version: "108.0.0_up1.0.0"},
			}},
			{BundleDeploymentOptions: fleet.BundleDeploymentOptions{
				Helm: &fleet.HelmOptions{Version: ">= 1.0.0"},
			}},
			{}, // no Helm options to normalize
		},
	}

	normalizeHelmVersions(&spec)

	if spec.Helm.Version != "109.0.1+up1.0.2" {
		t.Errorf("expected version %q, got %q", "109.0.1+up1.0.2", spec.Helm.Version)
	}

	if spec.Targets[0].Helm.Version != "108.0.0+up1.0.0" {
		t.Errorf("expected target version %q, got %q", "108.0.0+up1.0.0", spec.Targets[0].Helm.Version)
	}

	if spec.Targets[1].Helm.Version != ">= 1.0.0" {
		t.Errorf("expected target constraint to be left alone, got %q", spec.Targets[1].Helm.Version)
	}
}
