package mirror

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/mariusbertram/oc-mirror-operator/pkg/oclog"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/catalog"
	mirrorclient "github.com/mariusbertram/oc-mirror-operator/pkg/mirror/client"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/destpath"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/helm"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/release"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/state"
)

// TargetImage defines a source and destination for mirroring
type TargetImage struct {
	Source      string
	Destination string
	State       string
	// UnconstrainedRepo is the destination repository path before
	// MaxNestedPaths collapsing (equal to Destination's repo when
	// MaxNestedPaths is 0). Used to detect repository collisions before copying.
	UnconstrainedRepo string
	// BundleRef is a human-readable string listing the OLM bundle(s) that
	// reference this image (e.g. "myoperator.v1.2.0, myoperator.v1.1.0").
	// Set only for images collected from operator catalogs; empty otherwise.
	BundleRef string
	// IsBundleImage is true when this image is itself an operator bundle's
	// own container image (as opposed to one of its related/operand
	// images). Only meaningful for images collected from operator
	// catalogs; false otherwise. Used to mirror bundle images ahead of
	// related images so OLM has something installable sooner.
	IsBundleImage bool
}

// Collector gathers the list of target images from an ImageSet configuration
type Collector struct {
	client          *mirrorclient.MirrorClient
	releaseResolver *release.ReleaseResolver
	catalogResolver *catalog.CatalogResolver
	helmResolver    *helm.Resolver
}

func NewCollector(client *mirrorclient.MirrorClient) *Collector {
	return &Collector{
		client:          client,
		releaseResolver: release.New(client),
		catalogResolver: catalog.New(client),
		helmResolver:    helm.NewWithOCI(ociClientOrNil(client)),
	}
}

// ociClientOrNil returns client as a helm.OCIClient, or a nil interface for a
// nil client (a typed nil would make the helm resolver call methods on it).
func ociClientOrNil(client *mirrorclient.MirrorClient) helm.OCIClient {
	if client == nil {
		return nil
	}
	return client
}

// CollectTargetImages parses the ImageSet configuration and returns the list
// of images to mirror. It is a thin convenience wrapper that runs all three
// origin-scoped collectors (releases, operators, additional) and concatenates
// their results, used primarily by tests and the catalog-builder one-shot.
//
// In the production reconcile path the manager calls the per-origin methods
// directly so it can attach the correct ImageOrigin to each resulting entry
// when writing imagestate.
func (c *Collector) CollectTargetImages(ctx context.Context, spec *mirrorv1alpha1.ImageSetSpec, target *mirrorv1alpha1.MirrorTarget, meta *state.Metadata) ([]TargetImage, error) {
	policy := PolicyForTarget(target)
	if err := policy.Validate(); err != nil {
		return nil, err
	}
	matches, err := CompileBlockedImages(spec.Mirror.BlockedImages)
	if err != nil {
		return nil, err
	}
	var results []TargetImage

	rel, err := c.CollectReleases(ctx, spec, target, meta)
	if err != nil {
		return nil, err
	}
	results = append(results, rel...)

	op, err := c.CollectOperators(ctx, spec, target, meta)
	if err != nil {
		return nil, err
	}
	results = append(results, op...)

	add, err := c.CollectAdditional(ctx, spec, target, meta)
	if err != nil {
		return nil, err
	}
	results = append(results, add...)

	helmImages, err := c.CollectHelm(ctx, spec, target, meta)
	if err != nil {
		return nil, err
	}
	results = append(results, helmImages...)

	filtered := excludeImages(results, matches)
	if err := ValidatePlan(policy, spec, filtered); err != nil {
		return nil, err
	}
	return filtered, nil
}

// BlockImages removes any entry whose Source matches a configured
// spec.mirror.blockedImages name, regardless of which content type (release,
// operator, additional image) produced it. See ImageBlocked for the matching
// rules (registry-agnostic path, with optional tag/digest narrowing).
func BlockImages(images []TargetImage, blocked []mirrorv1alpha1.BlockedImage) ([]TargetImage, error) {
	matches, err := CompileBlockedImages(blocked)
	if err != nil {
		return nil, err
	}
	return excludeImages(images, matches), nil
}

