package mirror_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	confv1 "github.com/openshift/api/config/v1"
	"sigs.k8s.io/yaml"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/chartmirror"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/destpath"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/export"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/graph"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/imagestate"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/resources"
)

// TestMixedPlanConstrainedTarget validates a complete mixed plan (releases,
// release components, operator bundles & deep dependencies, additional images
// with and without overrides, Helm chart artifacts, operator catalog, and
// graph-data image) against a target with maxNestedPaths=2 and a 1-segment
// registry prefix, verifying that copy destinations, catalog target rewrites,
// IDMS, ITMS, CatalogSource, ClusterCatalog, UpdateService, and MirrorExport
// all agree 100% and stay within the depth limit.
func TestMixedPlanConstrainedTarget(t *testing.T) {
	const (
		registry       = "registry.example.com/mirror"
		maxNestedPaths = 2
	)
	policy := destpath.Policy{Registry: registry, MaxNestedPaths: maxNestedPaths}

	spec := &mirrorv1alpha1.ImageSetSpec{
		Mirror: mirrorv1alpha1.Mirror{
			Platform: mirrorv1alpha1.Platform{
				Graph: true,
			},
			Operators: []mirrorv1alpha1.Operator{
				{
					Catalog: "registry.redhat.io/redhat/redhat-operator-index:v4.16",
					Packages: []mirrorv1alpha1.IncludePackage{
						{Name: "web-terminal"},
					},
				},
			},
			AdditionalImages: []mirrorv1alpha1.AdditionalImage{
				{Name: "quay.io/org/sub/app:v1.2"},
				{Name: "quay.io/org/tool@sha256:aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111"},
				{Name: "quay.io/custom/svc:v3", TargetRepo: "custom-svc", TargetTag: "v3"},
			},
		},
	}

	// Build a mixed plan of release payload + components + operator bundle/deps + additional images.
	relPayloadDest, relPayloadUnconstrained, err := mirror.ReleasePayloadDestination(policy, "4.16.20-x86_64")
	if err != nil {
		t.Fatalf("ReleasePayloadDestination: %v", err)
	}
	relCompDest, relCompUnconstrained, err := mirror.ReleaseComponentDestination(
		policy, "4.16.20-x86_64", "etcd",
		"quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:1111111111111111111111111111111111111111111111111111111111111111",
	)
	if err != nil {
		t.Fatalf("ReleaseComponentDestination: %v", err)
	}
	opBundleSrc := "registry.redhat.io/openshift4/ose-web-terminal-bundle@sha256:2222222222222222222222222222222222222222222222222222222222222222"
	opBundleDest, opBundleUnconstrained, err := mirror.ComponentDestinationWithPolicy(policy, opBundleSrc)
	if err != nil {
		t.Fatalf("ComponentDestinationWithPolicy(bundle): %v", err)
	}
	opDepSrc := "registry.redhat.io/org/nested/team/operand@sha256:3333333333333333333333333333333333333333333333333333333333333333"
	opDepDest, opDepUnconstrained, err := mirror.ComponentDestinationWithPolicy(policy, opDepSrc)
	if err != nil {
		t.Fatalf("ComponentDestinationWithPolicy(dep): %v", err)
	}

	collector := mirror.NewCollector(nil)
	target := &mirrorv1alpha1.MirrorTarget{
		Spec: mirrorv1alpha1.MirrorTargetSpec{
			Registry:       registry,
			MaxNestedPaths: maxNestedPaths,
		},
	}
	additional, err := collector.CollectAdditional(context.Background(), spec, target, nil)
	if err != nil {
		t.Fatalf("CollectAdditional: %v", err)
	}

	chartDest, chartUnconstrained, err := chartmirror.ChartDestinationWithPolicy(policy, "bitnami", "nginx", "15.5.1")
	if err != nil {
		t.Fatalf("ChartDestinationWithPolicy: %v", err)
	}

	plan := make([]mirror.TargetImage, 0, 5+len(additional))
	plan = append(plan,
		mirror.TargetImage{
			Source:            "quay.io/openshift-release-dev/ocp-release@sha256:0000000000000000000000000000000000000000000000000000000000000000",
			Destination:       relPayloadDest,
			UnconstrainedRepo: relPayloadUnconstrained,
		},
		mirror.TargetImage{
			Source:            "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:1111111111111111111111111111111111111111111111111111111111111111",
			Destination:       relCompDest,
			UnconstrainedRepo: relCompUnconstrained,
		},
		mirror.TargetImage{
			Source:            opBundleSrc,
			Destination:       opBundleDest,
			UnconstrainedRepo: opBundleUnconstrained,
		},
		mirror.TargetImage{
			Source:            opDepSrc,
			Destination:       opDepDest,
			UnconstrainedRepo: opDepUnconstrained,
		},
		mirror.TargetImage{
			Source:            mirror.HelmChartSource("https://charts.example.com", "nginx", "15.5.1"),
			Destination:       chartDest,
			UnconstrainedRepo: chartUnconstrained,
		},
	)
	plan = append(plan, additional...)

	// 1. Plan validation must succeed with no collisions or depth violations.
	if err := mirror.ValidatePlan(policy, spec, plan); err != nil {
		t.Fatalf("ValidatePlan failed unexpectedly: %v", err)
	}

	// 2. Every destination must have depth <= maxNestedPaths.
	for _, img := range plan {
		if got := destpath.RepoDepth(img.Destination); got > maxNestedPaths {
			t.Errorf("destination %q has depth %d > %d", img.Destination, got, maxNestedPaths)
		}
	}

	// Verify exact deterministic collapsed paths.
	wantDests := map[string]string{
		"quay.io/openshift-release-dev/ocp-release@sha256:0000000000000000000000000000000000000000000000000000000000000000":      "registry.example.com/mirror/openshift-release-images:4.16.20-x86_64",
		"quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:1111111111111111111111111111111111111111111111111111111111111111": "registry.example.com/mirror/openshift-release:4.16.20-x86_64-etcd",
		opBundleSrc:                "registry.example.com/mirror/openshift4-ose-web-terminal-bundle:sha256-2222222222222222222222222222222222222222222222222222222222222222",
		opDepSrc:                   "registry.example.com/mirror/org-nested-team-operand:sha256-3333333333333333333333333333333333333333333333333333333333333333",
		"quay.io/org/sub/app:v1.2": "registry.example.com/mirror/quay.io-org-sub-app:v1.2",
		"quay.io/org/tool@sha256:aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111": "registry.example.com/mirror/quay.io-org-tool@sha256:aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111",
		"quay.io/custom/svc:v3": "registry.example.com/mirror/custom-svc:v3",
		mirror.HelmChartSource("https://charts.example.com", "nginx", "15.5.1"): "registry.example.com/mirror/charts-bitnami-nginx:15.5.1",
	}
	gotBySrc := make(map[string]string, len(plan))
	for _, img := range plan {
		gotBySrc[img.Source] = img.Destination
	}
	for src, want := range wantDests {
		if got := gotBySrc[src]; got != want {
			t.Errorf("dest(%q) = %q, want %q", src, got, want)
		}
	}

	// 3. Catalog target & graph target must also obey maxNestedPaths=2.
	catRef, _, err := resources.CatalogTargetImageWithPolicy(policy, spec.Mirror.Operators[0])
	if err != nil {
		t.Fatalf("CatalogTargetImageWithPolicy: %v", err)
	}
	wantCatRef := "registry.example.com/mirror/redhat-redhat-operator-index:v4.16"
	if catRef != wantCatRef {
		t.Errorf("catalog target = %q, want %q", catRef, wantCatRef)
	}
	graphRef, _, err := graph.TargetImageWithPolicy(policy)
	if err != nil {
		t.Fatalf("graph.TargetImageWithPolicy: %v", err)
	}
	wantGraphRef := "registry.example.com/mirror/openshift-graph-image:latest"
	if graphRef != wantGraphRef {
		t.Errorf("graph target = %q, want %q", graphRef, wantGraphRef)
	}

	// 4. Build an ImageState and verify IDMS, ITMS, UpdateService, and MirrorExport agree 100%.
	state, manifestEntries := buildMixedPlanState(plan)
	idmsBytes := assertMixedPlanIDMSAndITMS(t, state, maxNestedPaths)
	assertMixedPlanExportConsistency(t, spec, policy, manifestEntries, idmsBytes, wantCatRef, wantGraphRef)
}

