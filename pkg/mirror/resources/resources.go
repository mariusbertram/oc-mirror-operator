// Package resources generates Kubernetes/OpenShift cluster resources
// (IDMS, ITMS, CatalogSource, ClusterCatalog, signature ConfigMaps)
// from the operator's image state and catalog build information.
package resources

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	confv1 "github.com/openshift/api/config/v1"
	"github.com/operator-framework/operator-registry/alpha/declcfg"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/destpath"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/imagestate"
)

// --- Image reference parsing helpers ---

// splitImageRef splits an image reference into (registry+repo, tag-or-digest).
// It correctly handles registries with ports (e.g. registry.example.com:5000/repo)
// and references that carry both a tag and a digest (e.g. repo:tag@sha256:...).
// When both are present the digest is returned, since it is what uniquely
// identifies the image; the repo portion always has the tag stripped
// regardless, so callers that only need a bare repository (e.g. repoOnly)
// never see a tag leak through.
func splitImageRef(ref string) (repo, tagOrDigest string) {
	repo = ref
	var digest string
	// Digest-based: split at @, then keep stripping a tag from what's left.
	if idx := strings.Index(repo, "@"); idx != -1 {
		digest = repo[idx:]
		repo = repo[:idx]
	}
	// Tag-based: find last colon that is NOT part of a port number.
	// A port is always followed by / in a registry hostname.
	var tag string
	if lastColon := strings.LastIndex(repo, ":"); lastColon != -1 {
		afterColon := repo[lastColon+1:]
		// If there's a / after the colon, the colon is part of a port in the
		// hostname, not a tag.
		if !strings.Contains(afterColon, "/") {
			tag = ":" + afterColon
			repo = repo[:lastColon]
		}
	}
	if digest != "" {
		return repo, digest
	}
	return repo, tag
}

// repoOnly extracts the registry+repository portion from an image reference,
// stripping any tag or digest suffix.
func repoOnly(ref string) string {
	repo, _ := splitImageRef(ref)
	return repo
}

// isDigestRef returns true if the reference contains a digest (@sha256:...).
func isDigestRef(ref string) bool {
	return strings.Contains(ref, "@sha256:")
}

// isTagRef returns true if the reference is tag-based (has :tag, no @digest).
func isTagRef(ref string) bool {
	return !strings.Contains(ref, "@") && strings.Contains(ref, ":")
}

// --- IDMS / ITMS Generation ---

// GenerateIDMS generates an ImageDigestMirrorSet YAML from image state.
// Only includes images that are in "Mirrored" state with digest references.
func GenerateIDMS(name string, state imagestate.ImageState) ([]byte, error) {
	// Group: source-repo → set of mirror-repos
	type mirrorEntry struct {
		source  string
		mirrors map[string]struct{}
	}
	mirrorMap := make(map[string]*mirrorEntry)

	for dest, entry := range state {
		if entry.State != "Mirrored" {
			continue
		}
		if !isDigestRef(entry.Source) {
			continue
		}
		srcRepo := repoOnly(entry.Source)
		destRepo := repoOnly(dest)
		if srcRepo == destRepo {
			continue
		}
		e, ok := mirrorMap[srcRepo]
		if !ok {
			e = &mirrorEntry{source: srcRepo, mirrors: make(map[string]struct{})}
			mirrorMap[srcRepo] = e
		}
		e.mirrors[destRepo] = struct{}{}
	}

	// Sort for deterministic output.
	sources := make([]string, 0, len(mirrorMap))
	for src := range mirrorMap {
		sources = append(sources, src)
	}
	sort.Strings(sources)

	digestMirrors := make([]confv1.ImageDigestMirrors, 0, len(sources))
	for _, src := range sources {
		e := mirrorMap[src]
		mirrors := make([]string, 0, len(e.mirrors))
		for m := range e.mirrors {
			mirrors = append(mirrors, m)
		}
		sort.Strings(mirrors)
		imageMirrors := make([]confv1.ImageMirror, len(mirrors))
		for i, m := range mirrors {
			imageMirrors[i] = confv1.ImageMirror(m)
		}
		digestMirrors = append(digestMirrors, confv1.ImageDigestMirrors{
			Source:  src,
			Mirrors: imageMirrors,
		})
	}

	idms := &confv1.ImageDigestMirrorSet{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "config.openshift.io/v1",
			Kind:       "ImageDigestMirrorSet",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
		Spec: confv1.ImageDigestMirrorSetSpec{
			ImageDigestMirrors: digestMirrors,
		},
	}
	return yaml.Marshal(idms)
}

