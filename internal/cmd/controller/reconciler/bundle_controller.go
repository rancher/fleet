// Copyright (c) 2021-2023 SUSE LLC

package reconciler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/go-logr/logr"
	"github.com/rancher/fleet/internal/cmd/agent/deployer/kv"
	"github.com/rancher/fleet/internal/cmd/controller/bundleevents"
	fleetutil "github.com/rancher/fleet/internal/cmd/controller/errorutil"
	"github.com/rancher/fleet/internal/cmd/controller/finalize"
	"github.com/rancher/fleet/internal/cmd/controller/summary"
	"github.com/rancher/fleet/internal/cmd/controller/target"
	"github.com/rancher/fleet/internal/config"
	"github.com/rancher/fleet/internal/manifest"
	"github.com/rancher/fleet/internal/metrics"
	"github.com/rancher/fleet/internal/ocistorage"
	fleet "github.com/rancher/fleet/pkg/apis/fleet.cattle.io/v1alpha1"
	"github.com/rancher/fleet/pkg/durations"
	"github.com/rancher/fleet/pkg/helmvalues"
	"github.com/rancher/fleet/pkg/sharding"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	errutil "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	// period after which the Bundle reconciler is re-scheduled, in order to wait for the BundleDeploymentReconciler cleanup to finish
	requeueAfterBundleDeploymentCleanup = 2 * time.Second
)

type BundleQuery interface {
	// BundlesForCluster is used to map from a cluster to bundles
	BundlesForCluster(context.Context, *fleet.Cluster) ([]*fleet.Bundle, []*fleet.Bundle, error)
}

type Store interface {
	Store(context.Context, *manifest.Manifest) error
}

type TargetBuilder interface {
	Targets(ctx context.Context, bundle *fleet.Bundle, manifestID string) ([]*target.Target, bool, error)
}

// BundleReconciler reconciles a Bundle object
type BundleReconciler struct {
	client.Client
	Scheme    *runtime.Scheme
	Recorder  events.EventRecorder
	APIReader client.Reader

	// Events reports the deployment state of the bundle's deployments. It
	// may be nil, in which case no such events are created.
	Events bundleevents.Notifier

	Builder TargetBuilder
	Store   Store
	Query   BundleQuery
	ShardID string

	Workers int
}

// SetupWithManager sets up the controller with the Manager.
func (r *BundleReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&fleet.Bundle{},
			builder.WithPredicates(
				// do not trigger for bundle status changes (except for cache sync)
				predicate.Or(
					TypedResourceVersionUnchangedPredicate[client.Object]{},
					predicate.GenerationChangedPredicate{},
					predicate.AnnotationChangedPredicate{},
					predicate.LabelChangedPredicate{},
				),
				sharding.FilterByShardID(r.ShardID),
			),
		).
		// Note: Maybe improve with WatchesMetadata, does it have access to labels?
		Watches(
			// Fan out from bundledeployment to bundle, this is useful to update the
			// bundle's status fields.
			&fleet.BundleDeployment{}, handler.EnqueueRequestsFromMapFunc(BundleDeploymentMapFunc(r)),
			builder.WithPredicates(
				bundleDeploymentStatusChangedPredicate(),
				sharding.FilterByShardID(r.ShardID),
			),
		).
		Watches(
			// Fan out from cluster to bundle, this is useful for targeting and templating.
			&fleet.Cluster{},
			handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, a client.Object) []ctrl.Request {
				cluster := a.(*fleet.Cluster)
				bundlesToRefresh, _, err := r.Query.BundlesForCluster(ctx, cluster)
				if err != nil {
					return nil
				}
				requests := []ctrl.Request{}
				for _, bundle := range bundlesToRefresh {
					if !sharding.ShouldProcess(bundle, r.ShardID) {
						continue
					}
					requests = append(requests, ctrl.Request{
						NamespacedName: types.NamespacedName{
							Namespace: bundle.Namespace,
							Name:      bundle.Name,
						},
					})
				}

				return requests
			}),
			builder.WithPredicates(clusterChangedPredicate()),
			// Deliberately skipping the sharding filter here: a bundle may live in the namespace of a cluster with both
			// bearing distinct shard IDs.
		).
		Watches(
			// Fan out from secret to bundle, reconcile bundles when a secret
			// referenced in DownstreamResources changes.
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.downstreamResourceMapFunc("Secret")),
			builder.WithPredicates(dataChangedPredicate()),
		).
		Watches(
			// Fan out from configmap to bundle, reconcile bundles when a configmap
			// referenced in DownstreamResources changes.
			&corev1.ConfigMap{},
			handler.EnqueueRequestsFromMapFunc(r.downstreamResourceMapFunc("ConfigMap")),
			builder.WithPredicates(dataChangedPredicate()),
		).
		Watches(
			// Fan out from policy to bundle. A Bundle refused by Policy is not
			// requeued, so a Policy change must trigger the check again, and a
			// new or stricter Policy must apply to Bundles already deployed.
			&fleet.Policy{},
			handler.EnqueueRequestsFromMapFunc(r.policyMapFunc),
			builder.WithPredicates(predicate.GenerationChangedPredicate{}),
		).
		WithOptions(controller.Options{MaxConcurrentReconciles: r.Workers}).
		Complete(r)
}

