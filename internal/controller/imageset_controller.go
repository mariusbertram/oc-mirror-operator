package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilretry "k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	ocmetrics "github.com/mariusbertram/oc-mirror-operator/pkg/metrics"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/catalog"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/catalog/builder"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/destpath"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/imagestate"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/resources"
)

// ImageSetReconciler reconciles a ImageSet object
type ImageSetReconciler struct {
	client.Client
	Scheme          *runtime.Scheme
	CatalogBuildMgr *builder.CatalogBuildManager
}

const conditionMirrorComplete = "MirrorComplete"

const conditionCatalogReady = "CatalogReady"

// reasonWaitingForOperatorMirror is the CatalogReady condition reason used
// whenever a catalog build is deferred because operator bundle images
// aren't (yet) confirmed mirrored — including when there's no resolved
// digest to pin the build to. Shared with tests, which assert on it too.
const reasonWaitingForOperatorMirror = "WaitingForOperatorMirror"

// legacyCatalogBuildAnnotations are the catalog-build markers kept on the
// ImageSet before catalogs were built per MirrorTarget. They now live in each
// target's status entry (ImageSetTargetStatus.CatalogBuild*); the old
// annotations are removed.
var legacyCatalogBuildAnnotations = []string{
	"mirror.openshift.io/catalog-build-sig",
	"mirror.openshift.io/catalog-build-digests",
	"mirror.openshift.io/catalog-build-recollect-sig",
	"mirror.openshift.io/catalog-build-poll-sig",
	mirrorv1alpha1.RecollectHonoredAnnotation,
}

// reasonUnbound is the Ready reason while no MirrorTarget references the
// ImageSet.
const reasonUnbound = "Unbound"

// +kubebuilder:rbac:groups=mirror.openshift.io,resources=imagesets,verbs=get;list;watch;create;update;patch;delete,namespace=system
// +kubebuilder:rbac:groups=mirror.openshift.io,resources=imagesets/status,verbs=get;list;watch;update;patch,namespace=system
// +kubebuilder:rbac:groups=mirror.openshift.io,resources=imagesets/finalizers,verbs=update,namespace=system
// +kubebuilder:rbac:groups=mirror.openshift.io,resources=mirrortargets,verbs=get;list;watch,namespace=system
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete,namespace=system
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch;delete,namespace=system

func (r *ImageSetReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, rerr error) {
	l := log.FromContext(ctx)

	defer func() {
		if rerr != nil {
			ocmetrics.ReconcileErrorsTotal.WithLabelValues(req.Namespace, req.Name, "imageset").Inc()
		}
	}()

	is := &mirrorv1alpha1.ImageSet{}
	if err := r.Get(ctx, req.NamespacedName, is); err != nil {
		if errors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// 1. Find every MirrorTarget that lists this ImageSet in spec.imageSets.
	// Each one mirrors it into its own registry and has its own entry in
	// status.targets.
	targets, err := r.referencingMirrorTargets(ctx, is)
	if err != nil {
		return ctrl.Result{}, err
	}
	if len(targets) == 0 {
		l.Info("No MirrorTarget references this ImageSet", "imageSet", is.Name)
		if err := r.writeStatus(ctx, is, targets); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: 1 * time.Minute}, nil
	}
	if err := r.removeLegacyCatalogBuildAnnotations(ctx, is); err != nil {
		return ctrl.Result{}, err
	}
	// Create every target's entry up front: pointers into status.targets
	// stay valid only while no entry is appended.
	for _, mt := range targets {
		is.Status.EnsureTargetStatus(mt.Name)
	}

	// 2. Per target: poll state and CatalogBuildJobs. A catalog advertises
	// what is in ONE registry, so its build is gated on that target's
	// mirroring alone.
	requeueAfter := time.Duration(0)
	catalogErr := false
	for _, mt := range targets {
		pollInterval, pollingEnabled := catalogPollInterval(mt)
		pollExpired := false
		if ts := is.Status.TargetStatus(mt.Name); pollingEnabled && ts != nil && ts.LastSuccessfulPollTime != nil {
			pollExpired = time.Since(ts.LastSuccessfulPollTime.Time) >= pollInterval
		}
		if pollingEnabled && (requeueAfter == 0 || pollInterval < requeueAfter) {
			requeueAfter = pollInterval
		}

		// A CatalogBuildJob is only ever created (or recreated) once this
		// target has no pending images of the ImageSet left — see
		// mirrorSnapshot.
		if err := r.reconcileCatalogBuildJobs(ctx, is, mt, pollExpired); err != nil {
			l.Error(err, "Failed to reconcile catalog build jobs", "mirrorTarget", mt.Name)
			if ts := is.Status.TargetStatus(mt.Name); ts != nil {
				setCondition(&ts.Conditions, conditionCatalogReady, metav1.ConditionFalse, "CatalogBuildFailed", err.Error(), is.Generation)
			}
			catalogErr = true
		}
	}

	// 3. One-shot annotations: every target handles them on its own (see
	// ImageSetTargetStatus.RecollectHandled); remove them once all have.
	if err := r.reconcileOneShotAnnotations(ctx, is, targets); err != nil {
		return ctrl.Result{}, err
	}

	// Image-list resolution, the per-target state ConfigMaps and each
	// target's counts/Ready/poll status are owned by that MirrorTarget's
	// Manager pod. The controller derives the top-level summary from them.
	if err := r.writeStatus(ctx, is, targets); err != nil {
		return ctrl.Result{}, err
	}

	// Expose the last successful poll time as a Prometheus gauge so dashboards
	// and alerts can detect stale ImageSets without querying the API server.
	if is.Status.LastSuccessfulPollTime != nil {
		ocmetrics.ImageSetLastPollSeconds.WithLabelValues(is.Namespace, is.Name).Set(
			float64(is.Status.LastSuccessfulPollTime.Unix()),
		)
	}

	if catalogErr {
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}
	if requeueAfter > 0 {
		return ctrl.Result{RequeueAfter: requeueAfter}, nil
	}
	return ctrl.Result{}, nil
}

