package v1alpha1

import "slices"

// ImageSetOwner returns the MirrorTarget that owns the ImageSet isName among
// targets, or nil when none of them lists it in spec.imageSets.
//
// The owner is the oldest MirrorTarget (by creationTimestamp, then by name,
// since creationTimestamp only has second granularity). Several MirrorTargets
// may mirror the same ImageSet, each with its own state; ownership only
// decides which of them adopts per-ImageSet state written before state was
// kept per MirrorTarget and that carries no controller reference.
//
// Only MirrorTargets in the ImageSet's namespace may be passed in.
func ImageSetOwner(targets []MirrorTarget, isName string) *MirrorTarget {
	var owner *MirrorTarget
	for i := range targets {
		mt := &targets[i]
		if !slices.Contains(mt.Spec.ImageSets, isName) {
			continue
		}
		if owner == nil || ownsBefore(mt, owner) {
			owner = mt
		}
	}
	return owner
}

// ownsBefore reports whether a takes precedence over b as ImageSet owner.
func ownsBefore(a, b *MirrorTarget) bool {
	at, bt := a.CreationTimestamp.Time, b.CreationTimestamp.Time
	if !at.Equal(bt) {
		return at.Before(bt)
	}
	return a.Name < b.Name
}