// GenerateITMS generates an ImageTagMirrorSet YAML from image state.
// Only includes images that are in "Mirrored" state with tag references.
func GenerateITMS(name string, state imagestate.ImageState) ([]byte, error) {
	type mirrorEntry struct {
		source  string
		mirrors map[string]struct{}
	}
	mirrorMap := make(map[string]*mirrorEntry)

	for dest, entry := range state {
		if entry.State != "Mirrored" {
			continue
		}
		// A chart archive's source is a helm:// URL, not an image a cluster
		// could pull; it makes the whole ITMS invalid.
		if entry.Origin == imagestate.OriginHelmChart || !isTagRef(entry.Source) {
			continue
		}
		srcRepo := repoOnly(entry.Source)
		destRepo := repoOnly(dest)
		if srcRepo == destRepo {
			continue
		}
		e, ok := mirrorMap[srcRepo]
		if !ok {
			e = &mirrorEntry{source: srcRepo, mirrors: make(map[string]struct{})}
			mirrorMap[srcRepo] = e
		}
		e.mirrors[destRepo] = struct{}{}
	}

	sources := make([]string, 0, len(mirrorMap))
	for src := range mirrorMap {
		sources = append(sources, src)
	}
	sort.Strings(sources)

	tagMirrors := make([]confv1.ImageTagMirrors, 0, len(sources))
	for _, src := range sources {
		e := mirrorMap[src]
		mirrors := make([]string, 0, len(e.mirrors))
		for m := range e.mirrors {
			mirrors = append(mirrors, m)
		}
		sort.Strings(mirrors)
		imageMirrors := make([]confv1.ImageMirror, len(mirrors))
		for i, m := range mirrors {
			imageMirrors[i] = confv1.ImageMirror(m)
		}
		tagMirrors = append(tagMirrors, confv1.ImageTagMirrors{
			Source:  src,
			Mirrors: imageMirrors,
		})
	}

	itms := &confv1.ImageTagMirrorSet{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "config.openshift.io/v1",
			Kind:       "ImageTagMirrorSet",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
		Spec: confv1.ImageTagMirrorSetSpec{
			ImageTagMirrors: tagMirrors,
		},
	}
	return yaml.Marshal(itms)
}

// --- CatalogSource / ClusterCatalog Generation ---

// CatalogInfo describes a mirrored operator catalog.
type CatalogInfo struct {
	Options *mirrorv1alpha1.CatalogSourceOptions
	// SourceCatalog is the original catalog reference (e.g. registry.redhat.io/redhat/redhat-operator-index:v4.21).
	SourceCatalog string
	// TargetImage is the filtered catalog image in the target registry.
	TargetImage string
	// DisplayName is a human-readable name for the catalog.
	DisplayName string
}

// GenerateCatalogSource generates a CatalogSource YAML for OLM v0.
func GenerateCatalogSource(name, namespace string, catalog CatalogInfo, pullSecretName string) ([]byte, error) {
	interval := "10m"
	if options := catalog.Options; options != nil && options.PollIntervalMinutes != nil {
		if *options.PollIntervalMinutes < 1 {
			return nil, fmt.Errorf("catalogSource.pollIntervalMinutes must be at least 1")
		}
		interval = fmt.Sprintf("%dm", *options.PollIntervalMinutes)
	}
	cs := map[string]interface{}{
		"apiVersion": "operators.coreos.com/v1alpha1",
		"kind":       "CatalogSource",
		"metadata": map[string]interface{}{
			"name":      name,
			"namespace": namespace,
		},
		"spec": map[string]interface{}{
			"sourceType":  "grpc",
			"image":       catalog.TargetImage,
			"displayName": catalog.DisplayName,
			"publisher":   "oc-mirror-operator",
			"updateStrategy": map[string]interface{}{
				"registryPoll": map[string]interface{}{
					"interval": interval,
				},
			},
		},
	}
	if options := catalog.Options; options != nil && options.SecurityContextConfig != "" {
		switch options.SecurityContextConfig {
		case "legacy", "restricted":
			cs["spec"].(map[string]interface{})["grpcPodConfig"] = map[string]string{"securityContextConfig": options.SecurityContextConfig}
		default:
			return nil, fmt.Errorf("invalid catalogSource.securityContextConfig %q", options.SecurityContextConfig)
		}
	}
	if pullSecretName != "" {
		cs["spec"].(map[string]interface{})["secrets"] = []string{pullSecretName}
	}
	return yaml.Marshal(cs)
}