// catalogPollInterval returns how often mt re-checks upstream content
// (default 24h, at least 10m) and whether polling is enabled at all.
func catalogPollInterval(mt *mirrorv1alpha1.MirrorTarget) (time.Duration, bool) {
	if mt.Spec.PollInterval == nil {
		return 24 * time.Hour, true
	}
	if mt.Spec.PollInterval.Duration <= 0 {
		return 0, false
	}
	if mt.Spec.PollInterval.Duration < 10*time.Minute {
		return 10 * time.Minute, true
	}
	return mt.Spec.PollInterval.Duration, true
}

// referencingMirrorTargets returns every MirrorTarget in the ImageSet's
// namespace that lists it in spec.imageSets, sorted by name.
func (r *ImageSetReconciler) referencingMirrorTargets(ctx context.Context, is *mirrorv1alpha1.ImageSet) ([]*mirrorv1alpha1.MirrorTarget, error) {
	mtList := &mirrorv1alpha1.MirrorTargetList{}
	if err := r.List(ctx, mtList, client.InNamespace(is.Namespace)); err != nil {
		return nil, fmt.Errorf("failed to list MirrorTargets: %w", err)
	}
	var targets []*mirrorv1alpha1.MirrorTarget
	for i := range mtList.Items {
		if slices.Contains(mtList.Items[i].Spec.ImageSets, is.Name) {
			targets = append(targets, &mtList.Items[i])
		}
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].Name < targets[j].Name })
	return targets, nil
}

// removeLegacyCatalogBuildAnnotations drops the catalog-build markers that
// were kept on the ImageSet before catalogs were built per MirrorTarget.
func (r *ImageSetReconciler) removeLegacyCatalogBuildAnnotations(ctx context.Context, is *mirrorv1alpha1.ImageSet) error {
	found := false
	for _, k := range legacyCatalogBuildAnnotations {
		if _, ok := is.Annotations[k]; ok {
			found = true
		}
	}
	if !found {
		return nil
	}
	return r.updateAnnotations(ctx, is, func(a map[string]string) {
		for _, k := range legacyCatalogBuildAnnotations {
			delete(a, k)
		}
	})
}

// reconcileOneShotAnnotations removes the recollect and force-resync
// annotations once every MirrorTarget listing the ImageSet has handled their
// current value. Managers never remove them themselves: the first one would
// otherwise take the trigger away from all others.
func (r *ImageSetReconciler) reconcileOneShotAnnotations(ctx context.Context, is *mirrorv1alpha1.ImageSet, targets []*mirrorv1alpha1.MirrorTarget) error {
	handledBy := map[string]func(*mirrorv1alpha1.ImageSetTargetStatus) string{
		mirrorv1alpha1.RecollectAnnotation:   func(ts *mirrorv1alpha1.ImageSetTargetStatus) string { return ts.RecollectHandled },
		mirrorv1alpha1.ForceResyncAnnotation: func(ts *mirrorv1alpha1.ImageSetTargetStatus) string { return ts.ForceResyncHandled },
	}
	done := map[string]string{}
	for key, handled := range handledBy {
		value, ok := is.Annotations[key]
		if !ok {
			continue
		}
		all := true
		for _, mt := range targets {
			ts := is.Status.TargetStatus(mt.Name)
			if ts == nil || handled(ts) != value {
				all = false
				break
			}
		}
		if all {
			done[key] = value
		}
	}
	if len(done) == 0 {
		return nil
	}
	return r.updateAnnotations(ctx, is, func(a map[string]string) {
		for key, value := range done {
			// A new value set meanwhile is a new trigger and stays.
			if a[key] == value {
				delete(a, key)
			}
		}
	})
}

// updateAnnotations applies mutate to a fresh copy of the ImageSet's
// annotations and updates it, retrying on conflict; is receives the result.
func (r *ImageSetReconciler) updateAnnotations(ctx context.Context, is *mirrorv1alpha1.ImageSet, mutate func(map[string]string)) error {
	return utilretry.RetryOnConflict(utilretry.DefaultRetry, func() error {
		fresh := &mirrorv1alpha1.ImageSet{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(is), fresh); err != nil {
			return err
		}
		if fresh.Annotations == nil {
			fresh.Annotations = map[string]string{}
		}
		mutate(fresh.Annotations)
		if err := r.Update(ctx, fresh); err != nil {
			return err
		}
		is.Annotations = fresh.Annotations
		is.ResourceVersion = fresh.ResourceVersion
		is.Generation = fresh.Generation
		return nil
	})
}

