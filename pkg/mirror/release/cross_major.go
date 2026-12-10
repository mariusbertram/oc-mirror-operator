package release

import (
	"container/heap"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/blang/semver/v4"
)

// ReasonNoUpgradePath is the warning reason reported when an explicit
// cross-major channel selection has no qualifying unconditional upgrade path
// in the configured Cincinnati channel graphs.
const ReasonNoUpgradePath = "NoUpgradePath"

// ChannelSpec describes a single configured release channel for cross-channel
// bridge resolution.
type ChannelSpec struct {
	Name         string
	MinVersion   string
	MaxVersion   string
	Full         bool
	ShortestPath bool
	PlatformType string // "" or "ocp" for OCP; "okd" for OKD
}

// ChannelResolution holds one channel's resolved nodes and raw Cincinnati graph
// for a single architecture.
type ChannelResolution struct {
	Channel ChannelSpec
	Nodes   []Node
	Graph   *Graph
}

// CrossMajorWarning describes a missing cross-major upgrade path for one
// architecture.
type CrossMajorWarning struct {
	Arch          string
	SourceChannel string
	TargetChannel string
	FromVersion   string
	ToVersion     string
	Reason        string
	Message       string
}

// CrossMajorPlan is the per-architecture cross-major bridge resolution result.
type CrossMajorPlan struct {
	Arch          string
	SourceChannel string
	TargetChannel string
	FromVersion   string
	ToVersion     string
	// PathNodes contains the full upgrade path from FromVersion to ToVersion
	// when a qualifying unconditional path exists.
	PathNodes []Node
	// BridgeNodes contains the intermediate nodes on PathNodes that were not
	// already selected by any configured channel for this architecture.
	BridgeNodes []Node
	// Warning is non-nil when no qualifying unconditional upgrade path was
	// found in the configured channel graphs.
	Warning *CrossMajorWarning
}

// MergeGraphs combines two Cincinnati graphs into a new graph. primary is
// added first so its node payload references take precedence when both graphs
// contain the same version (matching upstream oc-mirror's target-first merge).
// Only valid unconditional edges are copied and deduplicated.
func MergeGraphs(primary, secondary *Graph) *Graph {
	merged := &Graph{}
	versionIdx := make(map[string]int)
	seenEdges := make(map[[2]int]bool)

	addGraph := func(g *Graph) {
		if g == nil {
			return
		}
		idxMap := make([]int, len(g.Nodes))
		for i, node := range g.Nodes {
			if existing, ok := versionIdx[node.Version]; ok {
				idxMap[i] = existing
				// Fill in payload if primary lacked one.
				if merged.Nodes[existing].Image == "" && node.Image != "" {
					merged.Nodes[existing].Image = node.Image
				}
				continue
			}
			newIdx := len(merged.Nodes)
			merged.Nodes = append(merged.Nodes, node)
			versionIdx[node.Version] = newIdx
			idxMap[i] = newIdx
		}
		for _, edge := range g.Edges {
			if len(edge) != 2 {
				continue
			}
			if edge[0] < 0 || edge[0] >= len(g.Nodes) || edge[1] < 0 || edge[1] >= len(g.Nodes) {
				continue
			}
			from := idxMap[edge[0]]
			to := idxMap[edge[1]]
			if from == to {
				continue
			}
			key := [2]int{from, to}
			if seenEdges[key] {
				continue
			}
			seenEdges[key] = true
			merged.Edges = append(merged.Edges, []int{from, to})
		}
	}

	addGraph(primary)
	addGraph(secondary)
	return merged
}

// parsedChannelRes pairs a channel resolution with its parsed min/max semver
// bounds.
type parsedChannelRes struct {
	res    ChannelResolution
	minVer semver.Version
	minRaw string
	maxVer semver.Version
	maxRaw string
	hasVer bool
}

