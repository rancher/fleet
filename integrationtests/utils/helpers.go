package utils

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/rancher/fleet/internal/names"
	"github.com/rancher/fleet/pkg/apis/fleet.cattle.io/v1alpha1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func CreateBundle(ctx context.Context, k8sClient client.Client, name, namespace string, targets []v1alpha1.BundleTarget, targetRestrictions []v1alpha1.BundleTarget) (*v1alpha1.Bundle, error) {
	restrictions := []v1alpha1.BundleTargetRestriction{}
	for _, r := range targetRestrictions {
		restrictions = append(restrictions, v1alpha1.BundleTargetRestriction{
			Name:                 r.Name,
			ClusterName:          r.ClusterName,
			ClusterSelector:      r.ClusterSelector,
			ClusterGroup:         r.ClusterGroup,
			ClusterGroupSelector: r.ClusterGroupSelector,
		})
	}
	bundle := v1alpha1.Bundle{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    map[string]string{"foo": "bar"},
		},
		Spec: v1alpha1.BundleSpec{
			Targets:            targets,
			TargetRestrictions: restrictions,
		},
	}

	return &bundle, k8sClient.Create(ctx, &bundle)
}

// CreateCluster creates a Cluster and its cluster namespace, the way
// agentmanagement does during registration. The cluster namespace name is
// computed from the Cluster's namespace and name, see names.ClusterNamespace,
// and returned in the Cluster's status.
func CreateCluster(ctx context.Context, k8sClient client.Client, name, controllerNs string, labels map[string]string) (*v1alpha1.Cluster, error) {
	cluster := &v1alpha1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: controllerNs,
			Labels:    labels,
		},
	}
	err := k8sClient.Create(ctx, cluster)
	if err != nil {
		return nil, err
	}

	clusterNs := names.ClusterNamespace(controllerNs, name)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: clusterNs}}
	if err := k8sClient.Create(ctx, ns); apierrors.IsAlreadyExists(err) {
		// envtest never finishes deleting a namespace, so a namespace left
		// over from an earlier test stays Terminating and BundleDeployments
		// can't be created in it. Fail here instead of later in the test.
		existing := &corev1.Namespace{}
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: clusterNs}, existing); err != nil {
			return nil, err
		}
		if !existing.DeletionTimestamp.IsZero() {
			return nil, fmt.Errorf("cluster namespace %s is being deleted, use a unique cluster or workspace name", clusterNs)
		}
	} else if err != nil {
		return nil, err
	}

	key := types.NamespacedName{
		Namespace: controllerNs,
		Name:      name,
	}
	err = retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		c := &v1alpha1.Cluster{}
		err := k8sClient.Get(ctx, key, c)
		if err != nil {
			return err
		}
		c.Status.Namespace = clusterNs
		return k8sClient.Status().Update(ctx, c)
	})
	// Annotate the cluster namespace so bundledeployment events can map back to the cluster.
	// These annotations are normally added by agent-management controllers during cluster registration.
	// In envtest, we must add them manually so the ClusterReconciler's mapBundleDeploymentToCluster()
	// handler can route bundledeployment events to trigger cluster reconciliation.
	// Without these annotations, cluster status fields (Summary.Ready, etc.) never update.
	if err == nil {
		nsName := types.NamespacedName{Name: clusterNs}
		err = retry.RetryOnConflict(retry.DefaultBackoff, func() error {
			ns := &corev1.Namespace{}
			if getErr := k8sClient.Get(ctx, nsName, ns); getErr != nil {
				return getErr
			}
			if ns.Annotations == nil {
				ns.Annotations = map[string]string{}
			}
			ns.Annotations[v1alpha1.ClusterNamespaceAnnotation] = controllerNs
			ns.Annotations[v1alpha1.ClusterAnnotation] = name
			return k8sClient.Update(ctx, ns)
		})
	}

	cluster.Status.Namespace = clusterNs
	return cluster, err
}

// ExtractResourceLogs extracts log lines related to a specific resource name
func ExtractResourceLogs(allLogs, resourceName string) string {
	var resourceLogs []string
	for _, line := range strings.Split(allLogs, "\n") {
		if strings.Contains(line, resourceName) {
			resourceLogs = append(resourceLogs, line)
		}
	}
	return strings.Join(resourceLogs, "\n")
}

// DisableReaper disables the testcontainers reaper (Ryuk) to avoid issues
// with Docker container state in local development environments.
// The reaper is mainly useful in CI but often causes race conditions locally.
// This should be called in init() functions of test packages that use testcontainers.
func DisableReaper() {
	if os.Getenv("TESTCONTAINERS_RYUK_DISABLED") == "" {
		os.Setenv("TESTCONTAINERS_RYUK_DISABLED", "true")
	}
}
