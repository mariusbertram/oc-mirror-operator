package release

import (
	"strings"
	"testing"
)

const testBridge4227 = "4.22.7"

func TestMergeGraphs(t *testing.T) {
	primary := &Graph{
		Nodes: []Node{
			{Version: testBridge4227, Image: "quay.io/ocp/release@sha256:target-4227"},
			{Version: "5.0.0", Image: "quay.io/ocp/release@sha256:target-500"},
		},
		Edges: [][]int{
			{0, 1},
			{0, 99}, // invalid index, skipped
			{1, 1},  // self-loop, skipped
		},
	}
	secondary := &Graph{
		Nodes: []Node{
			{Version: "4.22.0", Image: "quay.io/ocp/release@sha256:source-4220"},
			{Version: testBridge4227, Image: "quay.io/ocp/release@sha256:source-4227"},
		},
		Edges: [][]int{
			{0, 1},
			{0, 1},  // duplicate edge
			{-1, 1}, // invalid index
		},
	}

	merged := MergeGraphs(primary, secondary)
	if len(merged.Nodes) != 3 {
		t.Fatalf("len(Nodes) = %d, want 3: %+v", len(merged.Nodes), merged.Nodes)
	}
	byVer := make(map[string]string, len(merged.Nodes))
	for _, n := range merged.Nodes {
		byVer[n.Version] = n.Image
	}
	if byVer[testBridge4227] != "quay.io/ocp/release@sha256:target-4227" {
		t.Errorf("primary payload must win on version collision, got %q", byVer[testBridge4227])
	}
	if byVer["4.22.0"] != "quay.io/ocp/release@sha256:source-4220" {
		t.Errorf("secondary-only node missing, got %q", byVer["4.22.0"])
	}
	if len(merged.Edges) != 2 {
		t.Fatalf("len(Edges) = %d, want 2: %+v", len(merged.Edges), merged.Edges)
	}
}