// GenerateClusterCatalog generates a ClusterCatalog YAML for OLM v1.
func GenerateClusterCatalog(name string, catalog CatalogInfo) ([]byte, error) {
	cc := map[string]interface{}{
		"apiVersion": "olm.operatorframework.io/v1",
		"kind":       "ClusterCatalog",
		"metadata": map[string]interface{}{
			"name": name,
		},
		"spec": map[string]interface{}{
			"source": map[string]interface{}{
				"type": "Image",
				"image": map[string]interface{}{
					"ref": catalog.TargetImage,
				},
			},
		},
	}
	return yaml.Marshal(cc)
}

// --- Release Signature ConfigMaps ---

// CatalogTargetImage builds the target image reference for a filtered catalog
// image — the exact location the catalog-builder Job pushes to (see
// internal/controller reconcileCatalogBuildJobs). CatalogSource and
// ClusterCatalog resources MUST reference this same value; any divergent
// computation of the target path produces a resource that points at an image
// that either doesn't exist or is stale.
//
// It prefers op.TargetCatalog if set; otherwise derives a path from the
// source catalog name (its registry hostname is stripped — only the
// repository path is kept) and appends op.TargetTag, defaulting to the
// source's own tag, or "latest" when the source is digest-only.
func CatalogTargetImage(registry string, op mirrorv1alpha1.Operator) string {
	ref, _, _ := CatalogTargetImageWithPolicy(destpath.Policy{Registry: registry}, op)
	return ref
}

// CatalogTargetImageWithPolicy builds the target image reference for a
// filtered catalog image under policy. When policy.MaxNestedPaths > 0,
// automatically derived catalog paths are collapsed deterministically to stay
// within the depth limit, while an explicit op.TargetCatalog override that
// exceeds the limit is rejected with destpath.ErrIncompatibleOverride.
func CatalogTargetImageWithPolicy(policy destpath.Policy, op mirrorv1alpha1.Operator) (destRef, unconstrainedRepo string, err error) {
	tag := op.TargetTag
	if tag == "" {
		// Extract tag from the source catalog, handling "image:tag",
		// "image@sha256:..." and "image:tag@sha256:..." forms.
		catalogForTag := op.Catalog
		if i := strings.Index(catalogForTag, "@"); i >= 0 {
			catalogForTag = catalogForTag[:i] // strip digest, keep tag part
		}
		if i := strings.LastIndex(catalogForTag, ":"); i >= 0 && !strings.Contains(catalogForTag[i:], "/") {
			tag = catalogForTag[i+1:]
		}
	}
	if tag == "" {
		tag = "latest"
	}
	if op.TargetCatalog != "" {
		destRepo, unconstrained, err := policy.MapOverrideRepo(
			fmt.Sprintf("operators[%q].targetCatalog", op.Catalog),
			op.TargetCatalog,
		)
		if err != nil {
			return "", "", err
		}
		return fmt.Sprintf("%s:%s", destRepo, tag), unconstrained, nil
	}
	// Derive a safe path from the source catalog: strip registry prefix, keep image name.
	parts := strings.SplitN(op.Catalog, "/", 2)
	path := op.Catalog
	if len(parts) == 2 {
		path = parts[1]
	}
	// Remove tag/digest from path.
	if i := strings.IndexAny(path, ":@"); i >= 0 {
		path = path[:i]
	}
	destRepo, unconstrained, err := policy.MapRepo(path)
	if err != nil {
		return "", "", err
	}
	return fmt.Sprintf("%s:%s", destRepo, tag), unconstrained, nil
}