func (r *BundleReconciler) handleMatchedTarget(
	ctx context.Context,
	logger logr.Logger,
	bundle *fleet.Bundle,
	bundleOrig *fleet.Bundle,
	tgt *target.Target,
	contentsInOCI, contentsInHelmChart bool,
	manifestID string,
	bundleDeploymentUIDs sets.Set[types.UID],
	merr *[]error,
	refused *[]error,
) (ctrl.Result, error) {
	if tgt.Deployment == nil {
		return ctrl.Result{}, nil
	}
	if tgt.Deployment.Namespace == "" {
		logger.V(1).Info(
			"Skipping bundledeployment with empty namespace, waiting for agentmanagement to set cluster.status.namespace",
			"bundledeployment", tgt.Deployment,
		)
		return ctrl.Result{}, nil
	}

	// NOTE we don't re-use the existing BundleDeployment, we discard annotations, status, etc.
	// and copy labels from Bundle as they might have changed.
	// However, matchedTargets tgt.Deployment contains existing BundleDeployments.
	bd := tgt.BundleDeployment()
	logger = logger.WithValues("bundledeployment", bd.Name)

	// No need to check the deletion timestamp here before adding a finalizer, since the bundle has just
	// been created.
	controllerutil.AddFinalizer(bd, finalize.BundleDeploymentFinalizer)

	bd.Spec.OCIContents = contentsInOCI
	bd.Spec.HelmChartOptions = bundle.Spec.HelmOpOptions

	var optionsSecret *corev1.Secret
	// If the options secret was unavailable during Targets(). Preserve the
	// existing ValuesHash (already present in bd.Spec from BundleDeployment())
	// and skip writing the secret so we don't overwrite it with empty values.
	if !bd.Spec.WaitingForValues {
		var valuesHash string
		var err error
		valuesHash, optionsSecret, err = r.manageOptionsSecret(ctx, bd)
		if err != nil {
			return r.computeResult(ctx, logger, bundleOrig, bundle, "failed to initialize options secret", err)
		}

		// Changes in the values hash trigger a bundle deployment reconcile.
		bd.Spec.ValuesHash = valuesHash
	}

	// When content resources are stored in etcd, we need to keep track of the content resource so they
	// are properly garbage-collected by the content controller.
	if !contentsInOCI && !contentsInHelmChart {
		if bd.Labels == nil {
			bd.Labels = make(map[string]string)
		}
		bd.Labels[fleet.ContentNameLabel] = manifestID
	}

	helmvalues.ClearOptions(bd)

	// If there's already a bundledeployment for this target, track its UID
	// before calling createBundleDeployment, which might fail. This prevents
	// cleanupOrphanedBundleDeployments from incorrectly removing this bundledeployment
	// as "orphaned". See https://github.com/rancher/fleet/issues/4144
	if tgt.Deployment != nil && tgt.Deployment.UID != "" {
		bundleDeploymentUIDs.Insert(tgt.Deployment.UID)
	}

	op, bd, err := r.createBundleDeployment(
		ctx,
		logger,
		bd)
	if err != nil {
		// We could end up here, because we cannot add a
		// finalizer to a content resource, which has a
		// deletion timestamp.
		// Log the problem and keep trying to create the other
		// bundledeployments, but retry the whole reconcile
		// afterwards.
		*merr = append(*merr, fmt.Errorf("failed to create bundle deployment: %w", err))
		logger.Info(fmt.Sprintf("failed to create a bundledeployment, skipping and requeuing: %v", err))
		return ctrl.Result{}, nil
	}
	bundleDeploymentUIDs.Insert(bd.UID)

	// At this stage, we know the UID of our bundle deployment, hence we can use it to populate the owner reference in the
	// options secret.
	// If the bundle deployment already existed and has simply been updated, the secret will already bear an owner
	// reference from its creation or latest update.
	if op == controllerutil.OperationResultCreated {
		if err := r.ensureOwnerReferences(ctx, bd, optionsSecret); err != nil {
			return r.computeResult(ctx, logger, bundleOrig, bundle, "failed to ensure owner references are set in options secret", err)
		}
	}

	refusal, err := r.handleDownstreamObjects(ctx, bundle, bd)
	if err != nil {
		return r.computeResult(ctx, logger, bundleOrig, bundle, cloneDownstreamResourcesFailed, err)
	}
	if refusal != nil {
		// The copies for this target were not refreshed. Do not stop here: the
		// remaining targets still need their BundleDeployments written, see
		// handleDownstreamObjects. The caller reports the refusal once all
		// targets are handled.
		*refused = append(*refused, refusal)
	}

	if err := r.handleContentAccessSecrets(ctx, bundle, bd); err != nil {
		return r.computeResult(ctx, logger, bundleOrig, bundle, "failed to clone secrets downstream", err)
	}

	return ctrl.Result{}, nil
}

//+kubebuilder:rbac:groups=fleet.cattle.io,resources=bundles,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=fleet.cattle.io,resources=bundles/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=fleet.cattle.io,resources=bundles/finalizers,verbs=update