// writeStatus persists the fields of status.targets the controller owns (the
// CatalogReady condition and the CatalogBuild* markers) from is onto a fresh
// copy of the ImageSet — the managers concurrently write their own fields of
// the same entries — and recomputes the top-level summary. When targets is
// given, the entries are synced to exactly those MirrorTargets: entries of
// ones that no longer list the ImageSet are dropped. is receives the stored
// status.
func (r *ImageSetReconciler) writeStatus(ctx context.Context, is *mirrorv1alpha1.ImageSet, targets ...[]*mirrorv1alpha1.MirrorTarget) error {
	return utilretry.RetryOnConflict(utilretry.DefaultRetry, func() error {
		fresh := &mirrorv1alpha1.ImageSet{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(is), fresh); err != nil {
			return err
		}
		if len(targets) > 0 {
			targets := targets[0]
			kept := fresh.Status.Targets[:0:0]
			for _, ts := range fresh.Status.Targets {
				for _, mt := range targets {
					if mt.Name == ts.MirrorTarget {
						kept = append(kept, ts)
						break
					}
				}
			}
			fresh.Status.Targets = kept
			for _, mt := range targets {
				fresh.Status.EnsureTargetStatus(mt.Name).Registry = mt.Spec.Registry
			}
		} else {
			// Entries this reconcile added in memory (a target's first
			// catalog step) are written too; the next full reconcile prunes
			// any whose MirrorTarget has gone meanwhile.
			for _, src := range is.Status.Targets {
				fresh.Status.EnsureTargetStatus(src.MirrorTarget)
			}
		}
		for i := range fresh.Status.Targets {
			fts := &fresh.Status.Targets[i]
			if src := is.Status.TargetStatus(fts.MirrorTarget); src != nil {
				fts.CatalogBuildSig = src.CatalogBuildSig
				fts.CatalogBuildDigests = src.CatalogBuildDigests
				fts.CatalogBuildRecollect = src.CatalogBuildRecollect
				fts.CatalogBuildPoll = src.CatalogBuildPoll
				if c := apimeta.FindStatusCondition(src.Conditions, conditionCatalogReady); c != nil {
					apimeta.SetStatusCondition(&fts.Conditions, *c)
				} else {
					apimeta.RemoveStatusCondition(&fts.Conditions, conditionCatalogReady)
				}
			}
			// A handled trigger is forgotten once its annotation is gone,
			// so the same value set again later is a new trigger.
			if _, ok := fresh.Annotations[mirrorv1alpha1.RecollectAnnotation]; !ok {
				fts.RecollectHandled = ""
			}
			if _, ok := fresh.Annotations[mirrorv1alpha1.ForceResyncAnnotation]; !ok {
				fts.ForceResyncHandled = ""
			}
		}
		summarizeTargets(fresh)
		if err := r.Status().Update(ctx, fresh); err != nil {
			return err
		}
		is.Status = fresh.Status
		is.ResourceVersion = fresh.ResourceVersion
		return nil
	})
}

// summarizeTargets derives the ImageSet's top-level status from its
// status.targets entries: image counts are summed, ObservedGeneration and
// LastSuccessfulPollTime are the oldest among the targets, and Ready /
// CatalogReady are True only when True for every target.
func summarizeTargets(is *mirrorv1alpha1.ImageSet) {
	st := &is.Status
	st.TotalImages, st.MirroredImages, st.PendingImages, st.FailedImages = 0, 0, 0, 0
	st.FailedImageDetails = nil
	st.ObservedGeneration = 0
	st.LastSuccessfulPollTime = nil

	if len(st.Targets) == 0 {
		setCondition(&st.Conditions, conditionTypeReady, metav1.ConditionFalse, reasonUnbound,
			fmt.Sprintf("no MirrorTarget references ImageSet %s", is.Name), is.Generation)
		setCondition(&st.Conditions, conditionMirrorComplete, metav1.ConditionFalse, reasonUnbound, "No MirrorTarget references this ImageSet", is.Generation)
		apimeta.RemoveStatusCondition(&st.Conditions, conditionCatalogReady)
		apimeta.RemoveStatusCondition(&st.Conditions, conditionTypeUpgradePathReady)
		return
	}

	var details []mirrorv1alpha1.FailedImageDetail
	for i, ts := range st.Targets {
		status, reason, message := mirrorCompletion(is, &ts)
		setCondition(&st.Targets[i].Conditions, conditionMirrorComplete, status, reason, message, is.Generation)
		st.TotalImages += ts.TotalImages
		st.MirroredImages += ts.MirroredImages
		st.PendingImages += ts.PendingImages
		st.FailedImages += ts.FailedImages
		details = append(details, ts.FailedImageDetails...)
		if i == 0 || ts.ObservedGeneration < st.ObservedGeneration {
			st.ObservedGeneration = ts.ObservedGeneration
		}
	}
	oldestPoll := st.Targets[0].LastSuccessfulPollTime
	for _, ts := range st.Targets {
		if ts.LastSuccessfulPollTime == nil {
			oldestPoll = nil
			break
		}
		if ts.LastSuccessfulPollTime.Before(oldestPoll) {
			oldestPoll = ts.LastSuccessfulPollTime
		}
	}
	if oldestPoll != nil {
		t := *oldestPoll
		st.LastSuccessfulPollTime = &t
	}
	if len(details) > 20 {
		details = details[:20]
	}
	st.FailedImageDetails = details

	summarizeCondition(is, conditionMirrorComplete, true)
	summarizeCondition(is, conditionTypeReady, true)
	summarizeCondition(is, conditionCatalogReady, false)
	summarizeCondition(is, conditionTypeUpgradePathReady, false)
}

