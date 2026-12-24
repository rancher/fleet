package reconciler

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/reugn/go-quartz/quartz"

	"github.com/rancher/fleet/internal/cmd/controller/finalize"
	"github.com/rancher/fleet/internal/cmd/controller/imagescan"
	ctrlquartz "github.com/rancher/fleet/internal/cmd/controller/quartz"
	"github.com/rancher/fleet/internal/cmd/controller/reconciler"
	fleetstatus "github.com/rancher/fleet/internal/cmd/controller/status"
	"github.com/rancher/fleet/internal/config"
	"github.com/rancher/fleet/internal/metrics"
	v1alpha1 "github.com/rancher/fleet/pkg/apis/fleet.cattle.io/v1alpha1"
	"github.com/rancher/fleet/pkg/durations"
	"github.com/rancher/fleet/pkg/sharding"

	"github.com/rancher/wrangler/v3/pkg/condition"
	"github.com/rancher/wrangler/v3/pkg/genericcondition"
	"github.com/rancher/wrangler/v3/pkg/kstatus"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	errutil "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/cli-utils/pkg/kstatus/status"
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
	defaultPollingSyncInterval = 15 * time.Second
	gitPollingCondition        = "GitPolling"
	generationLabel            = "fleet.cattle.io/gitrepo-generation"
	forceSyncGenerationLabel   = "fleet.cattle.io/force-sync-generation"
	// The TTL is the grace period for short-lived metrics to be kept alive to
	// make sure Prometheus scrapes them.
	ShortLivedMetricsTTL       = 120 * time.Second
	gitJobPollingJitterPercent = 10

	// period after which the GitRepo reconciler is re-scheduled,
	// in order to wait for the dependent resources cleanup to finish
	requeueAfterResourceCleanup = 2 * time.Second

	// max time to wait for a git host to propagate a pushed commit before giving up
	webhookMaxWait = 30 * time.Second
	// requeue delay while waiting for webhook commit propagation
	webhookPropagationDelay = 2 * time.Second

	// Annotation keys for tracking secret data hashes
	clientSecretHashAnnotation       = "fleet.cattle.io/client-secret-hash"         //nolint:gosec // not a credential
	helmSecretHashAnnotation         = "fleet.cattle.io/helm-secret-hash"           //nolint:gosec // not a credential
	helmSecretForPathsHashAnnotation = "fleet.cattle.io/helm-secret-for-paths-hash" //nolint:gosec // not a credential
)

var (
	GitJobDurationBuckets = []float64{1, 2, 5, 10, 30, 60, 180, 300, 600, 1200, 1800, 3600}
	gitjobsCreatedSuccess = metrics.ObjCounter(
		"gitjobs_created_success_total",
		"Total number of successfully created git jobs",
	)
	gitjobsCreatedFailure = metrics.ObjCounter(
		"gitjobs_created_failure_total",
		"Total number of failed git job creations",
	)
	gitjobDuration = metrics.ObjHistogram(
		"gitjob_duration_seconds",
		"Duration to complete a Git job in seconds. Includes the time to fetch the git repo and to create the bundle.",
		GitJobDurationBuckets,
	)
	gitjobDurationGauge = metrics.ObjGauge(
		"gitjob_duration_seconds_gauge",
		"Duration to complete a Git job in seconds. Includes the time to fetch the git repo and to create the bundle.",
	)
	fetchLatestCommitSuccess = metrics.ObjCounter(
		"gitrepo_fetch_latest_commit_success_total",
		"Total number of successful fetches of latest commit",
	)
	fetchLatestCommitFailure = metrics.ObjCounter(
		"gitrepo_fetch_latest_commit_failure_total",
		"Total number of failed attempts to retrieve the latest commit, for any reason",
	)
	timeToFetchLatestCommit = metrics.ObjHistogram(
		"gitrepo_fetch_latest_commit_duration_seconds",
		"Duration in seconds to fetch the latest commit",
		metrics.BucketsLatency,
	)
)

type GitFetcher interface {
	LatestCommit(ctx context.Context, gitrepo *v1alpha1.GitRepo, client client.Client) (string, error)
}

// TimeGetter interface is used to mock the time.Now() call in unit tests
type TimeGetter interface {
	Now() time.Time
	Since(t time.Time) time.Duration
}

type RealClock struct{}

func (RealClock) Now() time.Time                  { return time.Now() }
func (RealClock) Since(t time.Time) time.Duration { return time.Since(t) }

type KnownHostsGetter interface {
	Get(ctx context.Context, client client.Client, namespace, secretName string) (string, error)
	IsStrict() bool
}

// GitJobReconciler reconciles a GitRepo resource to create a git cloning k8s job
type GitJobReconciler struct {
	client.Client
	Scheme          *runtime.Scheme
	Image           string
	Scheduler       quartz.Scheduler
	Workers         int
	ShardID         string
	JobNodeSelector string
	GitFetcher      GitFetcher
	Clock           TimeGetter
	Recorder        events.EventRecorder
	SystemNamespace string
	KnownHosts      KnownHostsGetter
	WithImagescan   bool
}

func (r *GitJobReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.GitRepo{},
			builder.WithPredicates(
				// do not trigger for GitRepo status changes (except for commit changes and cache sync)
				predicate.Or(
					reconciler.TypedResourceVersionUnchangedPredicate[client.Object]{},
					predicate.GenerationChangedPredicate{},
					// Use nonSecretAnnotationChangedPredicate instead of predicate.AnnotationChangedPredicate
					// to avoid redundant reconciles when the controller updates secret data hash
					// tracking annotations (e.g., fleet.cattle.io/client-secret-hash).
					nonSecretAnnotationChangedPredicate(),
					predicate.LabelChangedPredicate{},
					commitChangedPredicate(),
				),
			),
		).
		Owns(&batchv1.Job{}, builder.WithPredicates(jobUpdatedPredicate())).
		Watches(
			// Fan out from secret to gitrepo, reconcile gitrepos when a secret
			// referenced in ClientSecretName, HelmSecretName, or HelmSecretNameForPaths changes.
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.secretMapFunc()),
			builder.WithPredicates(secretDataChangedPredicate()),
		).
		WithEventFilter(sharding.FilterByShardID(r.ShardID)).
		WithOptions(controller.Options{MaxConcurrentReconciles: r.Workers}).
		Complete(r)
}

