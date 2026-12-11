package resources

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/imagestate"
)

const (
	// UpdateServiceAPIVersion is the OpenShift Update Service (OSUS) CRD API version.
	UpdateServiceAPIVersion = "updateservice.operator.openshift.io/v1"
	// UpdateServiceKind is the OpenShift Update Service CR kind.
	UpdateServiceKind = "UpdateService"
	// DefaultUpdateServiceName matches the oc-mirror v2 UpdateService CR name.
	DefaultUpdateServiceName = "update-service-oc-mirror"
	// DefaultUpdateServiceReplicas is the standard HA replica count for OSUS.
	DefaultUpdateServiceReplicas = 2
	// UpdateServiceResourceKey is the ConfigMap data key and artifact filename
	// for the rendered UpdateService manifest.
	UpdateServiceResourceKey = "update-service.yaml"
	// UpdateServiceDiagnosticAnnotation records why update-service.yaml was
	// not emitted when platform.graph is enabled (for example, when release
	// payload destinations are absent or span multiple repositories).
	UpdateServiceDiagnosticAnnotation = "mirror.openshift.io/update-service-diagnostic"
)

var (
	// ErrMissingGraphDataImage indicates spec.graphDataImage is empty.
	ErrMissingGraphDataImage = errors.New("missing graphDataImage")
	// ErrNoReleaseRepository indicates no resolved release payload repository
	// was found in the image state or export plan.
	ErrNoReleaseRepository = errors.New("no resolved release payload repository found")
	// ErrAmbiguousReleaseRepository indicates resolved release payload
	// destinations span more than one repository, so spec.releases cannot be
	// derived without guessing.
	ErrAmbiguousReleaseRepository = errors.New("ambiguous release payload repositories")
)

// UpdateServiceSpec holds the resolved inputs required to render an OpenShift
// Update Service (OSUS) UpdateService custom resource manifest.
type UpdateServiceSpec struct {
	// Name is metadata.name. Defaults to DefaultUpdateServiceName when empty.
	Name string
	// Namespace is an optional metadata.namespace. Omitted when empty so users
	// can apply the manifest into whichever namespace hosts the OSUS operator.
	Namespace string
	// Replicas is spec.replicas. Defaults to DefaultUpdateServiceReplicas (2)
	// when <= 0.
	Replicas int
	// Releases is spec.releases — the mirrored release payload repository
	// without tag or digest (e.g. "registry.example.com/mirror/openshift/release-images").
	Releases string
	// GraphDataImage is spec.graphDataImage — the mirrored Cincinnati
	// graph-data image reference (e.g. "registry.example.com/mirror/openshift/graph-image:latest").
	GraphDataImage string
}

type updateServiceManifest struct {
	APIVersion string                `json:"apiVersion"`
	Kind       string                `json:"kind"`
	Metadata   updateServiceMetadata `json:"metadata"`
	Spec       updateServiceSpecYAML `json:"spec"`
}

type updateServiceMetadata struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace,omitempty"`
}

type updateServiceSpecYAML struct {
	GraphDataImage string `json:"graphDataImage"`
	Releases       string `json:"releases"`
	Replicas       int    `json:"replicas"`
}

// GenerateUpdateService renders a deterministic UpdateService YAML manifest
// from explicit resolved inputs. It does not apply the resource to any cluster.
func GenerateUpdateService(spec UpdateServiceSpec) ([]byte, error) {
	graphDataImage := normalizeImageRef(spec.GraphDataImage)
	if graphDataImage == "" {
		return nil, fmt.Errorf("cannot generate UpdateService: %w", ErrMissingGraphDataImage)
	}

	releases := normalizeImageRepo(repoOnly(spec.Releases))
	if releases == "" {
		return nil, fmt.Errorf("cannot generate UpdateService: %w", ErrNoReleaseRepository)
	}

	name := strings.TrimSpace(spec.Name)
	if name == "" {
		name = DefaultUpdateServiceName
	}

	replicas := spec.Replicas
	if replicas <= 0 {
		replicas = DefaultUpdateServiceReplicas
	}

	manifest := updateServiceManifest{
		APIVersion: UpdateServiceAPIVersion,
		Kind:       UpdateServiceKind,
		Metadata: updateServiceMetadata{
			Name:      name,
			Namespace: strings.TrimSpace(spec.Namespace),
		},
		Spec: updateServiceSpecYAML{
			GraphDataImage: graphDataImage,
			Releases:       releases,
			Replicas:       replicas,
		},
	}

	return yaml.Marshal(manifest)
}