// Reconcile creates bundle deployments for a bundle
//
//nolint:gocyclo
func (r *BundleReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx).WithName("bundle")
	ctx = log.IntoContext(ctx, logger)

	bundle := &fleet.Bundle{}
	if err := r.Get(ctx, req.NamespacedName, bundle); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if bundle.Labels[fleet.RepoLabel] != "" {
		logger = logger.WithValues(
			"gitrepo", bundle.Labels[fleet.RepoLabel],
			"commit", bundle.Labels[fleet.CommitLabel],
		)
	}

	if userID := bundle.Labels[fleet.CreatedByUserIDLabel]; userID != "" {
		logger = logger.WithValues("userID", userID)
	}

	if !bundle.DeletionTimestamp.IsZero() {
		// The deployment state of a bundle which is going away is not
		// worth reporting any more.
		if r.Events != nil {
			r.Events.Forget(bundle.UID)
		}

		return r.handleDelete(ctx, logger, req, bundle)
	}

	bundleOrig := bundle.DeepCopy()

	if err := finalize.EnsureFinalizer(ctx, r.Client, bundle, finalize.BundleFinalizer); err != nil {
		return ctrl.Result{}, fmt.Errorf("%w, failed to add finalizer to bundle: %w", fleetutil.ErrRetryable, err)
	}

	// Migration: Remove the obsolete created-by-display-name label if it exists
	if err := r.removeDisplayNameLabel(ctx, bundle); err != nil {
		return r.computeResult(ctx, logger, bundleOrig, bundle, "failed to remove display name label", err)
	}

	// Policy restrictions: validate the Bundle before producing any BundleDeployments.
	// This closes the direct fleet-apply bypass path: a Bundle that violates policy is
	// never deployed regardless of how it was created.
	if err := r.authorizeBundle(ctx, bundle); err != nil {
		if done, res, ctrlErr := CheckRetryable(err, logger); done {
			return res, ctrlErr
		}
		return ctrl.Result{}, r.updateErrorStatus(ctx, bundleOrig, bundle, err)
	}

	logger.V(1).Info(
		"Reconciling bundle, checking targets, calculating changes, building objects",
		"generation",
		bundle.Generation,
		"observedGeneration",
		bundle.Status.ObservedGeneration,
	)

	// The values secret is optional, e.g. for non-helm type bundles.
	// This sets the values on the bundle, which is safe as we don't update bundle, just its status
	if bundle.Spec.ValuesHash != "" {
		if err := loadBundleValues(ctx, r.Client, bundle); err != nil {
			return r.computeResult(ctx, logger, bundleOrig, bundle, "failed to load values secret for bundle", err)
		}
	}

	contentsInOCI := bundle.Spec.ContentsID != "" && ocistorage.OCIIsEnabled()
	contentsInHelmChart := bundle.Spec.HelmOpOptions != nil

	// Skip bundle deployment creation if the bundle is a HelmOps bundle and the configured Helm version is still a
	// version constraint. That constraint should be resolved into a strict version by the HelmOps reconciler before bundle
	// deployments can be created.
	if contentsInHelmChart && bundle.Spec.Helm != nil && len(bundle.Spec.Helm.Version) > 0 {
		// #3953
		// There are helm repositories that list chart versions with the "v" prefix.
		// That's not recommended by Helm as the version with the prefix is not semver compliant,
		// but those repositories are still valid.
		// Delete the "v" prefix (if found) before checking for a valid semver.
		versionToCheck := strings.TrimPrefix(bundle.Spec.Helm.Version, "v")
		if _, err := semver.StrictNewVersion(versionToCheck); err != nil {
			err = fmt.Errorf("chart version cannot be deployed; check HelmOp status for more details: %w", err)

			return ctrl.Result{}, r.updateErrorStatus(ctx, bundleOrig, bundle, err)
		}
	}

	manifestID := bundle.Spec.ContentsID
	var resourcesManifest *manifest.Manifest
	if !contentsInOCI && !contentsInHelmChart {
		resourcesManifest = manifest.FromBundle(bundle)
		if bundle.Generation != bundle.Status.ObservedGeneration {
			resourcesManifest.ResetSHASum()
		}

		manifestDigest, err := resourcesManifest.SHASum()
		if err != nil {
			return ctrl.Result{},
				r.updateErrorStatus(
					ctx,
					bundleOrig,
					bundle,
					fmt.Errorf("failed to compute resources manifest SHA sum for OCI storage: %w", err),
				)
		}
		bundle.Status.ResourcesSHA256Sum = manifestDigest

		manifestID, err = resourcesManifest.ID()
		if err != nil {
			// this should never happen, since manifest.SHASum() cached the result and worked above.
			return ctrl.Result{},
				r.updateErrorStatus(
					ctx,
					bundleOrig,
					bundle,
					fmt.Errorf("failed to compute resources manifest ID for OCI storage: %w", err),
				)
		}
	}

	matchedTargets, secretsMissing, err := r.Builder.Targets(ctx, bundle, manifestID)
	if err != nil {
		wrappedErr := fmt.Errorf("targeting error: %w", err)
		if errors.Is(err, fleetutil.ErrHashMismatch) {
			// The BD options secret and BD.Spec.ValuesHash are inconsistent. This
			// happens when manageOptionsSecret wrote the secret but
			// createBundleDeployment failed in a previous reconcile cycle.
			// Make the error visible on the bundle status, then repair by clearing
			// ValuesHash on affected BDs so the next reconcile can re-sync the secret.
			SetCondition(string(fleet.Ready), &bundle.Status, wrappedErr)
			if statusErr := r.updateStatus(ctx, bundleOrig, bundle); statusErr != nil {
				return ctrl.Result{}, statusErr
			}
			if repairErr := r.repairHashMismatch(ctx, bundle); repairErr != nil {
				logger.Error(repairErr, "failed to repair BD secret/ValuesHash inconsistency")
			}
			return ctrl.Result{RequeueAfter: durations.DefaultRequeueAfter}, nil
		}
		return ctrl.Result{},
			r.updateErrorStatus(
				ctx,
				bundleOrig,
				bundle,
				wrappedErr,
			)
	}

	if (!contentsInOCI && !contentsInHelmChart) && len(matchedTargets) > 0 {
		// when not using the OCI registry or helm chart we need to create a contents resource
		// so the BundleDeployments are able to access the contents to be deployed.
		// Otherwise, do not create a content resource if there are no targets.
		// `fleet apply` puts all resources into `bundle.Spec.Resources`.
		// `Store` copies all the resources into the content resource.
		// There is no pruning of unused resources. Therefore we write
		// the content resource immediately, even though
		// `BundleDeploymentOptions`, e.g. `targetCustomizations` on
		// the `helm.Chart` field, change which resources are used. The
		// agents have access to all resources and use their specific
		// set of `BundleDeploymentOptions`.
		if err := r.Store.Store(ctx, resourcesManifest); err != nil {
			return r.computeResult(ctx, logger, bundleOrig, bundle, "could not copy manifest into Content resource", err)
		}
	}
	logger = logger.WithValues("manifestID", manifestID)

	if err := resetStatus(&bundle.Status, matchedTargets); err != nil {
		err = fmt.Errorf("failed to reset bundle status from targets: %w", err)

		return ctrl.Result{}, r.updateErrorStatus(ctx, bundleOrig, bundle, err)
	}

	// this will add the defaults for a new bundledeployment. It propagates stagedOptions to options.
	if err := target.UpdatePartitions(&bundle.Status, matchedTargets); err != nil {
		err = fmt.Errorf("failed to update partitions: %w", err)

		return ctrl.Result{}, r.updateErrorStatus(ctx, bundleOrig, bundle, err)
	}

	if contentsInOCI {
		url, err := r.getOCIReference(ctx, bundle)
		if err != nil {
			return r.computeResult(ctx, logger, bundleOrig, bundle, "failed to build OCI reference", err)
		}
		bundle.Status.OCIReference = url
	}

	// ResourceKey is deprecated and no longer used by the UI.
	bundle.Status.ResourceKey = nil

	summary.SetReadyConditions(&bundle.Status, "Cluster", bundle.Status.Summary)
	bundle.Status.ObservedGeneration = bundle.Generation

	// build BundleDeployments out of targets discarding Status, replacing DependsOn with the
	// bundle's DependsOn (pure function) and replacing the labels with the bundle's labels
	merr := []error{}
	// Policy refusals of downstreamResources named by a target's deployed options.
	refused := []error{}
	bundleDeploymentUIDs := make(sets.Set[types.UID])
	for _, tgt := range matchedTargets {
		result, err := r.handleMatchedTarget(ctx, logger, bundle, bundleOrig, tgt, contentsInOCI, contentsInHelmChart, manifestID, bundleDeploymentUIDs, &merr, &refused)
		if err != nil || !result.IsZero() {
			return result, err
		}
	}
	// the targets configuration may have changed, leaving behind some BundleDeployments that are no longer needed
	if err := r.cleanupOrphanedBundleDeployments(ctx, bundle, bundleDeploymentUIDs); err != nil {
		logger.V(1).Error(err, "deleting orphaned bundle deployments", "bundle", bundle.GetName())
	}

	updateDisplay(&bundle.Status)

	// Targets whose copies Policy did not allow to be refreshed did not stop
	// the reconcile. Report them now that every target has been handled: one
	// event, and the Ready condition, which the next reconcile without a
	// refusal resets.
	var refusedErr error
	if len(refused) > 0 {
		// The aggregate lists each distinct message once, however many targets share it.
		violation := errutil.NewAggregate(refused)
		r.recordPolicyViolation(bundle, violation)
		refusedErr = fmt.Errorf("%s: %w", cloneDownstreamResourcesFailed, violation)
		SetCondition(string(fleet.Ready), &bundle.Status, refusedErr)
	}

	if err := r.updateStatus(ctx, bundleOrig, bundle); err != nil {
		merr = append(merr, err)
		return ctrl.Result{}, errutil.NewAggregate(merr)
	}

	if secretsMissing {
		// At least one BundleDeployment had its options secret transiently
		// unavailable. Requeue so we can retry loading those values; we cannot
		// rely on an external event to re-trigger the reconcile.
		return ctrl.Result{RequeueAfter: durations.DefaultRequeueAfter}, errutil.NewAggregate(merr)
	}

	if refusedErr != nil && len(merr) == 0 {
		// Like a Bundle refused by AuthorizeBundle, this is not requeued. The
		// refusal ends when the affected targets receive the Bundle's current
		// options, which a rollout progressing or the Bundle being unpaused
		// triggers on its own.
		return ctrl.Result{}, reconcile.TerminalError(refusedErr)
	}

	return ctrl.Result{}, errutil.NewAggregate(merr)
}

// handleDelete runs cleanup for resources associated to a Bundle, finally removing the finalizer to unblock the deletion of the object from kubernetes.
func (r *BundleReconciler) handleDelete(ctx context.Context, logger logr.Logger, req ctrl.Request, bundle *fleet.Bundle) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(bundle, finalize.BundleFinalizer) {
		return ctrl.Result{}, nil
	}

	bds, err := r.listBundleDeploymentsForBundle(ctx, bundle)
	if err != nil {
		return ctrl.Result{}, err
	}

	// BundleDeployment deletion happens asynchronously: mark them for deletion and requeue
	// This ensures the Bundle is kept around until all its BundleDeployments are completely deleted.
	// Both GitRepo and HelmOp status reconcilers rely on this condition, as they watch Bundles and not BundleDeployments
	if len(bds) > 0 {
		logger.V(1).Info("Bundle deleted, purging bundle deployments")
		return ctrl.Result{RequeueAfter: requeueAfterBundleDeploymentCleanup}, batchDeleteBundleDeployments(ctx, r.Client, bds)
	}

	if err := r.maybeDeleteOCIArtifact(ctx, bundle); err != nil {
		return ctrl.Result{}, err
	}

	metrics.BundleCollector.Delete(req.Name, req.Namespace)
	controllerutil.RemoveFinalizer(bundle, finalize.BundleFinalizer)
	if err := r.Update(ctx, bundle); err != nil {
		return ctrl.Result{}, err
	}

	// pro-actively delete the bundle's secret. k8s owner garbage collection will handle remaining orphans.
	if err := r.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: bundle.Name, Namespace: bundle.Namespace}}); err != nil && !apierrors.IsNotFound(err) {
		logger.V(1).Info("Cannot delete bundle's values secret, owner garbage collection will remove it")
	}

	return ctrl.Result{}, err
}