// mirrorCompletion is derived from the most recently persisted result for this target.
func mirrorCompletion(is *mirrorv1alpha1.ImageSet, ts *mirrorv1alpha1.ImageSetTargetStatus) (metav1.ConditionStatus, string, string) {
	ready := apimeta.FindStatusCondition(ts.Conditions, conditionTypeReady)
	if ready != nil && ready.Status == metav1.ConditionFalse && ready.Reason != mirrorv1alpha1.ReasonEmpty {
		return metav1.ConditionFalse, ready.Reason, ready.Message
	}
	if ts.ObservedGeneration != is.Generation || ts.LastSuccessfulPollTime == nil || ready == nil || ready.ObservedGeneration != is.Generation {
		return metav1.ConditionFalse, "AwaitingResolution", "Waiting for this target to resolve the current ImageSet generation"
	}
	if v, ok := is.Annotations[mirrorv1alpha1.RecollectAnnotation]; ok && ts.RecollectHandled != v {
		return metav1.ConditionFalse, "RecollectPending", "Waiting for requested upstream resolution"
	}
	if v, ok := is.Annotations[mirrorv1alpha1.ForceResyncAnnotation]; ok && ts.ForceResyncHandled != v {
		return metav1.ConditionFalse, "ResyncPending", "Waiting for requested resync"
	}
	if ts.FailedImages > 0 {
		return metav1.ConditionFalse, "ImagesFailed", fmt.Sprintf("%d permanently failed images", ts.FailedImages)
	}
	if ts.PendingImages > 0 || ts.MirroredImages != ts.TotalImages {
		return metav1.ConditionFalse, "CopiesPending", "Copies or retries are pending"
	}
	for _, artifact := range []struct {
		requested bool
		condition string
	}{
		{len(is.Spec.Mirror.Operators) > 0, conditionCatalogReady}, {is.Spec.Mirror.Platform.Graph, mirrorv1alpha1.ConditionTypeGraphReady},
	} {
		if !artifact.requested {
			continue
		}
		c := apimeta.FindStatusCondition(ts.Conditions, artifact.condition)
		if c == nil || c.ObservedGeneration != is.Generation || c.Status != metav1.ConditionTrue {
			return metav1.ConditionFalse, "ArtifactsPending", fmt.Sprintf("Waiting for %s for the current generation", artifact.condition)
		}
	}
	// A configured cross-major selection without a supported upgrade path must
	// not be reported as complete: automation would treat the mirror as
	// upgrade-ready. The condition is absent when no cross-major pair is set.
	if c := apimeta.FindStatusCondition(ts.Conditions, conditionTypeUpgradePathReady); c != nil && c.Status != metav1.ConditionTrue {
		return metav1.ConditionFalse, c.Reason, c.Message
	}
	if ts.TotalImages == 0 {
		return metav1.ConditionTrue, "EmptyPlan", "Current generation resolved with no images to copy"
	}
	return metav1.ConditionTrue, "MirroringComplete", "All resolved images are mirrored and requested catalogs and graph data are ready"
}

// summarizeCondition sets the top-level condition condType from the targets'
// own. With a single target its condition is taken over as is. Otherwise it
// is True when True for every target, else False with the first non-True
// target's reason and every non-True target's message, prefixed with the
// MirrorTarget name. A target without the condition counts as not True when
// required (Ready: its manager has not resolved yet); otherwise targets
// without it are ignored, and the top-level condition is removed when none
// has it (CatalogReady without operator catalogs).
func summarizeCondition(is *mirrorv1alpha1.ImageSet, condType string, required bool) {
	st := &is.Status
	var reason string
	var notReady []string
	seen := 0
	for _, ts := range st.Targets {
		c := apimeta.FindStatusCondition(ts.Conditions, condType)
		if c == nil {
			if !required {
				continue
			}
			c = &metav1.Condition{Status: metav1.ConditionFalse, Reason: "Resolving",
				Message: fmt.Sprintf("bound to MirrorTarget %s; waiting for its manager to resolve the images", ts.MirrorTarget)}
		}
		seen++
		if len(st.Targets) == 1 {
			setCondition(&st.Conditions, condType, c.Status, c.Reason, c.Message, is.Generation)
			return
		}
		if c.Status != metav1.ConditionTrue {
			if reason == "" {
				reason = c.Reason
			}
			notReady = append(notReady, fmt.Sprintf("%s: %s", ts.MirrorTarget, c.Message))
		}
	}
	switch {
	case seen == 0:
		apimeta.RemoveStatusCondition(&st.Conditions, condType)
	case len(notReady) == 0:
		setCondition(&st.Conditions, condType, metav1.ConditionTrue, "AllTargets",
			fmt.Sprintf("%s on all %d MirrorTargets", condType, seen), is.Generation)
	default:
		setCondition(&st.Conditions, condType, metav1.ConditionFalse, reason, strings.Join(notReady, "; "), is.Generation)
	}
}

