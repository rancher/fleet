package reconciler_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/rancher/fleet/internal/cmd/controller/reconciler"
	"github.com/rancher/fleet/internal/names"
	fleet "github.com/rancher/fleet/pkg/apis/fleet.cattle.io/v1alpha1"
	"github.com/rancher/fleet/pkg/durations"
)

type noBundlesQuery struct{}

func (noBundlesQuery) BundlesForCluster(context.Context, *fleet.Cluster) ([]*fleet.Bundle, []*fleet.Bundle, error) {
	return nil, nil, nil
}

// TestClusterReconcileNamespace checks that the cluster reconciler uses the
// computed cluster namespace and not the one in the Cluster's status, which
// the agent may patch to point at any namespace.
func TestClusterReconcileNamespace(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, fleet.AddToScheme(scheme))

	newCluster := func() *fleet.Cluster {
		return &fleet.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "fleet-local"},
			Status:     fleet.ClusterStatus{Namespace: "agent-chosen"},
		}
	}
	computed := names.ClusterNamespace("fleet-local", "test-cluster")
	req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "fleet-local", Name: "test-cluster"}}

	newReconciler := func(objs ...client.Object) (*reconciler.ClusterReconciler, client.Client) {
		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(objs...).
			WithStatusSubresource(&fleet.Cluster{}).
			Build()
		return &reconciler.ClusterReconciler{Client: c, Scheme: scheme, Query: noBundlesQuery{}}, c
	}

	t.Run("waits for the computed namespace, even if the status names an existing namespace", func(t *testing.T) {
		cluster := newCluster()
		r, _ := newReconciler(cluster, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: cluster.Status.Namespace}})

		result, err := r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		assert.Equal(t, durations.ClusterRegisterDelay, result.RequeueAfter)
	})

	t.Run("overwrites an agent-chosen namespace in the status with the computed one", func(t *testing.T) {
		r, c := newReconciler(newCluster(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: computed}})

		_, err := r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		updated := &fleet.Cluster{}
		require.NoError(t, c.Get(context.Background(), req.NamespacedName, updated))
		assert.Equal(t, computed, updated.Status.Namespace)
	})
}