// Reconcile  compares the state specified by the GitRepo object against the
// actual cluster state. It checks the Git repository for new commits and
// creates a job to clone the repository if a new commit is found. In case of
// an error, the output of the job is stored in the status.
func (r *GitJobReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx).WithName("gitjob")
	gitrepo := &v1alpha1.GitRepo{}

	if err := r.Get(ctx, req.NamespacedName, gitrepo); err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	} else if apierrors.IsNotFound(err) {
		gitjobsCreatedSuccess.DeleteByReq(req)
		gitjobsCreatedFailure.DeleteByReq(req)
		gitjobDuration.DeleteByReq(req)
		fetchLatestCommitSuccess.DeleteByReq(req)
		fetchLatestCommitFailure.DeleteByReq(req)
		timeToFetchLatestCommit.DeleteByReq(req)

		logger.V(1).Info("Gitrepo deleted, cleaning up pull jobs")
		return ctrl.Result{}, nil
	}

	// A GitRepo being deleted must be cleaned up even if a restriction or policy
	// added after it was created now rejects it. Otherwise the restriction check
	// below returns early and the finalizer is never removed, so the deletion
	// hangs (rancher/fleet#6195).
	if !gitrepo.DeletionTimestamp.IsZero() {
		if controllerutil.ContainsFinalizer(gitrepo, finalize.GitRepoFinalizer) {
			return r.handleDelete(ctx, logger, gitrepo)
		}

		return ctrl.Result{}, nil
	}

	// Restrictions / Overrides, gitrepo reconciler is responsible for setting error in status
	oldStatus := gitrepo.Status.DeepCopy()
	oldSpec := gitrepo.Spec.DeepCopy()
	if err := AuthorizeAndAssignDefaults(ctx, r.Client, gitrepo); err != nil {
		r.Recorder.Eventf(
			gitrepo,
			nil,
			corev1.EventTypeWarning,
			"PolicyViolation",
			"ApplyGitRepoRestrictions",
			"%v",
			err,
		)

		return ctrl.Result{}, updateErrorStatus(ctx, r.Client, req.NamespacedName, *oldStatus, *oldStatus, err)
	}
	// Persist any spec defaults injected by AuthorizeAndAssignDefaults (e.g. defaultServiceAccount).
	// The spec update bumps the generation and triggers a fresh reconcile.
	if !reflect.DeepEqual(oldSpec, &gitrepo.Spec) {
		if err := r.Update(ctx, gitrepo); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	if err := finalize.EnsureFinalizer(ctx, r.Client, gitrepo, finalize.GitRepoFinalizer); err != nil {
		return ctrl.Result{}, err
	}

	// Migration: Remove the obsolete created-by-display-name label if it exists
	if err := r.removeDisplayNameLabel(ctx, req.NamespacedName); err != nil {
		logger.V(1).Error(err, "Failed to remove display name label")
		return ctrl.Result{}, err
	}

	logger = logger.WithValues("generation", gitrepo.Generation, "commit", gitrepo.Status.Commit).WithValues("conditions", gitrepo.Status.Conditions)

	if userID := gitrepo.Labels[v1alpha1.CreatedByUserIDLabel]; userID != "" {
		logger = logger.WithValues("userID", userID)
	}

	ctx = log.IntoContext(ctx, logger)

	logger.V(1).Info("Reconciling GitRepo")

	if gitrepo.Spec.Repo == "" {
		if err := r.deletePollingJob(*gitrepo); err != nil {
			return ctrl.Result{}, updateErrorStatus(ctx, r.Client, req.NamespacedName, gitrepo.Status, *oldStatus, err)
		}
		// TODO: return an error here, similar to what we already do for HelmOps
		return ctrl.Result{}, nil
	}

	jobUpdatedOrCreated, err := r.managePollingJob(logger, *gitrepo)
	if err != nil {
		return ctrl.Result{}, updateErrorStatus(ctx, r.Client, req.NamespacedName, gitrepo.Status, *oldStatus, err)
	}

	if jobUpdatedOrCreated {
		// Maybe an update from the polling job will come next
		// Requeue and stop this reconcile now as moving on to gitJob creation would
		// possibly lead to conflicts.
		return ctrl.Result{RequeueAfter: durations.DefaultRequeueAfter}, nil
	}

	oldCommit := gitrepo.Status.Commit
	oldUpdateGeneration := gitrepo.Status.UpdateGeneration
	oldObservedGeneration := gitrepo.Status.ObservedGeneration
	// maybe update the commit from webhooks or polling
	gitrepo.Status.Commit = getNextCommit(gitrepo.Status)

	res, err := r.manageGitJob(ctx, logger, gitrepo, oldCommit)
	if err != nil || res.RequeueAfter > 0 {
		// Restore the status fields that may have been mutated in memory
		// (by getNextCommit above or by updateGenerationValuesIfNeeded inside
		// manageGitJob) before persisting the error status. Without this, the
		// next reconcile would see all shouldCreateJob conditions as false and
		// never retry the failed job creation.
		// Refers to: https://github.com/rancher/fleet/issues/4948
		gitrepo.Status.Commit = oldCommit
		gitrepo.Status.UpdateGeneration = oldUpdateGeneration
		gitrepo.Status.ObservedGeneration = oldObservedGeneration
		return res, updateErrorStatus(ctx, r.Client, req.NamespacedName, gitrepo.Status, *oldStatus, err)
	}

	// Update secret data hash annotations after successful job management
	if err := r.updateSecretDataHashes(ctx, gitrepo); err != nil {
		logger.V(1).Error(err, "Failed to update secret data hash annotations")
		return ctrl.Result{}, err
	}

	reconciler.SetCondition(v1alpha1.GitRepoAcceptedCondition, &gitrepo.Status, nil)

	err = updateStatus(ctx, r.Client, req.NamespacedName, gitrepo.Status, *oldStatus)
	if err != nil {
		logger.Error(err, "Reconcile failed final update to git repo status", "status", gitrepo.Status)

		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

// fetchLatestCommit resolves the remote HEAD via ls-remote, updates
// gitrepo.Status.Commit and the polling condition, and emits the matching
// events.
func (r *GitJobReconciler) fetchLatestCommit(ctx context.Context, gitrepo *v1alpha1.GitRepo, oldCommit string) error {
	commit, fetchErr := monitorLatestCommit(gitrepo, func() (string, error) {
		return r.GitFetcher.LatestCommit(ctx, gitrepo, r.Client)
	})
	condition.Cond(gitPollingCondition).SetError(&gitrepo.Status, "", fetchErr)
	if fetchErr == nil && commit != "" {
		gitrepo.Status.Commit = commit
		// Keep PollingCommit aligned with the resolved HEAD.
		// Consider it as the "last seen commit from polling".
		gitrepo.Status.PollingCommit = commit
	}
	if fetchErr != nil {
		r.Recorder.Eventf(
			gitrepo,
			nil,
			corev1.EventTypeWarning,
			"Failed",
			"MonitorLatestCommit",
			"%v",
			fetchErr,
		)
	} else if oldCommit != gitrepo.Status.Commit {
		r.Recorder.Eventf(
			gitrepo,
			nil,
			corev1.EventTypeNormal,
			"GotNewCommit",
			"GetNewCommit",
			gitrepo.Status.Commit,
		)
	}
	return fetchErr
}

func monitorLatestCommit(obj metav1.Object, fetch func() (string, error)) (string, error) {
	start := time.Now()
	commit, err := fetch()
	if err != nil {
		fetchLatestCommitFailure.Inc(obj)
		return "", err
	}
	fetchLatestCommitSuccess.Inc(obj)
	timeToFetchLatestCommit.Observe(obj, time.Since(start).Seconds())
	return commit, nil
}

// manageGitJob is responsible for creating, updating and deleting the GitJob and setting the GitRepo's status accordingly
func (r *GitJobReconciler) manageGitJob(ctx context.Context, logger logr.Logger, gitrepo *v1alpha1.GitRepo, oldCommit string) (ctrl.Result, error) {
	// Validate referenced secrets up front. The result (clientSecretChanged,
	// helmSecretChanged) is reused by both the job-create and job-delete paths
	// below, avoiding a second hasReferencedSecretChanged call.
	clientSecretChanged, helmSecretChanged, err := r.hasReferencedSecretChanged(ctx, gitrepo)
	if err != nil {
		r.Recorder.Eventf(
			gitrepo,
			nil,
			corev1.EventTypeWarning,
			"FailedValidatingSecret",
			"ValidateSecret",
			"%v",
			err,
		)
		return ctrl.Result{}, fmt.Errorf("error validating external secrets: %w", err)
	}

	// A pending webhook means a commit was announced that we have not yet
	// observed at the remote HEAD. Resolve HEAD up front, before we delete or
	// create any job, so we never act on the stale commit and so a webhook
	// arriving mid-job can advance Status.Commit and supersede the running job.
	webhookPending := gitrepo.Status.WebhookCommit != "" && gitrepo.Status.WebhookCommit != oldCommit
	if webhookPending {
		fetchErr := r.fetchLatestCommit(ctx, gitrepo, oldCommit)

		// Propagation wait: HEAD hasn't moved yet after a recent webhook.
		// The git host may still be replicating the pushed commit. Requeue
		// with a short delay instead of deploying a stale HEAD. Give up after
		// webhookMaxWait so a miss-delivered webhook never blocks indefinitely.
		if fetchErr == nil && gitrepo.Status.Commit == oldCommit {
			if !gitrepo.Status.LastWebhookTime.IsZero() &&
				r.Clock.Since(gitrepo.Status.LastWebhookTime.Time) < webhookMaxWait {
				logger.V(1).Info("Webhook announced commit not yet visible in remote HEAD, requeuing",
					"webhookCommit", gitrepo.Status.WebhookCommit,
					"headCommit", gitrepo.Status.Commit)
				return ctrl.Result{RequeueAfter: webhookPropagationDelay}, nil
			}
			logger.V(1).Info("Webhook announced commit did not appear in remote HEAD within timeout",
				"webhookCommit", gitrepo.Status.WebhookCommit,
				"headCommit", gitrepo.Status.Commit)

			// Surface the give-up so it is not a silent no-op.
			r.Recorder.Eventf(
				gitrepo,
				nil,
				corev1.EventTypeWarning,
				"WebhookCommitNotVisible",
				"MonitorLatestCommit",
				"webhook commit %s not visible at remote HEAD after %s; clearing pending webhook",
				gitrepo.Status.WebhookCommit,
				webhookMaxWait,
			)

			// Clear the pending webhook by realigning WebhookCommit to the current
			// HEAD. Without this, webhookPending stays true forever and every
			// subsequent reconcile fires another ls-remote.
			ref := gitrepo.Status.LastWebhookTime
			if err := r.realignWebhookCommit(
				ctx,
				types.NamespacedName{Namespace: gitrepo.Namespace, Name: gitrepo.Name},
				oldCommit,
				&ref,
			); err != nil {
				logger.V(1).Error(err, "failed to clear timed-out webhook commit")
			}
		}
	}

	// With Status.Commit now reflecting the real HEAD (or unchanged when no
	// fetch was required), delete the previous Job if the commit advanced.
	deleted, err := r.deletePreviousJob(ctx, logger, *gitrepo, oldCommit)
	if err != nil {
		return ctrl.Result{}, err
	}
	// Requeue to give the deleted job's pod time to terminate before creating the new job.
	// Without this, both the old and the new fleet-apply pods may run concurrently and
	// race to create the same Bundle.
	if deleted {
		return ctrl.Result{RequeueAfter: durations.DefaultRequeueAfter}, nil
	}

	var job batchv1.Job
	err = r.Get(ctx, types.NamespacedName{
		Namespace: gitrepo.Namespace,
		Name:      jobName(gitrepo),
	}, &job)
	if err != nil && !apierrors.IsNotFound(err) {
		err = fmt.Errorf("error retrieving git job: %w", err)
		r.Recorder.Eventf(
			gitrepo,
			nil,
			corev1.EventTypeWarning,
			"FailedToGetGitJob",
			"GetGitJob",
			"%v",
			err,
		)

		return ctrl.Result{}, err
	}

	if apierrors.IsNotFound(err) {
		if !webhookPending && (gitrepo.Spec.DisablePolling || clientSecretChanged) {
			_ = r.fetchLatestCommit(ctx, gitrepo, oldCommit)
		}

		if r.shouldCreateJob(gitrepo, oldCommit, helmSecretChanged) {
			r.updateGenerationValuesIfNeeded(gitrepo)
			if err := r.validateExternalSecretExist(ctx, gitrepo); err != nil {
				r.Recorder.Eventf(
					gitrepo,
					nil,
					corev1.EventTypeWarning,
					"FailedValidatingSecret",
					"ValidateSecret",
					"%v",
					err,
				)
				return ctrl.Result{}, fmt.Errorf("error validating external secrets: %w", err)
			}
			if err := r.createJobAndResources(ctx, gitrepo, logger); err != nil {
				gitjobsCreatedFailure.Inc(gitrepo)
				return ctrl.Result{}, err
			}
			gitjobsCreatedSuccess.Inc(gitrepo)
		}
	} else if gitrepo.Status.Commit != "" && gitrepo.Status.Commit == oldCommit {
		err, recreateGitJob := r.deleteJobIfNeeded(ctx, gitrepo, &job, clientSecretChanged, helmSecretChanged)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("error deleting git job: %w", err)
		}
		// job was deleted and we need to recreate it
		// Requeue so the reconciler creates the job again
		if recreateGitJob {
			return ctrl.Result{RequeueAfter: durations.DefaultRequeueAfter}, nil
		}
	}

	gitrepo.Status.ObservedGeneration = gitrepo.Generation

	if err = setStatusFromGitjob(ctx, r.Client, gitrepo, &job); err != nil {
		return ctrl.Result{}, fmt.Errorf("error setting GitRepo status from git job: %w", err)
	}

	// Once the job is successful clear the pending webhook commit if it matches the deployed commit.
	// Without this, an out-of-order older delivery (a webhook for an older SHA arriving after a newer one)
	// would keep webhookPending=true on every subsequent reconcile
	// and fire redundant ls-remote calls indefinitely.
	if job.Status.Succeeded == 1 {
		if deployedCommit := job.Annotations["commit"]; deployedCommit != "" {
			if err := r.realignWebhookCommit(
				ctx,
				types.NamespacedName{Namespace: gitrepo.Namespace, Name: gitrepo.Name},
				deployedCommit,
				job.Status.StartTime,
			); err != nil {
				logger.V(1).Error(err, "best-effort WebhookCommit realignment failed")
			}
		}
	}

	return ctrl.Result{}, nil
}

func (r *GitJobReconciler) deletePreviousJob(ctx context.Context, logger logr.Logger, gitrepo v1alpha1.GitRepo, oldCommit string) (bool, error) {
	if oldCommit == gitrepo.Status.Commit {
		return false, nil
	}

	// the GitRepo is passed by value, just use the old commit
	// to calculate the job Name
	gitrepo.Status.Commit = oldCommit

	var job batchv1.Job
	err := r.Get(ctx, types.NamespacedName{
		Namespace: gitrepo.Namespace,
		Name:      jobName(&gitrepo),
	}, &job)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return false, err
		}

		return false, nil
	}

	// At this point we know the previous job still exists and the commit already changed.
	// Delete the previous one with background propagation so its pods are also terminated,
	// preventing concurrent fleet-apply runs from racing to create the same Bundle.
	logger.Info("Deleting previous job to avoid conflicts")
	if err := r.Delete(ctx, &job, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !apierrors.IsNotFound(err) {
		return false, err
	}
	return true, nil
}