func collectParsedOCPChannels(resolutions []ChannelResolution) ([]parsedChannelRes, map[string]bool, map[string]bool) {
	var ocp []parsedChannelRes
	selectedVersions := make(map[string]bool)
	selectedImages := make(map[string]bool)

	for _, res := range resolutions {
		if res.Channel.PlatformType != "" && res.Channel.PlatformType != "ocp" {
			continue
		}
		if len(res.Nodes) == 0 {
			continue
		}
		pr := parsedChannelRes{res: res}
		for _, n := range res.Nodes {
			selectedVersions[n.Version] = true
			if n.Image != "" {
				selectedImages[n.Image] = true
			}
			sv, err := semver.ParseTolerant(n.Version)
			if err != nil {
				continue
			}
			if !pr.hasVer {
				pr.minVer, pr.minRaw = sv, n.Version
				pr.maxVer, pr.maxRaw = sv, n.Version
				pr.hasVer = true
				continue
			}
			if sv.LT(pr.minVer) {
				pr.minVer, pr.minRaw = sv, n.Version
			}
			if sv.GT(pr.maxVer) {
				pr.maxVer, pr.maxRaw = sv, n.Version
			}
		}
		if pr.hasVer {
			ocp = append(ocp, pr)
		}
	}
	return ocp, selectedVersions, selectedImages
}

func mergeChannelGraphs(targets, allChannels []ChannelResolution) *Graph {
	var merged *Graph
	seen := make(map[string]bool, len(allChannels))
	add := func(ch ChannelResolution) {
		if ch.Graph == nil || seen[ch.Channel.Name] {
			return
		}
		seen[ch.Channel.Name] = true
		if merged == nil {
			merged = MergeGraphs(ch.Graph, nil)
		} else {
			merged = MergeGraphs(merged, ch.Graph)
		}
	}
	for _, t := range targets {
		add(t)
	}
	for _, ch := range allChannels {
		add(ch)
	}
	return merged
}

func searchCrossMajorCandidates(sources, targets, allChannels []ChannelResolution, startRaw, targetRaw string, gaOnly bool, selectedVersions map[string]bool) (path []Node, sourceCh, targetCh string, startFound bool) {
	type searchCandidate struct {
		target ChannelResolution
		source *ChannelResolution
	}

	candidates := make([]searchCandidate, 0, (1+len(sources))*len(targets))
	for i := range targets {
		candidates = append(candidates, searchCandidate{target: targets[i]})
		for j := range sources {
			src := sources[j]
			candidates = append(candidates, searchCandidate{target: targets[i], source: &src})
		}
	}

	for _, cand := range candidates {
		if !graphContainsVersion(cand.target.Graph, targetRaw) {
			continue
		}
		g := cand.target.Graph
		if cand.source != nil {
			if !graphContainsVersion(cand.source.Graph, startRaw) {
				continue
			}
			g = MergeGraphs(cand.target.Graph, cand.source.Graph)
		}
		foundPath, foundStart := shortestCrossMajorPath(g, startRaw, targetRaw, gaOnly, selectedVersions)
		if foundStart {
			startFound = true
		}
		if len(foundPath) > 0 {
			srcName := sources[0].Channel.Name
			if cand.source != nil {
				srcName = cand.source.Channel.Name
			}
			return foundPath, srcName, cand.target.Channel.Name, true
		}
	}

	// Final fallback when 3+ OCP channels are configured: merge all configured
	// OCP channel graphs (target-first, in deterministic spec order) so
	// intermediate channels (e.g. stable-4.22 between stable-4.21 and
	// stable-5.0) supply multi-hop bridge edges and releases.
	if len(allChannels) > 2 {
		if merged := mergeChannelGraphs(targets, allChannels); merged != nil {
			foundPath, foundStart := shortestCrossMajorPath(merged, startRaw, targetRaw, gaOnly, selectedVersions)
			if foundStart {
				startFound = true
			}
			if len(foundPath) > 0 {
				return foundPath, sources[0].Channel.Name, targets[0].Channel.Name, true
			}
		}
	}

	return nil, sources[0].Channel.Name, targets[0].Channel.Name, startFound
}