func excludeImages(images []TargetImage, matches func(string) bool) []TargetImage {
	if matches == nil {
		return images
	}
	filtered := make([]TargetImage, 0, len(images))
	for _, img := range images {
		if !matches(img.Source) {
			filtered = append(filtered, img)
		}
	}
	return filtered
}

// CompileBlockedImages validates rules once per plan. A nil matcher means no exclusions.
func CompileBlockedImages(rules []mirrorv1alpha1.BlockedImage) (func(string) bool, error) {
	if len(rules) == 0 {
		return nil, nil
	}
	var literals []string
	var patterns []*regexp.Regexp
	for i, rule := range rules {
		switch rule.MatchMode {
		case "", "Literal":
			literals = append(literals, rule.Name)
		case "Regex":
			if rule.Name == "" {
				return nil, fmt.Errorf("blockedImages[%d]: empty Regex", i)
			}
			re, err := regexp.Compile(rule.Name)
			if err != nil {
				return nil, fmt.Errorf("blockedImages[%d]: %w", i, err)
			}
			patterns = append(patterns, re)
		default:
			return nil, fmt.Errorf("blockedImages[%d]: unknown matchMode %q", i, rule.MatchMode)
		}
	}
	return func(source string) bool {
		for _, name := range literals {
			if ImageBlocked(source, name) {
				return true
			}
		}
		for _, re := range patterns {
			if re.MatchString(source) {
				return true
			}
		}
		return false
	}, nil
}

// ImageBlocked reports whether source matches the blockedName pattern from
// spec.mirror.blockedImages. Matching always starts with the
// registry-agnostic repository path (see ImageNamePath); if blockedName also
// specifies a tag or digest, source must match that exact tag/digest too —
// otherwise (a bare repository name) the pattern blocks every tag/digest of
// that repository.
//
//	blockedName: "foo/bar"                    → blocks every tag/digest of foo/bar
//	blockedName: "foo/bar:v1"                  → blocks only foo/bar:v1
//	blockedName: "foo/bar@sha256:abc"          → blocks only that digest
func ImageBlocked(source, blockedName string) bool {
	sPath, sTag, sDigest := splitImageRef(source)
	bPath, bTag, bDigest := splitImageRef(blockedName)
	if sPath != bPath {
		return false
	}
	switch {
	case bDigest != "":
		return sDigest == bDigest
	case bTag != "":
		return sTag == bTag
	default:
		return true
	}
}

// splitImageRef splits an image reference into its registry-agnostic
// repository path, and a trailing tag and/or digest if present.
func splitImageRef(img string) (path, tag, digest string) {
	ref := img
	if i := strings.Index(ref, "@"); i >= 0 {
		digest = ref[i+1:]
		ref = ref[:i]
	}
	if i := strings.LastIndex(ref, ":"); i >= 0 && !strings.Contains(ref[i+1:], "/") {
		tag = ref[i+1:]
		ref = ref[:i]
	}
	path = ref
	parts := strings.SplitN(path, "/", 2)
	if len(parts) > 1 && (strings.Contains(parts[0], ".") || strings.Contains(parts[0], ":")) {
		path = parts[1]
	}
	return path, tag, digest
}

// CollectReleases resolves all OCP/OKD release payloads referenced via
// spec.Mirror.Platform.Channels (including any intermediate bridge releases
// required for explicit cross-major upgrades such as 4.x to 5.x) and returns
// each payload + its ~190 extracted component images, plus optional KubeVirt
// container-disk images.
//
// All emitted TargetImages carry no Origin (caller-set; manager tags them
// OriginRelease before persisting to imagestate).
func (c *Collector) CollectReleases(ctx context.Context, spec *mirrorv1alpha1.ImageSetSpec, target *mirrorv1alpha1.MirrorTarget, meta *state.Metadata) ([]TargetImage, error) {
	results, _, err := c.CollectReleasesWithWarnings(ctx, spec, target, meta)
	return results, err
}