func TestResolveCrossMajorForArch_MissingIntermediatePatches(t *testing.T) {
	t.Run("discovers intermediate patch missing from independent channel selections", func(t *testing.T) {
		g422 := &Graph{
			Nodes: []Node{
				{Version: "4.22.0", Image: "quay.io/ocp/release@sha256:4220"},
				{Version: "4.22.5", Image: "quay.io/ocp/release@sha256:4225"},
				{Version: testBridge4227, Image: "quay.io/ocp/release@sha256:4227"},
			},
			Edges: [][]int{{0, 1}, {1, 2}},
		}
		g50 := &Graph{
			Nodes: []Node{
				{Version: testBridge4227, Image: "quay.io/ocp/release@sha256:4227"},
				{Version: "5.0.0", Image: "quay.io/ocp/release@sha256:500"},
				{Version: "5.0.2", Image: "quay.io/ocp/release@sha256:502"},
			},
			Edges: [][]int{{0, 1}, {1, 2}},
		}

		plan := ResolveCrossMajorForArch("amd64", []ChannelResolution{
			{
				Channel: ChannelSpec{Name: "stable-4.22", MinVersion: "4.22.0", MaxVersion: "4.22.5"},
				Nodes:   g422.Nodes[:2],
				Graph:   g422,
			},
			{
				Channel: ChannelSpec{Name: "stable-5.0", MinVersion: "5.0.0", MaxVersion: "5.0.2"},
				Nodes:   g50.Nodes[1:],
				Graph:   g50,
			},
		})
		if plan == nil || plan.Warning != nil {
			t.Fatalf("plan = %+v", plan)
		}
		if len(plan.BridgeNodes) != 1 || plan.BridgeNodes[0].Version != testBridge4227 {
			t.Fatalf("BridgeNodes = %+v, want [%s]", plan.BridgeNodes, testBridge4227)
		}
		if plan.FromVersion != "4.22.0" || plan.ToVersion != "5.0.2" {
			t.Errorf("FromVersion/ToVersion = %s->%s, want 4.22.0->5.0.2", plan.FromVersion, plan.ToVersion)
		}
	})

	t.Run("discovers multi-hop intermediate patches in order", func(t *testing.T) {
		g422 := &Graph{
			Nodes: []Node{
				{Version: "4.22.0", Image: "quay.io/ocp/release@sha256:4220"},
				{Version: "4.22.3", Image: "quay.io/ocp/release@sha256:4223"},
				{Version: testBridge4227, Image: "quay.io/ocp/release@sha256:4227"},
			},
			Edges: [][]int{{0, 1}, {1, 2}},
		}
		g50 := &Graph{
			Nodes: []Node{
				{Version: testBridge4227, Image: "quay.io/ocp/release@sha256:4227"},
				{Version: "5.0.0", Image: "quay.io/ocp/release@sha256:500"},
			},
			Edges: [][]int{{0, 1}},
		}

		plan := ResolveCrossMajorForArch("amd64", []ChannelResolution{
			{Channel: ChannelSpec{Name: "stable-4.22", MaxVersion: "4.22.0"}, Nodes: g422.Nodes[:1], Graph: g422},
			{Channel: ChannelSpec{Name: "stable-5.0", MaxVersion: "5.0.0"}, Nodes: g50.Nodes[1:], Graph: g50},
		})
		if plan == nil || plan.Warning != nil {
			t.Fatalf("plan = %+v", plan)
		}
		if len(plan.BridgeNodes) != 2 || plan.BridgeNodes[0].Version != "4.22.3" || plan.BridgeNodes[1].Version != testBridge4227 {
			t.Fatalf("BridgeNodes = %+v, want [4.22.3, %s]", plan.BridgeNodes, testBridge4227)
		}
	})

	t.Run("adds no bridge nodes when direct supported edge already exists among selected releases", func(t *testing.T) {
		g422 := &Graph{
			Nodes: []Node{
				{Version: "4.22.0", Image: "quay.io/ocp/release@sha256:4220"},
				{Version: "4.22.5", Image: "quay.io/ocp/release@sha256:4225"},
			},
			Edges: [][]int{{0, 1}},
		}
		g50 := &Graph{
			Nodes: []Node{
				{Version: "4.22.5", Image: "quay.io/ocp/release@sha256:4225"},
				{Version: "5.0.0", Image: "quay.io/ocp/release@sha256:500"},
			},
			Edges: [][]int{{0, 1}},
		}

		plan := ResolveCrossMajorForArch("amd64", []ChannelResolution{
			{Channel: ChannelSpec{Name: "stable-4.22"}, Nodes: g422.Nodes, Graph: g422},
			{Channel: ChannelSpec{Name: "stable-5.0"}, Nodes: g50.Nodes[1:], Graph: g50},
		})
		if plan == nil || plan.Warning != nil {
			t.Fatalf("plan = %+v", plan)
		}
		if len(plan.BridgeNodes) != 0 || len(plan.PathNodes) != 3 {
			t.Fatalf("BridgeNodes=%+v PathNodes=%+v, want 0 bridges and 3 path nodes", plan.BridgeNodes, plan.PathNodes)
		}
	})

	t.Run("breaks equal-hop ties by preferring already-selected releases", func(t *testing.T) {
		g422 := &Graph{
			Nodes: []Node{
				{Version: "4.22.0", Image: "quay.io/ocp/release@sha256:4220"},
				{Version: "4.22.3", Image: "quay.io/ocp/release@sha256:4223"},
				{Version: "4.22.5", Image: "quay.io/ocp/release@sha256:4225"},
				{Version: testBridge4227, Image: "quay.io/ocp/release@sha256:4227"},
			},
			Edges: [][]int{{0, 1}, {1, 3}, {0, 2}, {2, 3}},
		}
		g50 := &Graph{
			Nodes: []Node{
				{Version: testBridge4227, Image: "quay.io/ocp/release@sha256:4227"},
				{Version: "5.0.0", Image: "quay.io/ocp/release@sha256:500"},
			},
			Edges: [][]int{{0, 1}},
		}

		plan := ResolveCrossMajorForArch("amd64", []ChannelResolution{
			{Channel: ChannelSpec{Name: "stable-4.22"}, Nodes: []Node{g422.Nodes[0], g422.Nodes[2]}, Graph: g422},
			{Channel: ChannelSpec{Name: "stable-5.0"}, Nodes: g50.Nodes[1:], Graph: g50},
		})
		if plan == nil || plan.Warning != nil {
			t.Fatalf("plan = %+v", plan)
		}
		if len(plan.BridgeNodes) != 1 || plan.BridgeNodes[0].Version != testBridge4227 {
			t.Fatalf("BridgeNodes = %+v, want only [%s]", plan.BridgeNodes, testBridge4227)
		}
	})
}

