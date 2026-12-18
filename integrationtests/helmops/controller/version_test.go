package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/reugn/go-quartz/quartz"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/rancher/fleet/integrationtests/utils"
	"github.com/rancher/fleet/internal/cmd/controller/helmops/reconciler"
	fleet "github.com/rancher/fleet/pkg/apis/fleet.cattle.io/v1alpha1"
)

var _ = Describe("HelmOp resolved versions with stale status", func() {
	var helmOpName types.NamespacedName

	BeforeEach(func() {
		name, err := utils.NewNamespaceName()
		Expect(err).ToNot(HaveOccurred())
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		DeferCleanup(func() {
			Expect(k8sClient.Delete(ctx, ns)).To(Succeed())
		})
		helmOpName = types.NamespacedName{Name: "version-helmop", Namespace: name}
	})

	type versionScenario struct {
		polling          bool
		registryFailure  bool
		initialVersion   string
		cachedVersion    string
		requestedVersion string
	}

	DescribeTable("reconciles versions when cached status is stale",
		func(tc versionScenario) {
			var newerTagAvailable, registryUnavailable atomic.Bool
			var requests atomic.Int64
			newerTagAvailable.Store(tc.initialVersion == "0.2.0")
			svr := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v2/charts/alpine/tags/list" {
					http.NotFound(w, r)
					return
				}
				requests.Add(1)
				if registryUnavailable.Load() {
					http.Error(w, "chart tags unavailable", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if newerTagAvailable.Load() {
					fmt.Fprint(w, `{"name":"charts/alpine","tags":["0.1.0","0.2.0"]}`)
				} else {
					fmt.Fprint(w, `{"name":"charts/alpine","tags":["0.1.0"]}`)
				}
			}))
			DeferCleanup(svr.Close)

			helmop := newHelmOp(helmOpName, "stale-version-test-shard", "")
			helmop.Spec.Helm.Repo = "oci://" + strings.TrimPrefix(svr.URL, "https://") + "/charts/alpine"
			helmop.Spec.Helm.Version = tc.initialVersion
			helmop.Spec.InsecureSkipTLSverify = true
			if tc.polling {
				helmop.Spec.Helm.Version = "0.x.x"
				helmop.Spec.PollingInterval = &metav1.Duration{Duration: time.Hour}
			}
			Expect(k8sClient.Create(ctx, helmop)).To(Succeed())

			staleCopy := &fleet.HelmOp{}
			wrapped := &utils.StaleReadClient{
				Client:   k8sClient,
				Target:   helmOpName,
				CopyInto: copyHelmOpInto(staleCopy),
			}
			sched, err := quartz.NewStdScheduler()
			Expect(err).ToNot(HaveOccurred())
			DeferCleanup(func() { sched.Stop() })
			r := &reconciler.HelmOpReconciler{
				Client:    wrapped,
				Scheme:    k8sClient.Scheme(),
				Scheduler: sched,
				Workers:   1,
				Recorder:  &events.FakeRecorder{},
			}

			By("persisting the initially resolved version through the real API")
			_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: helmOpName})
			Expect(err).ToNot(HaveOccurred())
			if tc.polling {
				// Drive the job explicitly; the scheduler is never started, so
				// later registry changes cannot race the second reconcile.
				scheduled, err := sched.GetScheduledJob(quartz.NewJobKey(string(helmop.UID)))
				Expect(err).ToNot(HaveOccurred())
				Expect(scheduled.JobDetail().Job().Execute(ctx)).To(Succeed())
			}
			bundle := &fleet.Bundle{}
			Expect(k8sClient.Get(ctx, helmOpName, bundle)).To(Succeed())
			Expect(bundle.Spec.Helm.Version).To(Equal(tc.initialVersion))
			live := &fleet.HelmOp{}
			Expect(k8sClient.Get(ctx, helmOpName, live)).To(Succeed())
			Expect(live.Status.Version).To(Equal(tc.initialVersion))

			By("reconciling a new spec while only the first status read lags")
			live.Spec.ForceSyncGeneration++
			if tc.requestedVersion != "" {
				live.Spec.Helm.Version = tc.requestedVersion
			}
			Expect(k8sClient.Update(ctx, live)).To(Succeed())
			Expect(k8sClient.Get(ctx, helmOpName, live)).To(Succeed())
			live.DeepCopyInto(staleCopy)
			staleCopy.Status.Version = tc.cachedVersion
			wrapped.Arm(1)
			newerTagAvailable.Store(true)
			registryUnavailable.Store(tc.registryFailure)
			previousRequests := requests.Load()

			_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: helmOpName})
			if tc.registryFailure {
				Expect(err).To(MatchError(ContainSubstring("could not get a chart version")))
			} else {
				Expect(err).ToNot(HaveOccurred())
			}
			expectedVersion := tc.initialVersion
			if tc.requestedVersion != "" && !tc.registryFailure {
				expectedVersion = tc.requestedVersion
			}
			Expect(k8sClient.Get(ctx, helmOpName, bundle)).To(Succeed())
			Expect(bundle.Spec.Helm.Version).To(Equal(expectedVersion))
			if tc.registryFailure {
				Expect(bundle.Spec.ForceSyncGeneration).To(BeZero())
			} else {
				Expect(bundle.Spec.ForceSyncGeneration).To(Equal(live.Spec.ForceSyncGeneration))
			}
			Expect(k8sClient.Get(ctx, helmOpName, live)).To(Succeed())
			Expect(live.Status.Version).To(Equal(expectedVersion))
			if tc.polling {
				Expect(requests.Load()).To(Equal(previousRequests), "only the polling job should resolve a new version")
			}
		},
		Entry("an exact OCI pin with empty status when a newer tag exists", versionScenario{
			initialVersion: "0.1.0",
		}),
		Entry("a polling job's resolved version with empty status when a newer tag exists", versionScenario{
			polling:        true,
			initialVersion: "0.1.0",
		}),
		Entry("an exact OCI pin with empty status when resolving its version fails", versionScenario{
			registryFailure: true,
			initialVersion:  "0.1.0",
		}),
		Entry("an exact OCI pin with an older nonempty status version", versionScenario{
			initialVersion: "0.2.0",
			cachedVersion:  "0.1.0",
		}),
		Entry("a polling job's resolved version with an older nonempty status version", versionScenario{
			polling:        true,
			initialVersion: "0.2.0",
			cachedVersion:  "0.1.0",
		}),
		Entry("an exact OCI pin with an older nonempty status version when resolution fails", versionScenario{
			registryFailure: true,
			initialVersion:  "0.2.0",
			cachedVersion:   "0.1.0",
		}),
		Entry("an intentional downgrade with an older nonempty status version", versionScenario{
			initialVersion:   "0.2.0",
			cachedVersion:    "0.0.5",
			requestedVersion: "0.1.0",
		}),
	)

	It("does not overwrite a newer polling Bundle from an older cached Bundle read", func() {
		helmop := newHelmOp(helmOpName, "stale-version-test-shard", "alpine")
		helmop.Spec.Helm.Repo = newChartRepo()
		helmop.Spec.Helm.Version = "0.x.x"
		helmop.Spec.PollingInterval = &metav1.Duration{Duration: time.Hour}
		Expect(k8sClient.Create(ctx, helmop)).To(Succeed())

		bundle := &fleet.Bundle{
			ObjectMeta: metav1.ObjectMeta{
				Name:      helmOpName.Name,
				Namespace: helmOpName.Namespace,
				Labels:    helmop.Spec.Labels,
			},
			Spec: *helmop.Spec.BundleSpec.DeepCopy(),
		}
		bundle.Spec.HelmOpOptions = &fleet.BundleHelmOptions{}
		bundle.Spec.Helm.Version = "0.1.0"
		Expect(k8sClient.Create(ctx, bundle)).To(Succeed())
		staleBundle := bundle.DeepCopy()

		By("persisting a newer Bundle and status after the cached Bundle copy")
		bundle.Spec.Helm.Version = "0.2.0"
		Expect(k8sClient.Update(ctx, bundle)).To(Succeed())
		helmop.Status.Version = "0.2.0"
		Expect(k8sClient.Status().Update(ctx, helmop)).To(Succeed())
		helmop.Spec.ForceSyncGeneration++
		Expect(k8sClient.Update(ctx, helmop)).To(Succeed())

		wrapped := &utils.StaleReadClient{
			Client: k8sClient,
			Target: helmOpName,
			CopyInto: func(into client.Object) bool {
				b, ok := into.(*fleet.Bundle)
				if !ok {
					return false
				}
				staleBundle.DeepCopyInto(b)
				return true
			},
		}
		wrapped.Arm(1)
		sched, err := quartz.NewStdScheduler()
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(func() { sched.Stop() })
		r := &reconciler.HelmOpReconciler{
			Client:    wrapped,
			Scheme:    k8sClient.Scheme(),
			Scheduler: sched,
			Workers:   1,
			Recorder:  &events.FakeRecorder{},
		}

		By("rejecting an outdated version decision without regressing the persisted Bundle")
		_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: helmOpName})
		if err != nil {
			// A conflict protects the newer Bundle from a decision made with
			// the stale Bundle's resource version; reconciliation can retry.
			Expect(k8serrors.IsConflict(err)).To(BeTrue(), "unexpected reconcile error: %v", err)
		}
		Expect(k8sClient.Get(ctx, helmOpName, bundle)).To(Succeed())
		Expect(bundle.Spec.Helm.Version).To(Equal("0.2.0"))
		Expect(k8sClient.Get(ctx, helmOpName, helmop)).To(Succeed())
		Expect(helmop.Status.Version).To(Equal("0.2.0"))
	})
})
