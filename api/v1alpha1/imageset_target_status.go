package v1alpha1

const (
	// ConditionTypeGraphReady is the per-target ImageSet condition reporting
	// whether the Cincinnati graph-data image has been built and pushed.
	ConditionTypeGraphReady = "GraphReady"

	// ReasonEmpty is the Ready condition reason when an ImageSet resolved to
	// no images.
	ReasonEmpty = "Empty"
)

// TargetStatus returns the status entry of MirrorTarget mtName, or nil.
func (s *ImageSetStatus) TargetStatus(mtName string) *ImageSetTargetStatus {
	for i := range s.Targets {
		if s.Targets[i].MirrorTarget == mtName {
			return &s.Targets[i]
		}
	}
	return nil
}

// EnsureTargetStatus returns the status entry of MirrorTarget mtName,
// appending an empty one first if there is none.
func (s *ImageSetStatus) EnsureTargetStatus(mtName string) *ImageSetTargetStatus {
	if ts := s.TargetStatus(mtName); ts != nil {
		return ts
	}
	s.Targets = append(s.Targets, ImageSetTargetStatus{MirrorTarget: mtName})
	return &s.Targets[len(s.Targets)-1]
}