// --- Signature data type ---

// SignatureData maps release digests to their signature bytes.
// Key format: "sha256:abc123...", value: raw GPG signature data.
type SignatureData map[string][]byte

// GenerateSignatureConfigMaps generates ConfigMap YAMLs in the OpenShift
// release verification format.
// Namespace: openshift-config-managed
// Label: release.openshift.io/verification-signatures=""
func GenerateSignatureConfigMaps(signatures SignatureData) ([]byte, error) {
	if len(signatures) == 0 {
		return []byte("# No release signatures available\n"), nil
	}

	digests := make([]string, 0, len(signatures))
	for d := range signatures {
		digests = append(digests, d)
	}
	sort.Strings(digests)

	docs := make([]string, 0, len(digests))
	for _, digest := range digests {
		sig := signatures[digest]
		// ConfigMap name: sha256-<first 12 hex chars of hash>-1
		hashPart := strings.TrimPrefix(digest, "sha256:")
		cmName := fmt.Sprintf("sha256-%s-1", hashPart[:12])
		// Data key: sha256-<full-hash>-1
		dataKey := fmt.Sprintf("sha256-%s-1", hashPart)

		cm := &corev1.ConfigMap{
			TypeMeta: metav1.TypeMeta{
				APIVersion: "v1",
				Kind:       "ConfigMap",
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      cmName,
				Namespace: "openshift-config-managed",
				Labels: map[string]string{
					"release.openshift.io/verification-signatures": "",
				},
			},
			BinaryData: map[string][]byte{
				dataKey: sig,
			},
		}

		data, err := yaml.Marshal(cm)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal signature ConfigMap for %s: %w", digest, err)
		}
		docs = append(docs, string(data))
	}

	// Multi-document YAML
	return []byte(strings.Join(docs, "---\n")), nil
}

// GenerateSignatureConfigMapsBase64 is like GenerateSignatureConfigMaps but
// accepts base64-encoded signature data (as stored in ConfigMaps).
func GenerateSignatureConfigMapsBase64(signatures map[string]string) ([]byte, error) {
	raw := make(SignatureData, len(signatures))
	for digest, b64 := range signatures {
		data, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, fmt.Errorf("failed to decode signature for %s: %w", digest, err)
		}
		raw[digest] = data
	}
	return GenerateSignatureConfigMaps(raw)
}

// --- Catalog helpers ---

// CatalogSlug creates a URL-safe short name from a catalog reference.
// For tag-based refs the tag is appended with a dash (e.g. "redhat-operator-index-v4.21").
// For digest-based refs only the repository base name is used.
func CatalogSlug(source string) string {
	repo, tagOrDigest := splitImageRef(source)
	parts := strings.Split(repo, "/")
	base := "unknown"
	if len(parts) > 0 {
		base = parts[len(parts)-1]
	}
	// Append the tag (not digest) to distinguish e.g. :v4.20 from :v4.21.
	if tagOrDigest != "" && !strings.HasPrefix(tagOrDigest, "@") {
		tag := strings.TrimPrefix(tagOrDigest, ":")
		// Replace any characters that are not URL/label-safe.
		tag = strings.NewReplacer(":", "-", "/", "-", " ", "-").Replace(tag)
		return base + "-" + tag
	}
	return base
}

// --- Catalog packages response types ---

// CatalogPackagesResponse is the JSON envelope for the packages endpoint.
type CatalogPackagesResponse struct {
	Catalog     string           `json:"catalog"`
	TargetImage string           `json:"targetImage"`
	Packages    []PackageSummary `json:"packages"`
}

// PackageSummary describes a single operator package in the catalog.
type PackageSummary struct {
	Name           string           `json:"name"`
	DefaultChannel string           `json:"defaultChannel,omitempty"`
	Channels       []ChannelSummary `json:"channels"`
}