// reconcileCatalogBuildJobs ensures a Kubernetes Job exists for each operator
// catalog entry in the ImageSet spec, built for and pushed to MirrorTarget
// mt's registry, and surfaces their status as the CatalogReady condition of
// mt's entry in status.targets. Its rebuild markers live in that entry too.
//
// Invariant: a CatalogBuildJob is only ever created — and an existing one
// only ever deleted to make way for a rebuild — while mt has no pending
// images of the ImageSet left (see loadMirrorSnapshot), and the Job pulls
// exactly the catalog digest those images were resolved from. No trigger, the recollect
// annotation included, bypasses this: a catalog must never advertise a bundle
// that is not in the target registry yet.
func (r *ImageSetReconciler) reconcileCatalogBuildJobs( //nolint:gocyclo
	ctx context.Context,
	is *mirrorv1alpha1.ImageSet,
	mt *mirrorv1alpha1.MirrorTarget,
	pollExpired bool,
) error {
	l := log.FromContext(ctx)

	operators := is.Spec.Mirror.Operators
	if len(operators) == 0 {
		return nil
	}

	policy := destpath.Policy{Registry: mt.Spec.Registry, MaxNestedPaths: mt.Spec.MaxNestedPaths}
	if err := policy.Validate(); err != nil {
		return err
	}
	targetRefs := make(map[string]string, len(operators))
	catalogValidator := destpath.NewValidator(policy)
	for _, op := range operators {
		if op.Catalog == "" {
			continue
		}
		ref, unconstrained, err := resources.CatalogTargetImageWithPolicy(policy, op)
		if err != nil {
			return err
		}
		destRepo, _ := destpath.SplitRepoAndSuffix(ref)
		if err := catalogValidator.Add(destpath.Entry{
			Kind:              "catalog",
			Source:            op.Catalog,
			UnconstrainedRepo: unconstrained,
			DestRepo:          destRepo,
			DestRef:           ref,
		}); err != nil {
			return err
		}
		targetRefs[op.Catalog] = ref
	}

	// The entry is looked up afresh after every status write, which replaces
	// is.Status.
	ts := func() *mirrorv1alpha1.ImageSetTargetStatus { return is.Status.EnsureTargetStatus(mt.Name) }

	snap := loadMirrorSnapshot(ctx, r.Client, is, mt)

	alreadyBuilt := apimeta.IsStatusConditionTrue(ts().Conditions, conditionCatalogReady)

	phases := make(map[string]builder.JobPhase, len(operators))
	anyActive := false // a job is Pending or Running
	anyJob := false    // a job exists in any phase
	for _, op := range operators {
		if op.Catalog == "" {
			continue
		}
		phase, err := builder.GetBuildJobStatus(ctx, r.Client, builder.JobName(mt.Name, is.Name, op.Catalog), is.Namespace)
		if err != nil {
			return err
		}
		phases[op.Catalog] = phase
		if phase != builder.JobPhaseNotFound {
			anyJob = true
		}
		if phase == builder.JobPhasePending || phase == builder.JobPhaseRunning {
			anyActive = true
		}
	}

	// Nothing built yet, no job to report on, and images still pending: wait.
	// Existing jobs keep being reported below — creating a new one, or
	// deleting one for a rebuild, is what requires nothing to be pending.
	if !snap.complete && !alreadyBuilt && !anyJob {
		return r.deferCatalogBuild(ctx, is, mt, snap, "building")
	}

	buildSig := r.CatalogBuildMgr.BuildSignatureForTarget(operators, mt.Spec.MaxNestedPaths)
	digestsFP := catalogDigestsFingerprint(snap.digests, operators)
	recollectValue := ts().RecollectHonored
	lastSig := ts().CatalogBuildSig
	lastDigests := ts().CatalogBuildDigests
	lastHandledRecollect := ts().CatalogBuildRecollect
	lastHandledPoll := ts().CatalogBuildPoll

	// Each recollect the manager honored forces exactly one rebuild: the
	// marker stays set, and re-honoring it each time would keep
	// deleting+recreating the job.
	recollectForcesRebuild := recollectValue != "" && recollectValue != lastHandledRecollect
	sigChanged := lastSig != "" && lastSig != buildSig
	// The catalog content the manager resolved (and mirrored) differs from
	// what the current catalog image was built from — e.g. the upstream tag
	// moved on a poll or recollect. A catalog built before digests were
	// recorded (lastDigests == "") is rebuilt once as well.
	contentChanged := digestsFP != "" && lastDigests != digestsFP && (lastDigests != "" || alreadyBuilt)

	catalogNeedsRebuild := recollectForcesRebuild || sigChanged || contentChanged
	switch {
	case recollectForcesRebuild:
		l.Info("Catalog rebuild requested via recollect annotation", "imageSet", is.Name)
	case sigChanged:
		l.Info("Catalog build signature changed, forcing rebuild", "old", lastSig, "new", buildSig)
	case contentChanged:
		l.Info("Resolved catalog content changed, forcing rebuild", "imageSet", is.Name)
	}

	// Force a rebuild when the poll interval expired — upstream catalog images
	// may have been updated in-place. Only when no job is active (so a running
	// build is never killed), and once per LastSuccessfulPollTime value, which
	// only advances when the manager completes a fresh resolve.
	pollForcesRebuild := false
	currentPollMarker := ""
	if poll := ts().LastSuccessfulPollTime; poll != nil {
		currentPollMarker = poll.Time.UTC().Format(time.RFC3339)
	}
	if pollExpired && !catalogNeedsRebuild && currentPollMarker != lastHandledPoll && !anyActive {
		l.Info("Poll interval expired, forcing catalog rebuild")
		catalogNeedsRebuild = true
		pollForcesRebuild = true
	}

	if catalogNeedsRebuild && !snap.complete {
		return r.deferCatalogBuild(ctx, is, mt, snap, "rebuilding")
	}

	// A build is still running from the previous inputs: let it finish before
	// recording the new ones, otherwise its result would be taken for the
	// rebuild. The rebuild follows once the job is terminal.
	if catalogNeedsRebuild && anyActive {
		l.Info("Catalog rebuild waits for the running build job to finish", "imageSet", is.Name)
		setCondition(&ts().Conditions, conditionCatalogReady, metav1.ConditionFalse, "CatalogBuildRunning",
			"a catalog build job is still running; the rebuild starts once it has finished", is.Generation)
		return r.writeStatus(ctx, is)
	}

	// Record what is about to be built IMMEDIATELY, so subsequent reconciles
	// don't see the same mismatch again and endlessly delete+recreate jobs.
	if snap.complete && (catalogNeedsRebuild || lastSig != buildSig || (digestsFP != "" && lastDigests != digestsFP)) {
		ts().CatalogBuildSig = buildSig
		if digestsFP != "" {
			ts().CatalogBuildDigests = digestsFP
		}
		if recollectForcesRebuild {
			ts().CatalogBuildRecollect = recollectValue
		}
		if pollForcesRebuild {
			ts().CatalogBuildPoll = currentPollMarker
		}
		if err := r.writeStatus(ctx, is); err != nil {
			return fmt.Errorf("failed to persist catalog build signature: %w", err)
		}
	}

	// If the catalog is already built from the current inputs, don't recreate
	// jobs that were cleaned up by TTL.
	catalogAlreadyReady := alreadyBuilt && !catalogNeedsRebuild

	allSucceeded := true
	anyFailed := false

	for _, op := range operators {
		if op.Catalog == "" {
			continue
		}

		// Use the full IncludePackage slice (with channel/version filters) unless op.Full
		// is set (which means mirror everything, no package filtering).
		var packages []mirrorv1alpha1.IncludePackage
		if !op.Full {
			packages = op.Packages
		}

		targetRef := targetRefs[op.Catalog]
		jobName := builder.JobName(mt.Name, is.Name, op.Catalog)
		phase := phases[op.Catalog]

		// Only ever delete a terminal (Succeeded/Failed) job for a rebuild —
		// never one that is Pending/Running.
		if catalogNeedsRebuild && (phase == builder.JobPhaseSucceeded || phase == builder.JobPhaseFailed) {
			l.Info("Deleting stale CatalogBuildJob for rebuild", "job", jobName)
			if delErr := builder.DeleteBuildJob(ctx, r.Client, jobName, is.Namespace); delErr != nil {
				l.Error(delErr, "Failed to delete stale CatalogBuildJob", "job", jobName)
			}
			phase = builder.JobPhaseNotFound
		}

		// If the job was TTL-cleaned but catalog was already built, treat as succeeded.
		if phase == builder.JobPhaseNotFound && catalogAlreadyReady {
			l.Info("CatalogBuildJob already completed (TTL-cleaned)", "job", jobName)
			continue
		}

		if phase == builder.JobPhaseNotFound {
			if !snap.complete {
				return r.deferCatalogBuild(ctx, is, mt, snap, "building")
			}
			pullCatalog, pinOK := pinnedCatalogRef(snap.digests, op)
			if !pinOK {
				l.Info("Catalog build deferred: no resolved digest recorded yet for catalog entry",
					"imageSet", is.Name, "catalog", op.Catalog)
				setCondition(&ts().Conditions, conditionCatalogReady, metav1.ConditionFalse,
					reasonWaitingForOperatorMirror,
					"waiting for the manager to record a resolved catalog digest before building the filtered catalog",
					is.Generation)
				return r.writeStatus(ctx, is)
			}
			if err := r.CatalogBuildMgr.EnsureCatalogBuildJob(ctx, r.Client, is, mt, op.Catalog, pullCatalog, targetRef, packages, op.SkipDependencies); err != nil {
				return fmt.Errorf("failed to ensure CatalogBuildJob for %s: %w", op.Catalog, err)
			}
			var err error
			phase, err = builder.GetBuildJobStatus(ctx, r.Client, jobName, is.Namespace)
			if err != nil {
				return err
			}
		}

		l.Info("CatalogBuildJob status", "job", jobName, "phase", phase)

		switch phase {
		case builder.JobPhaseSucceeded:
			// good
		case builder.JobPhaseFailed:
			anyFailed = true
			allSucceeded = false
		default:
			allSucceeded = false
		}
	}

	switch {
	case anyFailed:
		setCondition(&ts().Conditions, conditionCatalogReady, metav1.ConditionFalse, "CatalogBuildFailed", "one or more catalog build jobs failed", is.Generation)
	case allSucceeded:
		setCondition(&ts().Conditions, conditionCatalogReady, metav1.ConditionTrue,
			"CatalogBuildSucceeded", "all catalog images built successfully", is.Generation)
	default:
		setCondition(&ts().Conditions, conditionCatalogReady, metav1.ConditionFalse, "CatalogBuildRunning", "catalog build jobs are still running", is.Generation)
	}

	return r.writeStatus(ctx, is)
}

