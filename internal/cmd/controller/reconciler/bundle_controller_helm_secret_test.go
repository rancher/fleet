// Copyright (c) 2021-2026 SUSE LLC

package reconciler

import (
	"context"
	"testing"

	fleet "github.com/rancher/fleet/pkg/apis/fleet.cattle.io/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestHandleContentAccessSecrets_SkipsDownstreamDuplicate(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	utilruntime.Must(corev1.AddToScheme(scheme))
	utilruntime.Must(fleet.AddToScheme(scheme))

	t.Run("skips helmSecretName clone when also listed in downstreamResources", func(t *testing.T) {
		srcSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "appco-creds", Namespace: "fleet-default"},
			Data:       map[string][]byte{"user": []byte("alice")},
			Type:       corev1.SecretTypeDockerConfigJson,
		}
		bd := &fleet.BundleDeployment{
			ObjectMeta: metav1.ObjectMeta{Name: "bd-1", Namespace: "cluster-ns", UID: "bd-uid"},
			Spec: fleet.BundleDeploymentSpec{
				Options: fleet.BundleDeploymentOptions{
					DownstreamResources: []fleet.DownstreamResource{
						{Kind: "secret", Name: "appco-creds"},
					},
				},
			},
		}
		bundle := &fleet.Bundle{
			ObjectMeta: metav1.ObjectMeta{Name: "helmop-1", Namespace: "fleet-default"},
			Spec: fleet.BundleSpec{
				HelmOpOptions: &fleet.BundleHelmOptions{SecretName: "appco-creds"},
			},
		}

		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(srcSecret, bd).Build()
		r := &BundleReconciler{Client: fakeClient, Scheme: scheme}

		if err := r.handleContentAccessSecrets(ctx, bundle, bd, true); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		var got corev1.Secret
		err := fakeClient.Get(ctx, types.NamespacedName{Namespace: "cluster-ns", Name: "appco-creds"}, &got)
		if !apierrors.IsNotFound(err) {
			t.Fatalf("expected helmSecretName clone to be skipped, got err=%v secret=%v", err, got)
		}
	})

	t.Run("clones helmSecretName when not listed in downstreamResources", func(t *testing.T) {
		srcSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "appco-creds", Namespace: "fleet-default"},
			Data:       map[string][]byte{"user": []byte("alice")},
			Type:       corev1.SecretTypeDockerConfigJson,
		}
		bd := &fleet.BundleDeployment{
			ObjectMeta: metav1.ObjectMeta{Name: "bd-1", Namespace: "cluster-ns", UID: "bd-uid"},
		}
		bundle := &fleet.Bundle{
			ObjectMeta: metav1.ObjectMeta{Name: "helmop-1", Namespace: "fleet-default"},
			Spec: fleet.BundleSpec{
				HelmOpOptions: &fleet.BundleHelmOptions{SecretName: "appco-creds"},
			},
		}

		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(srcSecret, bd).Build()
		r := &BundleReconciler{Client: fakeClient, Scheme: scheme}

		if err := r.handleContentAccessSecrets(ctx, bundle, bd, true); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		var got corev1.Secret
		if err := fakeClient.Get(ctx, types.NamespacedName{Namespace: "cluster-ns", Name: "appco-creds"}, &got); err != nil {
			t.Fatalf("expected helmSecretName to be cloned, got error: %v", err)
		}
		if got.Type != fleet.SecretTypeHelmOpsAccess {
			t.Errorf("expected secret type %q, got %q", fleet.SecretTypeHelmOpsAccess, got.Type)
		}
		if got.Labels[fleet.InternalSecretLabel] != "true" {
			t.Errorf("expected label %s=true, got %v", fleet.InternalSecretLabel, got.Labels)
		}
	})

	t.Run("keeps helmSecretName clone when downstream copy was refused", func(t *testing.T) {
		srcSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "appco-creds", Namespace: "fleet-default"},
			Data:       map[string][]byte{"user": []byte("alice")},
			Type:       corev1.SecretTypeDockerConfigJson,
		}
		bd := &fleet.BundleDeployment{
			ObjectMeta: metav1.ObjectMeta{Name: "bd-1", Namespace: "cluster-ns", UID: "bd-uid"},
			Spec: fleet.BundleDeploymentSpec{
				Options: fleet.BundleDeploymentOptions{
					DownstreamResources: []fleet.DownstreamResource{
						{Kind: "secret", Name: "appco-creds"},
					},
				},
			},
		}
		bundle := &fleet.Bundle{
			ObjectMeta: metav1.ObjectMeta{Name: "helmop-1", Namespace: "fleet-default"},
			Spec: fleet.BundleSpec{
				HelmOpOptions: &fleet.BundleHelmOptions{SecretName: "appco-creds"},
			},
		}

		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(srcSecret, bd).Build()
		r := &BundleReconciler{Client: fakeClient, Scheme: scheme}

		if err := r.handleContentAccessSecrets(ctx, bundle, bd, false); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		var got corev1.Secret
		if err := fakeClient.Get(ctx, types.NamespacedName{Namespace: "cluster-ns", Name: "appco-creds"}, &got); err != nil {
			t.Fatalf("expected helmSecretName fallback to be cloned on refusal, got error: %v", err)
		}
		if got.Type != fleet.SecretTypeHelmOpsAccess {
			t.Errorf("expected secret type %q, got %q", fleet.SecretTypeHelmOpsAccess, got.Type)
		}
	})

	t.Run("clears internal label when secret transitions to downstreamResources", func(t *testing.T) {
		srcSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "appco-creds", Namespace: "fleet-default"},
			Data:       map[string][]byte{"user": []byte("bob")},
			Type:       corev1.SecretTypeDockerConfigJson,
		}
		existing := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "appco-creds",
				Namespace: "cluster-ns",
				Labels: map[string]string{
					fleet.InternalSecretLabel: "true",
					"keep-me":                 "yes",
				},
			},
			Data: map[string][]byte{"user": []byte("alice")},
			Type: fleet.SecretTypeHelmOpsAccess,
		}
		bd := &fleet.BundleDeployment{
			ObjectMeta: metav1.ObjectMeta{Name: "bd-1", Namespace: "cluster-ns", UID: "bd-uid"},
		}

		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(srcSecret, existing, bd).Build()
		r := &BundleReconciler{Client: fakeClient, Scheme: scheme}

		if _, err := r.copySecret(ctx, srcSecret, "", bd); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		var got corev1.Secret
		if err := fakeClient.Get(ctx, types.NamespacedName{Namespace: "cluster-ns", Name: "appco-creds"}, &got); err != nil {
			t.Fatalf("expected secret to exist, got error: %v", err)
		}
		if _, hasInternal := got.Labels[fleet.InternalSecretLabel]; hasInternal {
			t.Errorf("expected %s label to be cleared, got %v", fleet.InternalSecretLabel, got.Labels)
		}
		if got.Labels["keep-me"] != "yes" {
			t.Errorf("expected unrelated label to be preserved, got %v", got.Labels)
		}
		if string(got.Data["user"]) != "bob" {
			t.Errorf("expected data to be updated to bob, got %q", got.Data["user"])
		}
	})
}