// CollectReleasesWithWarnings resolves all configured release channels per
// architecture, appends any missing intermediate cross-major bridge releases
// once per architecture, and returns both the collected TargetImages and any
// cross-major NoUpgradePath warnings.
func (c *Collector) CollectReleasesWithWarnings(ctx context.Context, spec *mirrorv1alpha1.ImageSetSpec, target *mirrorv1alpha1.MirrorTarget, _ *state.Metadata) ([]TargetImage, []release.CrossMajorWarning, error) {
	if err := PolicyForTarget(target).Validate(); err != nil {
		return nil, nil, err
	}
	arches := ReleaseArchitectures(spec)
	resolutionsByArch := make(map[string][]release.ChannelResolution, len(arches))
	seenVersionArch := make(map[string]bool)
	seenKubeVirtVersion := make(map[string]bool)

	var results []TargetImage
	for _, rel := range spec.Mirror.Platform.Channels {
		nodesByArch := make(map[string][]release.Node, len(arches))
		graphsByArch := make(map[string]*release.Graph, len(arches))
		var resolveErr error
		for _, arch := range arches {
			nodes, g, err := c.ResolveReleasePayloadNodesWithGraph(ctx, rel, arch)
			if err != nil {
				resolveErr = fmt.Errorf("resolve release %s (%s): %w", rel.Name, arch, err)
				break
			}
			nodesByArch[arch] = nodes
			graphsByArch[arch] = g
		}
		if resolveErr != nil {
			oclog.Printf("Warning: collect channel %s: %v\n", rel.Name, resolveErr)
			continue
		}
		for _, arch := range arches {
			resolutionsByArch[arch] = append(resolutionsByArch[arch], release.ChannelResolution{
				Channel: ReleaseChannelSpec(rel),
				Nodes:   nodesByArch[arch],
				Graph:   graphsByArch[arch],
			})
		}
		chImgs, err := c.collectReleasesForNodesDedup(ctx, spec, target, nodesByArch, seenVersionArch, seenKubeVirtVersion)
		if err != nil {
			return nil, nil, err
		}
		results = append(results, chImgs...)
	}

	var warnings []release.CrossMajorWarning
	if len(spec.Mirror.Platform.Channels) > 1 {
		bridgeNodesByArch := make(map[string][]release.Node, len(arches))
		for _, arch := range arches {
			plan := release.ResolveCrossMajorForArch(arch, resolutionsByArch[arch])
			if plan == nil {
				continue
			}
			if plan.Warning != nil {
				oclog.Printf("Warning: %s\n", plan.Warning.Message)
				warnings = append(warnings, *plan.Warning)
			}
			if len(plan.BridgeNodes) > 0 {
				bridgeNodesByArch[arch] = plan.BridgeNodes
			}
		}
		if len(bridgeNodesByArch) > 0 {
			bridgeImgs, err := c.collectReleasesForNodesDedup(ctx, spec, target, bridgeNodesByArch, seenVersionArch, seenKubeVirtVersion)
			if err != nil {
				return nil, nil, err
			}
			results = append(results, bridgeImgs...)
		}
	}

	return results, warnings, nil
}

// ReleaseChannelSpec converts an API ReleaseChannel to the release package's
// ChannelSpec used by cross-major bridge resolution.
func ReleaseChannelSpec(rel mirrorv1alpha1.ReleaseChannel) release.ChannelSpec {
	return release.ChannelSpec{
		Name:         rel.Name,
		MinVersion:   rel.MinVersion,
		MaxVersion:   rel.MaxVersion,
		Full:         rel.Full,
		ShortestPath: rel.ShortestPath,
		PlatformType: string(rel.Type),
	}
}

// ResolveReleasePayloadNodesWithGraph resolves the Cincinnati graph of the
// given channel for a single architecture and returns both the matched nodes
// and the raw fetched graph so callers can reuse it for cross-major resolution.
func (c *Collector) ResolveReleasePayloadNodesWithGraph(ctx context.Context, rel mirrorv1alpha1.ReleaseChannel, arch string) ([]release.Node, *release.Graph, error) {
	if arch == "" {
		arch = "amd64"
	}
	return c.releaseResolver.ResolveReleaseNodesWithGraph(ctx, rel.Name, rel.MinVersion, rel.MaxVersion, []string{arch}, rel.Full, rel.ShortestPath, string(rel.Type))
}