// deferCatalogBuild records that a catalog (re)build for mt is waiting for
// mt's mirroring of the ImageSet to finish.
func (r *ImageSetReconciler) deferCatalogBuild(ctx context.Context, is *mirrorv1alpha1.ImageSet, mt *mirrorv1alpha1.MirrorTarget, snap mirrorSnapshot, verb string) error {
	l := log.FromContext(ctx)
	var msg string
	switch {
	case !snap.knowState:
		l.Info("Catalog build deferred: imagestate not yet populated by manager", "imageSet", is.Name)
		msg = fmt.Sprintf("waiting for the manager to resolve and mirror the ImageSet before %s the filtered catalog", verb)
	case snap.pending > 0:
		l.Info("Catalog build deferred: images still mirroring", "imageSet", is.Name, "pending", snap.pending)
		msg = fmt.Sprintf("waiting for all images of the ImageSet to be mirrored (%d pending) before %s the filtered catalog", snap.pending, verb)
	default:
		l.Info("Catalog build deferred: current spec not fully resolved yet", "imageSet", is.Name)
		msg = fmt.Sprintf("waiting for the manager to resolve the current spec before %s the filtered catalog", verb)
	}
	setCondition(&is.Status.EnsureTargetStatus(mt.Name).Conditions, conditionCatalogReady, metav1.ConditionFalse,
		reasonWaitingForOperatorMirror, msg, is.Generation)
	return r.writeStatus(ctx, is)
}

