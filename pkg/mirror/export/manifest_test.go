/*
Copyright 2026 Marius Bertram.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package export

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror"
	mirrorclient "github.com/mariusbertram/oc-mirror-operator/pkg/mirror/client"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/imagestate"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/release"
)

// TestBuildManifest_AdditionalImages exercises BuildManifest end-to-end using
// only spec.mirror.additionalImages, since resolving those needs no registry
// I/O (unlike releases/operators/helm, already covered by
// pkg/mirror/collector_test.go) — this still validates BuildManifest's own
// logic: origin tagging and blocked-image filtering across collector calls.
func TestBuildManifest_AdditionalImages(t *testing.T) {
	spec := &mirrorv1alpha1.ImageSetSpec{
		Mirror: mirrorv1alpha1.Mirror{
			AdditionalImages: []mirrorv1alpha1.AdditionalImage{
				{Name: "quay.io/foo/bar:v1"},
				{Name: "quay.io/foo/blocked:v1"},
			},
			BlockedImages: []mirrorv1alpha1.BlockedImage{
				{Name: "foo/blocked"},
			},
		},
	}

	c := mirror.NewCollector(mirrorclient.NewMirrorClient(nil, ""))
	manifest, err := BuildManifest(context.Background(), c, spec, "registry.example.com/mirror")
	if err != nil {
		t.Fatalf("BuildManifest() error = %v", err)
	}

	if len(manifest.Images) != 1 {
		t.Fatalf("Images = %d, want 1 (blocked image must be filtered)", len(manifest.Images))
	}
	got := manifest.Images[0]
	if got.Source != "quay.io/foo/bar:v1" {
		t.Errorf("Source = %q, want quay.io/foo/bar:v1", got.Source)
	}
	if got.Destination != "registry.example.com/mirror/quay.io/foo/bar:v1" {
		t.Errorf("Destination = %q, want registry.example.com/mirror/quay.io/foo/bar:v1", got.Destination)
	}
	if got.Origin != imagestate.OriginAdditional {
		t.Errorf("Origin = %q, want %q", got.Origin, imagestate.OriginAdditional)
	}
}

func TestTagOrigin(t *testing.T) {
	images := []mirror.TargetImage{
		{Source: "a", Destination: "b", BundleRef: "bundle-a"},
	}
	entries := tagOrigin(images, imagestate.OriginOperator)
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
	if entries[0].Origin != imagestate.OriginOperator {
		t.Errorf("Origin = %q, want %q", entries[0].Origin, imagestate.OriginOperator)
	}
	if entries[0].BundleRef != "bundle-a" {
		t.Errorf("BundleRef = %q, want bundle-a", entries[0].BundleRef)
	}
}

func TestManifestAndCollectorShareRegexRules(t *testing.T) {
	spec := &mirrorv1alpha1.ImageSetSpec{}
	spec.Mirror.AdditionalImages = []mirrorv1alpha1.AdditionalImage{
		{Name: "quay.io/org/app:v1"}, {Name: "other.io/org/app:v1"}, {Name: "quay.io/org/app:v2"},
	}
	spec.Mirror.BlockedImages = []mirrorv1alpha1.BlockedImage{
		{Name: `^quay\.io/org/app:v1$`, MatchMode: "Regex"}, {Name: "org/app:v2"},
	}
	c := mirror.NewCollector(nil)
	target := &mirrorv1alpha1.MirrorTarget{Spec: mirrorv1alpha1.MirrorTargetSpec{Registry: "target.example"}}
	live, err := c.CollectTargetImages(context.Background(), spec, target, nil)
	if err != nil || len(live) != 1 || live[0].Source != "other.io/org/app:v1" {
		t.Fatalf("live plan: %v, %v", live, err)
	}
	exported, err := BuildManifest(context.Background(), c, spec, target.Spec.Registry)
	if err != nil || len(exported.Images) != 1 || exported.Images[0].Source != live[0].Source {
		t.Fatalf("export plan: %v, %v", exported, err)
	}
	spec.Mirror.BlockedImages[0].Name = "["
	if _, err := BuildManifest(context.Background(), nil, spec, target.Spec.Registry); err == nil {
		t.Fatal("accepted malformed regex")
	}
	if _, err := c.CollectTargetImages(context.Background(), spec, target, nil); err == nil {
		t.Fatal("collector accepted malformed regex")
	}
}

func TestBlockEntries(t *testing.T) {
	entries := []ManifestEntry{
		{Source: "registry.io/foo/bar:v1"},
		{Source: "registry.io/foo/baz@sha256:abc"},
	}
	blocked := []mirrorv1alpha1.BlockedImage{{Name: "foo/baz"}}

	matches, err := mirror.CompileBlockedImages(blocked)
	if err != nil {
		t.Fatal(err)
	}
	got := blockEntries(entries, matches)
	if len(got) != 1 {
		t.Fatalf("entries = %d, want 1", len(got))
	}
	if got[0].Source != "registry.io/foo/bar:v1" {
		t.Errorf("Source = %q, want registry.io/foo/bar:v1", got[0].Source)
	}

	// No blocked images: input returned unchanged (same behavior as mirror.BlockImages).
	if got := blockEntries(entries, nil); len(got) != len(entries) {
		t.Errorf("no blocklist: entries = %d, want %d", len(got), len(entries))
	}
}

func TestManifestToImageState_DeduplicatesByDestination(t *testing.T) {
	m := Manifest{Images: []ManifestEntry{
		{Source: "quay.io/foo/bar@sha256:abc", Destination: "registry.example.com/mirror/foo/bar", Origin: imagestate.OriginRelease},
		{Source: "quay.io/foo/bar@sha256:def", Destination: "registry.example.com/mirror/foo/bar", Origin: imagestate.OriginOperator},
	}}

	state := m.ToImageState()
	if len(state) != 1 {
		t.Fatalf("state entries = %d, want 1 (duplicate destination must be skipped)", len(state))
	}
	entry := state["registry.example.com/mirror/foo/bar"]
	if entry.Source != "quay.io/foo/bar@sha256:abc" {
		t.Errorf("expected the first entry for a duplicate destination to win, got Source = %q", entry.Source)
	}
}

func TestManifestToImageState(t *testing.T) {
	m := Manifest{Images: []ManifestEntry{
		{Source: "quay.io/foo/bar@sha256:abc", Destination: "registry.example.com/mirror/foo/bar", Origin: imagestate.OriginRelease},
	}}

	state := m.ToImageState()
	entry, ok := state["registry.example.com/mirror/foo/bar"]
	if !ok {
		t.Fatalf("destination not present in ImageState")
	}
	if entry.Source != "quay.io/foo/bar@sha256:abc" {
		t.Errorf("Source = %q, want quay.io/foo/bar@sha256:abc", entry.Source)
	}
	if entry.State != "Mirrored" {
		t.Errorf("State = %q, want Mirrored", entry.State)
	}
	if entry.Origin != imagestate.OriginRelease {
		t.Errorf("Origin = %q, want %q", entry.Origin, imagestate.OriginRelease)
	}
}

func TestBuildManifest_CrossMajorBridgeAndWarnings(t *testing.T) {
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
				Nodes: []release.Node{{Version: "4.22.0", Image: "quay.io/ocp/release@sha256:arm4220"}},
			})
		case "stable-5.0:arm64":
			_ = json.NewEncoder(w).Encode(release.Graph{
				Nodes: []release.Node{{Version: "5.0.0", Image: "quay.io/ocp/release@sha256:arm5000"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	origURL := release.OcpUpdateURL
	release.OcpUpdateURL = srv.URL
	defer func() { release.OcpUpdateURL = origURL }()

	spec := &mirrorv1alpha1.ImageSetSpec{
		Mirror: mirrorv1alpha1.Mirror{
			Platform: mirrorv1alpha1.Platform{
				Architectures: []string{"amd64", "arm64"},
				Channels: []mirrorv1alpha1.ReleaseChannel{
					{Name: "stable-4.22", MaxVersion: "4.22.0"},
					{Name: "stable-5.0", MaxVersion: "5.0.0"},
				},
			},
		},
	}

	c := mirror.NewCollector(mirrorclient.NewMirrorClient(nil, ""))
	manifest, err := BuildManifest(context.Background(), c, spec, "registry.example.com/mirror")
	if err != nil {
		t.Fatalf("BuildManifest() error = %v", err)
	}

	dests := make(map[string]int, len(manifest.Images))
	for _, img := range manifest.Images {
		dests[img.Destination]++
		if img.Origin != imagestate.OriginRelease {
			t.Errorf("unexpected origin %q for %s", img.Origin, img.Destination)
		}
	}
	for _, want := range []string{
		"registry.example.com/mirror/openshift/release-images:4.22.0-x86_64",
		"registry.example.com/mirror/openshift/release-images:4.22.7-x86_64",
		"registry.example.com/mirror/openshift/release-images:5.0.0-x86_64",
		"registry.example.com/mirror/openshift/release-images:4.22.0-aarch64",
		"registry.example.com/mirror/openshift/release-images:5.0.0-aarch64",
	} {
		if dests[want] != 1 {
			t.Errorf("destination %s count = %d, want 1", want, dests[want])
		}
	}
	if len(manifest.Warnings) != 1 || !strings.Contains(manifest.Warnings[0], release.ReasonNoUpgradePath) || !strings.Contains(manifest.Warnings[0], "arm64") {
		t.Fatalf("Warnings = %v, want 1 NoUpgradePath warning for arm64", manifest.Warnings)
	}

	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	var decoded Manifest
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	if len(decoded.Warnings) != 1 || decoded.Warnings[0] != manifest.Warnings[0] {
		t.Errorf("round-tripped warnings = %v, want %v", decoded.Warnings, manifest.Warnings)
	}
}