// ResolveCrossMajorForArch determines whether resolutions contain an explicit
// cross-major OCP selection (for example a 4.x channel and a 5.x channel) for
// arch and resolves the required intermediate bridge releases using supported
// unconditional Cincinnati edges.
//
// Search order mirrors upstream oc-mirror:
//  1. Target channel graph alone (must contain the highest selected release).
//  2. Merged target + source channel graphs (target first so target payloads win).
//  3. Other configured OCP channels tied on the same start or target version,
//     in deterministic spec order (target alone, then target merged with source).
//  4. All configured OCP channel graphs merged (target first, in deterministic
//     spec order) so intermediate channels supply multi-hop bridge edges.
//
// Pre-release nodes are skipped when both start and target releases are
// generally available. Returns nil when the selection does not span multiple
// major OCP versions.
func ResolveCrossMajorForArch(arch string, resolutions []ChannelResolution) *CrossMajorPlan {
	if arch == "" {
		arch = "amd64"
	}

	ocp, selectedVersions, selectedImages := collectParsedOCPChannels(resolutions)
	if len(ocp) < 2 {
		return nil
	}

	startSV, startRaw := ocp[0].minVer, ocp[0].minRaw
	targetSV, targetRaw := ocp[0].maxVer, ocp[0].maxRaw
	for _, pr := range ocp[1:] {
		if pr.minVer.LT(startSV) {
			startSV, startRaw = pr.minVer, pr.minRaw
		}
		if pr.maxVer.GT(targetSV) {
			targetSV, targetRaw = pr.maxVer, pr.maxRaw
		}
	}

	if startSV.Major >= targetSV.Major {
		return nil
	}

	allChannels := make([]ChannelResolution, 0, len(ocp))
	var sources []ChannelResolution
	var targets []ChannelResolution
	for _, pr := range ocp {
		allChannels = append(allChannels, pr.res)
		if pr.minVer.EQ(startSV) {
			sources = append(sources, pr.res)
		}
		if pr.maxVer.EQ(targetSV) {
			targets = append(targets, pr.res)
		}
	}

	gaOnly := len(startSV.Pre) == 0 && len(targetSV.Pre) == 0
	path, sourceChannel, targetChannel, startFound := searchCrossMajorCandidates(sources, targets, allChannels, startRaw, targetRaw, gaOnly, selectedVersions)

	plan := &CrossMajorPlan{
		Arch:          arch,
		SourceChannel: sourceChannel,
		TargetChannel: targetChannel,
		FromVersion:   startRaw,
		ToVersion:     targetRaw,
	}
	if len(path) > 0 {
		plan.PathNodes = path
		plan.BridgeNodes = missingBridgeNodes(path, selectedVersions, selectedImages)
		return plan
	}

	detail := noPathDetail(allChannels, startRaw, startFound, gaOnly)
	reason := fmt.Sprintf("no qualifying unconditional upgrade path from %s in channel %q to %s in channel %q for architecture %s (conditional edges are not followed): %s",
		startRaw, sourceChannel, targetRaw, targetChannel, arch, detail)
	plan.Warning = &CrossMajorWarning{
		Arch:          arch,
		SourceChannel: sourceChannel,
		TargetChannel: targetChannel,
		FromVersion:   startRaw,
		ToVersion:     targetRaw,
		Reason:        ReasonNoUpgradePath,
		Message:       fmt.Sprintf("%s: %s; only the individually selected releases will be mirrored and the mirror may not be upgrade-ready", ReasonNoUpgradePath, reason),
	}
	return plan
}