func TestResolveCrossMajorForArch_TargetPrecedenceAndTiedChannels(t *testing.T) {
	t.Run("prefers target graph payload and allows pre-release target paths", func(t *testing.T) {
		cases := []struct {
			name        string
			srcNode     Node
			tgtChannel  string
			tgtNodes    []Node
			wantVersion string
			wantImage   string
		}{
			{
				name:       "target graph already has full GA path",
				srcNode:    Node{Version: "4.22.0", Image: "quay.io/ocp/release@sha256:src-4220"},
				tgtChannel: "stable-5.0",
				tgtNodes: []Node{
					{Version: "4.22.0", Image: "quay.io/ocp/release@sha256:tgt-4220"},
					{Version: testBridge4227, Image: "quay.io/ocp/release@sha256:tgt-4227"},
					{Version: "5.0.0", Image: "quay.io/ocp/release@sha256:tgt-500"},
				},
				wantVersion: testBridge4227,
				wantImage:   "quay.io/ocp/release@sha256:tgt-4227",
			},
			{
				name:       "pre-release intermediate allowed when target is pre-release",
				srcNode:    Node{Version: "4.22.5", Image: "quay.io/ocp/release@sha256:4225"},
				tgtChannel: "candidate-5.0",
				tgtNodes: []Node{
					{Version: "4.22.5", Image: "quay.io/ocp/release@sha256:4225"},
					{Version: "5.0.0-rc.1", Image: "quay.io/ocp/release@sha256:500rc1"},
					{Version: "5.0.0-rc.2", Image: "quay.io/ocp/release@sha256:500rc2"},
				},
				wantVersion: "5.0.0-rc.1",
				wantImage:   "quay.io/ocp/release@sha256:500rc1",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				gSrc := &Graph{Nodes: []Node{tc.srcNode}}
				gTgt := &Graph{Nodes: tc.tgtNodes, Edges: [][]int{{0, 1}, {1, 2}}}
				plan := ResolveCrossMajorForArch("amd64", []ChannelResolution{
					{Channel: ChannelSpec{Name: "stable-4.22"}, Nodes: gSrc.Nodes, Graph: gSrc},
					{Channel: ChannelSpec{Name: tc.tgtChannel}, Nodes: gTgt.Nodes[2:], Graph: gTgt},
				})
				if plan == nil || plan.Warning != nil {
					t.Fatalf("plan = %+v", plan)
				}
				if len(plan.BridgeNodes) != 1 || plan.BridgeNodes[0].Version != tc.wantVersion || plan.BridgeNodes[0].Image != tc.wantImage {
					t.Fatalf("BridgeNodes = %+v, want %s (%s)", plan.BridgeNodes, tc.wantVersion, tc.wantImage)
				}
			})
		}
	})

	t.Run("searches tied configured channels when primary pair has no path", func(t *testing.T) {
		g422 := &Graph{
			Nodes: []Node{
				{Version: "4.22.0", Image: "quay.io/ocp/release@sha256:4220"},
				{Version: testBridge4227, Image: "quay.io/ocp/release@sha256:4227"},
			},
			Edges: [][]int{{0, 1}},
		}
		gStable50 := &Graph{
			Nodes: []Node{{Version: "5.0.1", Image: "quay.io/ocp/release@sha256:501"}},
		}
		gFast50 := &Graph{
			Nodes: []Node{
				{Version: testBridge4227, Image: "quay.io/ocp/release@sha256:4227"},
				{Version: "5.0.1", Image: "quay.io/ocp/release@sha256:501"},
			},
			Edges: [][]int{{0, 1}},
		}

		plan := ResolveCrossMajorForArch("amd64", []ChannelResolution{
			{Channel: ChannelSpec{Name: "stable-4.22"}, Nodes: g422.Nodes[:1], Graph: g422},
			{Channel: ChannelSpec{Name: "stable-5.0"}, Nodes: gStable50.Nodes, Graph: gStable50},
			{Channel: ChannelSpec{Name: "fast-5.0"}, Nodes: gFast50.Nodes[1:], Graph: gFast50},
		})
		if plan == nil || plan.Warning != nil {
			t.Fatalf("plan = %+v", plan)
		}
		if len(plan.BridgeNodes) != 1 || plan.BridgeNodes[0].Version != testBridge4227 || plan.TargetChannel != "fast-5.0" {
			t.Fatalf("plan = %+v, want bridge %s via fast-5.0", plan, testBridge4227)
		}
	})
}