// ResolveReleasePayloadNodes resolves the Cincinnati graph of the given
// channel for a single architecture (the graph, and so every payload digest,
// is per architecture) and returns the matched Nodes (Version + Image). The
// caller can use the returned Node.Version for per-version destination
// tagging and NodeImages() for signature computation.
func (c *Collector) ResolveReleasePayloadNodes(ctx context.Context, rel mirrorv1alpha1.ReleaseChannel, arch string) ([]release.Node, error) {
	nodes, _, err := c.ResolveReleasePayloadNodesWithGraph(ctx, rel, arch)
	return nodes, err
}

// ReleaseArchitectures returns spec's release architectures, defaulting to
// amd64.
func ReleaseArchitectures(spec *mirrorv1alpha1.ImageSetSpec) []string {
	if len(spec.Mirror.Platform.Architectures) == 0 {
		return []string{"amd64"}
	}
	return spec.Mirror.Platform.Architectures
}

// CollectReleasesForNodes emits the payload, component, and optional KubeVirt
// images for pre-resolved release nodes keyed by architecture. Each
// (version, arch) pair is emitted at most once, and KubeVirt container disks
// are extracted once per unique release version across architectures.
func (c *Collector) CollectReleasesForNodes(
	ctx context.Context,
	spec *mirrorv1alpha1.ImageSetSpec,
	target *mirrorv1alpha1.MirrorTarget,
	nodesByArch map[string][]release.Node,
) ([]TargetImage, error) {
	if err := PolicyForTarget(target).Validate(); err != nil {
		return nil, err
	}
	return c.collectReleasesForNodesDedup(ctx, spec, target, nodesByArch, make(map[string]bool), make(map[string]bool))
}

func (c *Collector) collectReleasesForNodesDedup(
	ctx context.Context,
	spec *mirrorv1alpha1.ImageSetSpec,
	target *mirrorv1alpha1.MirrorTarget,
	nodesByArch map[string][]release.Node,
	seenVersionArch map[string]bool,
	seenKubeVirtVersion map[string]bool,
) ([]TargetImage, error) {
	var results []TargetImage
	for _, arch := range ReleaseArchitectures(spec) {
		nodes := nodesByArch[arch]
		if len(nodes) == 0 {
			continue
		}
		for _, node := range nodes {
			key := arch + ":" + node.Version + ":" + node.Image
			if seenVersionArch[key] {
				continue
			}
			seenVersionArch[key] = true
			withKubeVirt := false
			if spec.Mirror.Platform.KubeVirtContainer && !seenKubeVirtVersion[node.Version] {
				seenKubeVirtVersion[node.Version] = true
				withKubeVirt = true
			}
			nodeImgs, err := c.collectReleasesForArch(ctx, spec, target, arch, withKubeVirt, []release.Node{node})
			if err != nil {
				return nil, err
			}
			results = append(results, nodeImgs...)
		}
	}
	return results, nil
}

// CollectReleasesForChannel resolves a single release channel for every
// architecture in spec.Mirror.Platform.Architectures and extracts component
// + KubeVirt images. Each architecture has its own payloads (own Cincinnati
// graph) and is tagged "<version>-<arch>" at the destination, so resolved
// versions and architectures never collide.
//
// nodesByArch holds the already resolved payload nodes per architecture
// (avoids an extra Cincinnati round-trip when the caller already invoked
// ResolveReleasePayloadNodes for caching purposes); architectures missing
// from it are resolved here. Pass nil to resolve all of them.
func (c *Collector) CollectReleasesForChannel(
	ctx context.Context,
	spec *mirrorv1alpha1.ImageSetSpec,
	target *mirrorv1alpha1.MirrorTarget,
	rel mirrorv1alpha1.ReleaseChannel,
	nodesByArch map[string][]release.Node,
) ([]TargetImage, error) {
	if err := PolicyForTarget(target).Validate(); err != nil {
		return nil, err
	}
	var results []TargetImage
	for i, arch := range ReleaseArchitectures(spec) {
		payloadNodes, ok := nodesByArch[arch]
		if !ok {
			var err error
			payloadNodes, err = c.ResolveReleasePayloadNodes(ctx, rel, arch)
			if err != nil {
				return nil, fmt.Errorf("resolve release %s (%s): %w", rel.Name, arch, err)
			}
		}
		// KubeVirt container disks for all architectures are listed in
		// every payload, so they are only extracted once (first arch).
		archImgs, err := c.collectReleasesForArch(ctx, spec, target, arch, i == 0, payloadNodes)
		if err != nil {
			return nil, err
		}
		results = append(results, archImgs...)
	}
	return results, nil
}