// removeDisplayNameLabel removes the obsolete created-by-display-name label from the bundle if it exists.
func (r *BundleReconciler) removeDisplayNameLabel(ctx context.Context, bundle *fleet.Bundle) error {
	if bundle.Labels == nil {
		return nil
	}

	const deprecatedLabel = "fleet.cattle.io/created-by-display-name"
	if _, exists := bundle.Labels[deprecatedLabel]; !exists {
		return nil
	}

	delete(bundle.Labels, deprecatedLabel)
	if err := r.Update(ctx, bundle); err != nil {
		return fmt.Errorf("%w: %w", fleetutil.ErrRetryable, err)
	}
	return nil
}

func (r *BundleReconciler) createBundleDeployment(
	ctx context.Context,
	l logr.Logger,
	bd *fleet.BundleDeployment,
) (controllerutil.OperationResult, *fleet.BundleDeployment, error) {
	logger := l.WithValues("deploymentID", bd.Spec.DeploymentID, "namespace", bd.Namespace, "name", bd.Name)

	updated := bd.DeepCopy()
	op, err := controllerutil.CreateOrUpdate(ctx, r.Client, bd, func() error {
		// check if there's any OCI secret that can be purged
		if err := maybePurgeOCIReferenceSecret(ctx, r.Client, bd, updated); err != nil {
			logger.Error(err, "Reconcile failed to purge old OCI reference secret")
		}

		bd.Spec = updated.Spec
		bd.Labels = updated.GetLabels()

		return nil
	})
	if err != nil {
		if apierrors.IsAlreadyExists(err) {
			// In this case CreateOrUpdate returned NotFound when running Get but
			// because the BundleDeployment was being created and was still not in sync in the
			// cache it got AlreadyExists when trying to Create it.
			// Consider this as a non error and return OperationCreated.
			// We need to get the BundleDeployment from the API server (bypassing the cache)
			// to obtain its UID, which is required for setting the owner reference on the
			// options secret for garbage collection.
			fetched := &fleet.BundleDeployment{}
			if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(bd), fetched); err != nil {
				logger.Error(err, "Reconcile failed to fetch bundledeployment from API server after AlreadyExists")
				return controllerutil.OperationResultNone, nil, err
			}
			return controllerutil.OperationResultCreated, fetched, nil
		}
		logger.Error(err, "Reconcile failed to create or update bundledeployment", "operation", op)
		return controllerutil.OperationResultNone, nil, err
	}
	logger.Info(upper(op)+" bundledeployment", "operation", op)

	return op, bd, nil
}

// manageOptionsSecret creates a secret, or updates the existing one, containing options extracted from bd, ensuring
// that said secret is up-to-date. If no options are extracted from bd, it deletes any existing options secret.
// Returns a hash of options, a pointer to the options secret and an error, if any.
func (r *BundleReconciler) manageOptionsSecret(
	ctx context.Context,
	bd *fleet.BundleDeployment,
) (string, *corev1.Secret, error) {
	hash, options, stagedOptions, err := helmvalues.ExtractOptions(bd)
	if err != nil {
		return "", nil, fmt.Errorf("failed to extract Helm options for secret creation: %w", err)
	}

	if hash == "" {
		// No values to store, delete the secret if it exists
		if err := r.Delete(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: bd.Name, Namespace: bd.Namespace},
		}); err != nil && !apierrors.IsNotFound(err) {
			return "", nil, fmt.Errorf("%w: failed to delete options secret: %w", fleetutil.ErrRetryable, err)
		}

		return "", nil, nil
	}

	// Ensure secret is up-to-date
	secret := &corev1.Secret{
		Type: fleet.SecretTypeBundleDeploymentOptions,
		ObjectMeta: metav1.ObjectMeta{
			Name:      bd.Name,
			Namespace: bd.Namespace,
		},
	}

	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, secret, func() error {
		// Setting the owner reference on the secret at create/update time is more efficient than doing it separately
		// after the bundle deployment is updated, if the bundle deployment already exists (in which case its UID is
		// non-empty and immutable).
		if bd.GetUID() != "" {
			if err := controllerutil.SetControllerReference(bd, secret, r.Scheme); err != nil {
				return err
			}
		}

		secret.Data = map[string][]byte{
			helmvalues.ValuesKey:       options,
			helmvalues.StagedValuesKey: stagedOptions,
		}
		return nil
	}); err != nil {
		return "", nil, fmt.Errorf("%w: %w", fleetutil.ErrRetryable, err)
	}

	return hash, secret, nil
}

// repairHashMismatch finds all BundleDeployments for the given bundle whose options secret
// content does not match their ValuesHash, and clears their ValuesHash so the next reconcile
// can re-sync the secret via manageOptionsSecret.
func (r *BundleReconciler) repairHashMismatch(ctx context.Context, bundle *fleet.Bundle) error {
	bdList := &fleet.BundleDeploymentList{}
	if err := r.List(ctx, bdList, client.MatchingLabels{
		fleet.BundleLabel:          bundle.Name,
		fleet.BundleNamespaceLabel: bundle.Namespace,
	}); err != nil {
		return err
	}

	for i := range bdList.Items {
		bd := &bdList.Items[i]
		if bd.Spec.ValuesHash == "" {
			continue
		}

		secret := &corev1.Secret{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: bd.Namespace, Name: bd.Name}, secret); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}

		h := helmvalues.HashOptions(secret.Data[helmvalues.ValuesKey], secret.Data[helmvalues.StagedValuesKey])
		if h == bd.Spec.ValuesHash {
			continue
		}

		// Clear ValuesHash so the next reconcile re-syncs the secret via manageOptionsSecret.
		patch := client.MergeFrom(bd.DeepCopy())
		bd.Spec.ValuesHash = ""
		// also set WaitingForValues to true to prevent the bundle deployment
		// from being deployed with an inconsistent secret while waiting for
		// the next reconcile to fix the issue.
		bd.Spec.WaitingForValues = true
		if err := r.Patch(ctx, bd, patch); err != nil {
			return fmt.Errorf("failed to clear ValuesHash on bundledeployment %s/%s: %w", bd.Namespace, bd.Name, err)
		}
	}

	return nil
}

// ensureOwnerReferences sets bd as the owner of s, and returns any error occurring in the process.
func (r *BundleReconciler) ensureOwnerReferences(ctx context.Context, bd *fleet.BundleDeployment, s *corev1.Secret) error {
	if s == nil {
		return nil
	}

	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, s, func() error {
		return controllerutil.SetControllerReference(bd, s, r.Scheme)
	})
	if err != nil {
		err = fmt.Errorf("%w: %w", fleetutil.ErrRetryable, err)
	}

	return err
}