func TestResolveCrossMajorForArch_ThreeOrMoreChannels(t *testing.T) {
	t.Run("uses intermediate channel graph to connect 4.21 -> 4.22 -> 5.0", func(t *testing.T) {
		g421 := &Graph{
			Nodes: []Node{{Version: "4.21.5", Image: "quay.io/ocp/release@sha256:4215"}},
		}
		g422 := &Graph{
			Nodes: []Node{
				{Version: "4.21.5", Image: "quay.io/ocp/release@sha256:4215"},
				{Version: "4.22.3", Image: "quay.io/ocp/release@sha256:4223"},
			},
			Edges: [][]int{{0, 1}},
		}
		g50 := &Graph{
			Nodes: []Node{
				{Version: "4.22.3", Image: "quay.io/ocp/release@sha256:4223"},
				{Version: "5.0.1", Image: "quay.io/ocp/release@sha256:501"},
			},
			Edges: [][]int{{0, 1}},
		}

		plan := ResolveCrossMajorForArch("amd64", []ChannelResolution{
			{Channel: ChannelSpec{Name: "stable-4.21"}, Nodes: g421.Nodes, Graph: g421},
			{Channel: ChannelSpec{Name: "stable-4.22"}, Nodes: g422.Nodes[1:], Graph: g422},
			{Channel: ChannelSpec{Name: "stable-5.0"}, Nodes: g50.Nodes[1:], Graph: g50},
		})
		if plan == nil || plan.Warning != nil {
			t.Fatalf("expected clean resolution via intermediate channel, got %+v", plan)
		}
		if len(plan.BridgeNodes) != 0 {
			t.Fatalf("BridgeNodes = %+v, want none since 4.22.3 is already selected", plan.BridgeNodes)
		}
		if len(plan.PathNodes) != 3 || plan.PathNodes[0].Version != "4.21.5" || plan.PathNodes[1].Version != "4.22.3" || plan.PathNodes[2].Version != "5.0.1" {
			t.Fatalf("PathNodes = %+v, want [4.21.5, 4.22.3, 5.0.1]", plan.PathNodes)
		}
	})

	t.Run("adds unselected bridge release supplied by intermediate channel", func(t *testing.T) {
		g421 := &Graph{
			Nodes: []Node{{Version: "4.21.5", Image: "quay.io/ocp/release@sha256:4215"}},
		}
		g422 := &Graph{
			Nodes: []Node{
				{Version: "4.21.5", Image: "quay.io/ocp/release@sha256:4215"},
				{Version: "4.22.3", Image: "quay.io/ocp/release@sha256:4223"},
				{Version: testBridge4227, Image: "quay.io/ocp/release@sha256:4227"},
			},
			Edges: [][]int{{0, 1}, {1, 2}},
		}
		g50 := &Graph{
			Nodes: []Node{
				{Version: testBridge4227, Image: "quay.io/ocp/release@sha256:4227"},
				{Version: "5.0.1", Image: "quay.io/ocp/release@sha256:501"},
			},
			Edges: [][]int{{0, 1}},
		}

		plan := ResolveCrossMajorForArch("amd64", []ChannelResolution{
			{Channel: ChannelSpec{Name: "stable-4.21"}, Nodes: g421.Nodes, Graph: g421},
			{Channel: ChannelSpec{Name: "stable-4.22"}, Nodes: []Node{g422.Nodes[1]}, Graph: g422},
			{Channel: ChannelSpec{Name: "stable-5.0"}, Nodes: g50.Nodes[1:], Graph: g50},
		})
		if plan == nil || plan.Warning != nil {
			t.Fatalf("expected clean resolution with bridge node, got %+v", plan)
		}
		if len(plan.BridgeNodes) != 1 || plan.BridgeNodes[0].Version != testBridge4227 {
			t.Fatalf("BridgeNodes = %+v, want [%s]", plan.BridgeNodes, testBridge4227)
		}
	})

	t.Run("lists all searched channels in NoUpgradePath warning when disconnected", func(t *testing.T) {
		g421 := &Graph{Nodes: []Node{{Version: "4.21.5", Image: "quay.io/ocp/release@sha256:4215"}}}
		g422 := &Graph{Nodes: []Node{{Version: "4.22.3", Image: "quay.io/ocp/release@sha256:4223"}}}
		g50 := &Graph{Nodes: []Node{{Version: "5.0.1", Image: "quay.io/ocp/release@sha256:501"}}}

		plan := ResolveCrossMajorForArch("amd64", []ChannelResolution{
			{Channel: ChannelSpec{Name: "stable-4.21"}, Nodes: g421.Nodes, Graph: g421},
			{Channel: ChannelSpec{Name: "stable-4.22"}, Nodes: g422.Nodes, Graph: g422},
			{Channel: ChannelSpec{Name: "stable-5.0"}, Nodes: g50.Nodes, Graph: g50},
		})
		if plan == nil || plan.Warning == nil {
			t.Fatalf("expected NoUpgradePath warning, got %+v", plan)
		}
		for _, want := range []string{`"stable-4.21"`, `"stable-4.22"`, `"stable-5.0"`} {
			if !strings.Contains(plan.Warning.Message, want) {
				t.Errorf("warning message %q missing searched channel %s", plan.Warning.Message, want)
			}
		}
	})
}