func buildMixedPlanState(plan []mirror.TargetImage) (imagestate.ImageState, []export.ManifestEntry) {
	manifestEntries := make([]export.ManifestEntry, 0, len(plan))
	state := make(imagestate.ImageState, len(plan))
	for i, img := range plan {
		var origin imagestate.ImageOrigin
		switch i {
		case 0, 1:
			origin = imagestate.OriginRelease
		case 2, 3:
			origin = imagestate.OriginOperator
		case 4:
			origin = imagestate.OriginHelmChart
		default:
			origin = imagestate.OriginAdditional
		}
		state[img.Destination] = &imagestate.ImageEntry{
			Source: img.Source,
			State:  "Mirrored",
			Origin: origin,
		}
		if origin != imagestate.OriginHelmChart {
			manifestEntries = append(manifestEntries, export.ManifestEntry{
				Source:      img.Source,
				Destination: img.Destination,
				Origin:      origin,
			})
		}
	}
	return state, manifestEntries
}

func assertMixedPlanIDMSAndITMS(t *testing.T, state imagestate.ImageState, maxNestedPaths int) []byte {
	t.Helper()
	idmsBytes, err := resources.GenerateIDMS("test", state)
	if err != nil {
		t.Fatalf("GenerateIDMS: %v", err)
	}
	var idms confv1.ImageDigestMirrorSet
	if err := yaml.Unmarshal(idmsBytes, &idms); err != nil {
		t.Fatalf("unmarshal IDMS: %v", err)
	}
	wantIDMS := map[string]string{
		"quay.io/openshift-release-dev/ocp-release":             "registry.example.com/mirror/openshift-release-images",
		"quay.io/openshift-release-dev/ocp-v4.0-art-dev":        "registry.example.com/mirror/openshift-release",
		"registry.redhat.io/openshift4/ose-web-terminal-bundle": "registry.example.com/mirror/openshift4-ose-web-terminal-bundle",
		"registry.redhat.io/org/nested/team/operand":            "registry.example.com/mirror/org-nested-team-operand",
		"quay.io/org/tool": "registry.example.com/mirror/quay.io-org-tool",
	}
	gotIDMS := make(map[string]string, len(idms.Spec.ImageDigestMirrors))
	for _, m := range idms.Spec.ImageDigestMirrors {
		if len(m.Mirrors) != 1 {
			t.Fatalf("IDMS source %q has %d mirrors, want 1", m.Source, len(m.Mirrors))
		}
		gotIDMS[m.Source] = string(m.Mirrors[0])
		if d := destpath.RepoDepth(string(m.Mirrors[0])); d > maxNestedPaths {
			t.Errorf("IDMS mirror %q has depth %d > %d", m.Mirrors[0], d, maxNestedPaths)
		}
	}
	for src, want := range wantIDMS {
		if got := gotIDMS[src]; got != want {
			t.Errorf("IDMS[%q] = %q, want %q", src, got, want)
		}
	}

	itmsBytes, err := resources.GenerateITMS("test", state)
	if err != nil {
		t.Fatalf("GenerateITMS: %v", err)
	}
	var itms confv1.ImageTagMirrorSet
	if err := yaml.Unmarshal(itmsBytes, &itms); err != nil {
		t.Fatalf("unmarshal ITMS: %v", err)
	}
	gotITMS := make(map[string]string, len(itms.Spec.ImageTagMirrors))
	for _, m := range itms.Spec.ImageTagMirrors {
		gotITMS[m.Source] = string(m.Mirrors[0])
	}
	if gotITMS["quay.io/org/sub/app"] != "registry.example.com/mirror/quay.io-org-sub-app" {
		t.Errorf("ITMS[quay.io/org/sub/app] = %q", gotITMS["quay.io/org/sub/app"])
	}
	if gotITMS["quay.io/custom/svc"] != "registry.example.com/mirror/custom-svc" {
		t.Errorf("ITMS[quay.io/custom/svc] = %q", gotITMS["quay.io/custom/svc"])
	}
	return idmsBytes
}