func (r *BundleReconciler) getOCIReference(ctx context.Context, bundle *fleet.Bundle) (string, error) {
	if bundle.Spec.ContentsID == "" {
		return "", errors.New("cannot get OCI reference. Bundle's ContentsID is not set")
	}
	namespacedName := types.NamespacedName{
		Namespace: bundle.Namespace,
		Name:      bundle.Spec.ContentsID,
	}
	var ociSecret corev1.Secret
	if err := r.Get(ctx, namespacedName, &ociSecret); err != nil {
		return "", fmt.Errorf("%w: %w", fleetutil.ErrRetryable, err)
	}
	ref, ok := ociSecret.Data[ocistorage.OCISecretReference]
	if !ok {
		return "", fmt.Errorf("expected data [reference] not found in secret: %s", bundle.Spec.ContentsID)
	}
	// this is not a valid reference, it is only for display
	return fmt.Sprintf("oci://%s/%s:latest", string(ref), bundle.Spec.ContentsID), nil
}

// cloneConfigMap clones a config map, identified by the provided name and
// namespace, to the namespace of the provided bundle deployment bd. This makes
// the config map available to agents when deploying bd to downstream clusters.
// Returns the operation result (Created, Updated, or Unchanged).
func (r *BundleReconciler) cloneConfigMap(
	ctx context.Context,
	namespace string,
	name string,
	bd *fleet.BundleDeployment,
) (controllerutil.OperationResult, error) {
	namespacedName := types.NamespacedName{
		Namespace: namespace,
		Name:      name,
	}
	var cm corev1.ConfigMap
	if err := r.Get(ctx, namespacedName, &cm); err != nil {
		return controllerutil.OperationResultNone, fmt.Errorf("failed to load source config map, cannot clone into %q: %w", namespace, err)
	}
	return r.copyConfigMap(ctx, &cm, bd)
}

// copyConfigMap copies the provided config map cm, as read by the caller, to
// the namespace of the provided bundle deployment bd.
// Returns the operation result (Created, Updated, or Unchanged).
func (r *BundleReconciler) copyConfigMap(
	ctx context.Context,
	cm *corev1.ConfigMap,
	bd *fleet.BundleDeployment,
) (controllerutil.OperationResult, error) {
	// clone the config map, and just change the namespace so it's in the target's namespace
	targetCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cm.Name,
			Namespace: bd.Namespace,
		},
		Data:       cm.Data,
		BinaryData: cm.BinaryData,
	}

	if err := controllerutil.SetControllerReference(bd, targetCM, r.Scheme); err != nil {
		return controllerutil.OperationResultNone, err
	}

	updated := targetCM.DeepCopy()
	result, err := controllerutil.CreateOrUpdate(ctx, r.Client, targetCM, func() error {
		targetCM.Data = updated.Data
		targetCM.BinaryData = updated.BinaryData

		return nil
	})
	if err != nil {
		return controllerutil.OperationResultNone, fmt.Errorf("failed to create or update source config map %s/%s: %w", bd.Namespace, cm.Name, err)
	}

	return result, nil
}

// cloneSecret clones a secret, identified by the provided secretName and
// namespace, to the namespace of the provided bundle deployment bd. This makes
// the secret available to agents when deploying bd to downstream clusters.
// Returns the operation result (Created, Updated, or Unchanged).
func (r *BundleReconciler) cloneSecret(
	ctx context.Context,
	ns string,
	secretName string,
	secretType string,
	bd *fleet.BundleDeployment,
) (controllerutil.OperationResult, error) {
	namespacedName := types.NamespacedName{
		Namespace: ns,
		Name:      secretName,
	}
	var secret corev1.Secret
	if err := r.Get(ctx, namespacedName, &secret); err != nil {
		return controllerutil.OperationResultNone, fmt.Errorf("failed to load source secret, cannot clone into %q: %w", ns, err)
	}
	return r.copySecret(ctx, &secret, secretType, bd)
}

// copySecret copies the provided secret, as read by the caller, to the
// namespace of the provided bundle deployment bd. A non-empty secretType marks
// the copy as internal and replaces its type.
// Returns the operation result (Created, Updated, or Unchanged).
func (r *BundleReconciler) copySecret(
	ctx context.Context,
	secret *corev1.Secret,
	secretType string,
	bd *fleet.BundleDeployment,
) (controllerutil.OperationResult, error) {
	// clone the secret, and just change the namespace so it's in the target's namespace
	targetSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secret.Name,
			Namespace: bd.Namespace,
		},
		Data:       secret.Data,
		StringData: secret.StringData,
		Type:       secret.Type,
	}

	if secretType != "" {
		targetSecret.Labels = map[string]string{fleet.InternalSecretLabel: "true"}
		targetSecret.Type = corev1.SecretType(secretType)
	}

	if err := controllerutil.SetControllerReference(bd, targetSecret, r.Scheme); err != nil {
		return controllerutil.OperationResultNone, err
	}

	updated := targetSecret.DeepCopy()
	result, err := controllerutil.CreateOrUpdate(ctx, r.Client, targetSecret, func() error {
		targetSecret.Data = updated.Data
		targetSecret.StringData = updated.StringData

		return nil
	})
	if err != nil {
		return controllerutil.OperationResultNone, fmt.Errorf("failed to create or update source secret %s/%s: %w", bd.Namespace, secret.Name, err)
	}

	return result, nil
}

func (r *BundleReconciler) handleContentAccessSecrets(ctx context.Context, bundle *fleet.Bundle, bd *fleet.BundleDeployment) error {
	contentsInOCI := bundle.Spec.ContentsID != "" && ocistorage.OCIIsEnabled()
	contentsInHelmChart := bundle.Spec.HelmOpOptions != nil

	if contentsInOCI {
		_, err := r.cloneSecret(
			ctx,
			bundle.Namespace,
			bundle.Spec.ContentsID,
			fleet.SecretTypeOCIStorage,
			bd,
		)
		if err != nil {
			return fmt.Errorf(
				"%w: failed to clone secret %s/%s to downstream cluster namespace: %w",
				fleetutil.ErrRetryable,
				bundle.Namespace,
				bundle.Spec.ContentsID,
				err,
			)
		}
	}
	if contentsInHelmChart && bundle.Spec.HelmOpOptions.SecretName != "" {
		_, err := r.cloneSecret(
			ctx,
			bundle.Namespace,
			bundle.Spec.HelmOpOptions.SecretName,
			fleet.SecretTypeHelmOpsAccess,
			bd,
		)
		if err != nil {
			return fmt.Errorf(
				"%w: failed to clone secret %s/%s to downstream cluster namespace: %w",
				fleetutil.ErrRetryable,
				bundle.Namespace,
				bundle.Spec.HelmOpOptions.SecretName,
				err,
			)
		}
	}
	return nil
}

// authorizeBundle validates the Bundle against Policy objects and records a
// warning event if a violation is found. Returns a non-nil error on violation,
// or a retryable error, without an event, if the check could not be completed.
func (r *BundleReconciler) authorizeBundle(ctx context.Context, bundle *fleet.Bundle) error {
	if err := AuthorizeBundle(ctx, r.Client, bundle); err != nil {
		if !errors.Is(err, fleetutil.ErrRetryable) {
			r.recordPolicyViolation(bundle, err)
		}
		return err
	}
	return nil
}