// collectReleasesForArch emits the payload and component images of
// payloadNodes (all of architecture arch), plus the KubeVirt images when
// withKubeVirt is set.
func (c *Collector) collectReleasesForArch(
	ctx context.Context,
	spec *mirrorv1alpha1.ImageSetSpec,
	target *mirrorv1alpha1.MirrorTarget,
	arch string,
	withKubeVirt bool,
	payloadNodes []release.Node,
) ([]TargetImage, error) {
	policy := PolicyForTarget(target)
	results := make([]TargetImage, 0, len(payloadNodes))
	for _, node := range payloadNodes {
		releaseTag := releaseTagFor(node.Version, arch)
		dest, unconstrained, err := ReleasePayloadDestination(policy, releaseTag)
		if err != nil {
			return nil, err
		}
		ti := c.toTargetImage(node.Image, dest, nil)
		ti.UnconstrainedRepo = unconstrained
		results = append(results, ti)

		componentImages, extractErr := c.releaseResolver.ExtractComponentImages(ctx, node.Image, arch)
		if extractErr != nil {
			oclog.Printf("Warning: failed to extract component images from %s: %v\n", node.Image, extractErr)
			continue
		}
		for _, comp := range componentImages {
			compDest, compUnconstrained, err := ReleaseComponentDestination(policy, releaseTag, comp.Name, comp.Image)
			if err != nil {
				return nil, err
			}
			cti := c.toTargetImage(comp.Image, compDest, nil)
			cti.UnconstrainedRepo = compUnconstrained
			results = append(results, cti)
		}

		if withKubeVirt && spec.Mirror.Platform.KubeVirtContainer {
			kvImages, kvErr := c.releaseResolver.ExtractKubeVirtImages(ctx, node.Image, ReleaseArchitectures(spec))
			if kvErr != nil {
				oclog.Printf("Warning: failed to extract KubeVirt images from %s: %v\n", node.Image, kvErr)
			} else {
				for _, kvImg := range kvImages {
					kvDest, kvUnconstrained, err := ReleaseComponentDestination(policy, releaseTag, kubeVirtComponentName, kvImg)
					if err != nil {
						return nil, err
					}
					kti := c.toTargetImage(kvImg, kvDest, nil)
					kti.UnconstrainedRepo = kvUnconstrained
					results = append(results, kti)
				}
			}
		}
	}
	return results, nil
}

// CollectOperators resolves all operator catalogs referenced via
// spec.Mirror.Operators and returns the union of bundle + related images that
// need mirroring. The filtered catalog itself is pushed by the
// CatalogBuildJob and is NOT included here.
//
// Each catalog is pulled and its FBC parsed. This requires registry
// credentials for every distinct catalog source, which the manager pod
// supplies via DOCKER_CONFIG.
func (c *Collector) CollectOperators(ctx context.Context, spec *mirrorv1alpha1.ImageSetSpec, target *mirrorv1alpha1.MirrorTarget, meta *state.Metadata) ([]TargetImage, error) {
	if err := PolicyForTarget(target).Validate(); err != nil {
		return nil, err
	}
	var results []TargetImage
	for _, op := range spec.Mirror.Operators {
		images, err := c.CollectOperatorEntry(ctx, op, target)
		if err != nil {
			if destpath.IsPolicyError(err) {
				return nil, err
			}
			oclog.Printf("Warning: failed to resolve catalog %s: %v\n", op.Catalog, err)
			continue
		}
		results = append(results, images...)
	}
	return results, nil
}