func (r *GitJobReconciler) handleDelete(ctx context.Context, logger logr.Logger, gitrepo *v1alpha1.GitRepo) (ctrl.Result, error) {
	logger.Info("Gitrepo deleted, deleting bundle, image scans")

	_ = r.deletePollingJob(*gitrepo)

	if !controllerutil.ContainsFinalizer(gitrepo, finalize.GitRepoFinalizer) {
		return ctrl.Result{}, nil
	}

	bundles, err := r.listBundlesForGitrepo(ctx, gitrepo)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Bundle deletion happens asynchronously: mark them for deletion and requeue
	// This ensures the Gitrepo is kept around until all its Bundles are completely deleted.
	if len(bundles.Items) > 0 {
		logger.V(1).Info("GitRepo deleted, purging bundles")
		return ctrl.Result{RequeueAfter: requeueAfterResourceCleanup}, batchDeleteDependentResources(ctx, r.Client, bundles)
	}

	// remove the job scheduled by imagescan, if any
	if r.WithImagescan {
		_ = r.Scheduler.DeleteJob(imagescan.GitCommitKey(gitrepo.Namespace, gitrepo.Name))

		images, err := r.listImageScansForGitrepo(ctx, gitrepo)
		if err != nil {
			return ctrl.Result{}, err
		}

		if len(images.Items) > 0 {
			logger.V(1).Info("GitRepo deleted, purging imagescans")
			return ctrl.Result{RequeueAfter: requeueAfterResourceCleanup}, batchDeleteDependentResources(ctx, r.Client, images)
		}
	}

	metrics.GitRepoCollector.Delete(gitrepo.Name, gitrepo.Namespace)

	// we don't have pending Bundles nor ImageScans, we can remove the finalizer
	nsName := types.NamespacedName{Name: gitrepo.Name, Namespace: gitrepo.Namespace}
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := r.Get(ctx, nsName, gitrepo); err != nil {
			return err
		}

		controllerutil.RemoveFinalizer(gitrepo, finalize.GitRepoFinalizer)

		return r.Update(ctx, gitrepo)
	})

	if client.IgnoreNotFound(err) != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