// GenerateUpdateServiceFromState derives spec.releases strictly from the
// resolved release payload destinations in state and renders a deterministic
// UpdateService YAML pointing at graphDataImage.
//
// It never guesses when graphDataImage is empty or when release payload
// destinations are absent or span multiple repositories — in those cases it
// returns a descriptive diagnostic error wrapping ErrMissingGraphDataImage,
// ErrNoReleaseRepository, or ErrAmbiguousReleaseRepository.
func GenerateUpdateServiceFromState(name, graphDataImage string, state imagestate.ImageState) ([]byte, error) {
	graphDataImage = normalizeImageRef(graphDataImage)
	if graphDataImage == "" {
		return nil, fmt.Errorf("cannot generate UpdateService: %w", ErrMissingGraphDataImage)
	}

	releasesRepo, err := ResolveReleaseRepository(state)
	if err != nil {
		return nil, err
	}

	return GenerateUpdateService(UpdateServiceSpec{
		Name:           name,
		Releases:       releasesRepo,
		GraphDataImage: graphDataImage,
	})
}

// ResolveReleaseRepository derives the single mirrored release payload
// repository (e.g. "registry.example.com/mirror/openshift/release-images")
// from resolved destinations in state.
//
// Only release payload entries contribute — extracted release component images
// (openshift/release), operator images, additional images, and Helm entries
// are ignored. If zero or more than one distinct release payload repositories
// are present, a descriptive diagnostic error is returned.
func ResolveReleaseRepository(state imagestate.ImageState) (string, error) {
	repos := make(map[string]struct{})
	for dest, entry := range state {
		if !isReleasePayloadEntry(dest, entry) {
			continue
		}
		repo := normalizeImageRepo(repoOnly(dest))
		if repo == "" {
			continue
		}
		repos[repo] = struct{}{}
	}

	if len(repos) == 0 {
		return "", fmt.Errorf("cannot generate UpdateService: %w", ErrNoReleaseRepository)
	}

	sorted := make([]string, 0, len(repos))
	for r := range repos {
		sorted = append(sorted, r)
	}
	sort.Strings(sorted)

	if len(sorted) > 1 {
		return "", fmt.Errorf("cannot generate UpdateService: %w: %s",
			ErrAmbiguousReleaseRepository, strings.Join(sorted, ", "))
	}
	return sorted[0], nil
}

// isReleasePayloadEntry reports whether a destination entry in state
// represents a mirrored release payload image (as opposed to a release
// component image or non-release image).
func isReleasePayloadEntry(dest string, entry *imagestate.ImageEntry) bool {
	if entry == nil || entry.Origin != imagestate.OriginRelease {
		return false
	}
	destRepo := normalizeImageRepo(repoOnly(dest))
	if destRepo == "" {
		return false
	}
	if destRepo == "openshift/release-images" || strings.HasSuffix(destRepo, "/openshift/release-images") ||
		destRepo == "openshift-release-images" || strings.HasSuffix(destRepo, "/openshift-release-images") {
		return true
	}
	// Extracted release component and KubeVirt images live under openshift/release
	// (or collapsed openshift-release), never in the release payload repository.
	if destRepo == "openshift/release" || strings.HasSuffix(destRepo, "/openshift/release") ||
		destRepo == "openshift-release" || strings.HasSuffix(destRepo, "/openshift-release") {
		return false
	}
	// Also recognize explicit upstream OCP/OKD release payload sources if a
	// custom destination repository path was used, so ambiguous release repos
	// are surfaced rather than silently dropped.
	srcRepo := normalizeImageRepo(repoOnly(entry.Source))
	return strings.HasSuffix(srcRepo, "/ocp-release") ||
		strings.HasSuffix(srcRepo, "/okd") ||
		strings.HasSuffix(srcRepo, "/scos-release")
}

// normalizeImageRef trims whitespace and collapses duplicate path slashes
// while preserving registry host, port, path prefixes, and tag/digest suffixes.
func normalizeImageRef(ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	repo, suffix := splitImageRef(ref)
	repo = normalizeImageRepo(repo)
	if repo == "" {
		return ""
	}
	return repo + suffix
}

// normalizeImageRepo trims whitespace and trailing slashes and collapses
// repeated slashes within a repository reference (e.g. "reg:5000/a//b/" →
// "reg:5000/a/b").
func normalizeImageRepo(repo string) string {
	repo = strings.TrimSpace(repo)
	for strings.Contains(repo, "//") {
		repo = strings.ReplaceAll(repo, "//", "/")
	}
	return strings.Trim(repo, "/")
}