// CollectOperatorEntry resolves a single Operator entry. Used by the manager
// when a per-entry cache miss requires re-resolution.
func (c *Collector) CollectOperatorEntry(ctx context.Context, op mirrorv1alpha1.Operator, target *mirrorv1alpha1.MirrorTarget) ([]TargetImage, error) {
	policy := PolicyForTarget(target)
	if err := policy.Validate(); err != nil {
		return nil, err
	}
	imagesWithBundles, err := c.catalogResolver.ResolveCatalogWithBundles(ctx, op.Catalog, op.Packages, catalog.SkipDependencies(op.SkipDependencies))
	if err != nil {
		return nil, err
	}
	results := make([]TargetImage, 0, len(imagesWithBundles))
	for img, info := range imagesWithBundles {
		dest, unconstrained, err := ComponentDestinationWithPolicy(policy, img)
		if err != nil {
			return nil, err
		}
		ti := c.toTargetImage(img, dest, nil)
		ti.UnconstrainedRepo = unconstrained
		ti.BundleRef = info.Label
		ti.IsBundleImage = info.IsBundleImage
		results = append(results, ti)
	}
	return results, nil
}

// CollectAdditional returns the destination entries for every image listed in
// spec.Mirror.AdditionalImages. No upstream resolution is needed because the
// user has already supplied the fully-qualified source reference.
//
// Note: for images referenced by tag (no "@sha256:..." in Name), the manager
// separately tracks upstream drift for the mirrored destination — see
// MirrorManager.additionalImageDriftedLocked in manager.go, run during its
// periodic CheckExist sweep — rather than here, so this collection stays a
// cheap, network-free enumeration safe to re-run on every resolve.
func (c *Collector) CollectAdditional(_ context.Context, spec *mirrorv1alpha1.ImageSetSpec, target *mirrorv1alpha1.MirrorTarget, meta *state.Metadata) ([]TargetImage, error) {
	policy := PolicyForTarget(target)
	if err := policy.Validate(); err != nil {
		return nil, err
	}
	results := make([]TargetImage, 0, len(spec.Mirror.AdditionalImages))
	for _, img := range spec.Mirror.AdditionalImages {
		dest, unconstrained, err := AdditionalImageDestination(policy, img)
		if err != nil {
			return nil, err
		}
		ti := c.toTargetImage(img.Name, dest, meta)
		ti.UnconstrainedRepo = unconstrained
		results = append(results, ti)
	}
	return results, nil
}

// CollectHelm resolves every chart listed in spec.Mirror.Helm.Repositories
// (downloading it from its repository, rendering its templates, and scanning
// the rendered manifests for image references — see pkg/mirror/helm) and
// returns their component images.
//
// spec.Mirror.Helm.Local (charts already present on disk) is intentionally
// not resolved here: the manager pod has no general host filesystem access,
// so a Local chart's Path is only meaningful if mounted into the pod via a
// ConfigMap/Secret/PVC, which this operator does not currently support.
//
// Destinations preserve the full image reference as their path suffix
// (including tag/digest), matching CollectAdditional's convention, since
// Helm-templated image references are typically tag-based rather than
// pre-resolved to a digest.
// HelmChartResolution is the result of resolving a single chart entry: the
// container images extracted from its rendered templates, plus the raw
// archive and the version the reference resolved to (for mirroring the
// chart itself).
type HelmChartResolution struct {
	Images  []string
	Archive []byte
	Version string
}

// EnumerateHelmChart resolves a single chart entry: it downloads the chart
// from its repository once, extracts the component images from its rendered
// templates, and returns both alongside the raw archive and the resolved
// version. The single resolution path shared by CollectHelm (image-only
// view, used by the one-shot collector and the Resource-API export) and the
// manager's resolveHelmChart (which additionally mirrors the archive).
func (c *Collector) EnumerateHelmChart(ctx context.Context, repoURL string, chart mirrorv1alpha1.Chart) (*HelmChartResolution, error) {
	archive, version, err := c.ResolveHelmChartArchive(ctx, repoURL, chart)
	if err != nil {
		return nil, err
	}
	ch, err := helm.LoadChartArchive(archive)
	if err != nil {
		return nil, err
	}
	images, err := helm.ImagesFromChart(ch, chart.ImagePaths...)
	if err != nil {
		return nil, err
	}
	return &HelmChartResolution{Images: images, Archive: archive, Version: version}, nil
}

