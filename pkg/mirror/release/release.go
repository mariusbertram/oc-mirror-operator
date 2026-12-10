package release

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/mariusbertram/oc-mirror-operator/pkg/oclog"

	"github.com/blang/semver/v4"
	mirrorclient "github.com/mariusbertram/oc-mirror-operator/pkg/mirror/client"
	"github.com/regclient/regclient/types/descriptor"
	"github.com/regclient/regclient/types/manifest"
	"github.com/regclient/regclient/types/platform"
	"github.com/regclient/regclient/types/ref"
	"sigs.k8s.io/yaml"
)

// OcpUpdateURL is the Cincinnati API endpoint for OpenShift release graphs.
// It is a variable (not a constant) so that tests can override it with httptest servers.
// Network requirement: outbound HTTPS to api.openshift.com:443 (Manager pod).
var OcpUpdateURL = "https://api.openshift.com/api/upgrades_info/v1/graph"

// OkdUpdateURL is the Cincinnati API endpoint for OKD release graphs
// (the same endpoint oc-mirror v2 uses for OKD channels). It is a variable
// (not a constant) so that tests can override it with httptest servers.
// Network requirement: outbound HTTPS to origin-release.ci.openshift.org:443
// (Manager pod).
var OkdUpdateURL = "https://origin-release.ci.openshift.org/graph"

// UpdateURLForType returns the Cincinnati graph endpoint for the given
// platform type ("ocp" or "okd"), defaulting to the OCP endpoint.
func UpdateURLForType(platformType string) string {
	if platformType == "okd" {
		return OkdUpdateURL
	}
	return OcpUpdateURL
}

type Graph struct {
	Nodes []Node  `json:"nodes"`
	Edges [][]int `json:"edges"` // each edge is [from_index, to_index]
}

type Node struct {
	Version string `json:"version"`
	Image   string `json:"payload"`
}

type ReleaseResolver struct {
	client     *mirrorclient.MirrorClient
	httpClient *http.Client
}

