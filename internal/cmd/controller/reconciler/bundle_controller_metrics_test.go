package reconciler

import (
	"context"
	"testing"

	"github.com/rancher/fleet/internal/metrics"
	fleetv1 "github.com/rancher/fleet/pkg/apis/fleet.cattle.io/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestBundleUpdateStatusCollectsMetricsOnEmptyPatch(t *testing.T) {
	bundle := &fleetv1.Bundle{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "unchanged-bundle",
			Namespace:  "fleet-local",
			Generation: 1,
		},
		Status: fleetv1.BundleStatus{
			Summary: fleetv1.BundleSummary{
				Ready:        1,
				DesiredReady: 1,
			},
		},
	}
	orig := bundle.DeepCopy()

	metrics.BundleCollector.Delete(bundle.Name, bundle.Namespace)
	t.Cleanup(func() {
		metrics.BundleCollector.Delete(bundle.Name, bundle.Namespace)
	})

	// Leave Client nil to ensure an empty status patch skips Status().Patch.
	r := &BundleReconciler{}
	if err := r.updateStatus(context.Background(), orig, bundle); err != nil {
		t.Fatalf("updateStatus returned unexpected error: %v", err)
	}

	if deleted := metrics.BundleCollector.Delete(bundle.Name, bundle.Namespace); deleted == 0 {
		t.Fatal("expected BundleCollector metrics to be populated on empty status patch")
	}
}