func (c *Collector) CollectHelm(ctx context.Context, spec *mirrorv1alpha1.ImageSetSpec, target *mirrorv1alpha1.MirrorTarget, meta *state.Metadata) ([]TargetImage, error) {
	policy := PolicyForTarget(target)
	if err := policy.Validate(); err != nil {
		return nil, err
	}
	var results []TargetImage
	for _, repo := range spec.Mirror.Helm.Repositories {
		for _, chart := range repo.Charts {
			res, err := c.EnumerateHelmChart(ctx, repo.URL, chart)
			if err != nil {
				oclog.Printf("Warning: failed to resolve helm chart %s/%s: %v\n", repo.Name, chart.Name, err)
				continue
			}
			for _, img := range res.Images {
				dest, unconstrained, err := HelmImageDestination(policy, img)
				if err != nil {
					return nil, err
				}
				ti := c.toTargetImage(img, dest, meta)
				ti.UnconstrainedRepo = unconstrained
				results = append(results, ti)
			}
		}
	}
	return results, nil
}

// ResolveHelmChartArchive downloads the named chart's raw .tgz archive from
// its repository and returns the archive bytes plus the version the
// reference resolved to (chart.Version, or the latest non-prerelease version
// picked from the repository index when chart.Version was empty). The
// manager uses it to mirror the chart itself into the target registry in
// addition to extracting its component images.
func (c *Collector) ResolveHelmChartArchive(ctx context.Context, repoURL string, chart mirrorv1alpha1.Chart) ([]byte, string, error) {
	return c.helmResolver.DownloadChartArchive(ctx, repoURL, chart)
}

func (c *Collector) toTargetImage(src, dest string, meta *state.Metadata) TargetImage {
	s := "Pending"
	if meta != nil && meta.MirroredImages[dest] != "" {
		s = "Mirrored"
	}
	return TargetImage{
		Source:      src,
		Destination: dest,
		State:       s,
	}
}

// ImageNamePath strips the registry host, tag, and digest from an image
// reference and returns only the repository path.
//
//	quay.io/foo/bar@sha256:…              → "foo/bar"
//	quay.io/foo/bar:v1.2@sha256:…        → "foo/bar"
//	localhost:5001/org/bundle:v1.2@sha256 → "org/bundle"
func ImageNamePath(img string) string {
	path, _, _ := splitImageRef(img)
	return path
}

// stripTagOrDigest removes a trailing "@sha256:…" digest or ":tag" suffix from
// an image reference, leaving the registry host and repository path intact.
func stripTagOrDigest(ref string) string {
	// Remove digest (everything from "@" onwards).
	if i := strings.Index(ref, "@"); i >= 0 {
		ref = ref[:i]
	}
	// Remove tag: strip the last ":" segment only when it is NOT followed by a
	// "/" (a "/" after the colon means it is part of a registry:port prefix,
	// not a tag).
	if i := strings.LastIndex(ref, ":"); i >= 0 && !strings.Contains(ref[i+1:], "/") {
		ref = ref[:i]
	}
	return ref
}

// Destination repository layout for release content, identical to oc-mirror v2
// (internal/pkg/release/const.go): release payloads land in
// openshift/release-images, extracted component images in openshift/release.
const (
	releaseImageRepo      = "openshift/release-images"
	releaseComponentRepo  = "openshift/release"
	kubeVirtComponentName = "kube-virt-container"
)

// releaseArchName converts a Cincinnati/GOARCH architecture name to the
// naming used in OCP release tags (amd64 → x86_64, arm64 → aarch64).
func releaseArchName(arch string) string {
	switch arch {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	default:
		return arch
	}
}

// releaseTagFor builds the oc-mirror v2 style release tag "<version>-<arch>"
// (e.g. "4.21.9-x86_64") used for the payload and as the prefix for every
// component tag. Falls back to "latest" when the version is unknown.
func releaseTagFor(version, arch string) string {
	if version == "" {
		return "latest"
	}
	return version + "-" + releaseArchName(arch)
}

// releasePayloadDestination builds the destination for a release payload image,
// matching oc-mirror v2:
//
//	quay.io/openshift-release-dev/ocp-release@sha256:abc →
//	registry/openshift/release-images:4.21.9-x86_64
func releasePayloadDestination(registry, releaseTag string) string {
	dest, _, _ := ReleasePayloadDestination(destpath.Policy{Registry: registry}, releaseTag)
	return dest
}