func TestResolveCrossMajorForArch_ArchSpecificAndWarnings(t *testing.T) {
	t.Run("resolves architecture-specific bridge releases independently", func(t *testing.T) {
		amd422 := &Graph{
			Nodes: []Node{
				{Version: "4.22.0", Image: "quay.io/ocp/release@sha256:amd-4220"},
				{Version: testBridge4227, Image: "quay.io/ocp/release@sha256:amd-4227"},
			},
			Edges: [][]int{{0, 1}},
		}
		amd50 := &Graph{
			Nodes: []Node{
				{Version: testBridge4227, Image: "quay.io/ocp/release@sha256:amd-4227"},
				{Version: "5.0.0", Image: "quay.io/ocp/release@sha256:amd-500"},
			},
			Edges: [][]int{{0, 1}},
		}
		arm422 := &Graph{
			Nodes: []Node{
				{Version: "4.22.0", Image: "quay.io/ocp/release@sha256:arm-4220"},
				{Version: "4.22.8", Image: "quay.io/ocp/release@sha256:arm-4228"},
			},
			Edges: [][]int{{0, 1}},
		}
		arm50 := &Graph{
			Nodes: []Node{
				{Version: "4.22.8", Image: "quay.io/ocp/release@sha256:arm-4228"},
				{Version: "5.0.0", Image: "quay.io/ocp/release@sha256:arm-500"},
			},
			Edges: [][]int{{0, 1}},
		}

		amdPlan := ResolveCrossMajorForArch("amd64", []ChannelResolution{
			{Channel: ChannelSpec{Name: "stable-4.22"}, Nodes: amd422.Nodes[:1], Graph: amd422},
			{Channel: ChannelSpec{Name: "stable-5.0"}, Nodes: amd50.Nodes[1:], Graph: amd50},
		})
		armPlan := ResolveCrossMajorForArch("arm64", []ChannelResolution{
			{Channel: ChannelSpec{Name: "stable-4.22"}, Nodes: arm422.Nodes[:1], Graph: arm422},
			{Channel: ChannelSpec{Name: "stable-5.0"}, Nodes: arm50.Nodes[1:], Graph: arm50},
		})

		if amdPlan == nil || len(amdPlan.BridgeNodes) != 1 || amdPlan.BridgeNodes[0].Version != testBridge4227 {
			t.Fatalf("amd64 plan = %+v, want bridge [%s]", amdPlan, testBridge4227)
		}
		if armPlan == nil || len(armPlan.BridgeNodes) != 1 || armPlan.BridgeNodes[0].Version != "4.22.8" {
			t.Fatalf("arm64 plan = %+v, want bridge [4.22.8]", armPlan)
		}
	})

	t.Run("reports visible NoUpgradePath warning when no unconditional path exists", func(t *testing.T) {
		g422 := &Graph{Nodes: []Node{{Version: "4.22.1", Image: "quay.io/ocp/release@sha256:4221"}}}
		g50 := &Graph{Nodes: []Node{{Version: "5.0.1", Image: "quay.io/ocp/release@sha256:501"}}}

		plan := ResolveCrossMajorForArch("ppc64le", []ChannelResolution{
			{Channel: ChannelSpec{Name: "stable-4.22"}, Nodes: g422.Nodes, Graph: g422},
			{Channel: ChannelSpec{Name: "stable-5.0"}, Nodes: g50.Nodes, Graph: g50},
		})
		if plan == nil || plan.Warning == nil {
			t.Fatalf("expected plan with warning, got %+v", plan)
		}
		if len(plan.BridgeNodes) != 0 || plan.Warning.Reason != ReasonNoUpgradePath {
			t.Fatalf("unexpected plan: %+v", plan)
		}
		for _, want := range []string{"NoUpgradePath", "4.22.1", "5.0.1", "stable-4.22", "stable-5.0", "ppc64le"} {
			if !strings.Contains(plan.Warning.Message, want) {
				t.Errorf("warning message %q missing %q", plan.Warning.Message, want)
			}
		}
	})

	t.Run("skips pre-release intermediates when start and target are GA", func(t *testing.T) {
		g422 := &Graph{Nodes: []Node{{Version: "4.22.5", Image: "quay.io/ocp/release@sha256:4225"}}}
		g50 := &Graph{
			Nodes: []Node{
				{Version: "4.22.5", Image: "quay.io/ocp/release@sha256:4225"},
				{Version: "5.0.0-rc.1", Image: "quay.io/ocp/release@sha256:500rc1"},
				{Version: "5.0.0", Image: "quay.io/ocp/release@sha256:500"},
			},
			Edges: [][]int{{0, 1}, {1, 2}},
		}

		plan := ResolveCrossMajorForArch("amd64", []ChannelResolution{
			{Channel: ChannelSpec{Name: "stable-4.22"}, Nodes: g422.Nodes, Graph: g422},
			{Channel: ChannelSpec{Name: "stable-5.0"}, Nodes: g50.Nodes[2:], Graph: g50},
		})
		if plan == nil || plan.Warning == nil || len(plan.BridgeNodes) != 0 {
			t.Fatalf("expected NoUpgradePath warning without bridge nodes, got %+v", plan)
		}
		if !strings.Contains(plan.Warning.Message, "generally available") {
			t.Errorf("expected GA mention in warning, got %q", plan.Warning.Message)
		}
	})

	t.Run("ignores same-major channels and OKD channels", func(t *testing.T) {
		g416 := &Graph{Nodes: []Node{{Version: "4.16.1", Image: "quay.io/a@sha256:1"}}}
		g417 := &Graph{Nodes: []Node{{Version: "4.17.1", Image: "quay.io/a@sha256:2"}}}
		if plan := ResolveCrossMajorForArch("amd64", []ChannelResolution{
			{Channel: ChannelSpec{Name: "stable-4.16"}, Nodes: g416.Nodes, Graph: g416},
			{Channel: ChannelSpec{Name: "stable-4.17"}, Nodes: g417.Nodes, Graph: g417},
		}); plan != nil {
			t.Fatalf("expected nil for same-major channels, got %+v", plan)
		}

		g50 := &Graph{Nodes: []Node{{Version: "5.0.0", Image: "quay.io/a@sha256:3"}}}
		if plan := ResolveCrossMajorForArch("amd64", []ChannelResolution{
			{Channel: ChannelSpec{Name: "4-stable", PlatformType: "okd"}, Nodes: g416.Nodes, Graph: g416},
			{Channel: ChannelSpec{Name: "5-stable", PlatformType: "okd"}, Nodes: g50.Nodes, Graph: g50},
		}); plan != nil {
			t.Fatalf("expected nil for OKD channels, got %+v", plan)
		}
	})
}

