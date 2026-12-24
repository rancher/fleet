package reconciler

import (
	"context"
	"testing"
	"time"

	"github.com/rancher/fleet/internal/cmd/controller/finalize"
	fleetv1 "github.com/rancher/fleet/pkg/apis/fleet.cattle.io/v1alpha1"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

type noopRecorder struct{}

func (noopRecorder) Eventf(runtime.Object, runtime.Object, string, string, string, string, ...any) {}

// A GitRepo that is deleted after a GitRepoRestriction made it invalid must
// still have its finalizer removed, so the deletion can complete
// (rancher/fleet#6195).
func TestReconcile_DeleteGitRepoRejectedByRestriction(t *testing.T) {
	scheme := runtime.NewScheme()
	utilruntime.Must(fleetv1.AddToScheme(scheme))
	utilruntime.Must(batchv1.AddToScheme(scheme))
	utilruntime.Must(corev1.AddToScheme(scheme))

	now := metav1.NewTime(time.Now())
	gitrepo := &fleetv1.GitRepo{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "stuck",
			Namespace:         "gr-repro",
			Finalizers:        []string{finalize.GitRepoFinalizer},
			DeletionTimestamp: &now,
		},
		Spec: fleetv1.GitRepoSpec{
			Repo: "https://github.com/rancher/fleet-examples",
		},
	}
	restriction := &fleetv1.GitRepoRestriction{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "r",
			Namespace: "gr-repro",
		},
		AllowedTargetNamespaces: []string{"default"},
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(gitrepo, restriction).
		Build()

	r := GitJobReconciler{
		Client: c,
		Scheme: scheme,
		Clock:  RealClock{},
		// The upstream code path records a PolicyViolation event before the
		// deletion is handled, so the recorder must be non-nil.
		Recorder: noopRecorder{},
	}

	key := types.NamespacedName{Name: gitrepo.Name, Namespace: gitrepo.Namespace}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile returned unexpected error: %v", err)
	}

	var got fleetv1.GitRepo
	err := c.Get(context.Background(), key, &got)
	if apierrors.IsNotFound(err) {
		return
	}
	if err != nil {
		t.Fatalf("unexpected error getting GitRepo: %v", err)
	}
	if controllerutil.ContainsFinalizer(&got, finalize.GitRepoFinalizer) {
		t.Errorf("GitRepo still has finalizer %q after deletion; deletion stays stuck", finalize.GitRepoFinalizer)
	}
}
