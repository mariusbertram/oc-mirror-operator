package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ImageSetSpec defines the desired state of ImageSet
type ImageSetSpec struct {
	// Mirror defines the configuration for content types within the imageset.
	// This matches the ImageSetConfiguration of oc-mirror.
	// The ImageSet is associated with a MirrorTarget via the MirrorTarget's
	// spec.imageSets list — the ImageSet itself does not reference a target.
	Mirror Mirror `json:"mirror"`
}

// FailedImageDetail describes a single image that could not be mirrored.
type FailedImageDetail struct {
	// Source is the upstream image reference.
	Source string `json:"source"`
	// Destination is the mirroring target reference.
	Destination string `json:"destination"`
	// Error is the last error message from the mirroring attempt.
	// +optional
	Error string `json:"error,omitempty"`
	// Origin is a human-readable description of which spec entry produced
	// this image (e.g. "registry.../redhat-operator-index:v4.21 [web-terminal]"
	// or "stable-4.14 [amd64]").
	// +optional
	Origin string `json:"origin,omitempty"`
}

// ImageSetTargetStatus is the state of an ImageSet as mirrored by one
// MirrorTarget. An ImageSet may be listed by several MirrorTargets, each
// mirroring it into its own registry; every one of them resolves, mirrors,
// counts and builds catalogs for it independently.
//
// The MirrorTarget's manager owns the image counts, FailedImageDetails,
// ObservedGeneration, LastSuccessfulPollTime, the Ready condition and the
// *Handled/RecollectHonored fields; the operator's ImageSet controller owns
// the CatalogReady condition and the CatalogBuild* fields.
type ImageSetTargetStatus struct {
	// MirrorTarget is the name of the MirrorTarget (same namespace).
	MirrorTarget string `json:"mirrorTarget"`

	// Registry is the MirrorTarget's target registry, for display.
	// +optional
	Registry string `json:"registry,omitempty"`

	// Conditions are this target's Ready and CatalogReady conditions.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// +optional
	TotalImages int `json:"totalImages,omitempty"`
	// +optional
	MirroredImages int `json:"mirroredImages,omitempty"`
	// +optional
	PendingImages int `json:"pendingImages,omitempty"`
	// +optional
	FailedImages int `json:"failedImages,omitempty"`
	// FailedImageDetails is capped at 20 entries.
	// +optional
	FailedImageDetails []FailedImageDetail `json:"failedImageDetails,omitempty"`

	// ObservedGeneration is the ImageSet generation this target last
	// resolved completely.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// LastSuccessfulPollTime is when this target last resolved the upstream
	// content successfully.
	// +optional
	LastSuccessfulPollTime *metav1.Time `json:"lastSuccessfulPollTime,omitempty"`

	// RecollectHandled is the value of the recollect annotation this target
	// last acted on. The annotation is removed once every target has
	// handled its current value.
	// +optional
	RecollectHandled string `json:"recollectHandled,omitempty"`

	// ForceResyncHandled is the value of the force-resync annotation this
	// target last acted on; see RecollectHandled.
	// +optional
	ForceResyncHandled string `json:"forceResyncHandled,omitempty"`

	// RecollectHonored is a unique marker set each time this target finished
	// a recollect; every new value triggers exactly one catalog rebuild.
	// +optional
	RecollectHonored string `json:"recollectHonored,omitempty"`

	// CatalogBuildSig is the build signature (catalogs and package
	// filters) of this target's last catalog build.
	// +optional
	CatalogBuildSig string `json:"catalogBuildSig,omitempty"`

	// CatalogBuildDigests fingerprints the resolved catalog digests this
	// target's catalogs were last built from.
	// +optional
	CatalogBuildDigests string `json:"catalogBuildDigests,omitempty"`

	// CatalogBuildRecollect is the RecollectHonored value last turned into a
	// catalog rebuild.
	// +optional
	CatalogBuildRecollect string `json:"catalogBuildRecollect,omitempty"`

	// CatalogBuildPoll is the LastSuccessfulPollTime last turned into a
	// catalog rebuild.
	// +optional
	CatalogBuildPoll string `json:"catalogBuildPoll,omitempty"`
}

// ImageSetStatus defines the observed state of ImageSet
type ImageSetStatus struct {
	// Conditions represent the latest available observations of an object's
	// state. Ready and CatalogReady summarise all Targets: True only when
	// they are True for every MirrorTarget that lists the ImageSet.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Targets holds the state per MirrorTarget that lists this ImageSet in
	// spec.imageSets. The image counts, ObservedGeneration and
	// LastSuccessfulPollTime below summarise these entries.
	// +listType=map
	// +listMapKey=mirrorTarget
	// +optional
	Targets []ImageSetTargetStatus `json:"targets,omitempty"`

	// TotalImages is the total number of images to be mirrored, summed over
	// all Targets.
	// +optional
	TotalImages int `json:"totalImages,omitempty"`

	// MirroredImages is the number of images successfully mirrored.
	// +optional
	MirroredImages int `json:"mirroredImages,omitempty"`

	// PendingImages is the number of images waiting to be mirrored or in progress.
	// +optional
	PendingImages int `json:"pendingImages,omitempty"`

	// FailedImages is the number of images that failed mirroring (exhausted retries).
	// +optional
	FailedImages int `json:"failedImages,omitempty"`

	// FailedImageDetails lists the images that failed mirroring with their error
	// and the spec entry that referenced them. Capped at 20 entries to bound
	// status size; the FailedImages counter always reflects the full count.
	// +optional
	FailedImageDetails []FailedImageDetail `json:"failedImageDetails,omitempty"`

	// ObservedGeneration is the oldest generation of the ImageSet that every
	// target has resolved.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// LastSuccessfulPollTime is the oldest LastSuccessfulPollTime among the
	// Targets.
	// +optional
	LastSuccessfulPollTime *metav1.Time `json:"lastSuccessfulPollTime,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// ImageSet is the Schema for the imagesets API
type ImageSet struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ImageSetSpec   `json:"spec,omitempty"`
	Status ImageSetStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ImageSetList contains a list of ImageSet
type ImageSetList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ImageSet `json:"items"`
}
