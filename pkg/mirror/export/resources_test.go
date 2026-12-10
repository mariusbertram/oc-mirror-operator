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
	"strings"
	"testing"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/imagestate"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/resources"
)

func TestRenderResources(t *testing.T) {
	spec := &mirrorv1alpha1.ImageSetSpec{
		Mirror: mirrorv1alpha1.Mirror{
			Operators: []mirrorv1alpha1.Operator{
				{Catalog: "registry.redhat.io/redhat/redhat-operator-index:v4.14"},
			},
		},
	}
	manifest := Manifest{Images: []ManifestEntry{
		{
			Source:      "quay.io/foo/bar@sha256:1111111111111111111111111111111111111111111111111111111111111111",
			Destination: "registry.example.com/mirror/foo/bar",
			Origin:      imagestate.OriginRelease,
		},
	}}

	out, err := RenderResources("my-export", "my-namespace", spec, manifest, "registry.example.com/mirror")
	if err != nil {
		t.Fatalf("RenderResources() error = %v", err)
	}

	slug := resources.CatalogSlug(spec.Mirror.Operators[0].Catalog)
	csKey := "catalogsource-" + slug + ".yaml"
	ccKey := "clustercatalog-" + slug + ".yaml"

	for _, key := range []string{"idms.yaml", "itms.yaml", csKey, ccKey} {
		if _, ok := out[key]; !ok {
			t.Errorf("missing rendered artifact %q; got keys %v", key, keysOf(out))
		}
	}

	if !strings.Contains(string(out["idms.yaml"]), "quay.io/foo/bar") {
		t.Errorf("idms.yaml does not reference source image: %s", out["idms.yaml"])
	}
	if !strings.Contains(string(out[csKey]), "registry.example.com/mirror/redhat/redhat-operator-index") {
		t.Errorf("catalogsource yaml does not reference target catalog: %s", out[csKey])
	}
}

func TestRenderResources_NoOperators(t *testing.T) {
	spec := &mirrorv1alpha1.ImageSetSpec{}
	manifest := Manifest{}

	out, err := RenderResources("my-export", "my-namespace", spec, manifest, "registry.example.com/mirror")
	if err != nil {
		t.Fatalf("RenderResources() error = %v", err)
	}
	if len(out) != 2 {
		t.Fatalf("expected only idms.yaml/itms.yaml with no operators, got keys %v", keysOf(out))
	}
}

func TestRenderResources_SkipsOperatorEntryWithEmptyCatalog(t *testing.T) {
	spec := &mirrorv1alpha1.ImageSetSpec{
		Mirror: mirrorv1alpha1.Mirror{
			Operators: []mirrorv1alpha1.Operator{{Catalog: ""}},
		},
	}
	manifest := Manifest{}

	out, err := RenderResources("my-export", "my-namespace", spec, manifest, "registry.example.com/mirror")
	if err != nil {
		t.Fatalf("RenderResources() error = %v", err)
	}
	if len(out) != 2 {
		t.Fatalf("expected only idms.yaml/itms.yaml when the only operator entry has an empty catalog, got keys %v", keysOf(out))
	}
}

