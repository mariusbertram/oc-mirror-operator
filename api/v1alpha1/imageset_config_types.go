package v1alpha1

import corev1 "k8s.io/api/core/v1"

// PlatformType defines the content type for platforms
// +kubebuilder:validation:Enum=ocp;okd
type PlatformType string

const (
	TypeOCP PlatformType = "ocp"
	TypeOKD PlatformType = "okd"
)

// Mirror defines the configuration for content types within the imageset.
type Mirror struct {
	// Platform defines the configuration for OpenShift and OKD platform types.
	// +optional
	Platform Platform `json:"platform,omitempty,omitzero"`
	// Operators defines the configuration for Operator content types.
	// +optional
	Operators []Operator `json:"operators,omitempty"`
	// AdditionalImages defines the configuration for a list
	// of individual image content types.
	// +optional
	AdditionalImages []AdditionalImage `json:"additionalImages,omitempty"`
	// Helm define the configuration for Helm content types.
	// +optional
	Helm Helm `json:"helm,omitempty,omitzero"`
	// BlockedImages define a list of images that will be blocked
	// from the mirroring process if they exist in other content
	// types in the configuration.
	// +optional
	BlockedImages []BlockedImage `json:"blockedImages,omitempty"`
	// Samples defines the configuration for Sample content types.
	// This is currently not implemented.
	// +optional
	Samples []SampleImage `json:"samples,omitempty"`
	// RequireSignedImages requires every image mirrored for this ImageSet —
	// release components, operator bundles, additional images, and Helm
	// images alike — to carry a cosign signature. This is a presence/shape
	// check: it confirms a well-formed cosign signature exists for the
	// image's digest (and, when the signature embeds a certificate via the
	// keyless/Fulcio flow, that the signature cryptographically matches that
	// embedded certificate's key), but does not verify the image was signed
	// by any particular trusted key or identity. Unlike
	// ReleaseChannel.SkipSignatureVerification (checked once against the
	// source before mirroring) and Operator.SignatureVerification (checked
	// once against a specific public key), this is checked against the mirrored
	// destination after every copy; until it passes, the image does not count
	// as mirrored. Release payload tags and Helm chart archives are exempt. Use Operator.SignatureVerification instead when a
	// specific trusted public key must be enforced.
	// +optional
	RequireSignedImages bool `json:"requireSignedImages,omitempty"`
	// Architectures limits multi-architecture images to these CPU
	// architectures: of each manifest list only the per-architecture images
	// listed here are copied. The manifest list itself is pushed unchanged,
	// so its digest — the one bundles and IDMS/ITMS refer to — is preserved,
	// and the destination holds a sparse manifest list; the destination
	// registry must accept those (Quay: FEATURE_SPARSE_INDEX). Empty (the
	// default) copies all architectures. Single-architecture images are
	// always copied. Applies to every image of this ImageSet; for an image
	// shared by several ImageSets the union of their lists is copied (all
	// architectures if any of them sets none). Release payloads are selected
	// by platform.architectures; this only narrows what is copied of each
	// image. Changing the list later reconciles images already mirrored
	// while they stay usable: added architectures are copied, and removed
	// ones are deleted at the destination when the MirrorTarget has
	// cleanup-policy=Delete. Honored by MirrorTarget mirroring, not by
	// MirrorExport.
	// +optional
	// +listType=set
	// +kubebuilder:validation:items:Enum=amd64;arm64;ppc64le;s390x;arm;"386";riscv64
	Architectures []string `json:"architectures,omitempty"`
	// SkipMissingArchitectures mirrors multi-architecture images whose
	// manifest list references per-architecture images that do not exist at
	// the source registry (a broken upstream index, e.g. an s390x entry that
	// was never pushed and makes the copy fail with 404). The architectures
	// that exist are copied; as with Architectures the manifest list is pushed
	// unchanged (digest preserved) and the destination registry must accept
	// sparse manifest lists. Images whose children all exist are mirrored as
	// usual. Combines with Architectures. Applies to every image of this
	// ImageSet; for an image shared by several ImageSets it applies if any of
	// them sets it. Honored by MirrorTarget mirroring, not by MirrorExport.
	// +optional
	SkipMissingArchitectures bool `json:"skipMissingArchitectures,omitempty"`
}