// shouldCreateJob checks if the conditions to create a new job are met.
// It checks for all the conditions so, in case more than one is met, it sets all the
// values related in one single reconciler loop
func (r *GitJobReconciler) shouldCreateJob(gitrepo *v1alpha1.GitRepo, oldCommit string, helmSecretsChanged bool) bool {
	// When polling is enabled and we don't have a commit yet, wait for the polling
	// job to provide one. Creating a job without a commit is wasteful and risks
	// racing with the job created once polling returns the first commit.
	if gitrepo.Status.Commit == "" && !gitrepo.Spec.DisablePolling {
		return false
	}

	if gitrepo.Status.Commit != "" && gitrepo.Status.Commit != oldCommit {
		return true
	}

	if gitrepo.Spec.ForceSyncGeneration != gitrepo.Status.UpdateGeneration {
		return true
	}

	// k8s Jobs are immutable. Recreate the job if the GitRepo Spec has changed.
	// Avoid deleting the job twice
	if generationChanged(gitrepo) {
		return true
	}

	// Finally check if any of the referenced secrets changed
	return helmSecretsChanged
}

func (r *GitJobReconciler) updateGenerationValuesIfNeeded(gitrepo *v1alpha1.GitRepo) {
	if gitrepo.Spec.ForceSyncGeneration != gitrepo.Status.UpdateGeneration {
		gitrepo.Status.UpdateGeneration = gitrepo.Spec.ForceSyncGeneration
	}

	if generationChanged(gitrepo) {
		gitrepo.Status.ObservedGeneration = gitrepo.Generation
	}
}

// removeDisplayNameLabel removes the obsolete created-by-display-name label from the gitrepo if it exists.
func (r *GitJobReconciler) removeDisplayNameLabel(ctx context.Context, nsName types.NamespacedName) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		gitrepo := &v1alpha1.GitRepo{}
		if err := r.Get(ctx, nsName, gitrepo); err != nil {
			return err
		}

		if gitrepo.Labels == nil {
			return nil
		}

		const deprecatedLabel = "fleet.cattle.io/created-by-display-name"
		if _, exists := gitrepo.Labels[deprecatedLabel]; !exists {
			return nil
		}

		delete(gitrepo.Labels, deprecatedLabel)
		return r.Update(ctx, gitrepo)
	})
}

func (r *GitJobReconciler) validateExternalSecretExist(ctx context.Context, gitrepo *v1alpha1.GitRepo) error {
	if gitrepo.Spec.HelmSecretNameForPaths != "" {
		if err := r.Get(ctx, types.NamespacedName{Namespace: gitrepo.Namespace, Name: gitrepo.Spec.HelmSecretNameForPaths}, &corev1.Secret{}); err != nil {
			return fmt.Errorf("failed to look up HelmSecretNameForPaths, error: %w", err)
		}
	} else if gitrepo.Spec.HelmSecretName != "" {
		if err := r.Get(ctx, types.NamespacedName{Namespace: gitrepo.Namespace, Name: gitrepo.Spec.HelmSecretName}, &corev1.Secret{}); err != nil {
			return fmt.Errorf("failed to look up helmSecretName, error: %w", err)
		}
	}
	return nil
}

// deleteJobIfNeeded deletes the Job when a force-sync, generation change, success,
// or secret rotation requires it. The secret-changed flags are precomputed by
// the caller (manageGitJob already needs them for the LatestCommit decision).
func (r *GitJobReconciler) deleteJobIfNeeded(ctx context.Context, gitRepo *v1alpha1.GitRepo, job *batchv1.Job, clientSecretChanged, helmSecretChanged bool) (error, bool) {
	logger := log.FromContext(ctx)

	// the following cases imply that the job is still running but we need to stop it and
	// create a new one
	if gitRepo.Spec.ForceSyncGeneration != gitRepo.Status.UpdateGeneration {
		if forceSync, ok := job.Labels[forceSyncGenerationLabel]; ok {
			t := strconv.FormatInt(gitRepo.Spec.ForceSyncGeneration, 10)
			if t != forceSync {
				jobDeletedMessage := "job deletion triggered because of ForceUpdateGeneration"
				logger.V(1).Info(jobDeletedMessage)
				if err := r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !apierrors.IsNotFound(err) {
					return err, true
				}
				return nil, true
			}
		}
	}

	// k8s Jobs are immutable. Recreate the job if the GitRepo Spec has changed.
	// Avoid deleting the job twice
	if generationChanged(gitRepo) {
		if gen, ok := job.Labels[generationLabel]; ok {
			t := strconv.FormatInt(gitRepo.Generation, 10)
			if t != gen {
				jobDeletedMessage := "job deletion triggered because of generation change"
				logger.V(1).Info(jobDeletedMessage)
				if err := r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !apierrors.IsNotFound(err) {
					return err, true
				}
				return nil, true
			}
		}
	}

	// check if the job finished and was successful
	if job.Status.Succeeded == 1 {
		if job.Status.StartTime != nil && job.Status.CompletionTime != nil {
			duration := job.Status.CompletionTime.Sub(job.Status.StartTime.Time)
			gitjobDuration.Observe(gitRepo, duration.Seconds())
			gitjobDurationGauge.Set(gitRepo, duration.Seconds())

			go func() {
				time.Sleep(ShortLivedMetricsTTL)
				gitjobDurationGauge.Delete(gitRepo)
			}()
		}
		jobDeletedMessage := "job deletion triggered because job succeeded"
		logger.Info(jobDeletedMessage)
		if err := r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !apierrors.IsNotFound(err) {
			return err, false
		}
		r.Recorder.Eventf(
			gitRepo,
			nil,
			corev1.EventTypeNormal,
			"JobDeleted",
			"DeleteJob",
			jobDeletedMessage,
		)
	}

	// finally if there's a job and any of the secrets related to the gitrepo changed,
	// we need to delete the job so it gets recreated. The flags are computed once
	// in manageGitJob and passed in to avoid a second hasReferencedSecretChanged call.
	if clientSecretChanged || helmSecretChanged {
		jobDeletedMessage := "job deletion triggered because referenced secret changed"
		logger.Info(jobDeletedMessage)
		if err := r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !apierrors.IsNotFound(err) {
			return err, true
		}
		return nil, true
	}

	return nil, false
}