// mirrorSnapshot is one consistent read of a MirrorTarget's imagestate
// ConfigMap of an ImageSet.
type mirrorSnapshot struct {
	// complete is true when the ImageSet has no pending images at all: every
	// entry, of any origin, is Mirrored or PermanentlyFailed — and the state
	// reflects the current spec (see loadMirrorSnapshot).
	complete bool
	// knowState is false when the manager has not written any state yet.
	knowState bool
	// pending counts entries that are neither Mirrored nor PermanentlyFailed.
	pending int
	// digests are the catalog-digest annotations the entries were resolved
	// from (imagestate.CatalogDigestsAnnotation), written in the same
	// ConfigMap update as the entries themselves.
	digests map[string]string
}

// loadMirrorSnapshot reads mt's imagestate ConfigMap of the ImageSet and
// reports whether a catalog may be built from it for mt's registry.
func loadMirrorSnapshot(ctx context.Context, c client.Client, is *mirrorv1alpha1.ImageSet, mt *mirrorv1alpha1.MirrorTarget) mirrorSnapshot {
	state, digests, err := imagestate.LoadWithCatalogDigests(ctx, c, is.Namespace, mt.Name, is.Name)
	if err != nil || len(state) == 0 {
		return mirrorSnapshot{}
	}
	snap := mirrorSnapshot{knowState: true, digests: digests}

	// Expected per-entry signatures of the CURRENT spec: after an operator is
	// added or changed, the state still shows the previously resolved
	// content until the manager has resolved the new entry.
	expectedSigs := make(map[string]bool, len(is.Spec.Mirror.Operators))
	for _, op := range is.Spec.Mirror.Operators {
		if op.Catalog != "" {
			expectedSigs[mirrorv1alpha1.OperatorEntrySignature(op)] = false
		}
	}

	// After a change of the MirrorTarget's registry or maxNestedPaths the state
	// still lists the old destinations until the manager has resolved it again
	// (#297, #329); those count as pending, so no catalog is built from them.
	registryPrefix := strings.TrimSuffix(mt.Spec.Registry, "/") + "/"
	wantDepthMarker := ""
	if mt.Spec.MaxNestedPaths > 0 {
		wantDepthMarker = strconv.Itoa(mt.Spec.MaxNestedPaths)
	}
	depthStale := digests[mirrorv1alpha1.ResolvedMaxNestedPathsAnnotation] != wantDepthMarker

	hasOperator := false
	legacySigSeen := false
	for dest, e := range state {
		if e == nil {
			continue
		}
		if e.State != "Mirrored" && !e.PermanentlyFailed {
			snap.pending++
		} else if mt.Spec.Registry != "" && e.Origin.Resolved() && !strings.HasPrefix(dest, registryPrefix) {
			snap.pending++
		} else if e.Origin.Resolved() && (depthStale || (mt.Spec.MaxNestedPaths > 0 && destpath.RepoDepth(dest) > mt.Spec.MaxNestedPaths)) {
			snap.pending++
		}
		if e.Origin != imagestate.OriginOperator {
			continue
		}
		hasOperator = true
		if e.EntrySig == "" {
			// Written before per-entry signatures existed — cannot be
			// attributed to a specific spec entry.
			legacySigSeen = true
		} else if _, ok := expectedSigs[e.EntrySig]; ok {
			expectedSigs[e.EntrySig] = true
		}
	}

	if snap.pending > 0 || !hasOperator {
		return snap
	}
	// The manager only advances ObservedGeneration once it has cleanly
	// resolved the whole current spec; until then the state may be missing
	// entries a spec change should have added.
	ts := is.Status.TargetStatus(mt.Name)
	if ts == nil || ts.ObservedGeneration != is.Generation {
		return snap
	}
	if !legacySigSeen {
		for _, seen := range expectedSigs {
			if !seen {
				return snap
			}
		}
	}
	snap.complete = true
	return snap
}