func TestResolvedBridgeSignature(t *testing.T) {
	sigEmpty := ResolvedBridgeSignature(nil, nil)
	if sigEmpty == "" {
		t.Fatal("expected non-empty signature even for direct path with zero bridge nodes")
	}

	sigBridgeA := ResolvedBridgeSignature(map[string][]Node{
		"amd64": {{Version: testBridge4227, Image: "quay.io/ocp/release@sha256:aaa"}},
	}, nil)
	sigBridgeB := ResolvedBridgeSignature(map[string][]Node{
		"amd64": {{Version: "4.22.9", Image: "quay.io/ocp/release@sha256:bbb"}},
	}, nil)
	sigWarn := ResolvedBridgeSignature(nil, []CrossMajorWarning{{
		Arch: "amd64", FromVersion: "4.22.0", ToVersion: "5.0.0", Reason: ReasonNoUpgradePath, Message: "no path",
	}})

	if sigEmpty == sigBridgeA || sigBridgeA == sigBridgeB || sigEmpty == sigWarn || sigBridgeA == sigWarn {
		t.Fatalf("expected distinct signatures: empty=%s A=%s B=%s warn=%s", sigEmpty, sigBridgeA, sigBridgeB, sigWarn)
	}

	sigOrder1 := ResolvedBridgeSignature(map[string][]Node{
		"amd64": {
			{Version: "4.22.3", Image: "quay.io/ocp/release@sha256:3"},
			{Version: testBridge4227, Image: "quay.io/ocp/release@sha256:7"},
		},
		"arm64": {{Version: "4.22.8", Image: "quay.io/ocp/release@sha256:8"}},
	}, nil)
	sigOrder2 := ResolvedBridgeSignature(map[string][]Node{
		"arm64": {{Version: "4.22.8", Image: "quay.io/ocp/release@sha256:8"}},
		"amd64": {
			{Version: testBridge4227, Image: "quay.io/ocp/release@sha256:7"},
			{Version: "4.22.3", Image: "quay.io/ocp/release@sha256:3"},
		},
	}, nil)
	if sigOrder1 != sigOrder2 {
		t.Errorf("expected order-independent signature, got %s != %s", sigOrder1, sigOrder2)
	}
}