// realignWebhookCommit clears a stale WebhookCommit by setting it to the
// just-deployed commit. Without this, an out-of-order older delivery (a
// webhook for an older SHA arriving after a newer one) would keep
// webhookPending=true on every subsequent reconcile and fire redundant
// calls indefinitely.
func (r *GitJobReconciler) realignWebhookCommit(
	ctx context.Context,
	nsName types.NamespacedName,
	deployedCommit string,
	jobStartTime *metav1.Time,
) error {
	return retry.OnError(retry.DefaultRetry, apierrors.IsConflict, func() error {
		current := &v1alpha1.GitRepo{}
		if err := r.Get(ctx, nsName, current); err != nil {
			return client.IgnoreNotFound(err)
		}
		// already aligned or never received a webhook
		if current.Status.WebhookCommit == "" || current.Status.WebhookCommit == deployedCommit {
			return nil
		}
		if jobStartTime != nil &&
			!current.Status.LastWebhookTime.IsZero() &&
			current.Status.LastWebhookTime.After(jobStartTime.Time) {
			return nil
		}
		orig := current.DeepCopy()
		current.Status.WebhookCommit = deployedCommit
		return r.Status().Patch(
			ctx,
			current,
			client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{}),
		)
	})
}

func jobKey(g v1alpha1.GitRepo) *quartz.JobKey {
	return quartz.NewJobKey(string(g.UID))
}

// deletePollingJob deletes the polling job scheduled for the provided gitrepo, if any, and returns any error that may
// have happened in the process.
// Returns a nil error if the job could be deleted or if none existed.
func (r *GitJobReconciler) deletePollingJob(gitrepo v1alpha1.GitRepo) error {
	if r.Scheduler == nil {
		return nil
	}
	jobKey := jobKey(gitrepo)
	if _, err := r.Scheduler.GetScheduledJob(jobKey); err == nil {
		if err = r.Scheduler.DeleteJob(jobKey); err != nil {
			return fmt.Errorf("failed to delete outdated polling job: %w", err)
		}
	} else if !errors.Is(err, quartz.ErrJobNotFound) {
		return fmt.Errorf("failed to get outdated polling job for deletion: %w", err)
	}

	return nil
}

// managePollingJob creates, updates or deletes a polling job for the provided GitRepo.
func (r *GitJobReconciler) managePollingJob(logger logr.Logger, gitrepo v1alpha1.GitRepo) (bool, error) {
	jobUpdatedOrCreated := false
	if r.Scheduler == nil {
		logger.V(1).Info("Scheduler is not set; this should only happen in tests")
		return jobUpdatedOrCreated, nil
	}

	jobKey := jobKey(gitrepo)
	scheduled, err := r.Scheduler.GetScheduledJob(jobKey)

	if err != nil && !errors.Is(err, quartz.ErrJobNotFound) {
		return jobUpdatedOrCreated, fmt.Errorf("an unknown error occurred when looking for a polling job: %w", err)
	}

	if !gitrepo.Spec.DisablePolling {
		scheduledJobDescription := ""

		if err == nil {
			if detail := scheduled.JobDetail(); detail != nil {
				scheduledJobDescription = detail.Job().Description()
			}
		}

		newJob := newGitPollingJob(r.Client, r.Recorder, gitrepo, r.GitFetcher)
		currentTrigger := ctrlquartz.NewControllerTrigger(
			GetPollingIntervalDuration(&gitrepo),
			gitJobPollingJitterPercent,
		)

		if errors.Is(err, quartz.ErrJobNotFound) ||
			scheduled.Trigger().Description() != currentTrigger.Description() ||
			scheduledJobDescription != newJob.Description() {
			err = r.Scheduler.ScheduleJob(
				quartz.NewJobDetailWithOptions(
					newJob,
					jobKey,
					&quartz.JobDetailOptions{
						Replace: true,
					},
				),
				currentTrigger,
			)

			if err != nil {
				return jobUpdatedOrCreated, fmt.Errorf("failed to schedule polling job: %w", err)
			}

			logger.V(1).Info("Scheduled new polling job")
			jobUpdatedOrCreated = true
		}
	} else if err == nil {
		// A job still exists, but is no longer needed; delete it.
		if err = r.Scheduler.DeleteJob(jobKey); err != nil {
			return jobUpdatedOrCreated, fmt.Errorf("failed to delete polling job: %w", err)
		}
	}

	return jobUpdatedOrCreated, nil
}

func (r *GitJobReconciler) listBundlesForGitrepo(ctx context.Context, gitrepo *v1alpha1.GitRepo) (*v1alpha1.BundleList, error) {
	list := &v1alpha1.BundleList{}
	err := r.List(ctx, list, client.MatchingLabels{v1alpha1.RepoLabel: gitrepo.Name}, client.InNamespace(gitrepo.Namespace))
	if err != nil {
		return nil, err
	}
	return list, nil
}

func (r *GitJobReconciler) listImageScansForGitrepo(ctx context.Context, gitrepo *v1alpha1.GitRepo) (*v1alpha1.ImageScanList, error) {
	list := &v1alpha1.ImageScanList{}

	if err := r.List(ctx, list,
		client.InNamespace(gitrepo.Namespace),
		client.MatchingFields{
			config.ImageScanGitRepoIndex: gitrepo.Name,
		},
	); err != nil {
		return nil, err
	}
	return list, nil
}

