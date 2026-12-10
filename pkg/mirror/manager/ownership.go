package manager

import (
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
)

// triggerState is what this MirrorTarget did about an ImageSet's one-shot
// annotations; persisted into its ImageSet.status.targets entry.
type triggerState struct {
	// recollectHandled / forceResyncHandled are the annotation values acted on.
	recollectHandled   string
	forceResyncHandled string
	// recollectHonored is a unique marker set after each completed recollect.
	recollectHonored string
}

// setTriggerLocked updates isName's trigger bookkeeping and marks status
// dirty so Phase G persists it. Caller must hold m.mu.
func (m *MirrorManager) setTriggerLocked(isName string, update func(*triggerState)) {
	if m.triggers == nil {
		m.triggers = make(map[string]triggerState)
	}
	t := m.triggers[isName]
	update(&t)
	m.triggers[isName] = t
	m.statusDirty = true
}

// isResolveCacheKey reports whether an ImageSet annotation key is one of the
// manager's resolve-cache keys (upstream catalog/release digests, graph image
// build time). They describe what one MirrorTarget resolved and mirrored, so
// they are kept per MirrorTarget in its state ConfigMap of the ImageSet
// (imagestate.CatalogDigestsAnnotation) — never on the shared ImageSet.
func isResolveCacheKey(k string) bool {
	return strings.HasPrefix(k, mirrorv1alpha1.CatalogDigestAnnotationPrefix) ||
		strings.HasPrefix(k, mirrorv1alpha1.ReleaseDigestAnnotationPrefix) ||
		k == mirrorv1alpha1.GraphImageBuiltAnnotation ||
		k == mirrorv1alpha1.ResolvedMaxNestedPathsAnnotation
}

// resolveCacheOf returns only the resolve-cache annotations.
func resolveCacheOf(annotations map[string]string) map[string]string {
	out := make(map[string]string)
	for k, v := range annotations {
		if isResolveCacheKey(k) {
			out[k] = v
		}
	}
	return out
}

// targetViewLocked returns a copy of is as this MirrorTarget sees it, so the
// resolve/dispatch/status logic written for a single target works unchanged
// while other MirrorTargets mirror the same ImageSet:
//   - Status carries this target's own entry of status.targets (counts,
//     conditions, ObservedGeneration, LastSuccessfulPollTime).
//   - The resolve-cache annotations are this target's own, loaded from its
//     state ConfigMap; any on the ImageSet itself (written before state was
//     kept per target) are ignored.
//   - The recollect and force-resync annotations are only present while this
//     target has not handled their current value yet.
//
// Caller must hold m.mu.
func (m *MirrorManager) targetViewLocked(is *mirrorv1alpha1.ImageSet) *mirrorv1alpha1.ImageSet {
	view := is.DeepCopy()

	view.Status = mirrorv1alpha1.ImageSetStatus{}
	ts := is.Status.TargetStatus(m.TargetName)
	if ts != nil {
		view.Status.Conditions = ts.Conditions
		view.Status.TotalImages = ts.TotalImages
		view.Status.MirroredImages = ts.MirroredImages
		view.Status.PendingImages = ts.PendingImages
		view.Status.FailedImages = ts.FailedImages
		view.Status.FailedImageDetails = ts.FailedImageDetails
		view.Status.ObservedGeneration = ts.ObservedGeneration
		view.Status.LastSuccessfulPollTime = ts.LastSuccessfulPollTime
	}

	annotations := make(map[string]string, len(is.Annotations))
	for k, v := range is.Annotations {
		if isResolveCacheKey(k) || k == mirrorv1alpha1.RecollectHonoredAnnotation {
			continue
		}
		annotations[k] = v
	}
	for k, v := range m.catalogDigests[is.Name] {
		annotations[k] = v
	}

	// Once an annotation is gone (the ImageSet controller removes it after
	// every target handled it) the record of having handled it is dropped,
	// so the same value set again later is a new trigger.
	if t, ok := m.triggers[is.Name]; ok {
		if _, set := is.Annotations[mirrorv1alpha1.RecollectAnnotation]; !set {
			t.recollectHandled = ""
		}
		if _, set := is.Annotations[mirrorv1alpha1.ForceResyncAnnotation]; !set {
			t.forceResyncHandled = ""
		}
		m.triggers[is.Name] = t
	}

	// Handled values: the in-memory record wins over the persisted one, so
	// a trigger is not acted on twice while the status write is pending.
	handled := m.triggers[is.Name]
	if ts != nil {
		if handled.recollectHandled == "" {
			handled.recollectHandled = ts.RecollectHandled
		}
		if handled.forceResyncHandled == "" {
			handled.forceResyncHandled = ts.ForceResyncHandled
		}
	}
	if v, ok := annotations[mirrorv1alpha1.RecollectAnnotation]; ok && v == handled.recollectHandled {
		delete(annotations, mirrorv1alpha1.RecollectAnnotation)
	}
	if v, ok := annotations[mirrorv1alpha1.ForceResyncAnnotation]; ok && v == handled.forceResyncHandled {
		delete(annotations, mirrorv1alpha1.ForceResyncAnnotation)
	}
	view.Annotations = annotations
	return view
}

// mayAdoptLegacyState decides whether mt adopts ImageSet isName's legacy
// state ConfigMap ("<imageset>-images", from before state was kept per
// MirrorTarget). Its entries are destinations in the registry of the
// MirrorTarget that wrote them — the ConfigMap's controller — so only that
// one adopts them. Without a controller reference (very old state), the
// oldest MirrorTarget listing the ImageSet does. mtList nil (not listable)
// adopts only by controller reference.
func (m *MirrorManager) mayAdoptLegacyState(mt *mirrorv1alpha1.MirrorTarget, isName string, mtList *mirrorv1alpha1.MirrorTargetList) func(*metav1.OwnerReference) bool {
	return func(controller *metav1.OwnerReference) bool {
		if controller != nil {
			return controller.UID == mt.UID
		}
		if mtList == nil {
			return false
		}
		owner := mirrorv1alpha1.ImageSetOwner(mtList.Items, isName)
		return owner != nil && owner.Name == mt.Name
	}
}

// inRegistry reports whether a destination lies in registry.
func inRegistry(registry string) func(dest string) bool {
	prefix := strings.TrimSuffix(registry, "/") + "/"
	return func(dest string) bool { return strings.HasPrefix(dest, prefix) }
}