// catalogDigestsFingerprint identifies the resolved content of every
// configured catalog, or "" when any catalog has no recorded digest yet.
func catalogDigestsFingerprint(digests map[string]string, operators []mirrorv1alpha1.Operator) string {
	parts := make([]string, 0, len(operators))
	for _, op := range operators {
		if op.Catalog == "" {
			continue
		}
		key := mirrorv1alpha1.CatalogDigestAnnotationKey(mirrorv1alpha1.OperatorEntrySignature(op))
		digest, ok := mirrorv1alpha1.ParseOperatorCacheDigest(digests[key])
		if !ok {
			return ""
		}
		parts = append(parts, key+"="+digest)
	}
	if len(parts) == 0 {
		return ""
	}
	sort.Strings(parts)
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:])
}

// pinnedCatalogRef returns op.Catalog rewritten to reference the exact
// catalog digest the ImageSet's imagestate entries were resolved from
// (imagestate.CatalogDigestsAnnotation, see mirrorSnapshot.digests). Returns
// ok=false if no parseable digest is recorded for op.
//
// op.Catalog is normally a mutable tag. Pulling it unpinned would let the Job
// land on newer upstream content than the manager resolved — and pinning to
// the ImageSet's own cache annotation is not enough either: the manager
// updates that annotation as soon as it resolves a new digest, before the new
// digest's Pending entries are written to the imagestate ConfigMap, so a
// build started in between would see "everything Mirrored" for content that
// has not been mirrored at all. The digest stored with the entries has no
// such window.
func pinnedCatalogRef(digests map[string]string, op mirrorv1alpha1.Operator) (string, bool) {
	annoKey := mirrorv1alpha1.CatalogDigestAnnotationKey(mirrorv1alpha1.OperatorEntrySignature(op))
	digest, ok := mirrorv1alpha1.ParseOperatorCacheDigest(digests[annoKey])
	if !ok {
		return "", false
	}
	pinned, err := catalog.PinDigest(op.Catalog, digest)
	if err != nil {
		return "", false
	}
	return pinned, true
}

// SetupWithManager sets up the controller with the Manager.
func (r *ImageSetReconciler) SetupWithManager(mgr ctrl.Manager) error {
	bm, err := builder.New()
	if err != nil {
		return fmt.Errorf("init catalog build manager: %w", err)
	}
	r.CatalogBuildMgr = bm

	return ctrl.NewControllerManagedBy(mgr).
		For(&mirrorv1alpha1.ImageSet{}).
		Owns(&batchv1.Job{}).
		Watches(
			&mirrorv1alpha1.MirrorTarget{},
			handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
				mt, ok := obj.(*mirrorv1alpha1.MirrorTarget)
				if !ok {
					return nil
				}
				// Requeue all ImageSets listed in this MirrorTarget's spec.imageSets.
				var requests []reconcile.Request
				for _, isName := range mt.Spec.ImageSets {
					requests = append(requests, reconcile.Request{
						NamespacedName: types.NamespacedName{
							Name:      isName,
							Namespace: mt.Namespace,
						},
					})
				}
				return requests
			}),
		).
		// Watch the imagestate ConfigMaps ("<imageset>-images", plus the
		// legacy per-MirrorTarget "<mirrortarget>-images") written by the
		// manager pod, so the catalog-build gate is re-evaluated as soon as the
		// last pending image is mirrored instead of at the next pollInterval.
		Watches(
			&corev1.ConfigMap{},
			handler.EnqueueRequestsFromMapFunc(r.imageStateConfigMapToRequests),
		).
		Complete(r)
}

// imageStateConfigMapToRequests maps an imagestate ConfigMap to the ImageSet
// whose catalog-build gate it feeds: a per-target state ConfigMap names its
// ImageSet in imagestate.ImageSetAnnotation; the legacy consolidated
// "<mirrortarget>-images" maps to every ImageSet of the target.
func (r *ImageSetReconciler) imageStateConfigMapToRequests(ctx context.Context, obj client.Object) []reconcile.Request {
	if isName := obj.GetAnnotations()[imagestate.ImageSetAnnotation]; isName != "" {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: isName, Namespace: obj.GetNamespace()}}}
	}
	name := obj.GetName()
	const suffix = "-images"
	if !strings.HasSuffix(name, suffix) {
		return nil
	}
	mt := &mirrorv1alpha1.MirrorTarget{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: obj.GetNamespace(), Name: strings.TrimSuffix(name, suffix)}, mt); err != nil {
		return nil
	}
	var requests []reconcile.Request
	for _, isName := range mt.Spec.ImageSets {
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Name:      isName,
				Namespace: obj.GetNamespace(),
			},
		})
	}
	return requests
}