// secretMapFunc returns a function that maps a Secret to GitRepos that reference it
// in ClientSecretName, HelmSecretName, or HelmSecretNameForPaths fields.
func (r *GitJobReconciler) secretMapFunc() func(ctx context.Context, obj client.Object) []reconcile.Request {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		logger := log.FromContext(ctx).WithName("secret-watch")
		secretName := obj.GetName()
		namespace := obj.GetNamespace()

		// Use a map to deduplicate requests (same GitRepo might reference secret in multiple fields)
		seen := make(map[types.NamespacedName]struct{})
		requests := make([]reconcile.Request, 0)

		addRequest := func(gitRepo *v1alpha1.GitRepo) {
			if !sharding.ShouldProcess(gitRepo, r.ShardID) {
				return
			}
			key := types.NamespacedName{
				Namespace: gitRepo.Namespace,
				Name:      gitRepo.Name,
			}
			if _, exists := seen[key]; !exists {
				seen[key] = struct{}{}
				requests = append(requests, reconcile.Request{NamespacedName: key})
			}
		}

		// Find GitRepos using this secret as ClientSecretName
		gitRepoList := &v1alpha1.GitRepoList{}
		if err := r.List(ctx, gitRepoList,
			client.InNamespace(namespace),
			client.MatchingFields{config.GitRepoClientSecretNameIndex: secretName},
		); err != nil {
			logger.V(1).Error(err, "Failed to list GitRepos by ClientSecretName", "secret", secretName)
		} else {
			for _, gr := range gitRepoList.Items {
				addRequest(&gr)
			}
		}

		// Find GitRepos using this secret as HelmSecretName
		gitRepoList = &v1alpha1.GitRepoList{}
		if err := r.List(ctx, gitRepoList,
			client.InNamespace(namespace),
			client.MatchingFields{config.GitRepoHelmSecretNameIndex: secretName},
		); err != nil {
			logger.V(1).Error(err, "Failed to list GitRepos by HelmSecretName", "secret", secretName)
		} else {
			for _, gr := range gitRepoList.Items {
				addRequest(&gr)
			}
		}

		// Find GitRepos using this secret as HelmSecretNameForPaths
		gitRepoList = &v1alpha1.GitRepoList{}
		if err := r.List(ctx, gitRepoList,
			client.InNamespace(namespace),
			client.MatchingFields{config.GitRepoHelmSecretNameForPathsIndex: secretName},
		); err != nil {
			logger.V(1).Error(err, "Failed to list GitRepos by HelmSecretNameForPaths", "secret", secretName)
		} else {
			for _, gr := range gitRepoList.Items {
				addRequest(&gr)
			}
		}

		return requests
	}
}

// hasReferencedSecretChanged checks if any of the secrets referenced by the GitRepo
// (ClientSecretName, HelmSecretName, or HelmSecretNameForPaths) has been modified.
// It compares a hash of the current secret Data with the one stored in the GitRepo's annotations.
// Returns two booleans: clientSecretChanged (true if ClientSecretName changed) and
// helmSecretChanged (true if HelmSecretName or HelmSecretNameForPaths changed).
//
// This function returns true in the following cases:
// - The secret exists and was not previously tracked (no annotation) - newly available secret
// - The secret's data hash differs from the stored annotation - secret data was updated
// - The secret was deleted but we had a previous version recorded - secret was removed
func (r *GitJobReconciler) hasReferencedSecretChanged(ctx context.Context, gitrepo *v1alpha1.GitRepo) (bool, bool, error) {
	// Check ClientSecretName
	clientSecretChanged, err := r.hasSecretChanged(ctx, gitrepo, gitrepo.Spec.ClientSecretName, clientSecretHashAnnotation, "ClientSecretName")
	if err != nil {
		return false, false, err
	}

	// Check HelmSecretName
	helmSecretChanged, err := r.hasSecretChanged(ctx, gitrepo, gitrepo.Spec.HelmSecretName, helmSecretHashAnnotation, "helmSecretName")
	if err != nil {
		return false, false, err
	}
	// return early if helmSecretChanged is true
	if helmSecretChanged {
		return clientSecretChanged, true, nil
	}

	// Check HelmSecretNameForPaths
	helmSecretForPathsChanged, err := r.hasSecretChanged(ctx, gitrepo, gitrepo.Spec.HelmSecretNameForPaths, helmSecretForPathsHashAnnotation, "HelmSecretNameForPaths")
	if err != nil {
		return false, false, err
	}

	return clientSecretChanged, helmSecretChanged || helmSecretForPathsChanged, nil
}

// hasSecretChanged checks if a single secret has changed by comparing a hash of its current Data
// with the one stored in the GitRepo's annotations.
func (r *GitJobReconciler) hasSecretChanged(ctx context.Context, gitrepo *v1alpha1.GitRepo, secretName, annotationKey, fieldName string) (bool, error) {
	if secretName == "" {
		return false, nil
	}

	secret := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{
		Namespace: gitrepo.Namespace,
		Name:      secretName,
	}, secret)

	if err != nil {
		if apierrors.IsNotFound(err) {
			// Secret doesn't exist, check if we had a previous version recorded
			if gitrepo.Annotations != nil && gitrepo.Annotations[annotationKey] != "" {
				// Secret was deleted, consider this as changed
				return true, nil
			}
			return false, nil
		}
		return false, fmt.Errorf("failed to look up %s, error: %w", fieldName, err)
	}

	// Compute hash of current secret data
	currentHash := hashSecretData(secret.Data)

	// Check if data hash has changed or if this is a new secret (no previous annotation)
	previousHash := ""
	if gitrepo.Annotations != nil {
		previousHash = gitrepo.Annotations[annotationKey]
	}

	// If there was no previous annotation, the secret is newly available - treat as changed
	if previousHash == "" {
		return true, nil
	}

	// If there was a previous hash and it differs, the secret data changed
	if previousHash != currentHash {
		return true, nil
	}

	return false, nil
}

// updateSecretDataHashes updates the GitRepo's annotations with a hash of the current Data
// of each referenced secret. This allows hasReferencedSecretChanged to detect changes.
func (r *GitJobReconciler) updateSecretDataHashes(ctx context.Context, gitrepo *v1alpha1.GitRepo) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		// Fetch the latest version of the GitRepo
		current := &v1alpha1.GitRepo{}
		if err := r.Get(ctx, types.NamespacedName{
			Namespace: gitrepo.Namespace,
			Name:      gitrepo.Name,
		}, current); err != nil {
			return err
		}

		secretRefs := []struct {
			name          string
			annotationKey string
		}{
			{current.Spec.ClientSecretName, clientSecretHashAnnotation},
			{current.Spec.HelmSecretName, helmSecretHashAnnotation},
			{current.Spec.HelmSecretNameForPaths, helmSecretForPathsHashAnnotation},
		}

		annotations := make(map[string]string)
		hasChanges := false
		var errs []error

		for _, secretRef := range secretRefs {
			if secretRef.name == "" {
				// Mark annotation for deletion if secret is no longer referenced
				if current.Annotations != nil && current.Annotations[secretRef.annotationKey] != "" {
					annotations[secretRef.annotationKey] = ""
					hasChanges = true
				}
				continue
			}

			secret := &corev1.Secret{}
			err := r.Get(ctx, types.NamespacedName{
				Namespace: current.Namespace,
				Name:      secretRef.name,
			}, secret)

			if err != nil {
				if apierrors.IsNotFound(err) {
					// Secret doesn't exist, mark annotation for deletion
					if current.Annotations != nil && current.Annotations[secretRef.annotationKey] != "" {
						annotations[secretRef.annotationKey] = ""
						hasChanges = true
					}
					continue
				}
				// Collect the error but continue processing other secrets
				errs = append(errs, fmt.Errorf("failed to get secret %s: %w", secretRef.name, err))
				continue
			}

			// Compute hash of secret data
			dataHash := hashSecretData(secret.Data)

			// Check if the annotation needs to be updated
			if current.Annotations == nil || current.Annotations[secretRef.annotationKey] != dataHash {
				annotations[secretRef.annotationKey] = dataHash
				hasChanges = true
			}
		}

		// Return aggregated errors if any occurred
		if len(errs) > 0 {
			return errors.Join(errs...)
		}

		// Only patch if there are changes
		if !hasChanges {
			return nil
		}

		patch := client.MergeFrom(current.DeepCopy())
		if current.Annotations == nil {
			current.Annotations = make(map[string]string)
		}
		for key, value := range annotations {
			if value == "" {
				delete(current.Annotations, key)
			} else {
				current.Annotations[key] = value
			}
		}

		return r.Patch(ctx, current, patch)
	})
}

