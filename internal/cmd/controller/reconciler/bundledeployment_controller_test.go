package reconciler

import (
	"context"
	"testing"

	"github.com/rancher/fleet/internal/cmd/controller/summary"
	"github.com/rancher/fleet/internal/metrics"
	fleetv1 "github.com/rancher/fleet/pkg/apis/fleet.cattle.io/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func TestBundleDeploymentStatusChangedPredicate(t *testing.T) {
	p := bundleDeploymentStatusChangedPredicate()

	t.Run("Create", func(t *testing.T) {
		e := event.CreateEvent{Object: &fleetv1.BundleDeployment{}}
		if !p.Create(e) {
			t.Error("expected true for create event")
		}
	})

	t.Run("Delete", func(t *testing.T) {
		// Delete is not defined, so it should be false
		e := event.DeleteEvent{Object: &fleetv1.BundleDeployment{}}
		if !p.Delete(e) {
			t.Error("expected true for delete event")
		}
	})

	t.Run("Generic", func(t *testing.T) {
		// Generic is not defined, so it should be false
		e := event.GenericEvent{Object: &fleetv1.BundleDeployment{}}
		if p.Generic(e) {
			t.Error("expected false for generic event")
		}
	})

	t.Run("Update", func(t *testing.T) {
		oldBD := &fleetv1.BundleDeployment{
			Status: fleetv1.BundleDeploymentStatus{Ready: false},
		}
		newBD := oldBD.DeepCopy()

		// No change
		e := event.UpdateEvent{ObjectOld: oldBD, ObjectNew: newBD}
		if p.Update(e) {
			t.Error("should be false when status is identical")
		}

		// Status changed
		newBD.Status.Ready = true
		e = event.UpdateEvent{ObjectOld: oldBD, ObjectNew: newBD}
		if !p.Update(e) {
			t.Error("should be true when status changes")
		}

		// Deletion timestamp added
		newBD = oldBD.DeepCopy()
		now := metav1.Now()
		newBD.DeletionTimestamp = &now
		e = event.UpdateEvent{ObjectOld: oldBD, ObjectNew: newBD}
		if !p.Update(e) {
			t.Error("should be true when deletion timestamp is set")
		}

		// Nil objects
		e = event.UpdateEvent{ObjectOld: nil, ObjectNew: newBD}
		if p.Update(e) {
			t.Error("should be false for nil old object")
		}
		e = event.UpdateEvent{ObjectOld: oldBD, ObjectNew: nil}
		if p.Update(e) {
			t.Error("should be false for nil new object")
		}
	})
}

func TestBundleDeploymentReconcileCollectsMetricsOnEmptyStatusPatch(t *testing.T) {
	scheme := runtime.NewScheme()
	utilruntime.Must(fleetv1.AddToScheme(scheme))

	bd := &fleetv1.BundleDeployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "unchanged-bd",
			Namespace:  "cluster-ns",
			Generation: 1,
		},
		Status: fleetv1.BundleDeploymentStatus{
			Ready: true,
		},
	}
	bd.Status.Display = fleetv1.BundleDeploymentDisplay{
		State: string(summary.GetDeploymentState(bd)),
	}

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(bd).
		WithStatusSubresource(bd).
		Build()

	metrics.BundleDeploymentCollector.Delete(bd.Name, bd.Namespace)
	t.Cleanup(func() {
		metrics.BundleDeploymentCollector.Delete(bd.Name, bd.Namespace)
	})

	r := &BundleDeploymentReconciler{Client: cl, Scheme: scheme}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: bd.Name, Namespace: bd.Namespace}}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("Reconcile returned unexpected error: %v", err)
	}

	if deleted := metrics.BundleDeploymentCollector.Delete(bd.Name, bd.Namespace); deleted == 0 {
		t.Fatal("expected BundleDeploymentCollector metrics to be populated on empty status patch")
	}
}