func assertMixedPlanExportConsistency(
	t *testing.T,
	spec *mirrorv1alpha1.ImageSetSpec,
	policy destpath.Policy,
	manifestEntries []export.ManifestEntry,
	idmsBytes []byte,
	wantCatRef, wantGraphRef string,
) {
	t.Helper()
	rendered, diags, err := export.RenderResourcesWithPolicy("test", "openshift-marketplace", spec, export.Manifest{Images: manifestEntries}, policy)
	if err != nil {
		t.Fatalf("RenderResourcesWithPolicy: %v", err)
	}
	if len(diags) != 0 {
		t.Fatalf("unexpected diagnostics: %v", diags)
	}
	if string(rendered["idms.yaml"]) != string(idmsBytes) {
		t.Errorf("export idms.yaml differs from live IDMS:\nexport:\n%s\nlive:\n%s", rendered["idms.yaml"], idmsBytes)
	}
	csYAML := string(rendered["catalogsource-redhat-operator-index-v4.16.yaml"])
	if !strings.Contains(csYAML, wantCatRef) {
		t.Errorf("CatalogSource missing collapsed catalog ref %q:\n%s", wantCatRef, csYAML)
	}
	ccYAML := string(rendered["clustercatalog-redhat-operator-index-v4.16.yaml"])
	if !strings.Contains(ccYAML, wantCatRef) {
		t.Errorf("ClusterCatalog missing collapsed catalog ref %q:\n%s", wantCatRef, ccYAML)
	}
	usYAML := string(rendered[resources.UpdateServiceResourceKey])
	if !strings.Contains(usYAML, "releases: registry.example.com/mirror/openshift-release-images") {
		t.Errorf("UpdateService missing collapsed releases repo:\n%s", usYAML)
	}
	if !strings.Contains(usYAML, "graphDataImage: "+wantGraphRef) {
		t.Errorf("UpdateService missing collapsed graphDataImage:\n%s", usYAML)
	}

	bs, err := export.BuildSpecForPolicy(spec, policy)
	if err != nil {
		t.Fatalf("BuildSpecForPolicy: %v", err)
	}
	if len(bs.Catalogs) != 1 || bs.Catalogs[0].TargetRef != wantCatRef {
		t.Errorf("BuildSpec catalogs = %+v, want TargetRef %q", bs.Catalogs, wantCatRef)
	}
	if bs.Graph == nil || bs.Graph.TargetRef != wantGraphRef {
		t.Errorf("BuildSpec graph = %+v, want TargetRef %q", bs.Graph, wantGraphRef)
	}
}