func generationChanged(r *v1alpha1.GitRepo) bool {
	// checks if generation changed.
	// it ignores the case when Status.ObservedGeneration=0 because that's
	// the initial value of a just created GitRepo and the initial value
	// for Generation in k8s is 1.
	// If we don't ignore we would be deleting the gitjob that was just created
	// until later we reconcile ObservedGeneration with Generation
	return (r.Generation != r.Status.ObservedGeneration) && r.Status.ObservedGeneration > 0
}

func GetPollingIntervalDuration(gitrepo *v1alpha1.GitRepo) time.Duration {
	if gitrepo.Spec.PollingInterval == nil || gitrepo.Spec.PollingInterval.Duration == 0 {
		return defaultPollingSyncInterval
	}

	return gitrepo.Spec.PollingInterval.Duration
}

// setStatusFromGitjob sets the status fields relative to the given job in the gitRepo
func setStatusFromGitjob(ctx context.Context, c client.Client, gitRepo *v1alpha1.GitRepo, job *batchv1.Job) error {
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(job)
	if err != nil {
		return err
	}
	uJob := &unstructured.Unstructured{Object: obj}

	result, err := status.Compute(uJob)
	if err != nil {
		return err
	}

	terminationMessage := ""
	if result.Status == status.FailedStatus {
		selector := labels.SelectorFromSet(labels.Set{"job-name": job.Name})
		podList := &corev1.PodList{}
		err := c.List(ctx, podList, &client.ListOptions{LabelSelector: selector})
		if err != nil {
			return err
		}

		sort.Slice(podList.Items, func(i, j int) bool {
			return podList.Items[i].CreationTimestamp.Before(&podList.Items[j].CreationTimestamp)
		})

		terminationMessage = result.Message
		if len(podList.Items) > 0 {
			var terminationMessageSb1056 strings.Builder
			for _, podStatus := range podList.Items[len(podList.Items)-1].Status.ContainerStatuses {
				if podStatus.Name != "step-git-source" && podStatus.State.Terminated != nil {
					terminationMessageSb1056.WriteString(podStatus.State.Terminated.Message)
				}
			}
			terminationMessage += terminationMessageSb1056.String()

			// set also the message from init containers (if they failed)
			var terminationMessageSb1063 strings.Builder
			for _, podStatus := range podList.Items[len(podList.Items)-1].Status.InitContainerStatuses {
				if podStatus.Name != "step-git-source" &&
					podStatus.State.Terminated != nil &&
					podStatus.State.Terminated.ExitCode != 0 {
					terminationMessageSb1063.WriteString(podStatus.State.Terminated.Message)
				}
			}
			terminationMessage += terminationMessageSb1063.String()
		}
	}

	gitRepo.Status.GitJobStatus = result.Status.String()

	for _, con := range result.Conditions {
		if con.Type.String() == "Ready" {
			continue
		}
		condition.Cond(con.Type.String()).SetStatus(gitRepo, string(con.Status))
		condition.Cond(con.Type.String()).SetMessageIfBlank(gitRepo, con.Message)
		condition.Cond(con.Type.String()).Reason(gitRepo, con.Reason)
	}

	// status.Compute() possible results are
	//   - InProgress
	//   - Current
	//   - Failed
	//   - Terminating
	switch result.Status {
	case status.FailedStatus:
		kstatus.SetError(gitRepo, filterFleetCLIJobOutput(terminationMessage))
	case status.CurrentStatus:
		if strings.Contains(result.Message, "Job Completed") {
			gitRepo.Status.Commit = job.Annotations["commit"]
		}
		kstatus.SetActive(gitRepo)
	case status.InProgressStatus:
		kstatus.SetTransitioning(gitRepo, "")
	case status.TerminatingStatus:
		// set active set both conditions to False
		// the job is terminating so avoid reporting errors in
		// that case
		kstatus.SetActive(gitRepo)
	}

	return nil
}

// updateErrorStatus sets the condition in the status and tries to update the resource.
//
// base is the GitRepo status as this reconcile first read it; see updateStatus.
func updateErrorStatus(
	ctx context.Context,
	c client.Client,
	req types.NamespacedName,
	status v1alpha1.GitRepoStatus,
	base v1alpha1.GitRepoStatus,
	orgErr error,
) error {
	// SetCondition edits conditions in place, and status is a struct copy which
	// may share its conditions backing array with base (and with the caller's
	// GitRepo). Detach it, so that base keeps describing the status as read and
	// the merge below can still tell what this reconciler computed.
	status.Conditions = append([]genericcondition.GenericCondition(nil), status.Conditions...)

	reconciler.SetCondition(v1alpha1.GitRepoAcceptedCondition, &status, orgErr)

	if statusErr := updateStatus(ctx, c, req, status, base); statusErr != nil {
		merr := []error{orgErr, fmt.Errorf("failed to update the status: %w", statusErr)}
		return errutil.NewAggregate(merr)
	}
	return orgErr
}

// updateStatus updates the status for the GitRepo resource. It retries on
// conflict. If the status was updated successfully, it also collects (as in
// updates) metrics for the resource GitRepo resource.
//
// base is the GitRepo status as this reconcile first read it, used to tell the
// conditions and polling fields this reconciler computed apart from the ones it
// merely carried over from that read. See status.MergeConditions.
func updateStatus(
	ctx context.Context,
	c client.Client,
	req types.NamespacedName,
	status v1alpha1.GitRepoStatus,
	base v1alpha1.GitRepoStatus,
) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		t := &v1alpha1.GitRepo{}
		err := c.Get(ctx, req, t)
		if err != nil {
			return err
		}

		commit := t.Status.Commit

		// selectively update the status fields this reconciler is responsible for
		t.Status.Commit = status.Commit
		t.Status.GitJobStatus = status.GitJobStatus
		t.Status.ObservedGeneration = status.ObservedGeneration
		t.Status.UpdateGeneration = status.UpdateGeneration

		// LastPollingTime and PollingCommit belong to the polling job. This
		// reconciler never computes LastPollingTime, and computes PollingCommit
		// only on the fetchLatestCommit paths, so assigning either from the
		// reconcile-start snapshot would revert whatever the polling job wrote
		// while this reconcile was running. That matters most with polling
		// enabled: PollingCommit is then the only channel by which a new commit
		// reaches getNextCommit, so reverting it hides the commit until the next
		// poll, and the revert itself re-triggers this reconciler through
		// commitChangedPredicate.
		//
		// base tells the two apart. Unlike the conditions below, a value the
		// reconciler recomputed to what base already held needs no special care:
		// live then holds either that same value or something newer from the
		// polling job, and keeping live is right either way.
		if status.PollingCommit != base.PollingCommit {
			t.Status.PollingCommit = status.PollingCommit
		}

		// Merge rather than replace: the Ready condition belongs to the status
		// reconciler, and the polling job owns GitPolling and the kstatus
		// conditions, which it may well have written since base was read.
		t.Status.Conditions = fleetstatus.MergeConditions(
			t.Status.Conditions,
			base.Conditions,
			status.Conditions,
			"Ready",
		)

		if commit != "" && status.Commit == "" {
			// we could incur in a race condition between the poller job
			// setting the Commit and the first time the reconciler runs.
			// The poller could be faster than the reconciler setting the
			// Commit and we could reset back to "" in here
			t.Status.Commit = commit
		}

		err = c.Status().Update(ctx, t)
		if err != nil {
			return err
		}

		metrics.GitRepoCollector.Collect(ctx, t)

		return nil
	})
}

