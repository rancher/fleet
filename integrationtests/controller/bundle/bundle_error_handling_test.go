package bundle

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/rancher/fleet/integrationtests/utils"
	"github.com/rancher/fleet/internal/names"
	"github.com/rancher/fleet/pkg/apis/fleet.cattle.io/v1alpha1"
	"github.com/rancher/wrangler/v3/pkg/genericcondition"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// getCondition returns the Ready condition from the list of conditions
func getCondition(conditions []genericcondition.GenericCondition) *genericcondition.GenericCondition {
	for _, c := range conditions {
		if c.Type == "Ready" {
			return &c
		}
	}
	return nil
}

const (
	testFinalizer   = "test.fleet.cattle.io/block-deletion"
	testFinalizerNS = "test.fleet.cattle.io/block-ns-deletion"
)

var _ = Describe("Bundle controller error handling", Ordered, func() {
	var bundleNS string

	createNamespace := func(name string) {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
		Expect(k8sClient.Create(ctx, ns)).ToNot(HaveOccurred())
	}

	// createCluster creates a Cluster, statusNamespace must be its computed
	// cluster namespace, see names.ClusterNamespace.
	createCluster := func(name, namespace, statusNamespace string, labels map[string]string) *v1alpha1.Cluster {
		cluster := &v1alpha1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: labels},
			Spec:       v1alpha1.ClusterSpec{Paused: false},
		}
		Expect(k8sClient.Create(ctx, cluster)).ToNot(HaveOccurred())

		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, cluster)).To(Succeed())
			cluster.Status.Namespace = statusNamespace
			g.Expect(k8sClient.Status().Update(ctx, cluster)).To(Succeed())
		}).Should(Succeed())

		return cluster
	}

	createBundle := func(name, namespace, defaultNS, configMapName string, targets []v1alpha1.BundleTarget) *v1alpha1.Bundle {
		bundle := &v1alpha1.Bundle{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec: v1alpha1.BundleSpec{
				BundleDeploymentOptions: v1alpha1.BundleDeploymentOptions{DefaultNamespace: defaultNS},
				Targets:                 targets,
				Resources: []v1alpha1.BundleResource{{
					Name:    "test.yaml",
					Content: "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + configMapName + "\ndata:\n  key: value",
				}},
			},
		}
		Expect(k8sClient.Create(ctx, bundle)).ToNot(HaveOccurred())
		return bundle
	}

	getBundleDeployments := func(bundleName, bundleNS string) *v1alpha1.BundleDeploymentList {
		bdList := &v1alpha1.BundleDeploymentList{}
		Expect(k8sClient.List(ctx, bdList, client.MatchingLabelsSelector{
			Selector: labels.SelectorFromSet(map[string]string{
				"fleet.cattle.io/bundle-name":      bundleName,
				"fleet.cattle.io/bundle-namespace": bundleNS,
			}),
		})).To(Succeed())
		return bdList
	}

	addFinalizer := func(obj client.Object, finalizer string) {
		Eventually(func(g Gomega) {
			key := client.ObjectKeyFromObject(obj)
			g.Expect(k8sClient.Get(ctx, key, obj)).To(Succeed())
			if !controllerutil.ContainsFinalizer(obj, finalizer) {
				controllerutil.AddFinalizer(obj, finalizer)
				g.Expect(k8sClient.Update(ctx, obj)).To(Succeed())
			}
		}).Should(Succeed())
	}

	removeFinalizer := func(obj client.Object, finalizer string) {
		Eventually(func(g Gomega) {
			key := client.ObjectKeyFromObject(obj)
			g.Expect(k8sClient.Get(ctx, key, obj)).To(Succeed())
			controllerutil.RemoveFinalizer(obj, finalizer)
			g.Expect(k8sClient.Update(ctx, obj)).To(Succeed())
		}).Should(Succeed())
	}

	updateBundleDefaultNamespace := func(bundle *v1alpha1.Bundle, newNS string) {
		Eventually(func(g Gomega) {
			latestBundle := &v1alpha1.Bundle{}
			key := client.ObjectKeyFromObject(bundle)
			g.Expect(k8sClient.Get(ctx, key, latestBundle)).To(Succeed())
			latestBundle.Spec.BundleDeploymentOptions.DefaultNamespace = newNS
			g.Expect(k8sClient.Update(ctx, latestBundle)).To(Succeed())
		}).Should(Succeed())
	}

	generateTestID := func() string {
		testID, err := utils.NewNamespaceName()
		Expect(err).ToNot(HaveOccurred())
		if len(testID) > 5 {
			testID = testID[5:]
		}
		return testID
	}

	setupClusters := func(cluster1Name, cluster2Name string, clusterLabels []map[string]string) (*v1alpha1.Cluster, *v1alpha1.Cluster) {
		cluster1NS := names.ClusterNamespace(bundleNS, cluster1Name)
		cluster2NS := names.ClusterNamespace(bundleNS, cluster2Name)

		createNamespace(cluster1NS)
		createNamespace(cluster2NS)

		cluster1 := createCluster(cluster1Name, bundleNS, cluster1NS, clusterLabels[0])
		cluster2 := createCluster(cluster2Name, bundleNS, cluster2NS, clusterLabels[1])

		return cluster1, cluster2
	}

	cleanupResources := func(bundle *v1alpha1.Bundle, bundleName string, resources ...client.Object) {
		_ = k8sClient.Delete(ctx, bundle)
		Eventually(func() int {
			return len(getBundleDeployments(bundleName, bundleNS).Items)
		}).Should(Equal(0))

		for _, resource := range resources {
			_ = k8sClient.Delete(ctx, resource)
			if c, ok := resource.(*v1alpha1.Cluster); ok {
				_ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: names.ClusterNamespace(c.Namespace, c.Name)}})
			}
		}
	}

	BeforeAll(func() {
		var err error
		bundleNS, err = utils.NewNamespaceName()
		Expect(err).ToNot(HaveOccurred())
		createNamespace(bundleNS)
		DeferCleanup(func() {
			Expect(k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: bundleNS}})).ToNot(HaveOccurred())
		})
	})

	Context("Issue #4144 - UID tracking prevents incorrect deletion", func() {
		var (
			bundle     *v1alpha1.Bundle
			cluster1   *v1alpha1.Cluster
			cluster2   *v1alpha1.Cluster
			content    *v1alpha1.Content
			bundleName string
			testID     string
		)

		BeforeEach(func() {
			bundleName = "test-bundle-uid"
			testID = generateTestID()
			cluster1, cluster2 = setupClusters("cluster1", "cluster2", []map[string]string{
				{"env": "test"},
				{"env": "test"},
			})

			content = &v1alpha1.Content{
				ObjectMeta: metav1.ObjectMeta{Name: "test-content-" + testID},
				Content:    []byte("test content"),
			}
			Expect(k8sClient.Create(ctx, content)).ToNot(HaveOccurred())

			bundle = createBundle(bundleName, bundleNS, "default", "test", []v1alpha1.BundleTarget{{
				ClusterSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"env": "test"}},
			}})
		})

		AfterEach(func() {
			cleanupResources(bundle, bundleName, content, cluster1, cluster2)
		})

		It("should not delete existing bundledeployments when bundle deployment creation fails", func() {
			By("capturing the original bundledeployment UIDs")
			var uid1, uid2 types.UID
			Eventually(func(g Gomega) {
				bdList := getBundleDeployments(bundleName, bundleNS)
				g.Expect(bdList.Items).To(HaveLen(2))
				uid1 = bdList.Items[0].UID
				uid2 = bdList.Items[1].UID
			}).Should(Succeed())

			By("putting content resource in deleting state (causes createBundleDeployment to fail)")
			addFinalizer(content, testFinalizer)
			Expect(k8sClient.Delete(ctx, content)).To(Succeed())

			Eventually(func(g Gomega) {
				c := &v1alpha1.Content{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: content.Name}, c)).To(Succeed())
				g.Expect(c.DeletionTimestamp).NotTo(BeNil())
			}).Should(Succeed())

			By("triggering bundle reconcile which will fail to update bundledeployments")
			updateBundleDefaultNamespace(bundle, "kube-system")

			By("verifying bundledeployments keep their original UIDs despite the failure")
			Consistently(func(g Gomega) {
				bdList := getBundleDeployments(bundleName, bundleNS)
				g.Expect(bdList.Items).To(HaveLen(2))
				currentUIDs := make(map[types.UID]bool)
				for _, bd := range bdList.Items {
					currentUIDs[bd.UID] = true
				}
				g.Expect(currentUIDs).To(HaveKey(uid1))
				g.Expect(currentUIDs).To(HaveKey(uid2))
			}, 5*time.Second, time.Second).Should(Succeed())

			removeFinalizer(content, testFinalizer)

			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{Name: content.Name}, &v1alpha1.Content{})
				g.Expect(err).To(HaveOccurred())
			}).Should(Succeed())
		})
	})

	Context("Issue #4028 - Continue processing all bundledeployments on error", func() {
		var (
			bundle     *v1alpha1.Bundle
			cluster1   *v1alpha1.Cluster
			cluster2   *v1alpha1.Cluster
			bundleName string
			cluster1NS string
			cluster2NS string
		)

		BeforeEach(func() {
			bundleName = "test-bundle-continue"
			cluster1, cluster2 = setupClusters("cluster1-continue", "cluster2-continue", []map[string]string{
				{"env": "test", "order": "1"},
				{"env": "test", "order": "2"},
			})
			cluster1NS = cluster1.Status.Namespace
			cluster2NS = cluster2.Status.Namespace

			bundle = createBundle(bundleName, bundleNS, "default", "test-continue", []v1alpha1.BundleTarget{{
				ClusterSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"env": "test"},
					MatchExpressions: []metav1.LabelSelectorRequirement{{
						Key:      "order",
						Operator: metav1.LabelSelectorOpIn,
						Values:   []string{"1", "2"},
					}},
				},
			}})
		})

		AfterEach(func() {
			cleanupResources(bundle, bundleName, cluster1, cluster2)
		})

		It("should continue processing second bundledeployment when first fails", func() {
			By("capturing the original bundledeployment UIDs")
			var bd1UID, bd2UID types.UID
			Eventually(func(g Gomega) {
				bdList := getBundleDeployments(bundleName, bundleNS)
				g.Expect(bdList.Items).To(HaveLen(2))
				for _, bd := range bdList.Items {
					switch bd.Namespace {
					case cluster1NS:
						bd1UID = bd.UID
					case cluster2NS:
						bd2UID = bd.UID
					}
				}
				g.Expect(bd1UID).NotTo(BeEmpty())
				g.Expect(bd2UID).NotTo(BeEmpty())
			}).Should(Succeed())

			By("putting cluster1 namespace in deleting state (causes bundledeployment update to fail)")
			cluster1Namespace := &corev1.Namespace{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: cluster1NS}, cluster1Namespace)).To(Succeed())
			addFinalizer(cluster1Namespace, testFinalizerNS)
			Expect(k8sClient.Delete(ctx, cluster1Namespace)).To(Succeed())

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: cluster1NS}, cluster1Namespace)).To(Succeed())
				g.Expect(cluster1Namespace.DeletionTimestamp).NotTo(BeNil())
			}).Should(Succeed())

			By("triggering bundle reconcile which will fail for cluster1 but should continue to cluster2")
			updateBundleDefaultNamespace(bundle, "kube-system")

			By("verifying cluster2 bundledeployment was updated successfully despite cluster1 failure")
			Eventually(func(g Gomega) {
				bdList := &v1alpha1.BundleDeploymentList{}
				g.Expect(k8sClient.List(ctx, bdList, client.InNamespace(cluster2NS))).To(Succeed())

				var bd2 *v1alpha1.BundleDeployment
				for _, bd := range bdList.Items {
					if bd.Labels["fleet.cattle.io/bundle-name"] == bundleName {
						bd2 = &bd
						break
					}
				}
				g.Expect(bd2).NotTo(BeNil())
				g.Expect(bd2.Spec.Options.DefaultNamespace).To(Equal("kube-system"))
			}).Should(Succeed())

			removeFinalizer(cluster1Namespace, testFinalizerNS)
		})
	})

	// Issue #4561 - Ready condition Reason not cleared when transitioning from error to ready
	Context("Issue #4561 - Ready condition Reason not cleared when becoming ready", func() {
		var (
			bundle     *v1alpha1.Bundle
			cluster    *v1alpha1.Cluster
			bundleName string
			clusterNS  string
		)

		BeforeEach(func() {
			bundleName = "test-bundle-reason"
			clusterNS = names.ClusterNamespace(bundleNS, "cluster-reason")

			createNamespace(clusterNS)

			cluster = createCluster("cluster-reason", bundleNS, clusterNS, map[string]string{"env": "test"})
		})

		AfterEach(func() {
			if bundle != nil {
				cleanupResources(bundle, bundleName, cluster)
			} else {
				_ = k8sClient.Delete(ctx, cluster)
			}
			_ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: clusterNS}})
		})

		It("should clear the Reason field when Ready status becomes True", func() {
			By("creating a bundle with an invalid label selector to trigger a targeting error")
			// An invalid MatchExpressions operator will cause a targeting error
			bundle = &v1alpha1.Bundle{
				ObjectMeta: metav1.ObjectMeta{Name: bundleName, Namespace: bundleNS},
				Spec: v1alpha1.BundleSpec{
					BundleDeploymentOptions: v1alpha1.BundleDeploymentOptions{DefaultNamespace: "default"},
					Targets: []v1alpha1.BundleTarget{{
						ClusterSelector: &metav1.LabelSelector{
							MatchExpressions: []metav1.LabelSelectorRequirement{{
								Key:      "env",
								Operator: metav1.LabelSelectorOperator("InvalidOperator"), // Invalid operator causes error
								Values:   []string{"test"},
							}},
						},
					}},
					Resources: []v1alpha1.BundleResource{{
						Name:    "test.yaml",
						Content: "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: test-reason\ndata:\n  key: value",
					}},
				},
			}
			Expect(k8sClient.Create(ctx, bundle)).ToNot(HaveOccurred())

			By("verifying the Ready condition has Status=False and Reason=Error due to targeting error")
			Eventually(func(g Gomega) {
				latestBundle := &v1alpha1.Bundle{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: bundleName, Namespace: bundleNS}, latestBundle)).To(Succeed())
				readyCond := getCondition(latestBundle.Status.Conditions)
				g.Expect(readyCond).NotTo(BeNil(), "Ready condition should exist")
				g.Expect(string(readyCond.Status)).To(Equal("False"), "Ready status should be False during error")
				g.Expect(readyCond.Reason).To(Equal("Error"), "Ready reason should be Error during error state")
				g.Expect(readyCond.Message).To(ContainSubstring("targeting error"), "Message should mention targeting error")
			}).Should(Succeed())

			By("fixing the bundle by updating to a valid label selector")
			Eventually(func(g Gomega) {
				latestBundle := &v1alpha1.Bundle{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: bundleName, Namespace: bundleNS}, latestBundle)).To(Succeed())
				// Fix the target with a valid label selector
				latestBundle.Spec.Targets = []v1alpha1.BundleTarget{{
					ClusterSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"env": "test"},
					},
				}}
				g.Expect(k8sClient.Update(ctx, latestBundle)).To(Succeed())
			}).Should(Succeed())

			By("waiting for the bundledeployment to be created")
			Eventually(func(g Gomega) {
				bdList := getBundleDeployments(bundleName, bundleNS)
				g.Expect(bdList.Items).To(HaveLen(1))
			}).Should(Succeed())

			By("setting the bundledeployment to ready state")
			Eventually(func(g Gomega) {
				bdList := getBundleDeployments(bundleName, bundleNS)
				g.Expect(bdList.Items).To(HaveLen(1))
				bd := &bdList.Items[0]
				bd.Status.Display.State = "Ready"
				bd.Status.AppliedDeploymentID = bd.Spec.DeploymentID
				bd.Status.Ready = true
				bd.Status.NonModified = true
				g.Expect(k8sClient.Status().Update(ctx, bd)).To(Succeed())
			}).Should(Succeed())

			By("waiting for the Bundle to become ready with Status=True")
			Eventually(func(g Gomega) {
				latestBundle := &v1alpha1.Bundle{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: bundleName, Namespace: bundleNS}, latestBundle)).To(Succeed())
				g.Expect(latestBundle.Status.Summary.Ready).To(Equal(1))
				readyCond := getCondition(latestBundle.Status.Conditions)
				g.Expect(readyCond).NotTo(BeNil())
				g.Expect(string(readyCond.Status)).To(Equal("True"), "Ready status should be True")
			}).Should(Succeed())

			By("checking the Ready condition")
			latestBundle := &v1alpha1.Bundle{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: bundleName, Namespace: bundleNS}, latestBundle)).To(Succeed())
			readyCond := getCondition(latestBundle.Status.Conditions)
			Expect(readyCond).NotTo(BeNil(), "Ready condition should exist")
			Expect(string(readyCond.Status)).To(Equal("True"), "Ready status should be True when bundle is ready")

			// This is the actual bug assertion - when fixed, this should pass
			Expect(readyCond.Reason).To(BeEmpty(), "Ready condition Reason should be empty when Status is True")
		})
	})

	// Issue #594 - stale error is suppressed once the spec advances past the bad commit, even
	// when the cluster agent is offline and has not applied the fix yet.
	// This covers the scenario where the agent's deployErrToStatus routes an "unknown field"
	// type error into the Installed condition (Deployed=True, AppliedDeploymentID=errorID).
	// The controller must suppress that stale Installed message once DeploymentID advances.
	Context("Issue #594 - stale error suppressed when cluster is offline after unknown-field deploy failure", func() {
		var (
			bundle     *v1alpha1.Bundle
			cluster    *v1alpha1.Cluster
			bundleName string
			testID     string
			clusterNS  string
		)

		BeforeEach(func() {
			testID = generateTestID()
			bundleName = "bundle-594-" + testID
			clusterNS = names.ClusterNamespace(bundleNS, "cluster-594-"+testID)

			createNamespace(clusterNS)
			cluster = createCluster("cluster-594-"+testID, bundleNS, clusterNS, map[string]string{"env": "test-594-" + testID})
			bundle = createBundle(bundleName, bundleNS, "default", "cm-594", []v1alpha1.BundleTarget{{
				ClusterSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"env": "test-594-" + testID}},
			}})
		})

		AfterEach(func() {
			_ = k8sClient.Delete(ctx, bundle)
			Eventually(func() int {
				return len(getBundleDeployments(bundleName, bundleNS).Items)
			}).Should(Equal(0))
			_ = k8sClient.Delete(ctx, cluster)
			_ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: clusterNS}})
		})

		It("does not retain stale unknown-field error while cluster is offline and spec has advanced", func() {
			By("waiting for the bundle deployment to be created")
			var bd v1alpha1.BundleDeployment
			var errorCommitID string
			Eventually(func(g Gomega) {
				bdList := getBundleDeployments(bundleName, bundleNS)
				g.Expect(bdList.Items).To(HaveLen(1))
				bd = bdList.Items[0]
				errorCommitID = bd.Spec.DeploymentID
				g.Expect(errorCommitID).NotTo(BeEmpty())
			}).Should(Succeed())

			By("simulating the agent reporting an unknown-field error via deployErrToStatus")
			// deployErrToStatus now matches "unknown field" errors and:
			//   - sets AppliedDeploymentID = Spec.DeploymentID (errorCommitID)
			//   - returns (status, nil), so the reconciler sets Deployed=True
			//   - stores the error in the Installed condition
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: bd.Name, Namespace: bd.Namespace}, &bd)).To(Succeed())
				bd.Status.Ready = false
				bd.Status.NonModified = true
				bd.Status.AppliedDeploymentID = errorCommitID
				bd.Status.Conditions = []genericcondition.GenericCondition{
					{Type: "Deployed", Status: "True"},
					{
						Type:   "Installed",
						Status: "False",
						Message: `not installed: Deployment.apps "test" is invalid: ` +
							`spec.template.spec.containers[0].lifecycle.preStart: ` +
							`Invalid value: "null": unknown field`,
					},
				}
				g.Expect(k8sClient.Status().Update(ctx, &bd)).To(Succeed())
			}).Should(Succeed())

			By("verifying the bundle surfaces the unknown-field error before the spec advances")
			// IDs match (AppliedDeploymentID == Spec.DeploymentID), Deployed=True, Ready=false
			// → GetDeploymentState → NotReady
			// → MessageFromDeployment: IDs match → surfaces Installed message → "unknown field" appears
			Eventually(func(g Gomega) {
				b := &v1alpha1.Bundle{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: bundleName, Namespace: bundleNS}, b)).To(Succeed())
				g.Expect(b.Status.Summary.NotReady).To(Equal(1))
				readyCond := getCondition(b.Status.Conditions)
				g.Expect(readyCond).NotTo(BeNil())
				g.Expect(readyCond.Message).To(ContainSubstring("unknown field"))
			}).Should(Succeed())

			By("advancing the bundle spec to simulate a fix commit while the cluster stays offline")
			// Changing DefaultNamespace causes the bundle controller to compute a new DeploymentID.
			// The cluster is "offline": we do not update BD.Status, so AppliedDeploymentID stays at errorCommitID.
			updateBundleDefaultNamespace(bundle, "kube-system")

			By("waiting for the controller to write the new DeploymentID into the bundle deployment spec")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: bd.Name, Namespace: bd.Namespace}, &bd)).To(Succeed())
				g.Expect(bd.Spec.DeploymentID).NotTo(Equal(errorCommitID))
			}).Should(Succeed())

			By("verifying the stale unknown-field error is suppressed while the cluster is still offline")
			// effectiveDeployment uses the new spec ID (fixID), which differs from AppliedDeploymentID (errorCommitID).
			// IDs differ, Deployed=True → WaitApplied (not ErrApplied).
			// MessageFromDeployment: IDs differ → Installed message suppressed → no "unknown field" in bundle.
			Eventually(func(g Gomega) {
				b := &v1alpha1.Bundle{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: bundleName, Namespace: bundleNS}, b)).To(Succeed())
				g.Expect(b.Status.Summary.WaitApplied).To(Equal(1), "expected WaitApplied while agent is offline")
				g.Expect(b.Status.Summary.ErrApplied).To(Equal(0), "should not be ErrApplied since Deployed=True")
				readyCond := getCondition(b.Status.Conditions)
				g.Expect(readyCond).NotTo(BeNil())
				g.Expect(readyCond.Message).NotTo(ContainSubstring("unknown field"),
					"stale unknown-field error should be suppressed once spec advances past the bad commit")
			}).Should(Succeed())
		})
	})
})