func TestValidatePlanDetectsCollisionsAndIncompatibleOverrides(t *testing.T) {
	policy := destpath.Policy{Registry: "registry.example.com/mirror", MaxNestedPaths: 2}

	t.Run("incompatible additionalImage targetRepo rejected", func(t *testing.T) {
		spec := &mirrorv1alpha1.ImageSetSpec{
			Mirror: mirrorv1alpha1.Mirror{
				AdditionalImages: []mirrorv1alpha1.AdditionalImage{
					{Name: "quay.io/org/app:v1", TargetRepo: "team/app", TargetTag: "v1"},
				},
			},
		}
		err := mirror.ValidateStaticSpec(policy, spec)
		if !errors.Is(err, destpath.ErrIncompatibleOverride) {
			t.Fatalf("err = %v, want ErrIncompatibleOverride", err)
		}
	})

	t.Run("incompatible operator targetCatalog rejected", func(t *testing.T) {
		spec := &mirrorv1alpha1.ImageSetSpec{
			Mirror: mirrorv1alpha1.Mirror{
				Operators: []mirrorv1alpha1.Operator{
					{Catalog: "registry.redhat.io/redhat/redhat-operator-index:v4.16", TargetCatalog: "custom/nested-index"},
				},
			},
		}
		err := mirror.ValidateStaticSpec(policy, spec)
		if !errors.Is(err, destpath.ErrIncompatibleOverride) {
			t.Fatalf("err = %v, want ErrIncompatibleOverride", err)
		}
	})

	t.Run("collapsed operator dependency collision detected before copying", func(t *testing.T) {
		src1 := "registry.redhat.io/a/b/c@sha256:1111111111111111111111111111111111111111111111111111111111111111"
		src2 := "registry.redhat.io/a/b-c@sha256:2222222222222222222222222222222222222222222222222222222222222222"
		d1, u1, err := mirror.ComponentDestinationWithPolicy(policy, src1)
		if err != nil {
			t.Fatal(err)
		}
		d2, u2, err := mirror.ComponentDestinationWithPolicy(policy, src2)
		if err != nil {
			t.Fatal(err)
		}
		err = mirror.ValidatePlan(policy, &mirrorv1alpha1.ImageSetSpec{}, []mirror.TargetImage{
			{Source: src1, Destination: d1, UnconstrainedRepo: u1},
			{Source: src2, Destination: d2, UnconstrainedRepo: u2},
		})
		if !errors.Is(err, destpath.ErrPathCollision) {
			t.Fatalf("err = %v, want ErrPathCollision", err)
		}
	})

	t.Run("additional image colliding with collapsed release repo detected", func(t *testing.T) {
		relDest, relUnconstrained, err := mirror.ReleasePayloadDestination(policy, "4.16.20-x86_64")
		if err != nil {
			t.Fatal(err)
		}
		addSpec := mirrorv1alpha1.AdditionalImage{
			Name:       "quay.io/org/app:v1",
			TargetRepo: "openshift-release-images",
			TargetTag:  "v1",
		}
		addDest, addUnconstrained, err := mirror.AdditionalImageDestination(policy, addSpec)
		if err != nil {
			t.Fatal(err)
		}
		err = mirror.ValidatePlan(policy, &mirrorv1alpha1.ImageSetSpec{
			Mirror: mirrorv1alpha1.Mirror{AdditionalImages: []mirrorv1alpha1.AdditionalImage{addSpec}},
		}, []mirror.TargetImage{
			{Source: "quay.io/openshift-release-dev/ocp-release@sha256:1111", Destination: relDest, UnconstrainedRepo: relUnconstrained},
			{Source: addSpec.Name, Destination: addDest, UnconstrainedRepo: addUnconstrained},
		})
		if !errors.Is(err, destpath.ErrPathCollision) {
			t.Fatalf("err = %v, want ErrPathCollision", err)
		}
	})

	t.Run("unset maxNestedPaths retains existing deep paths without error", func(t *testing.T) {
		unset := destpath.Policy{Registry: "registry.example.com/org/team", MaxNestedPaths: 0}
		spec := &mirrorv1alpha1.ImageSetSpec{
			Mirror: mirrorv1alpha1.Mirror{
				AdditionalImages: []mirrorv1alpha1.AdditionalImage{
					{Name: "quay.io/a/b/c:v1"},
					{Name: "quay.io/a/b-c:v1", TargetRepo: "deep/nested/override", TargetTag: "v1"},
				},
			},
		}
		target := &mirrorv1alpha1.MirrorTarget{Spec: mirrorv1alpha1.MirrorTargetSpec{Registry: unset.Registry}}
		imgs, err := mirror.NewCollector(nil).CollectTargetImages(context.Background(), spec, target, nil)
		if err != nil {
			t.Fatalf("unexpected error with unset maxNestedPaths: %v", err)
		}
		if len(imgs) != 2 {
			t.Fatalf("len(imgs) = %d, want 2", len(imgs))
		}
		if imgs[0].Destination != "registry.example.com/org/team/quay.io/a/b/c:v1" {
			t.Errorf("imgs[0].Destination = %q", imgs[0].Destination)
		}
		if imgs[1].Destination != "registry.example.com/org/team/deep/nested/override:v1" {
			t.Errorf("imgs[1].Destination = %q", imgs[1].Destination)
		}
	})
}
