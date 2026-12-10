package mirror

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	mirrorclient "github.com/mariusbertram/oc-mirror-operator/pkg/mirror/client"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/release"
)

func pushReleasePayloadWithComponent(t *testing.T, compImage string) string {
	t.Helper()
	ir := `{"spec":{"tags":[{"name":"comp","from":{"name":"` + compImage + `"}}]}}`
	layer := ocidirBuildTarGz(t, map[string][]byte{
		"release-manifests/image-references": []byte(ir),
	})
	return pushSingleManifestImage(t, [][]byte{layer})
}

func TestCollectReleases_CrossMajorBridgeAddsMissingPatchAndComponentsOnce(t *testing.T) {
	payload4220 := pushReleasePayloadWithComponent(t, "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:4220")
	payload4225 := pushReleasePayloadWithComponent(t, "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:4225")
	payload4227 := pushReleasePayloadWithComponent(t, "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:4227")
	payload500 := pushReleasePayloadWithComponent(t, "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:5000")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("channel") {
		case "stable-4.22":
			_ = json.NewEncoder(w).Encode(release.Graph{
				Nodes: []release.Node{
					{Version: "4.22.0", Image: payload4220},
					{Version: "4.22.5", Image: payload4225},
					{Version: "4.22.7", Image: payload4227},
				},
				Edges: [][]int{{0, 1}, {1, 2}},
			})
		case "stable-5.0":
			_ = json.NewEncoder(w).Encode(release.Graph{
				Nodes: []release.Node{
					{Version: "4.22.7", Image: payload4227},
					{Version: "5.0.0", Image: payload500},
				},
				Edges: [][]int{{0, 1}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	origURL := release.OcpUpdateURL
	release.OcpUpdateURL = srv.URL
	defer func() { release.OcpUpdateURL = origURL }()

	col := NewCollector(mirrorclient.NewMirrorClient(nil, ""))
	spec := &mirrorv1alpha1.ImageSetSpec{
		Mirror: mirrorv1alpha1.Mirror{
			Platform: mirrorv1alpha1.Platform{
				Architectures: []string{"amd64"},
				Channels: []mirrorv1alpha1.ReleaseChannel{
					{Name: "stable-4.22", MinVersion: "4.22.0", MaxVersion: "4.22.5"},
					{Name: "stable-5.0", MaxVersion: "5.0.0"},
				},
			},
		},
	}
	target := &mirrorv1alpha1.MirrorTarget{Spec: mirrorv1alpha1.MirrorTargetSpec{Registry: "mirror.io"}}

	images, warnings, err := col.CollectReleasesWithWarnings(context.Background(), spec, target, nil)
	if err != nil {
		t.Fatalf("CollectReleasesWithWarnings() error = %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %+v", warnings)
	}

	counts := make(map[string]int, len(images))
	for _, img := range images {
		counts[img.Destination]++
	}
	wantDests := []string{
		"mirror.io/openshift/release-images:4.22.0-x86_64",
		"mirror.io/openshift/release:4.22.0-x86_64-comp",
		"mirror.io/openshift/release-images:4.22.5-x86_64",
		"mirror.io/openshift/release:4.22.5-x86_64-comp",
		"mirror.io/openshift/release-images:4.22.7-x86_64",
		"mirror.io/openshift/release:4.22.7-x86_64-comp",
		"mirror.io/openshift/release-images:5.0.0-x86_64",
		"mirror.io/openshift/release:5.0.0-x86_64-comp",
	}
	if len(images) != len(wantDests) {
		t.Fatalf("got %d images (%v), want %d", len(images), counts, len(wantDests))
	}
	for _, d := range wantDests {
		if counts[d] != 1 {
			t.Errorf("destination %s count = %d, want 1", d, counts[d])
		}
	}
}

func TestCollectReleases_CrossMajorArchitectureSpecificAndUnavailablePath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		ch := r.URL.Query().Get("channel")
		arch := r.URL.Query().Get("arch")
		switch ch + ":" + arch {
		case "stable-4.22:amd64":
			_ = json.NewEncoder(w).Encode(release.Graph{
				Nodes: []release.Node{
					{Version: "4.22.0", Image: "quay.io/ocp/release@sha256:amd4220"},
					{Version: "4.22.7", Image: "quay.io/ocp/release@sha256:amd4227"},
				},
				Edges: [][]int{{0, 1}},
			})
		case "stable-5.0:amd64":
			_ = json.NewEncoder(w).Encode(release.Graph{
				Nodes: []release.Node{
					{Version: "4.22.7", Image: "quay.io/ocp/release@sha256:amd4227"},
					{Version: "5.0.0", Image: "quay.io/ocp/release@sha256:amd5000"},
				},
				Edges: [][]int{{0, 1}},
			})
		case "stable-4.22:arm64":
			_ = json.NewEncoder(w).Encode(release.Graph{
				Nodes: []release.Node{
					{Version: "4.22.0", Image: "quay.io/ocp/release@sha256:arm4220"},
					{Version: "4.22.8", Image: "quay.io/ocp/release@sha256:arm4228"},
				},
				Edges: [][]int{{0, 1}},
			})
		case "stable-5.0:arm64":
			_ = json.NewEncoder(w).Encode(release.Graph{
				Nodes: []release.Node{
					{Version: "4.22.8", Image: "quay.io/ocp/release@sha256:arm4228"},
					{Version: "5.0.0", Image: "quay.io/ocp/release@sha256:arm5000"},
				},
				Edges: [][]int{{0, 1}},
			})
		case "stable-4.22:s390x":
			_ = json.NewEncoder(w).Encode(release.Graph{
				Nodes: []release.Node{{Version: "4.22.0", Image: "quay.io/ocp/release@sha256:s3904220"}},
			})
		case "stable-5.0:s390x":
			_ = json.NewEncoder(w).Encode(release.Graph{
				Nodes: []release.Node{{Version: "5.0.0", Image: "quay.io/ocp/release@sha256:s3905000"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	origURL := release.OcpUpdateURL
	release.OcpUpdateURL = srv.URL
	defer func() { release.OcpUpdateURL = origURL }()

	col := NewCollector(mirrorclient.NewMirrorClient(nil, ""))
	spec := &mirrorv1alpha1.ImageSetSpec{
		Mirror: mirrorv1alpha1.Mirror{
			Platform: mirrorv1alpha1.Platform{
				Architectures: []string{"amd64", "arm64", "s390x"},
				Channels: []mirrorv1alpha1.ReleaseChannel{
					{Name: "stable-4.22", MaxVersion: "4.22.0"},
					{Name: "stable-5.0", MaxVersion: "5.0.0"},
				},
			},
		},
	}
	target := &mirrorv1alpha1.MirrorTarget{Spec: mirrorv1alpha1.MirrorTargetSpec{Registry: "mirror.io"}}

	images, warnings, err := col.CollectReleasesWithWarnings(context.Background(), spec, target, nil)
	if err != nil {
		t.Fatalf("CollectReleasesWithWarnings() error = %v", err)
	}

	dests := make(map[string]bool, len(images))
	for _, img := range images {
		dests[img.Destination] = true
	}
	if !dests["mirror.io/openshift/release-images:4.22.7-x86_64"] {
		t.Errorf("missing amd64 bridge 4.22.7 in %v", dests)
	}
	if dests["mirror.io/openshift/release-images:4.22.8-x86_64"] {
		t.Errorf("amd64 must not receive arm64 bridge 4.22.8")
	}
	if !dests["mirror.io/openshift/release-images:4.22.8-aarch64"] {
		t.Errorf("missing arm64 bridge 4.22.8 in %v", dests)
	}
	if dests["mirror.io/openshift/release-images:4.22.7-aarch64"] {
		t.Errorf("arm64 must not receive amd64 bridge 4.22.7")
	}
	// s390x selected releases are still mirrored even without a path.
	if !dests["mirror.io/openshift/release-images:4.22.0-s390x"] || !dests["mirror.io/openshift/release-images:5.0.0-s390x"] {
		t.Errorf("expected s390x selected releases to still be mirrored, got %v", dests)
	}
	if len(warnings) != 1 || warnings[0].Arch != "s390x" || !strings.Contains(warnings[0].Message, release.ReasonNoUpgradePath) {
		t.Fatalf("warnings = %+v, want 1 NoUpgradePath warning for s390x", warnings)
	}
}