// recordPolicyViolation records a warning event on the Bundle for a Policy violation.
func (r *BundleReconciler) recordPolicyViolation(bundle *fleet.Bundle, err error) {
	r.Recorder.Eventf(
		bundle,
		nil,
		corev1.EventTypeWarning,
		"PolicyViolation",
		"ApplyPolicyRestrictions",
		"Bundle in namespace %s violates Policy: %v",
		bundle.Namespace,
		err,
	)
}

// updateErrorStatus sets the Ready condition in the bundle status and tries to update the resource.
// Setting that condition makes the error message visible in the Rancher UI.
// Upon successful update of the status, updateErrorStatus returns a TerminalError, preventing requeues.
func (r *BundleReconciler) updateErrorStatus(
	ctx context.Context,
	orig, bundle *fleet.Bundle,
	orgErr error,
) error {
	SetCondition(string(fleet.Ready), &bundle.Status, orgErr)

	if statusErr := r.updateStatus(ctx, orig, bundle); statusErr != nil {
		merr := []error{orgErr, fmt.Errorf("failed to update the status: %w", statusErr)}
		return errutil.NewAggregate(merr)
	}

	return reconcile.TerminalError(orgErr)
}

// cloneDownstreamResourcesFailed prefixes errors from handleDownstreamObjects in the Bundle's status.
const cloneDownstreamResourcesFailed = "failed to clone config maps and secrets downstream"

// downstreamResourcesHashAnnotation records a hash of the source Secrets and ConfigMaps
// referenced by a BundleDeployment so that every sharing BundleDeployment increments
// DownstreamResourcesGeneration when a source changes, even if another BundleDeployment
// already updated the shared cluster-namespace copy.
const downstreamResourcesHashAnnotation = "fleet.cattle.io/downstream-resources-hash"

func writeLenPrefixed(h interface{ Write([]byte) (int, error) }, b []byte) {
	_, _ = h.Write([]byte(strconv.Itoa(len(b))))
	_, _ = h.Write([]byte{':'})
	_, _ = h.Write(b)
	_, _ = h.Write([]byte{';'})
}

func writeSortedBytesMap(h interface{ Write([]byte) (int, error) }, m map[string][]byte) {
	keys := slices.Sorted(maps.Keys(m))
	_, _ = h.Write([]byte(strconv.Itoa(len(keys))))
	_, _ = h.Write([]byte{':'})
	for _, k := range keys {
		writeLenPrefixed(h, []byte(k))
		writeLenPrefixed(h, m[k])
	}
}

func writeSortedStringMap(h interface{ Write([]byte) (int, error) }, m map[string]string) {
	keys := slices.Sorted(maps.Keys(m))
	_, _ = h.Write([]byte(strconv.Itoa(len(keys))))
	_, _ = h.Write([]byte{':'})
	for _, k := range keys {
		writeLenPrefixed(h, []byte(k))
		writeLenPrefixed(h, []byte(m[k]))
	}
}