// Platform defines the configuration for OpenShift and OKD platform types.
type Platform struct {
	// Graph defines whether Cincinnati graph data will
	// downloaded and publish
	// +optional
	Graph bool `json:"graph,omitempty"`
	// Channels defines the configuration for individual
	// OCP and OKD channels
	// +optional
	Channels []ReleaseChannel `json:"channels,omitempty"`
	// Architectures defines one or more architectures
	// to mirror for the release image. This is defined at the
	// platform level to enable cross-channel upgrades.
	// +optional
	Architectures []string `json:"architectures,omitempty"`
	// This new field will allow the diskToMirror functionality
	// to copy from a release location on disk
	// +optional
	Release string `json:"release,omitempty"`
	// The kubeVirtContainer flag when set to true (default false)
	// will be used to extract the kubeVirtContainer image
	// from the release payload file 0000_50_installer_coreos-bootimages
	// +optional
	KubeVirtContainer bool `json:"kubeVirtContainer,omitempty"`
}

// IsZero treats empty collections like nil for optional platform configuration.
func (p Platform) IsZero() bool {
	return !p.Graph && len(p.Channels) == 0 && len(p.Architectures) == 0 &&
		p.Release == "" && !p.KubeVirtContainer
}

// ReleaseChannel defines the configuration for individual
// OCP and OKD channels
type ReleaseChannel struct {
	Name string `json:"name"`
	// Type of the platform in the context of this tool.
	// OCP is the default.
	// +optional
	// +kubebuilder:default=ocp
	Type PlatformType `json:"type,omitempty"`
	// MinVersion is minimum version in the
	// release channel to mirror
	// +optional
	MinVersion string `json:"minVersion,omitempty"`
	// MaxVersion is maximum version in the
	// release channel to mirror
	// +optional
	MaxVersion string `json:"maxVersion,omitempty"`
	// ShortestPath mode calculates the shortest path
	// between the min and mav version
	// +optional
	ShortestPath bool `json:"shortestPath,omitempty"`
	// Full mode set the MinVersion to the
	// first release in the channel and the MaxVersion
	// to the last release in the channel.
	// +optional
	Full bool `json:"full,omitempty"`
	// SkipSignatureVerification disables cryptographic verification of the
	// release payload's GPG signature against the embedded Red Hat release
	// signing keys before mirroring. Verification is enabled by default;
	// only disable this for test environments mirroring unpublished or
	// unsigned release payloads (e.g. CI/nightly builds without a matching
	// trusted key). Release nodes whose signature cannot be downloaded or
	// fails verification are skipped (not mirrored) unless this is set.
	// Signature lookup only queries the official Red Hat release mirror, so
	// this must be set to true for Type: okd channels and any OCP channel
	// mirroring unpublished CI/nightly payloads.
	// +optional
	SkipSignatureVerification bool `json:"skipSignatureVerification,omitempty"`
}

// Operator defines the configuration for operator catalog mirroring.
type Operator struct {
	// CatalogSource configures the OLM Classic consumer manifest for this catalog.
	// +optional
	CatalogSource *CatalogSourceOptions `json:"catalogSource,omitempty"`
	// IncludeConfig defines specific operator packages to include.
	// +optional
	IncludeConfig `json:",inline"`
	// Catalog image to mirror.
	Catalog string `json:"catalog"`
	// TargetCatalog replaces TargetName and allows for specifying the exact URL of the target catalog.
	// +optional
	TargetCatalog string `json:"targetCatalog,omitempty"`
	// TargetTag is the tag the catalog image will be built with.
	// +optional
	TargetTag string `json:"targetTag,omitempty"`
	// Full defines whether all packages within the catalog will be mirrored.
	// +optional
	Full bool `json:"full,omitempty"`
	// SkipDependencies will not include dependencies if true.
	// +optional
	SkipDependencies bool `json:"skipDependencies,omitempty"`
	// SignatureVerification, when set, requires the catalog image to carry a
	// valid cosign/sigstore signature verifiable against the referenced
	// public key before it is resolved. Unlike OpenShift release payloads
	// (which are always verified against embedded Red Hat keys), there is no
	// single trusted signer for third-party operator catalogs, so
	// verification here is opt-in and the key is supplied per-catalog.
	// Unset (the default) means no verification is performed, matching
	// pre-existing behavior.
	// +optional
	SignatureVerification *CosignVerification `json:"signatureVerification,omitempty"`
}

// CatalogSourceOptions controls how OLM Classic serves the mirrored catalog.
type CatalogSourceOptions struct {
	// PollIntervalMinutes is the positive polling interval in minutes. Defaults to 10.
	// +kubebuilder:validation:Minimum=1
	// +optional
	PollIntervalMinutes *int32 `json:"pollIntervalMinutes,omitempty"`
	// SecurityContextConfig selects the security mode for the OLM catalog pod.
	// +kubebuilder:validation:Enum=legacy;restricted
	// +optional
	SecurityContextConfig string `json:"securityContextConfig,omitempty"`
}

