// Copyright (c) 2021-2026 SUSE LLC

package reconciler

import (
	"context"
	"testing"

	fleet "github.com/rancher/fleet/pkg/apis/fleet.cattle.io/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestHandleDownstreamObjects_SharedSecretUpdatesBothBundles(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	utilruntime.Must(corev1.AddToScheme(scheme))
	utilruntime.Must(fleet.AddToScheme(scheme))

	srcSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "my-secret", Namespace: "fleet-local"},
		Data:       map[string][]byte{"key": []byte("v1")},
	}
	bundle1 := &fleet.Bundle{ObjectMeta: metav1.ObjectMeta{Name: "bundle-1", Namespace: "fleet-local"}}
	bundle2 := &fleet.Bundle{ObjectMeta: metav1.ObjectMeta{Name: "bundle-2", Namespace: "fleet-local"}}
	bd1 := &fleet.BundleDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "bundle-1", Namespace: "cluster-ns", UID: "uid-1"},
		Spec: fleet.BundleDeploymentSpec{
			Options: fleet.BundleDeploymentOptions{
				DownstreamResources: []fleet.DownstreamResource{{Kind: "Secret", Name: "my-secret"}},
			},
		},
	}
	bd2 := &fleet.BundleDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "bundle-2", Namespace: "cluster-ns", UID: "uid-2"},
		Spec: fleet.BundleDeploymentSpec{
			Options: fleet.BundleDeploymentOptions{
				DownstreamResources: []fleet.DownstreamResource{{Kind: "Secret", Name: "my-secret"}},
			},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(srcSecret, bundle1, bundle2, bd1, bd2).Build()
	r := &BundleReconciler{Client: fakeClient, Scheme: scheme}

	// Initial reconcile for both bundles.
	if _, err := r.handleDownstreamObjects(ctx, bundle1, bd1); err != nil {
		t.Fatalf("bundle1 initial: %v", err)
	}
	if _, err := r.handleDownstreamObjects(ctx, bundle2, bd2); err != nil {
		t.Fatalf("bundle2 initial: %v", err)
	}
	if bd1.Spec.DownstreamResourcesGeneration != 1 {
		t.Fatalf("expected bd1 initial gen 1, got %d", bd1.Spec.DownstreamResourcesGeneration)
	}
	if bd2.Spec.DownstreamResourcesGeneration != 0 {
		t.Fatalf("expected bd2 initial gen 0 (copy already existed), got %d", bd2.Spec.DownstreamResourcesGeneration)
	}

	// Update shared source Secret.
	if err := fakeClient.Get(ctx, types.NamespacedName{Namespace: "fleet-local", Name: "my-secret"}, srcSecret); err != nil {
		t.Fatalf("get source secret: %v", err)
	}
	srcSecret.Data["key"] = []byte("v2")
	if err := fakeClient.Update(ctx, srcSecret); err != nil {
		t.Fatalf("update source secret: %v", err)
	}

	// bundle1 updates the shared copy first.
	if _, err := r.handleDownstreamObjects(ctx, bundle1, bd1); err != nil {
		t.Fatalf("bundle1 update: %v", err)
	}
	// bundle2 sees the shared copy already updated, but must still increment its generation.
	if _, err := r.handleDownstreamObjects(ctx, bundle2, bd2); err != nil {
		t.Fatalf("bundle2 update: %v", err)
	}
	if bd1.Spec.DownstreamResourcesGeneration != 2 {
		t.Errorf("expected bd1 gen 2 after update, got %d", bd1.Spec.DownstreamResourcesGeneration)
	}
	if bd2.Spec.DownstreamResourcesGeneration != 1 {
		t.Errorf("expected bd2 gen 1 after update, got %d", bd2.Spec.DownstreamResourcesGeneration)
	}

	// Reconciling again with no changes must not increment either generation.
	if _, err := r.handleDownstreamObjects(ctx, bundle1, bd1); err != nil {
		t.Fatalf("bundle1 noop: %v", err)
	}
	if _, err := r.handleDownstreamObjects(ctx, bundle2, bd2); err != nil {
		t.Fatalf("bundle2 noop: %v", err)
	}
	if bd1.Spec.DownstreamResourcesGeneration != 2 || bd2.Spec.DownstreamResourcesGeneration != 1 {
		t.Errorf("expected stable generations (2, 1), got (%d, %d)", bd1.Spec.DownstreamResourcesGeneration, bd2.Spec.DownstreamResourcesGeneration)
	}

	// Changing only Secret.Type (which copySecret does not update) must not bump generation.
	if err := fakeClient.Get(ctx, types.NamespacedName{Namespace: "fleet-local", Name: "my-secret"}, srcSecret); err != nil {
		t.Fatalf("get source secret: %v", err)
	}
	srcSecret.Type = corev1.SecretTypeDockerConfigJson
	if err := fakeClient.Update(ctx, srcSecret); err != nil {
		t.Fatalf("update source secret type: %v", err)
	}
	if _, err := r.handleDownstreamObjects(ctx, bundle1, bd1); err != nil {
		t.Fatalf("bundle1 type change: %v", err)
	}
	if _, err := r.handleDownstreamObjects(ctx, bundle2, bd2); err != nil {
		t.Fatalf("bundle2 type change: %v", err)
	}
	if bd1.Spec.DownstreamResourcesGeneration != 2 || bd2.Spec.DownstreamResourcesGeneration != 1 {
		t.Errorf("expected stable generations after type-only change (2, 1), got (%d, %d)", bd1.Spec.DownstreamResourcesGeneration, bd2.Spec.DownstreamResourcesGeneration)
	}
}