// ChannelSummary describes a single channel within an operator package.
type ChannelSummary struct {
	Name    string        `json:"name"`
	Entries []BundleEntry `json:"entries"`
	// Versions is the sorted, deduplicated list of all available version strings
	// in this channel. Populated by BuildUpstreamCatalogPackagesResponse to allow
	// full version range selection in the UI without storing every bundle entry.
	Versions []string `json:"versions,omitempty"`
	// BundleNames maps a version from Versions to its bundle name, for the
	// bundles whose name does not follow the usual "<package>.v<version>"
	// scheme (see ConventionalBundleName). Together they let the UI pin
	// individual bundles by name without the response listing every bundle.
	BundleNames map[string]string `json:"bundleNames,omitempty"`
}

// ConventionalBundleName is the bundle name most catalogs use for a
// package version; ChannelSummary.BundleNames lists only the exceptions.
func ConventionalBundleName(pkg, version string) string {
	return pkg + ".v" + version
}

// BundleEntry describes a single bundle version within a channel.
type BundleEntry struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

// BuildUpstreamCatalogPackagesResponse builds a compact packages response from
// the full upstream FBC. To stay within the ConfigMap 1 MB limit, each channel
// only includes the channel-head bundle (the bundle not replaced by any other).
func BuildUpstreamCatalogPackagesResponse(cat CatalogInfo, cfg *declcfg.DeclarativeConfig) CatalogPackagesResponse {
	channelsByPkg := make(map[string][]declcfg.Channel)
	for _, ch := range cfg.Channels {
		channelsByPkg[ch.Package] = append(channelsByPkg[ch.Package], ch)
	}

	bundleVersions := make(map[string]string, len(cfg.Bundles))
	for _, b := range cfg.Bundles {
		bundleVersions[b.Name] = bundleVersion(b)
	}

	defaultChannels := make(map[string]string, len(cfg.Packages))
	for _, p := range cfg.Packages {
		defaultChannels[p.Name] = p.DefaultChannel
	}

	pkgNames := make([]string, 0, len(cfg.Packages))
	for _, p := range cfg.Packages {
		pkgNames = append(pkgNames, p.Name)
	}
	sort.Strings(pkgNames)

	packages := make([]PackageSummary, 0, len(pkgNames))
	for _, pkgName := range pkgNames {
		channels := channelsByPkg[pkgName]
		sort.Slice(channels, func(i, j int) bool { return channels[i].Name < channels[j].Name })

		chSummaries := make([]ChannelSummary, 0, len(channels))
		for _, ch := range channels {
			heads := channelHeadNames(ch)
			entries := make([]BundleEntry, 0, len(heads))
			for _, h := range heads {
				entries = append(entries, BundleEntry{Name: h, Version: bundleVersions[h]})
			}
			sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })

			// Collect all unique non-empty version strings across every bundle in
			// the channel so the UI version-range dropdowns can show the full list.
			versionSet := make(map[string]struct{}, len(ch.Entries))
			var bundleNames map[string]string
			for _, e := range ch.Entries {
				v := bundleVersions[e.Name]
				if v == "" {
					continue
				}
				versionSet[v] = struct{}{}
				if e.Name != ConventionalBundleName(pkgName, v) {
					if bundleNames == nil {
						bundleNames = make(map[string]string)
					}
					if _, dup := bundleNames[v]; !dup {
						bundleNames[v] = e.Name
					}
				}
			}
			versions := make([]string, 0, len(versionSet))
			for v := range versionSet {
				versions = append(versions, v)
			}
			sortVersionStrings(versions)

			chSummaries = append(chSummaries, ChannelSummary{Name: ch.Name, Entries: entries, Versions: versions, BundleNames: bundleNames})
		}

		packages = append(packages, PackageSummary{
			Name:           pkgName,
			DefaultChannel: defaultChannels[pkgName],
			Channels:       chSummaries,
		})
	}

	return CatalogPackagesResponse{
		Catalog:     cat.SourceCatalog,
		TargetImage: cat.TargetImage,
		Packages:    packages,
	}
}