func filterFleetCLIJobOutput(output string) string {
	// first split the output in lines
	lines := strings.Split(output, "\n")
	var sb strings.Builder
	for _, l := range lines {
		sb.WriteString(getFleetCLIErrorsFromLine(l))
	}

	s := strings.Trim(sb.String(), "\n")
	// in the case that all the messages from fleet apply are from libraries
	// we just report an unknown error
	if s == "" {
		s = "Unknown error"
	}

	return s
}

func getFleetCLIErrorsFromLine(l string) string {
	type LogEntry struct {
		Level         string `json:"level"`
		FleetErrorMsg string `json:"fleetErrorMessage"`
		Time          string `json:"time"`
		Msg           string `json:"msg"`
	}
	s := ""
	open := strings.IndexByte(l, '{')
	if open == -1 {
		// line does not contain a valid json string
		return ""
	}
	close := strings.IndexByte(l, '}')
	if close != -1 {
		if close < open {
			// looks like there is some garbage before a possible json string
			// ignore everything up to that closing bracked and try again
			return getFleetCLIErrorsFromLine(l[close+1:])
		}
	} else if close == -1 {
		// line does not contain a valid json string
		return ""
	}
	var entry LogEntry
	if err := json.Unmarshal([]byte(l[open:close+1]), &entry); err == nil {
		if entry.FleetErrorMsg != "" {
			s = s + entry.FleetErrorMsg + "\n"
		}
	}
	// check if there's more to parse
	if close+1 < len(l) {
		s += getFleetCLIErrorsFromLine(l[close+1:])
	}

	return s
}

// getNextCommit returns the candidate commit to deploy, using the polling commit
// with higher precedence than the last-deployed commit. WebhookCommit is
// intentionally excluded: it is a trigger and freshness hint only, not a value
// to deploy. HEAD is resolved via LatestCommit in manageGitJob when a webhook
// is pending.
func getNextCommit(status v1alpha1.GitRepoStatus) string {
	commit := status.Commit
	if status.PollingCommit != "" && status.PollingCommit != commit {
		commit = status.PollingCommit
	}
	return commit
}

func batchDeleteDependentResources(ctx context.Context, c client.Client, list client.ObjectList) error {
	var errs []error

	_ = meta.EachListItem(list, func(obj runtime.Object) error {
		o, ok := obj.(client.Object)
		if !ok {
			errs = append(errs, fmt.Errorf("item does not implement client.Object: %T", obj))
			return nil // continue iterating
		}
		if o.GetDeletionTimestamp() != nil {
			// already being deleted
			return nil
		}

		if err := c.Delete(ctx, o); err != nil {
			errs = append(errs, err)
		}

		return nil // continue iterating no matter what
	})

	return errors.Join(errs...)
}

// hashSecretData computes a SHA256 hash of the secret's Data field.
// This provides a stable identifier for the secret's content that doesn't change
// when only metadata is modified.
// Always returns a non-empty hash, even for empty Data, to avoid collision with
// the empty string sentinel used for annotation deletion.
//
// The encoding uses length prefixes to avoid collisions from different key/value
// combinations (e.g., key="a", val="bc" vs key="ab", val="c" would otherwise
// both produce the same concatenated bytes "abc").
func hashSecretData(data map[string][]byte) string {
	h := sha256.New()

	// Sort keys for deterministic ordering
	keys := make([]string, 0, len(data))
	for k := range data {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	// Create a hash of all key-value pairs using length-prefixed encoding
	// to avoid collisions from ambiguous concatenation
	buf := make([]byte, 8) // buffer for encoding lengths as uint64
	for _, k := range keys {
		keyBytes := []byte(k)
		// Write key length, then key bytes
		binary.LittleEndian.PutUint64(buf, uint64(len(keyBytes)))
		h.Write(buf)
		h.Write(keyBytes)
		// Write value length, then value bytes
		binary.LittleEndian.PutUint64(buf, uint64(len(data[k])))
		h.Write(buf)
		h.Write(data[k])
	}

	return hex.EncodeToString(h.Sum(nil))
}

// secretDataChangedPredicate filters Secret events to only trigger reconciliation
// when Data field has changed, or when the secret is created or deleted.
func secretDataChangedPredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return true
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			newSecret, newOk := e.ObjectNew.(*corev1.Secret)
			oldSecret, oldOk := e.ObjectOld.(*corev1.Secret)
			if !newOk || !oldOk {
				return false
			}
			// Secrets only have Data field (map[string][]byte)
			return !reflect.DeepEqual(newSecret.Data, oldSecret.Data)
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return true
		},
	}
}

// nonSecretAnnotationChangedPredicate returns true if annotations changed,
// excluding changes to only the secret data hash tracking annotations.
// This prevents redundant reconciliations when the controller updates these
// annotations after processing a secret change.
func nonSecretAnnotationChangedPredicate() predicate.Funcs {
	secretAnnotationKeys := map[string]struct{}{
		clientSecretHashAnnotation:       {},
		helmSecretHashAnnotation:         {},
		helmSecretForPathsHashAnnotation: {},
	}

	annotationsChangedExcludingSecrets := func(oldAnnotations, newAnnotations map[string]string) bool {
		// Check if any non-secret annotation was added, removed, or changed
		for key, newVal := range newAnnotations {
			if _, isSecretAnnotation := secretAnnotationKeys[key]; isSecretAnnotation {
				continue
			}
			if oldVal, exists := oldAnnotations[key]; !exists || oldVal != newVal {
				return true
			}
		}
		// Check if any non-secret annotation was removed
		for key := range oldAnnotations {
			if _, isSecretAnnotation := secretAnnotationKeys[key]; isSecretAnnotation {
				continue
			}
			if _, exists := newAnnotations[key]; !exists {
				return true
			}
		}
		return false
	}

	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return false
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			return annotationsChangedExcludingSecrets(
				e.ObjectOld.GetAnnotations(),
				e.ObjectNew.GetAnnotations(),
			)
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return false
		},
	}
}
