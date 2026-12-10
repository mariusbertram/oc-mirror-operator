package export

import (
	"context"
	"errors"
	"testing"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/destpath"
)

func TestBuildManifestWithPolicy_MaxNestedPaths(t *testing.T) {
	c := mirror.NewCollector(nil)
	policy := destpath.Policy{Registry: "registry.airgap.example.com/mirror", MaxNestedPaths: 2}

	t.Run("collapses automatic additional image paths and preserves compatible overrides", func(t *testing.T) {
		spec := &mirrorv1alpha1.ImageSetSpec{
			Mirror: mirrorv1alpha1.Mirror{
				AdditionalImages: []mirrorv1alpha1.AdditionalImage{
					{Name: "quay.io/org/sub/app:v1"},
					{Name: "quay.io/other/tool:v2", TargetRepo: "tool-override", TargetTag: "v2"},
				},
			},
		}
		m, err := BuildManifestWithPolicy(context.Background(), c, spec, policy)
		if err != nil {
			t.Fatalf("BuildManifestWithPolicy: %v", err)
		}
		if len(m.Images) != 2 {
			t.Fatalf("got %d images, want 2", len(m.Images))
		}
		if m.Images[0].Destination != "registry.airgap.example.com/mirror/quay.io-org-sub-app:v1" {
			t.Errorf("Images[0].Destination = %q", m.Images[0].Destination)
		}
		if m.Images[1].Destination != "registry.airgap.example.com/mirror/tool-override:v2" {
			t.Errorf("Images[1].Destination = %q", m.Images[1].Destination)
		}
	})

	t.Run("rejects collapsed collision before returning manifest", func(t *testing.T) {
		spec := &mirrorv1alpha1.ImageSetSpec{
			Mirror: mirrorv1alpha1.Mirror{
				AdditionalImages: []mirrorv1alpha1.AdditionalImage{
					{Name: "quay.io/a/b/c:v1"},
					{Name: "quay.io/a/b-c:v1"},
				},
			},
		}
		_, err := BuildManifestWithPolicy(context.Background(), c, spec, policy)
		if !errors.Is(err, destpath.ErrPathCollision) {
			t.Fatalf("err = %v, want ErrPathCollision", err)
		}
	})

	t.Run("rejects incompatible override", func(t *testing.T) {
		spec := &mirrorv1alpha1.ImageSetSpec{
			Mirror: mirrorv1alpha1.Mirror{
				AdditionalImages: []mirrorv1alpha1.AdditionalImage{
					{Name: "quay.io/a/b:v1", TargetRepo: "nested/repo", TargetTag: "v1"},
				},
			},
		}
		_, err := BuildManifestWithPolicy(context.Background(), c, spec, policy)
		if !errors.Is(err, destpath.ErrIncompatibleOverride) {
			t.Fatalf("err = %v, want ErrIncompatibleOverride", err)
		}
	})

	t.Run("rejects incompatible registry prefix", func(t *testing.T) {
		badPolicy := destpath.Policy{Registry: "registry.airgap.example.com/org/team", MaxNestedPaths: 2}
		spec := &mirrorv1alpha1.ImageSetSpec{
			Mirror: mirrorv1alpha1.Mirror{
				AdditionalImages: []mirrorv1alpha1.AdditionalImage{{Name: "quay.io/a/b:v1"}},
			},
		}
		_, err := BuildManifestWithPolicy(context.Background(), c, spec, badPolicy)
		if !errors.Is(err, destpath.ErrInvalidPolicy) {
			t.Fatalf("err = %v, want ErrInvalidPolicy", err)
		}
	})
}