// ResolvedBridgeSignature computes a stable SHA-256 fingerprint of the resolved
// cross-major bridge nodes (per architecture) and any cross-major warnings.
//
// Unlike ResolvedSignature (which returns "" for an empty node list), this
// always returns a non-empty hash once cross-major resolution has run so cache
// comparisons distinguish "never cached" ("") from "direct path needs zero
// bridge nodes", "path needs bridge X", and "no path warning".
func ResolvedBridgeSignature(nodesByArch map[string][]Node, warnings []CrossMajorWarning) string {
	var parts []string
	arches := make([]string, 0, len(nodesByArch))
	for arch := range nodesByArch {
		arches = append(arches, arch)
	}
	sort.Strings(arches)
	for _, arch := range arches {
		nodes := append([]Node(nil), nodesByArch[arch]...)
		sort.Slice(nodes, func(i, j int) bool {
			if nodes[i].Version != nodes[j].Version {
				return nodes[i].Version < nodes[j].Version
			}
			return nodes[i].Image < nodes[j].Image
		})
		for _, n := range nodes {
			parts = append(parts, fmt.Sprintf("node:%s:%s:%s", arch, n.Version, n.Image))
		}
	}
	warns := append([]CrossMajorWarning(nil), warnings...)
	sort.Slice(warns, func(i, j int) bool {
		if warns[i].Arch != warns[j].Arch {
			return warns[i].Arch < warns[j].Arch
		}
		if warns[i].FromVersion != warns[j].FromVersion {
			return warns[i].FromVersion < warns[j].FromVersion
		}
		if warns[i].ToVersion != warns[j].ToVersion {
			return warns[i].ToVersion < warns[j].ToVersion
		}
		return warns[i].Message < warns[j].Message
	})
	for _, w := range warns {
		parts = append(parts, fmt.Sprintf("warn:%s:%s:%s:%s:%s", w.Arch, w.FromVersion, w.ToVersion, w.Reason, w.Message))
	}

	h := sha256.New()
	_, _ = h.Write([]byte("bridge:v1\x00"))
	for _, p := range parts {
		_, _ = h.Write([]byte(p))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func graphContainsVersion(g *Graph, version string) bool {
	if g == nil {
		return false
	}
	for _, n := range g.Nodes {
		if n.Version == version {
			return true
		}
	}
	return false
}

func missingBridgeNodes(path []Node, selectedVersions, selectedImages map[string]bool) []Node {
	var bridge []Node
	seenVersion := make(map[string]bool)
	seenImage := make(map[string]bool)
	for _, n := range path {
		if selectedVersions[n.Version] || (n.Image != "" && selectedImages[n.Image]) {
			continue
		}
		if seenVersion[n.Version] || (n.Image != "" && seenImage[n.Image]) {
			continue
		}
		seenVersion[n.Version] = true
		if n.Image != "" {
			seenImage[n.Image] = true
		}
		bridge = append(bridge, n)
	}
	return bridge
}

func noPathDetail(searched []ChannelResolution, startVer string, startFound, gaOnly bool) string {
	seen := make(map[string]bool, len(searched))
	names := make([]string, 0, len(searched))
	for _, r := range searched {
		if !seen[r.Channel.Name] {
			seen[r.Channel.Name] = true
			names = append(names, strconv.Quote(r.Channel.Name))
		}
	}
	sort.Strings(names)
	chList := strings.Join(names, ", ")
	if !startFound {
		return fmt.Sprintf("start version %s is not in the searched channel graphs (%s)", startVer, chList)
	}
	if gaOnly {
		return fmt.Sprintf("the searched channel graphs (%s) publish no unconditional update path through generally available releases", chList)
	}
	return fmt.Sprintf("the searched channel graphs (%s) publish no unconditional update path", chList)
}

type pathCost struct {
	hops  int
	extra int
}

func (c pathCost) less(other pathCost) bool {
	if c.hops != other.hops {
		return c.hops < other.hops
	}
	return c.extra < other.extra
}

type pathQueueItem struct {
	idx     int
	cost    pathCost
	version string
}

type pathPriorityQueue []pathQueueItem

func (pq pathPriorityQueue) Len() int { return len(pq) }
func (pq pathPriorityQueue) Less(i, j int) bool {
	if pq[i].cost != pq[j].cost {
		return pq[i].cost.less(pq[j].cost)
	}
	return pq[i].version < pq[j].version
}
func (pq pathPriorityQueue) Swap(i, j int) { pq[i], pq[j] = pq[j], pq[i] }
func (pq *pathPriorityQueue) Push(x any)   { *pq = append(*pq, x.(pathQueueItem)) }
func (pq *pathPriorityQueue) Pop() any {
	old := *pq
	n := len(old)
	item := old[n-1]
	*pq = old[:n-1]
	return item
}

func buildCrossMajorAdjacency(graph *Graph, fromIdx, toIdx int, gaOnly bool) [][]int {
	allowed := make([]bool, len(graph.Nodes))
	for i, node := range graph.Nodes {
		if i == fromIdx || i == toIdx || !gaOnly {
			allowed[i] = true
			continue
		}
		sv, err := semver.ParseTolerant(node.Version)
		if err == nil && len(sv.Pre) == 0 {
			allowed[i] = true
		}
	}

	adj := make([][]int, len(graph.Nodes))
	for _, edge := range graph.Edges {
		if len(edge) != 2 {
			continue
		}
		u, v := edge[0], edge[1]
		if u < 0 || u >= len(graph.Nodes) || v < 0 || v >= len(graph.Nodes) || u == v {
			continue
		}
		if !allowed[u] || !allowed[v] {
			continue
		}
		adj[u] = append(adj[u], v)
	}
	for u := range adj {
		sort.Slice(adj[u], func(i, j int) bool {
			return graph.Nodes[adj[u][i]].Version < graph.Nodes[adj[u][j]].Version
		})
	}
	return adj
}

func reconstructPath(graph *Graph, prev []int, fromIdx, toIdx int) []Node {
	var idxs []int
	for curr := toIdx; curr != -1; curr = prev[curr] {
		idxs = append(idxs, curr)
		if curr == fromIdx {
			break
		}
	}
	for i, j := 0, len(idxs)-1; i < j; i, j = i+1, j-1 {
		idxs[i], idxs[j] = idxs[j], idxs[i]
	}

	path := make([]Node, 0, len(idxs))
	for _, idx := range idxs {
		path = append(path, graph.Nodes[idx])
	}
	return path
}

// shortestCrossMajorPath finds a minimum-hop unconditional upgrade path from
// fromVersion to toVersion in graph. Among equal-hop paths it prefers nodes
// already present in preferredVersions (to avoid adding redundant intermediate
// releases) and breaks remaining ties deterministically by version string.
// When gaOnly is true, intermediate pre-release nodes are skipped.
func shortestCrossMajorPath(graph *Graph, fromVersion, toVersion string, gaOnly bool, preferredVersions map[string]bool) ([]Node, bool) {
	if graph == nil {
		return nil, false
	}
	versionIdx := make(map[string]int, len(graph.Nodes))
	for i, node := range graph.Nodes {
		if _, exists := versionIdx[node.Version]; !exists {
			versionIdx[node.Version] = i
		}
	}

	fromIdx, ok := versionIdx[fromVersion]
	if !ok {
		return nil, false
	}
	toIdx, ok := versionIdx[toVersion]
	if !ok {
		return nil, true
	}
	if fromIdx == toIdx {
		return []Node{graph.Nodes[fromIdx]}, true
	}

	adj := buildCrossMajorAdjacency(graph, fromIdx, toIdx, gaOnly)

	const inf = int(^uint(0) >> 1)
	dist := make([]pathCost, len(graph.Nodes))
	prev := make([]int, len(graph.Nodes))
	for i := range dist {
		dist[i] = pathCost{hops: inf, extra: inf}
		prev[i] = -1
	}
	dist[fromIdx] = pathCost{hops: 0, extra: 0}

	pq := &pathPriorityQueue{{idx: fromIdx, cost: dist[fromIdx], version: graph.Nodes[fromIdx].Version}}
	heap.Init(pq)

	for pq.Len() > 0 {
		curr := heap.Pop(pq).(pathQueueItem)
		if curr.cost != dist[curr.idx] {
			continue
		}
		if curr.idx == toIdx {
			break
		}
		for _, next := range adj[curr.idx] {
			extra := 1
			if preferredVersions[graph.Nodes[next].Version] {
				extra = 0
			}
			nextCost := pathCost{
				hops:  curr.cost.hops + 1,
				extra: curr.cost.extra + extra,
			}
			if nextCost.less(dist[next]) {
				dist[next] = nextCost
				prev[next] = curr.idx
				heap.Push(pq, pathQueueItem{idx: next, cost: nextCost, version: graph.Nodes[next].Version})
			}
		}
	}

	if dist[toIdx].hops == inf {
		return nil, true
	}

	return reconstructPath(graph, prev, fromIdx, toIdx), true
}