// channelHeadNames returns the names of head bundles in a channel — bundles
// whose name does not appear in any other entry's Replaces or Skips list.
func channelHeadNames(ch declcfg.Channel) []string {
	replaced := make(map[string]bool, len(ch.Entries))
	for _, e := range ch.Entries {
		if e.Replaces != "" {
			replaced[e.Replaces] = true
		}
		for _, s := range e.Skips {
			replaced[s] = true
		}
	}
	var heads []string
	for _, e := range ch.Entries {
		if !replaced[e.Name] {
			heads = append(heads, e.Name)
		}
	}
	if len(heads) == 0 && len(ch.Entries) > 0 {
		// Fallback: channel has no clear head (cycle or missing data) — return last entry.
		heads = []string{ch.Entries[len(ch.Entries)-1].Name}
	}
	return heads
}

// BuildCatalogPackagesResponse builds a structured packages response from catalog info and FBC config.
func BuildCatalogPackagesResponse(cat CatalogInfo, cfg *declcfg.DeclarativeConfig) CatalogPackagesResponse {
	channelsByPkg := make(map[string][]declcfg.Channel)
	for _, ch := range cfg.Channels {
		channelsByPkg[ch.Package] = append(channelsByPkg[ch.Package], ch)
	}

	bundleVersions := make(map[string]string, len(cfg.Bundles))
	for _, b := range cfg.Bundles {
		bundleVersions[b.Name] = bundleVersion(b)
	}

	defaultChannels := make(map[string]string, len(cfg.Packages))
	for _, p := range cfg.Packages {
		defaultChannels[p.Name] = p.DefaultChannel
	}

	pkgNames := make([]string, 0, len(cfg.Packages))
	for _, p := range cfg.Packages {
		pkgNames = append(pkgNames, p.Name)
	}
	sort.Strings(pkgNames)

	packages := make([]PackageSummary, 0, len(pkgNames))
	for _, pkgName := range pkgNames {
		channels := channelsByPkg[pkgName]
		sort.Slice(channels, func(i, j int) bool { return channels[i].Name < channels[j].Name })

		chSummaries := make([]ChannelSummary, 0, len(channels))
		for _, ch := range channels {
			entries := make([]BundleEntry, 0, len(ch.Entries))
			for _, e := range ch.Entries {
				entries = append(entries, BundleEntry{
					Name:    e.Name,
					Version: bundleVersions[e.Name],
				})
			}
			sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
			chSummaries = append(chSummaries, ChannelSummary{
				Name:    ch.Name,
				Entries: entries,
			})
		}

		packages = append(packages, PackageSummary{
			Name:           pkgName,
			DefaultChannel: defaultChannels[pkgName],
			Channels:       chSummaries,
		})
	}

	return CatalogPackagesResponse{
		Catalog:     cat.SourceCatalog,
		TargetImage: cat.TargetImage,
		Packages:    packages,
	}
}

// bundleVersion extracts the version from a bundle's olm.package property.
// Falls back to parsing the conventional ".v<version>" suffix from the bundle
// name when the property is absent, as some FBC catalogs omit olm.package.
func bundleVersion(b declcfg.Bundle) string {
	for _, prop := range b.Properties {
		if prop.Type != "olm.package" {
			continue
		}
		var v struct {
			Version string `json:"version"`
		}
		if json.Unmarshal(prop.Value, &v) == nil && v.Version != "" {
			return v.Version
		}
	}
	// Fallback: extract version from name suffix using the ".v<semver>" convention.
	if idx := strings.LastIndex(b.Name, ".v"); idx >= 0 {
		candidate := b.Name[idx+2:]
		if len(candidate) > 0 && candidate[0] >= '0' && candidate[0] <= '9' {
			return candidate
		}
	}
	return ""
}

// sortVersionStrings sorts a slice of semver-like version strings in ascending
// order (major.minor.patch numeric comparison, then lexicographic fallback).
func sortVersionStrings(versions []string) {
	sort.Slice(versions, func(i, j int) bool {
		ai := strings.SplitN(versions[i], ".", 4)
		aj := strings.SplitN(versions[j], ".", 4)
		for k := 0; k < 3; k++ {
			var a, b int
			if k < len(ai) {
				_, _ = fmt.Sscanf(ai[k], "%d", &a)
			}
			if k < len(aj) {
				_, _ = fmt.Sscanf(aj[k], "%d", &b)
			}
			if a != b {
				return a < b
			}
		}
		return versions[i] < versions[j]
	})
}