// ReleasePayloadDestination builds the destination for a release payload image
// under policy, applying MaxNestedPaths when > 0.
func ReleasePayloadDestination(policy destpath.Policy, releaseTag string) (destRef, unconstrainedRepo string, err error) {
	destRepo, unconstrained, err := policy.MapRepo(releaseImageRepo)
	if err != nil {
		return "", "", err
	}
	return fmt.Sprintf("%s:%s", destRepo, releaseTag), unconstrained, nil
}

// releaseComponentDestination builds the destination for a release component
// image, matching oc-mirror v2: all components share the openshift/release
// repository and are tagged "<releaseTag>-<componentName>".
//
//	quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:184844… (name "etcd") →
//	registry/openshift/release:4.21.9-x86_64-etcd
//
// Components without a name (should not occur in well-formed image-references)
// fall back to the digest-tagged source-path layout.
func releaseComponentDestination(registry, releaseTag, name, img string) string {
	dest, _, _ := ReleaseComponentDestination(destpath.Policy{Registry: registry}, releaseTag, name, img)
	return dest
}

// ReleaseComponentDestination builds the destination for a release component
// image under policy, applying MaxNestedPaths when > 0.
func ReleaseComponentDestination(policy destpath.Policy, releaseTag, name, img string) (destRef, unconstrainedRepo string, err error) {
	if name == "" {
		return ComponentDestinationWithPolicy(policy, img)
	}
	destRepo, unconstrained, err := policy.MapRepo(releaseComponentRepo)
	if err != nil {
		return "", "", err
	}
	return fmt.Sprintf("%s:%s-%s", destRepo, releaseTag, name), unconstrained, nil
}

// ComponentDestination builds the destination for a component image (release or
// operator bundle). The source digest is encoded as the tag so each distinct
// image gets a unique, deterministic destination.
//
//	e.g. quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:184844… →
//	     registry/openshift-release-dev/ocp-v4.0-art-dev:sha256-184844…
func ComponentDestination(registry, img string) string {
	dest, _, _ := ComponentDestinationWithPolicy(destpath.Policy{Registry: registry}, img)
	return dest
}

// ComponentDestinationWithPolicy builds the destination for a component or
// operator bundle/related image under policy, applying MaxNestedPaths when > 0.
func ComponentDestinationWithPolicy(policy destpath.Policy, img string) (destRef, unconstrainedRepo string, err error) {
	namePath := ImageNamePath(img)
	destRepo, unconstrained, err := policy.MapRepo(namePath)
	if err != nil {
		return "", "", err
	}
	// Derive a stable tag from the digest so each component gets a unique destination.
	if idx := strings.Index(img, "@sha256:"); idx >= 0 {
		tag := "sha256-" + img[idx+8:] // "sha256-{hex}"
		return fmt.Sprintf("%s:%s", destRepo, tag), unconstrained, nil
	}
	return destRepo, unconstrained, nil
}

// AdditionalImageDestination builds the destination for an AdditionalImage
// under policy. Explicit TargetRepo overrides are validated against
// MaxNestedPaths without silently rewriting them.
func AdditionalImageDestination(policy destpath.Policy, img mirrorv1alpha1.AdditionalImage) (destRef, unconstrainedRepo string, err error) {
	if img.TargetRepo != "" {
		relRef := img.TargetRepo
		if img.TargetTag != "" {
			relRef = stripTagOrDigest(relRef) + ":" + img.TargetTag
		}
		destRef, _, unconstrained, err := policy.MapOverrideRef(
			fmt.Sprintf("additionalImages[%q].targetRepo", img.Name),
			relRef,
		)
		return destRef, unconstrained, err
	}
	relRef := img.Name
	if img.TargetTag != "" {
		relRef = stripTagOrDigest(relRef) + ":" + img.TargetTag
	}
	destRef, _, unconstrained, err := policy.MapRef(relRef)
	return destRef, unconstrained, err
}

// HelmImageDestination builds the destination for an image extracted from a
// rendered Helm chart under policy.
func HelmImageDestination(policy destpath.Policy, img string) (destRef, unconstrainedRepo string, err error) {
	destRef, _, unconstrained, err := policy.MapRef(img)
	return destRef, unconstrained, err
}