func New(client *mirrorclient.MirrorClient) *ReleaseResolver {
	return &ReleaseResolver{
		client: client,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

// NodeImages extracts the Image field from a slice of Nodes, returning only
// the payload image references. Useful for callers that need []string from a
// []Node result (e.g. for ResolvedSignature computation).
func NodeImages(nodes []Node) []string {
	imgs := make([]string, 0, len(nodes))
	for _, n := range nodes {
		imgs = append(imgs, n.Image)
	}
	return imgs
}

// ResolvedSignature returns a stable hash that uniquely identifies the result
// of ResolveReleaseNodes for a given channel-spec entry. It is the SHA-256 hex
// of the sorted, comma-joined payload-image references (which themselves embed
// upstream digests in OCP cincinnati graphs).
//
// Used by the manager as a cheap caching probe: if the new ResolvedSignature
// matches the value previously stored in the ImageSet annotation, the
// expensive ExtractComponentImages calls can be skipped because the resolved
// payload set is unchanged.
//
// Returns an empty string if the input list is empty.
func ResolvedSignature(payloadImages []string) string {
	if len(payloadImages) == 0 {
		return ""
	}
	sorted := append([]string(nil), payloadImages...)
	sort.Strings(sorted)
	h := sha256.New()
	for _, p := range sorted {
		_, _ = h.Write([]byte(p))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// FetchGraph retrieves the raw Cincinnati upgrade graph for the given channel and arch.
// It is exported so callers (e.g., integration tests) can inspect nodes and edges directly.
// platformType selects the Cincinnati endpoint: "okd" fetches the OKD graph
// (origin-release.ci.openshift.org), anything else the OCP graph
// (api.openshift.com).
func (r *ReleaseResolver) FetchGraph(ctx context.Context, channel string, arch []string, platformType string) (*Graph, error) {
	u, err := url.Parse(UpdateURLForType(platformType))
	if err != nil {
		return nil, fmt.Errorf("failed to parse update URL: %w", err)
	}

	q := u.Query()
	q.Set("channel", channel)
	if len(arch) > 0 {
		q.Set("arch", arch[0])
	}
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Add("Accept", "application/json")

	resp, err := r.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch release graph: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status code %d from %s", resp.StatusCode, u.String())
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024))
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	var graph Graph
	if err := json.Unmarshal(body, &graph); err != nil {
		return nil, fmt.Errorf("failed to unmarshal release graph: %w", err)
	}
	return &graph, nil
}

// ResolveReleaseNodesWithGraph fetches the Cincinnati upgrade graph for the
// given channel and architecture, applies the version constraints via
// SelectReleaseNodes, and returns both the matched nodes and the fetched graph
// so callers performing cross-channel resolution can reuse the graph without a
// second HTTP request.
func (r *ReleaseResolver) ResolveReleaseNodesWithGraph(ctx context.Context, channel, minVersion, maxVersion string, arch []string, full, shortestPath bool, platformType string) ([]Node, *Graph, error) {
	graph, err := r.FetchGraph(ctx, channel, arch, platformType)
	if err != nil {
		return nil, nil, err
	}
	nodes, err := SelectReleaseNodes(graph, channel, minVersion, maxVersion, full, shortestPath)
	if err != nil {
		return nil, nil, err
	}
	return nodes, graph, nil
}

// SelectReleaseNodes filters an already-fetched Cincinnati graph according to
// the channel's version constraints.
//
// Resolution modes (evaluated in order):
//   - full=true: return all nodes in the channel.
//   - minVersion="" && maxVersion!="": return the single node matching maxVersion.
//   - minVersion!="" && maxVersion!="" && shortestPath: BFS from min to max.
//   - minVersion!="" && maxVersion!="": range filter [min, max] inclusive.
//   - minVersion!="" && maxVersion="": all nodes >= minVersion.
//   - no constraints: return only the latest (highest semver) node.
func SelectReleaseNodes(graph *Graph, channel, minVersion, maxVersion string, full, shortestPath bool) ([]Node, error) {
	if graph == nil {
		return nil, fmt.Errorf("empty graph for channel %s", channel)
	}
	if full {
		nodes := make([]Node, len(graph.Nodes))
		copy(nodes, graph.Nodes)
		return nodes, nil
	}

	// only maxVersion: return just that node
	if minVersion == "" && maxVersion != "" {
		for _, node := range graph.Nodes {
			if node.Version == maxVersion {
				return []Node{node}, nil
			}
		}
		return nil, fmt.Errorf("version %s not found in channel %s", maxVersion, channel)
	}

	// both minVersion and maxVersion set
	if minVersion != "" && maxVersion != "" {
		if shortestPath {
			return shortestPathNodes(graph, minVersion, maxVersion)
		}
		minSV, err := semver.ParseTolerant(minVersion)
		if err != nil {
			return nil, fmt.Errorf("failed to parse minVersion %s: %w", minVersion, err)
		}
		maxSV, err := semver.ParseTolerant(maxVersion)
		if err != nil {
			return nil, fmt.Errorf("failed to parse maxVersion %s: %w", maxVersion, err)
		}
		var nodes []Node
		for _, node := range graph.Nodes {
			sv, parseErr := semver.ParseTolerant(node.Version)
			if parseErr != nil {
				continue
			}
			if sv.GTE(minSV) && sv.LTE(maxSV) {
				nodes = append(nodes, node)
			}
		}
		return nodes, nil
	}

	// only minVersion set: all nodes >= minVersion (min to latest)
	if minVersion != "" {
		minSV, err := semver.ParseTolerant(minVersion)
		if err != nil {
			return nil, fmt.Errorf("failed to parse minVersion %s: %w", minVersion, err)
		}
		var nodes []Node
		for _, node := range graph.Nodes {
			sv, parseErr := semver.ParseTolerant(node.Version)
			if parseErr != nil {
				continue
			}
			if sv.GTE(minSV) {
				nodes = append(nodes, node)
			}
		}
		return nodes, nil
	}

	// no constraints: return only the latest version in the channel
	latest := latestNode(graph)
	if latest == nil {
		return nil, fmt.Errorf("no nodes found in channel %s", channel)
	}
	oclog.Printf("No version constraint specified for channel %s, defaulting to latest: %s\n", channel, latest.Version)
	return []Node{*latest}, nil
}

// ResolveReleaseNodes resolves the Cincinnati upgrade graph for the given
// channel and version constraints, returning the matching Nodes (both Image
// and Version fields populated). This allows callers to use the version string
// for destination tagging, avoiding the tag-collision bug that occurs when
// multiple versions are resolved but only a single effectiveMaxVersion is
// available.
func (r *ReleaseResolver) ResolveReleaseNodes(ctx context.Context, channel, minVersion, maxVersion string, arch []string, full, shortestPath bool, platformType string) ([]Node, error) {
	nodes, _, err := r.ResolveReleaseNodesWithGraph(ctx, channel, minVersion, maxVersion, arch, full, shortestPath, platformType)
	return nodes, err
}

// ResolveRelease resolves the Cincinnati graph and returns the payload image
// references. It is a thin wrapper around ResolveReleaseNodes that discards
// the version information. Prefer ResolveReleaseNodes when the version string
// is needed for destination tagging.
func (r *ReleaseResolver) ResolveRelease(ctx context.Context, channel, minVersion, maxVersion string, arch []string, full, shortestPath bool, platformType string) ([]string, error) {
	nodes, err := r.ResolveReleaseNodes(ctx, channel, minVersion, maxVersion, arch, full, shortestPath, platformType)
	if err != nil {
		return nil, err
	}
	return NodeImages(nodes), nil
}

// ResolveLatestVersion returns the highest semver version available in the given channel.
// It is used by the collector to determine the destination path when no version is pinned.
func (r *ReleaseResolver) ResolveLatestVersion(ctx context.Context, channel string, arch []string, platformType string) (string, error) {
	graph, err := r.FetchGraph(ctx, channel, arch, platformType)
	if err != nil {
		return "", err
	}
	n := latestNode(graph)
	if n == nil {
		return "", fmt.Errorf("no nodes found in channel %s", channel)
	}
	return n.Version, nil
}

// latestNode returns the node with the highest semver in the graph.
func latestNode(graph *Graph) *Node {
	var best *Node
	for i := range graph.Nodes {
		node := &graph.Nodes[i]
		if best == nil {
			best = node
			continue
		}
		sv, err := semver.ParseTolerant(node.Version)
		if err != nil {
			continue
		}
		bestSV, err := semver.ParseTolerant(best.Version)
		if err != nil {
			best = node
			continue
		}
		if sv.GT(bestSV) {
			best = node
		}
	}
	return best
}

// imageStream is a minimal representation of an OpenShift ImageStream used to
// parse the release-manifests/image-references file embedded in a release payload.
type imageStream struct {
	Spec struct {
		Tags []struct {
			Name string `json:"name"`
			From struct {
				Name string `json:"name"`
			} `json:"from"`
		} `json:"tags"`
	} `json:"spec"`
}

// ComponentImage is a single entry from the release payload's
// release-manifests/image-references ImageStream: the component (tag) name and
// the digest-pinned image reference it points to.
type ComponentImage struct {
	Name  string
	Image string
}

// MultiArch is the architecture name of the multi-architecture release
// payload (Cincinnati arch=multi): a manifest list with one entry per
// architecture, whose component images are manifest lists as well.
const MultiArch = "multi"

// platformManifest returns the platform-specific manifest of m (and its
// reference) when m is a manifest list, or m itself otherwise. For arch
// MultiArch any member carries the same release metadata (the
// image-references and CoreOS stream it lists are multi-arch too), so
// linux/amd64 is used when present and the first entry otherwise.
func (r *ReleaseResolver) platformManifest(ctx context.Context, imgRef ref.Ref, m manifest.Manifest, arch, payloadImage string) (ref.Ref, manifest.Manifest, error) {
	if !m.IsList() {
		return imgRef, m, nil
	}
	var desc descriptor.Descriptor
	if arch == MultiArch {
		entries, listErr := m.(manifest.Indexer).GetManifestList()
		if listErr != nil || len(entries) == 0 {
			return imgRef, nil, fmt.Errorf("empty manifest list in %s: %v", payloadImage, listErr)
		}
		desc = entries[0]
		amd64 := platform.Platform{OS: "linux", Architecture: "amd64"}
		if d, err := manifest.GetPlatformDesc(m, &amd64); err == nil {
			desc = *d
		}
	} else {
		p, parseErr := platform.Parse(fmt.Sprintf("linux/%s", arch))
		if parseErr != nil {
			return imgRef, nil, fmt.Errorf("failed to parse platform linux/%s: %w", arch, parseErr)
		}
		d, descErr := manifest.GetPlatformDesc(m, &p)
		if descErr != nil {
			return imgRef, nil, fmt.Errorf("no manifest found for linux/%s in %s: %w", arch, payloadImage, descErr)
		}
		desc = *d
	}
	imgRef.Digest = desc.Digest.String()
	imgRef.Tag = ""
	pm, err := r.client.ManifestGet(ctx, imgRef)
	if err != nil {
		return imgRef, nil, fmt.Errorf("failed to get platform manifest for %s: %w", payloadImage, err)
	}
	return imgRef, pm, nil
}

// ExtractComponentImages pulls the release payload image, locates the
// release-manifests/image-references layer, and returns all ~190 component
// images contained in it, each with its component name.
//
// If the payload is a multi-arch manifest list, the platform-specific manifest
// for the requested arch is resolved first. The caller must provide a non-nil
// MirrorClient when constructing the ReleaseResolver via New().
func (r *ReleaseResolver) ExtractComponentImages(ctx context.Context, payloadImage, arch string) ([]ComponentImage, error) {
	if r.client == nil {
		return nil, fmt.Errorf("ExtractComponentImages requires a non-nil MirrorClient")
	}

	imgRef, err := ref.New(payloadImage)
	if err != nil {
		return nil, fmt.Errorf("failed to parse payload image reference %q: %w", payloadImage, err)
	}

	m, err := r.client.ManifestGet(ctx, imgRef)
	if err != nil {
		return nil, fmt.Errorf("failed to get manifest for %s: %w", payloadImage, err)
	}

	// If the manifest is a list (multi-arch), resolve the requested platform.
	imgRef, m, err = r.platformManifest(ctx, imgRef, m, arch, payloadImage)
	if err != nil {
		return nil, err
	}

	layers, err := m.GetLayers() //nolint:staticcheck
	if err != nil {
		return nil, fmt.Errorf("failed to get layers from manifest: %w", err)
	}
	if len(layers) == 0 {
		return nil, fmt.Errorf("release payload %s has no layers", payloadImage)
	}

	// image-references is placed in the release-manifests overlay layer.
	// Scan layers from last to first — it is typically the last or second-to-last.
	for i := len(layers) - 1; i >= 0; i-- {
		blobRdr, blobErr := r.client.BlobGet(ctx, imgRef, layers[i])
		if blobErr != nil {
			continue
		}
		images, found, scanErr := scanLayerForImageReferences(blobRdr)
		_ = blobRdr.Close()
		if scanErr != nil || !found {
			continue
		}
		return images, nil
	}

	return nil, fmt.Errorf("release-manifests/image-references not found in any layer of %s", payloadImage)
}

// scanLayerForImageReferences reads a gzipped tar layer and looks for
// release-manifests/image-references. Returns (images, found, error).
func scanLayerForImageReferences(rdr io.Reader) ([]ComponentImage, bool, error) {
	gz, err := gzip.NewReader(rdr)
	if err != nil {
		return nil, false, fmt.Errorf("failed to create gzip reader: %w", err)
	}
	defer func() { _ = gz.Close() }()

	tr := tar.NewReader(gz)
	for {
		hdr, nextErr := tr.Next()
		if nextErr == io.EOF {
			break
		}
		if nextErr != nil {
			return nil, false, fmt.Errorf("tar read error: %w", nextErr)
		}

		if !strings.HasSuffix(hdr.Name, "image-references") {
			continue
		}

		data, readErr := io.ReadAll(tr)
		if readErr != nil {
			return nil, false, fmt.Errorf("failed to read image-references: %w", readErr)
		}

		var is imageStream
		if jsonErr := json.Unmarshal(data, &is); jsonErr != nil {
			return nil, false, fmt.Errorf("failed to parse image-references: %w", jsonErr)
		}

		images := make([]ComponentImage, 0, len(is.Spec.Tags))
		for _, tag := range is.Spec.Tags {
			if tag.From.Name != "" {
				images = append(images, ComponentImage{Name: tag.Name, Image: tag.From.Name})
			}
		}
		return images, true, nil
	}
	return nil, false, nil
}

// --- KubeVirt Container Image Extraction ---

// bootimagesConfigMap is a minimal representation of the
// 0000_50_installer_coreos-bootimages ConfigMap in a release payload.
type bootimagesConfigMap struct {
	Data struct {
		Stream string `json:"stream"`
	} `json:"data"`
}

// coreOSStream is the JSON structure embedded in the bootimages ConfigMap
// under the "stream" key.
type coreOSStream struct {
	Architectures map[string]coreOSArch `json:"architectures"`
}

type coreOSArch struct {
	Images map[string]coreOSImage `json:"images,omitempty"`
}

type coreOSImage struct {
	Image     string `json:"image"`
	DigestRef string `json:"digest-ref"`
}

// ExtractKubeVirtImages extracts the KubeVirt container disk images from a
// release payload. It looks for the 0000_50_installer_coreos-bootimages
// ConfigMap in the release-manifests layer and returns the digest-ref for
// each architecture that has a kubevirt image.
func (r *ReleaseResolver) ExtractKubeVirtImages(ctx context.Context, payloadImage string, arches []string) ([]string, error) {
	if r.client == nil {
		return nil, fmt.Errorf("ExtractKubeVirtImages requires a non-nil MirrorClient")
	}

	imgRef, err := ref.New(payloadImage)
	if err != nil {
		return nil, fmt.Errorf("failed to parse payload image reference %q: %w", payloadImage, err)
	}

	// Use first arch for the platform manifest resolution.
	primaryArch := "amd64"
	if len(arches) > 0 {
		primaryArch = arches[0]
	}

	m, err := r.client.ManifestGet(ctx, imgRef)
	if err != nil {
		return nil, fmt.Errorf("failed to get manifest for %s: %w", payloadImage, err)
	}

	imgRef, m, err = r.platformManifest(ctx, imgRef, m, primaryArch, payloadImage)
	if err != nil {
		return nil, err
	}

	layers, err := m.GetLayers() //nolint:staticcheck
	if err != nil {
		return nil, fmt.Errorf("failed to get layers from manifest: %w", err)
	}

	// Scan layers from last to first for the bootimages ConfigMap.
	for i := len(layers) - 1; i >= 0; i-- {
		blobRdr, blobErr := r.client.BlobGet(ctx, imgRef, layers[i])
		if blobErr != nil {
			continue
		}
		images, found, scanErr := scanLayerForKubeVirtImages(blobRdr, arches)
		_ = blobRdr.Close()
		if scanErr != nil || !found {
			continue
		}
		return images, nil
	}

	return nil, fmt.Errorf("coreos-bootimages not found in any layer of %s", payloadImage)
}

// scanLayerForKubeVirtImages reads a gzipped tar layer and looks for
// 0000_50_installer_coreos-bootimages. Returns digest-refs for requested architectures.
func scanLayerForKubeVirtImages(rdr io.Reader, arches []string) ([]string, bool, error) {
	gz, err := gzip.NewReader(rdr)
	if err != nil {
		return nil, false, fmt.Errorf("failed to create gzip reader: %w", err)
	}
	defer func() { _ = gz.Close() }()

	// Map user arch names to CoreOS stream arch names.
	archMap := map[string]string{
		"amd64":   "x86_64",
		"x86_64":  "x86_64",
		"arm64":   "aarch64",
		"aarch64": "aarch64",
		"s390x":   "s390x",
		"ppc64le": "ppc64le",
	}

	wantArches := make(map[string]bool)
	for _, a := range arches {
		if a == MultiArch {
			// The multi payload serves every architecture: take them all.
			wantArches = nil
			break
		}
		if mapped, ok := archMap[a]; ok {
			wantArches[mapped] = true
		} else {
			wantArches[a] = true
		}
	}

	tr := tar.NewReader(gz)
	for {
		hdr, nextErr := tr.Next()
		if nextErr == io.EOF {
			break
		}
		if nextErr != nil {
			return nil, false, fmt.Errorf("tar read error: %w", nextErr)
		}

		// Match the installer bootimages file (not the artifacts variant).
		if !strings.HasSuffix(hdr.Name, "installer_coreos-bootimages.yaml") {
			continue
		}

		data, readErr := io.ReadAll(tr)
		if readErr != nil {
			return nil, false, fmt.Errorf("failed to read coreos-bootimages: %w", readErr)
		}

		// The file is a Kubernetes ConfigMap YAML with a "stream" key
		// containing embedded JSON. Use a YAML parser to properly handle
		// line folding in single-quoted strings.
		var cm bootimagesConfigMap
		if yamlErr := yaml.Unmarshal(data, &cm); yamlErr != nil {
			return nil, false, fmt.Errorf("failed to parse coreos-bootimages YAML: %w", yamlErr)
		}
		if cm.Data.Stream == "" {
			return nil, false, fmt.Errorf("coreos-bootimages ConfigMap has empty stream field")
		}

		var stream coreOSStream
		if jsonErr := json.Unmarshal([]byte(cm.Data.Stream), &stream); jsonErr != nil {
			return nil, false, fmt.Errorf("failed to parse stream JSON: %w", jsonErr)
		}
		return collectKubeVirtRefs(stream, wantArches), true, nil
	}
	return nil, false, nil
}

// collectKubeVirtRefs extracts kubevirt digest-refs for the wanted architectures.
func collectKubeVirtRefs(stream coreOSStream, wantArches map[string]bool) []string {
	var refs []string
	for archName, archData := range stream.Architectures {
		if len(wantArches) > 0 && !wantArches[archName] {
			continue
		}
		if kv, ok := archData.Images["kubevirt"]; ok {
			kvRef := kv.DigestRef
			if kvRef == "" {
				kvRef = kv.Image
			}
			if kvRef != "" {
				refs = append(refs, kvRef)
			}
		}
	}
	return refs
}
func (r *ReleaseResolver) shortestPathNodes(graph *Graph, fromVersion, toVersion string) ([]Node, error) {
	return shortestPathNodes(graph, fromVersion, toVersion)
}

func shortestPathNodes(graph *Graph, fromVersion, toVersion string) ([]Node, error) {
	versionIdx := make(map[string]int, len(graph.Nodes))
	for i, node := range graph.Nodes {
		versionIdx[node.Version] = i
	}

	fromIdx, ok := versionIdx[fromVersion]
	if !ok {
		return nil, fmt.Errorf("version %s not found in graph", fromVersion)
	}
	toIdx, ok := versionIdx[toVersion]
	if !ok {
		return nil, fmt.Errorf("version %s not found in graph", toVersion)
	}

	adj := make(map[int][]int, len(graph.Nodes))
	for _, edge := range graph.Edges {
		if len(edge) != 2 {
			continue
		}
		// Skip edges that reference nodes outside the declared node array;
		// otherwise visited[next]/prev[next] would panic on a malformed graph.
		if edge[0] < 0 || edge[0] >= len(graph.Nodes) ||
			edge[1] < 0 || edge[1] >= len(graph.Nodes) {
			continue
		}
		adj[edge[0]] = append(adj[edge[0]], edge[1])
	}

	prev := make([]int, len(graph.Nodes))
	for i := range prev {
		prev[i] = -1
	}
	visited := make([]bool, len(graph.Nodes))
	visited[fromIdx] = true
	queue := []int{fromIdx}
	found := false

	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]
		if curr == toIdx {
			found = true
			break
		}
		for _, next := range adj[curr] {
			if next < 0 || next >= len(visited) {
				continue
			}
			if !visited[next] {
				visited[next] = true
				prev[next] = curr
				queue = append(queue, next)
			}
		}
	}

	if !found {
		return nil, fmt.Errorf("no upgrade path found from %s to %s", fromVersion, toVersion)
	}

	var path []int
	for curr := toIdx; curr != fromIdx; curr = prev[curr] {
		path = append([]int{curr}, path...)
	}
	path = append([]int{fromIdx}, path...)

	nodes := make([]Node, 0, len(path))
	for _, idx := range path {
		nodes = append(nodes, graph.Nodes[idx])
	}
	return nodes, nil
}