func hashDownstreamSources(secrets []corev1.Secret, configMaps []corev1.ConfigMap) string {
	slices.SortFunc(secrets, func(a, b corev1.Secret) int {
		return strings.Compare(a.Name, b.Name)
	})
	slices.SortFunc(configMaps, func(a, b corev1.ConfigMap) int {
		return strings.Compare(a.Name, b.Name)
	})

	h := sha256.New()
	for _, s := range secrets {
		writeLenPrefixed(h, []byte("secret"))
		writeLenPrefixed(h, []byte(s.Name))
		writeLenPrefixed(h, []byte(s.Type))
		writeSortedBytesMap(h, s.Data)
		writeSortedStringMap(h, s.StringData)
	}
	for _, cm := range configMaps {
		writeLenPrefixed(h, []byte("configmap"))
		writeLenPrefixed(h, []byte(cm.Name))
		writeSortedStringMap(h, cm.Data)
		writeSortedBytesMap(h, cm.BinaryData)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// handleDownstreamObjects copies the Secrets and ConfigMaps named in the
// BundleDeployment's downstreamResources into the cluster namespace. It runs on
// every reconcile, so for a BundleDeployment that already has its copies it
// refreshes them from their sources.
//
// It returns two kinds of failure. err means the refresh could not be done and
// the reconcile must stop. refusal means a Policy does not allow one of the
// named objects to be copied: none of this BundleDeployment's copies were
// refreshed. Copies made earlier stay in the cluster namespace with the
// content they had, they are neither updated nor deleted, and a missing one is
// not created. The caller must carry on with the remaining targets.
//
// A refusal must not stop the reconcile because of when it happens.
// AuthorizeBundle has just accepted the Bundle's spec, so a refusal here
// concerns options that lag behind the spec: the BundleDeployment of a target
// that is paused, or that a rollout strategy is holding back, still names an
// object the Bundle itself no longer names. That target only receives the
// current options once the rollout reaches it. If the refusal stopped the
// reconcile, the BundleDeployments of the targets processed after this one
// would not be written, the rollout would not advance, and the lagging options
// would never be replaced. The Bundle would stay refused although its spec is
// fine. Allowing the object in the Policy would not help either, as that only
// takes effect on the next reconcile.
func (r *BundleReconciler) handleDownstreamObjects(
	ctx context.Context,
	bundle *fleet.Bundle,
	bd *fleet.BundleDeployment,
) (refusal error, err error) {
	// Track if any resources were created or updated
	resourcesUpdated := false

	// AuthorizeBundle checks the Bundle's spec, but the BundleDeployment's options
	// can lag behind it, e.g. while the Bundle is paused or a rollout is held back.
	// Check again what is actually about to be read. Without this, a Bundle that
	// no longer names an object would keep receiving its new content.
	if len(bd.Spec.Options.DownstreamResources) > 0 {
		pol, err := namespacePolicy(ctx, r.Client, bundle.Namespace)
		if err != nil {
			return nil, err
		}
		if pol != nil {
			if refusal := checkDownstreamResourcesAllowed(*pol, bd.Spec.Options.DownstreamResources); refusal != nil {
				return refusal, nil
			}
		}
	}

	var (
		sourceSecrets    []corev1.Secret
		sourceConfigMaps []corev1.ConfigMap
	)

	for _, dr := range bd.Spec.Options.DownstreamResources {
		switch strings.ToLower(dr.Kind) {
		case "secret":
			var secret corev1.Secret
			if err := r.Get(ctx, types.NamespacedName{Namespace: bundle.Namespace, Name: dr.Name}, &secret); err != nil {
				return nil, fmt.Errorf(
					"%w: failed to copy secret %s/%s to downstream cluster namespace: %w",
					fleetutil.ErrRetryable,
					bundle.Namespace,
					dr.Name,
					fmt.Errorf("failed to load source secret, cannot clone into %q: %w", bundle.Namespace, err),
				)
			}
			sourceSecrets = append(sourceSecrets, secret)
			result, err := r.copySecret(ctx, &secret, "", bd)
			if err != nil {
				return nil, fmt.Errorf(
					"%w: failed to copy secret %s/%s to downstream cluster namespace: %w",
					fleetutil.ErrRetryable,
					bundle.Namespace,
					dr.Name,
					err,
				)
			}
			if result == controllerutil.OperationResultCreated || result == controllerutil.OperationResultUpdated {
				resourcesUpdated = true
			}
		case "configmap":
			var cm corev1.ConfigMap
			if err := r.Get(ctx, types.NamespacedName{Namespace: bundle.Namespace, Name: dr.Name}, &cm); err != nil {
				return nil, fmt.Errorf(
					"%w: failed to copy config map %s/%s to downstream cluster namespace: %w",
					fleetutil.ErrRetryable,
					bundle.Namespace,
					dr.Name,
					fmt.Errorf("failed to load source config map, cannot clone into %q: %w", bundle.Namespace, err),
				)
			}
			sourceConfigMaps = append(sourceConfigMaps, cm)
			result, err := r.copyConfigMap(ctx, &cm, bd)
			if err != nil {
				return nil, fmt.Errorf(
					"%w: failed to copy config map %s/%s to downstream cluster namespace: %w",
					fleetutil.ErrRetryable,
					bundle.Namespace,
					dr.Name,
					err,
				)
			}
			if result == controllerutil.OperationResultCreated || result == controllerutil.OperationResultUpdated {
				resourcesUpdated = true
			}
		default:
			return nil, fmt.Errorf("unsupported kind for object to copy to downstream: %q", dr.Kind)
		}
	}

	if len(bd.Spec.Options.DownstreamResources) == 0 {
		return nil, nil
	}

	currentHash := hashDownstreamSources(sourceSecrets, sourceConfigMaps)
	prevHash := bd.Annotations[downstreamResourcesHashAnnotation]
	hashChanged := prevHash != "" && prevHash != currentHash

	// Increment when this reconcile wrote the copy, or when another BundleDeployment
	// already updated the shared copy while this one still holds the previous source hash.
	shouldIncrement := resourcesUpdated || hashChanged
	shouldRecordHash := prevHash != currentHash

	if shouldIncrement || shouldRecordHash {
		patch := client.MergeFrom(bd.DeepCopy())
		if shouldIncrement {
			bd.Spec.DownstreamResourcesGeneration++
		}
		if bd.Annotations == nil {
			bd.Annotations = make(map[string]string, 1)
		}
		bd.Annotations[downstreamResourcesHashAnnotation] = currentHash

		if patchData, err := patch.Data(bd); err == nil && string(patchData) != "{}" {
			if err := r.Patch(ctx, bd, patch); err != nil {
				return nil, fmt.Errorf(
					"%w: failed to patch BundleDeployment with DownstreamResourcesGeneration: %w",
					fleetutil.ErrRetryable,
					err,
				)
			}
		}
	}

	return nil, nil
}

// updateStatus patches the status of the bundle and collects metrics upon a successful update of
// the bundle status. It returns nil if the status update is successful, otherwise it returns an
// error.
func (r *BundleReconciler) updateStatus(ctx context.Context, orig *fleet.Bundle, bundle *fleet.Bundle) error {
	logger := log.FromContext(ctx).WithName("bundle - updateStatus")
	statusPatch := client.MergeFrom(orig)

	if patchData, err := statusPatch.Data(bundle); err == nil && string(patchData) == "{}" {
		// skip update if patch is empty
		return nil
	}
	if err := r.Status().Patch(ctx, bundle, statusPatch); err != nil {
		logger.V(1).Info("Reconcile failed update to bundle status", "status", bundle.Status, "error", err)
		return err
	}
	metrics.BundleCollector.Collect(ctx, bundle)

	// The summary is only reported once it is persisted, and against the
	// previously persisted one, so that the state change is detected even if
	// the controller restarted in between. Reporting here, rather than at the
	// end of Reconcile, covers the paths which persist a summary and then
	// return early on an error.
	if r.Events != nil {
		r.Events.ObserveBundle(ctx, orig, bundle)
	}

	return nil
}

func (r *BundleReconciler) listBundleDeploymentsForBundle(ctx context.Context, bundle *fleet.Bundle) ([]fleet.BundleDeployment, error) {
	list := &fleet.BundleDeploymentList{}
	if err := r.List(ctx, list,
		client.MatchingLabels{
			fleet.BundleLabel:          bundle.GetName(),
			fleet.BundleNamespaceLabel: bundle.GetNamespace(),
		},
	); err != nil {
		return nil, err
	}
	return list.Items, nil
}

// cleanupOrphanedBundleDeployments will delete all existing BundleDeployments which do not have a match in a provided list of UIDs
func (r *BundleReconciler) cleanupOrphanedBundleDeployments(ctx context.Context, bundle *fleet.Bundle, uidsToKeep sets.Set[types.UID]) error {
	list, err := r.listBundleDeploymentsForBundle(ctx, bundle)
	if err != nil {
		return err
	}
	toDelete := slices.DeleteFunc(list, func(bd fleet.BundleDeployment) bool {
		// don't delete BundleDeployments that are not in schedule as
		// that would uninstall the deployment in the agent
		return uidsToKeep.Has(bd.UID) || bd.Spec.OffSchedule
	})
	return batchDeleteBundleDeployments(ctx, r.Client, toDelete)
}

func (r *BundleReconciler) maybeDeleteOCIArtifact(ctx context.Context, bundle *fleet.Bundle) error {
	if bundle.Spec.ContentsID == "" {
		return nil
	}

	secretID := client.ObjectKey{Name: bundle.Spec.ContentsID, Namespace: bundle.Namespace}
	opts, err := ocistorage.ReadOptsFromSecret(ctx, r.Client, secretID)
	if err != nil {
		return err
	}
	err = ocistorage.NewOCIWrapper().DeleteManifest(ctx, opts, bundle.Spec.ContentsID)
	if err != nil {
		r.Recorder.Eventf(
			bundle,
			nil,
			corev1.EventTypeWarning,
			"FailedToDeleteOCIArtifact",
			"DeleteOCIArtifact",
			"deleting OCI artifact %q: %v",
			bundle.Spec.ContentsID,
			"%v",
			err,
		)
	}

	// In case there's an error deleting from the OCI registry,
	// we return nil because otherwise the controller would retry the operation,
	// and since the registry is not a component of Fleet,
	// we don't have full control over it.
	return nil
}

// computeResult computes the controller result and error to return, depending on whether err is a retryable
// error, which will be wrapped with the provided prefix.
// If err is non-retryable, it will be propagated to the bundle status.
func (r *BundleReconciler) computeResult(
	ctx context.Context,
	logger logr.Logger,
	bundleOrig,
	bundle *fleet.Bundle,
	prefix string,
	err error,
) (ctrl.Result, error) {
	if done, res, ctrlErr := CheckRetryable(err, logger); done {
		return res, ctrlErr
	}

	err = fmt.Errorf("%s: %w", prefix, err)

	SetCondition(string(fleet.Ready), &bundle.Status, err)

	return ctrl.Result{}, r.updateErrorStatus(ctx, bundleOrig, bundle, err)
}

// policyMapFunc returns a reconcile request for every Bundle in the namespace
// of the Policy obj, as each Policy applies to its whole namespace.
func (r *BundleReconciler) policyMapFunc(ctx context.Context, obj client.Object) []reconcile.Request {
	bundleList := &fleet.BundleList{}
	if err := r.List(ctx, bundleList, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}

	requests := make([]reconcile.Request, 0, len(bundleList.Items))
	for _, bundle := range bundleList.Items {
		if !sharding.ShouldProcess(&bundle, r.ShardID) {
			continue
		}
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: bundle.Namespace,
				Name:      bundle.Name,
			},
		})
	}

	return requests
}