func TestRenderResourcesWithDiagnostics_UpdateService(t *testing.T) {
	t.Run("graph disabled omits update-service.yaml with no diagnostic", func(t *testing.T) {
		spec := &mirrorv1alpha1.ImageSetSpec{
			Mirror: mirrorv1alpha1.Mirror{
				Platform: mirrorv1alpha1.Platform{Graph: false},
			},
		}
		manifest := Manifest{Images: []ManifestEntry{
			{
				Source:      "quay.io/openshift-release-dev/ocp-release@sha256:1111",
				Destination: "registry.example.com/mirror/openshift/release-images:4.16.20-x86_64",
				Origin:      imagestate.OriginRelease,
			},
		}}

		out, diags, err := RenderResourcesWithDiagnostics("my-export", "my-namespace", spec, manifest, "registry.example.com/mirror")
		if err != nil {
			t.Fatalf("RenderResourcesWithDiagnostics() error = %v", err)
		}
		if _, ok := out[resources.UpdateServiceResourceKey]; ok {
			t.Fatalf("unexpected %s when graph is disabled", resources.UpdateServiceResourceKey)
		}
		if len(diags) != 0 {
			t.Fatalf("expected no diagnostics when graph is disabled, got %v", diags)
		}
	})

	t.Run("graph enabled with custom registry prefix renders update-service.yaml", func(t *testing.T) {
		spec := &mirrorv1alpha1.ImageSetSpec{
			Mirror: mirrorv1alpha1.Mirror{
				Platform: mirrorv1alpha1.Platform{Graph: true},
			},
		}
		manifest := Manifest{Images: []ManifestEntry{
			{
				Source:      "quay.io/openshift-release-dev/ocp-release@sha256:1111",
				Destination: "registry.airgap.local:5000/corp/ocp/openshift/release-images:4.16.20-x86_64",
				Origin:      imagestate.OriginRelease,
			},
			{
				Source:      "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:2222",
				Destination: "registry.airgap.local:5000/corp/ocp/openshift/release:4.16.20-x86_64-etcd",
				Origin:      imagestate.OriginRelease,
			},
		}}

		out, diags, err := RenderResourcesWithDiagnostics("my-export", "my-namespace", spec, manifest, "registry.airgap.local:5000/corp/ocp/")
		if err != nil {
			t.Fatalf("RenderResourcesWithDiagnostics() error = %v", err)
		}
		if len(diags) != 0 {
			t.Fatalf("unexpected diagnostics: %v", diags)
		}
		got := string(out[resources.UpdateServiceResourceKey])
		for _, want := range []string{
			"apiVersion: updateservice.operator.openshift.io/v1",
			"kind: UpdateService",
			"name: update-service-oc-mirror",
			"graphDataImage: registry.airgap.local:5000/corp/ocp/openshift/graph-image:latest",
			"releases: registry.airgap.local:5000/corp/ocp/openshift/release-images",
			"replicas: 2",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("update-service.yaml missing %q:\n%s", want, got)
			}
		}
	})

	t.Run("graph enabled with absent release data omits update-service.yaml and returns diagnostic", func(t *testing.T) {
		spec := &mirrorv1alpha1.ImageSetSpec{
			Mirror: mirrorv1alpha1.Mirror{
				Platform: mirrorv1alpha1.Platform{Graph: true},
			},
		}
		manifest := Manifest{Images: []ManifestEntry{
			{
				Source:      "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:2222",
				Destination: "registry.example.com/mirror/openshift/release:4.16.20-x86_64-etcd",
				Origin:      imagestate.OriginRelease,
			},
		}}

		out, diags, err := RenderResourcesWithDiagnostics("my-export", "my-namespace", spec, manifest, "registry.example.com/mirror")
		if err != nil {
			t.Fatalf("RenderResourcesWithDiagnostics() error = %v", err)
		}
		if _, ok := out[resources.UpdateServiceResourceKey]; ok {
			t.Fatalf("expected %s to be omitted when release payload is absent", resources.UpdateServiceResourceKey)
		}
		if diag := diags[resources.UpdateServiceResourceKey]; !strings.Contains(diag, "no resolved release payload repository") {
			t.Fatalf("expected absent-release diagnostic, got %q", diag)
		}
	})

	t.Run("graph enabled with ambiguous release repos omits update-service.yaml and returns diagnostic", func(t *testing.T) {
		spec := &mirrorv1alpha1.ImageSetSpec{
			Mirror: mirrorv1alpha1.Mirror{
				Platform: mirrorv1alpha1.Platform{Graph: true},
			},
		}
		manifest := Manifest{Images: []ManifestEntry{
			{
				Source:      "quay.io/openshift-release-dev/ocp-release@sha256:1111",
				Destination: "registry.example.com/a/openshift/release-images:4.16.20-x86_64",
				Origin:      imagestate.OriginRelease,
			},
			{
				Source:      "quay.io/openshift-release-dev/ocp-release@sha256:2222",
				Destination: "registry.example.com/b/openshift/release-images:4.16.21-x86_64",
				Origin:      imagestate.OriginRelease,
			},
		}}

		out, diags, err := RenderResourcesWithDiagnostics("my-export", "my-namespace", spec, manifest, "registry.example.com/a")
		if err != nil {
			t.Fatalf("RenderResourcesWithDiagnostics() error = %v", err)
		}
		if _, ok := out[resources.UpdateServiceResourceKey]; ok {
			t.Fatalf("expected %s to be omitted when release repos are ambiguous", resources.UpdateServiceResourceKey)
		}
		diag := diags[resources.UpdateServiceResourceKey]
		if !strings.Contains(diag, "ambiguous release payload repositories") ||
			!strings.Contains(diag, "registry.example.com/a/openshift/release-images") ||
			!strings.Contains(diag, "registry.example.com/b/openshift/release-images") {
			t.Fatalf("expected ambiguous-release diagnostic, got %q", diag)
		}
	})

	t.Run("graph enabled with empty destRegistry omits update-service.yaml and returns diagnostic", func(t *testing.T) {
		spec := &mirrorv1alpha1.ImageSetSpec{
			Mirror: mirrorv1alpha1.Mirror{
				Platform: mirrorv1alpha1.Platform{Graph: true},
			},
		}
		manifest := Manifest{Images: []ManifestEntry{
			{
				Source:      "quay.io/openshift-release-dev/ocp-release@sha256:1111",
				Destination: "registry.example.com/openshift/release-images:4.16.20-x86_64",
				Origin:      imagestate.OriginRelease,
			},
		}}

		out, diags, err := RenderResourcesWithDiagnostics("my-export", "my-namespace", spec, manifest, "")
		if err != nil {
			t.Fatalf("RenderResourcesWithDiagnostics() error = %v", err)
		}
		if _, ok := out[resources.UpdateServiceResourceKey]; ok {
			t.Fatalf("expected %s to be omitted when destRegistry is empty", resources.UpdateServiceResourceKey)
		}
		if diag := diags[resources.UpdateServiceResourceKey]; !strings.Contains(diag, "missing graphDataImage") {
			t.Fatalf("expected missing graphDataImage diagnostic, got %q", diag)
		}
	})
}

func keysOf(m Resources) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}