// CosignVerification defines cosign/sigstore public-key signature
// verification for a container image.
type CosignVerification struct {
	// PublicKeySecretRef references a key within a Secret, in the same
	// namespace as the ImageSet, whose value is a PEM-encoded cosign public
	// key used to verify the image's signature.
	PublicKeySecretRef corev1.SecretKeySelector `json:"publicKeySecretRef"`
}

// IncludeConfig defines a list of packages for
// operator version selection.
type IncludeConfig struct {
	// Packages to include.
	// +optional
	Packages []IncludePackage `json:"packages,omitempty"`
}

// IncludePackage contains a name (required) and channels and/or versions (optional).
// +kubebuilder:validation:XValidation:rule="!has(self.bundles) || size(self.bundles) == 0 || ((!has(self.channels) || size(self.channels) == 0) && (!has(self.minVersion) || size(self.minVersion) == 0) && (!has(self.maxVersion) || size(self.maxVersion) == 0) && (!has(self.previousVersions) || self.previousVersions == 0))",message="bundles cannot be combined with channels, minVersion, maxVersion or previousVersions"
type IncludePackage struct {
	// Name of package.
	Name string `json:"name"`
	// Channels to include.
	// +optional
	Channels []IncludeChannel `json:"channels,omitempty"`
	// +optional
	DefaultChannel string `json:"defaultChannel,omitempty"`
	// PreviousVersions is the number of older versions (before the channel
	// head) to include per channel when no explicit channels or version
	// ranges are specified (heads-only mode). Defaults to 0 (head only).
	// +optional
	// +kubebuilder:default=0
	PreviousVersions int `json:"previousVersions,omitempty"`

	// +optional
	IncludeBundle `json:",inline"`

	// Bundles selects individual bundles of the package by name (e.g.
	// "web-terminal.v1.11.0"). Only these bundles are mirrored (plus their
	// dependencies), and the filtered catalog contains them in every channel
	// they belong to. Cannot be combined with channels, minVersion,
	// maxVersion or previousVersions.
	// +optional
	// +listType=map
	// +listMapKey=name
	Bundles []SelectedBundle `json:"bundles,omitempty"`
}

// SelectedBundle names a single bundle of an operator package.
type SelectedBundle struct {
	// Name of the bundle as listed in the catalog (olm.bundle name).
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// IncludeChannel contains a name (required) and versions (optional).
type IncludeChannel struct {
	// Name of channel.
	Name string `json:"name"`

	// +optional
	IncludeBundle `json:",inline"`
}

// IncludeBundle contains a name (required) and versions (optional).
type IncludeBundle struct {
	// MinVersion to include.
	// +optional
	MinVersion string `json:"minVersion,omitempty"`
	// MaxVersion to include.
	// +optional
	MaxVersion string `json:"maxVersion,omitempty"`
}

// AdditionalImage contains image pull information for additional images.
type AdditionalImage struct {
	// Name of the image.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// TargetRepo replaces the repository path.
	// +optional
	TargetRepo string `json:"targetRepo,omitempty"`
	// TargetTag is the tag the image will be mirrored with.
	// +optional
	TargetTag string `json:"targetTag,omitempty"`
}

// BlockedImage contains image information used for excluding images.
type BlockedImage struct {
	// MatchMode defaults to Literal. Regex matches the complete source reference as recorded by the resolver using Go regular expression syntax.
	// +kubebuilder:validation:Enum=Literal;Regex
	// +optional
	MatchMode string `json:"matchMode,omitempty"`
	Name      string `json:"name"`
}

// SampleImage defines the configuration for Sample content types.
type SampleImage struct {
	Name string `json:"name"`
}

// Helm defines the configuration for Helm chart download and image mirroring.
type Helm struct {
	// Repositories are the Helm repositories containing the charts.
	// +optional
	Repositories []Repository `json:"repositories,omitempty"`
	// Local is the configuration for locally stored helm charts.
	// +optional
	Local []Chart `json:"local,omitempty"`
}

// IsZero treats empty collections like nil for optional Helm configuration.
func (h Helm) IsZero() bool {
	return len(h.Repositories) == 0 && len(h.Local) == 0
}

// Repository defines the configuration for a Helm repository.
type Repository struct {
	// URL is the url of the Helm repository.
	URL string `json:"url"`
	// Name is the name of the Helm repository.
	Name string `json:"name"`
	// Charts is a list of charts to pull from the repo.
	Charts []Chart `json:"charts"`
}

// Chart is the information an individual Helm chart.
type Chart struct {
	// Name is the chart name.
	Name string `json:"name"`
	// Version is the chart version.
	// +optional
	Version string `json:"version,omitempty"`
	// Path defines the path on disk where the chart is stored.
	// +optional
	Path string `json:"path,omitempty"`
	// ImagePaths are custom JSON paths for images location.
	// +optional
	ImagePaths []string `json:"imagePaths,omitempty"`
}