// downstreamResourceMapFunc returns a function that maps a Secret or ConfigMap to Bundles
// that reference it in their DownstreamResources.
func (r *BundleReconciler) downstreamResourceMapFunc(kind string) func(ctx context.Context, obj client.Object) []reconcile.Request {
	kind = strings.ToLower(kind) // the index uses lowercase kind

	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		// Create the index key for this resource (Kind/Name)
		indexKey := fmt.Sprintf("%s/%s", kind, obj.GetName())

		// Find all bundles that reference this resource
		bundleList := &fleet.BundleList{}
		err := r.List(ctx, bundleList,
			client.InNamespace(obj.GetNamespace()),
			client.MatchingFields{config.BundleDownstreamResourceIndex: indexKey},
		)
		if err != nil {
			return nil
		}

		// Create reconcile requests for each bundle found
		requests := make([]reconcile.Request, 0, len(bundleList.Items))
		for _, bundle := range bundleList.Items {
			if !sharding.ShouldProcess(&bundle, r.ShardID) {
				continue
			}
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Namespace: bundle.Namespace,
					Name:      bundle.Name,
				},
			})
		}

		return requests
	}
}

func batchDeleteBundleDeployments(ctx context.Context, c client.Client, list []fleet.BundleDeployment) error {
	var errs []error
	for _, bd := range list {
		if bd.DeletionTimestamp != nil {
			// already being deleted
			continue
		}
		// Mark the object for deletion. The BundleDeployment reconciler will react to that calling PurgeContent and finally removing the finalizer
		if err := c.Delete(ctx, &bd); client.IgnoreNotFound(err) != nil {
			errs = append(errs, err)
		}

		// k8s ownership garbage collection can take a long time, so we explicitly delete the secrets here.
		// GC will delete any remaining orphaned secrets, no need to add an error.
		_ = c.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: bd.Name, Namespace: bd.Namespace}})
	}

	return errors.Join(errs...)
}

// dataChangedPredicate filters Secret and ConfigMap events to only trigger reconciliation
// when Data or BinaryData fields have changed.
func dataChangedPredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return true
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			switch new := e.ObjectNew.(type) {
			case *corev1.Secret:
				old, ok := e.ObjectOld.(*corev1.Secret)
				if !ok {
					return false
				}
				// Secrets only have Data field (map[string][]byte)
				return !reflect.DeepEqual(new.Data, old.Data)
			case *corev1.ConfigMap:
				old, ok := e.ObjectOld.(*corev1.ConfigMap)
				if !ok {
					return false
				}
				// ConfigMaps have Data (map[string]string) and BinaryData (map[string][]byte)
				return !maps.Equal(new.Data, old.Data) || !reflect.DeepEqual(new.BinaryData, old.BinaryData)
			default:
				return false
			}
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return false
		},
	}
}

// clusterChangedPredicate filters cluster events that relate to bundldeployment creation.
func clusterChangedPredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return true
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			n := e.ObjectNew.(*fleet.Cluster)
			o := e.ObjectOld.(*fleet.Cluster)
			// cluster deletion will eventually trigger a delete event
			if n == nil || !n.DeletionTimestamp.IsZero() {
				return true
			}
			// labels and annotations are used for templating and targeting
			if !maps.Equal(n.Labels, o.Labels) {
				return true
			}
			if !maps.Equal(n.Annotations, o.Annotations) {
				return true
			}
			// spec templateValues is used in templating
			if !reflect.DeepEqual(n.Spec, o.Spec) {
				return true
			}
			// agentmanagement writes the namespace to the status once it has
			// created the namespace that contains the bundledeployments. Only
			// used as a trigger, the namespace name is computed.
			if n.Status.Namespace != o.Status.Namespace {
				return true
			}
			// this namespace indicates the agent is running
			if n.Status.Agent.Namespace != o.Status.Agent.Namespace {
				return true
			}

			if n.Status.Scheduled != o.Status.Scheduled {
				return true
			}

			if n.Status.ActiveSchedule != o.Status.ActiveSchedule {
				return true
			}

			return false
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return true
		},
	}
}

// loadBundleValues loads the values from the secret and sets them in the bundle spec
func loadBundleValues(ctx context.Context, c client.Client, bundle *fleet.Bundle) error {
	secret := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Name: bundle.Name, Namespace: bundle.Namespace}, secret); apierrors.IsNotFound(err) {
		return fmt.Errorf("%w, retrying to get values secret for bundle: %w", fleetutil.ErrRetryable, err)
	} else if err != nil {
		return fmt.Errorf("failed to get values secret for bundle: %w", err)
	}

	hash, err := helmvalues.HashValuesSecret(secret.Data)
	if err != nil {
		return fmt.Errorf("failed to hash values secret %q: %w", secret.Name, err)
	}

	if bundle.Spec.ValuesHash != hash {
		return fmt.Errorf("%w, retrying since bundle values secret has changed, expected hash %q, calculated %q", fleetutil.ErrRetryable, bundle.Spec.ValuesHash, hash)
	}

	if err := helmvalues.SetValues(bundle, secret.Data); err != nil {
		return fmt.Errorf("failed to set values from secret %q: %w", secret.Name, err)
	}

	return nil
}

// maybePurgeOCIReferenceSecret deletes an outdated OCI reference secret if necessary, i.e. if a bundle has been updated
// and either of the following applies:
// * the old bundle used OCI storage while the new one does not anymore
// * both old and new bundles use OCI storage, but the deployment ID has changed between the old bundles and the new one.
func maybePurgeOCIReferenceSecret(ctx context.Context, c client.Client, old, new *fleet.BundleDeployment) error {
	if !old.Spec.OCIContents || old.Spec.DeploymentID == "" {
		return nil
	}

	if !new.Spec.OCIContents || (old.Spec.DeploymentID != new.Spec.DeploymentID) {
		id, _ := kv.Split(old.Spec.DeploymentID, ":")
		var secret corev1.Secret
		secretID := client.ObjectKey{Name: id, Namespace: old.Namespace}
		if err := c.Get(ctx, secretID, &secret); err != nil {
			if !apierrors.IsNotFound(err) {
				return err
			}
		} else {
			if err := c.Delete(ctx, &secret); err != nil {
				return err
			}
		}
	}

	return nil
}

func upper(op controllerutil.OperationResult) string {
	switch op {
	case controllerutil.OperationResultNone:
		return "Unchanged"
	case controllerutil.OperationResultCreated:
		return "Created"
	case controllerutil.OperationResultUpdated:
		return "Updated"
	case controllerutil.OperationResultUpdatedStatus:
		return "Updated"
	case controllerutil.OperationResultUpdatedStatusOnly:
		return "Updated"
	default:
		return "Unknown"
	}
}

// BundleDeploymentMapFunc returns a function that maps a BundleDeployment to a Bundle.
func BundleDeploymentMapFunc(r *BundleReconciler) func(ctx context.Context, a client.Object) []reconcile.Request {
	return func(ctx context.Context, a client.Object) []reconcile.Request {
		bd, ok := a.(*fleet.BundleDeployment)
		if !ok {
			return nil
		}

		if !sharding.ShouldProcess(bd, r.ShardID) {
			return nil
		}
		labels := bd.GetLabels()
		if labels == nil {
			return nil
		}

		ns, name := target.BundleFromDeployment(labels)
		if ns != "" && name != "" {
			return []reconcile.Request{{
				NamespacedName: types.NamespacedName{
					Namespace: ns,
					Name:      name,
				},
			}}
		}

		return nil
	}
}
