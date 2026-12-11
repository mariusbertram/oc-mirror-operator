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

package mirror

import (
	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/destpath"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/graph"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/resources"
)

// PolicyForTarget returns the destpath.Policy derived from a MirrorTarget.
func PolicyForTarget(target *mirrorv1alpha1.MirrorTarget) destpath.Policy {
	if target == nil {
		return destpath.Policy{}
	}
	return destpath.Policy{
		Registry:       target.Spec.Registry,
		MaxNestedPaths: target.Spec.MaxNestedPaths,
	}
}

// ValidateStaticSpec validates all spec-level path-depth constraints that can
// be checked without any network calls: registry prefix depth, explicit
// additionalImages[].targetRepo and operators[].targetCatalog overrides, and
// collisions among additional images, operator catalog targets, and the
// graph-data image.
func ValidateStaticSpec(policy destpath.Policy, spec *mirrorv1alpha1.ImageSetSpec) error {
	if err := policy.Validate(); err != nil {
		return err
	}
	if policy.MaxNestedPaths <= 0 || spec == nil {
		return nil
	}

	v := destpath.NewValidator(policy)
	for _, img := range spec.Mirror.AdditionalImages {
		destRef, unconstrained, err := AdditionalImageDestination(policy, img)
		if err != nil {
			return err
		}
		destRepo, _ := destpath.SplitRepoAndSuffix(destRef)
		if err := v.Add(destpath.Entry{
			Kind:              "additionalImage",
			Source:            img.Name,
			UnconstrainedRepo: unconstrained,
			DestRepo:          destRepo,
			DestRef:           destRef,
		}); err != nil {
			return err
		}
	}

	if err := addSpecBuildArtifacts(v, policy, spec); err != nil {
		return err
	}
	return nil
}

// ValidatePlan validates a complete resolved image plan (releases, operator
// dependencies, additional images, Helm images) together with built artifacts
// (operator catalogs, graph-data image) against policy, detecting incompatible
// overrides and destination path collisions before any copy starts.
func ValidatePlan(policy destpath.Policy, spec *mirrorv1alpha1.ImageSetSpec, images []TargetImage) error {
	if err := policy.Validate(); err != nil {
		return err
	}
	if policy.MaxNestedPaths <= 0 {
		return nil
	}

	v := destpath.NewValidator(policy)
	if spec != nil {
		// Re-check explicit AdditionalImage overrides even if an image was
		// filtered out later so misconfigured overrides are always reported.
		for _, img := range spec.Mirror.AdditionalImages {
			if _, _, err := AdditionalImageDestination(policy, img); err != nil {
				return err
			}
		}
	}

	for _, img := range images {
		destRepo, _ := destpath.SplitRepoAndSuffix(img.Destination)
		if err := v.Add(destpath.Entry{
			Kind:              "image",
			Source:            img.Source,
			UnconstrainedRepo: img.UnconstrainedRepo,
			DestRepo:          destRepo,
			DestRef:           img.Destination,
		}); err != nil {
			return err
		}
	}

	if spec != nil {
		if err := addSpecBuildArtifacts(v, policy, spec); err != nil {
			return err
		}
	}
	return nil
}

func addSpecBuildArtifacts(v *destpath.Validator, policy destpath.Policy, spec *mirrorv1alpha1.ImageSetSpec) error {
	for _, op := range spec.Mirror.Operators {
		if op.Catalog == "" {
			continue
		}
		destRef, unconstrained, err := resources.CatalogTargetImageWithPolicy(policy, op)
		if err != nil {
			return err
		}
		destRepo, _ := destpath.SplitRepoAndSuffix(destRef)
		if err := v.Add(destpath.Entry{
			Kind:              "catalog",
			Source:            op.Catalog,
			UnconstrainedRepo: unconstrained,
			DestRepo:          destRepo,
			DestRef:           destRef,
		}); err != nil {
			return err
		}
	}

	if spec.Mirror.Platform.Graph {
		destRef, unconstrained, err := graph.TargetImageWithPolicy(policy)
		if err != nil {
			return err
		}
		destRepo, _ := destpath.SplitRepoAndSuffix(destRef)
		if err := v.Add(destpath.Entry{
			Kind:              "graph",
			Source:            "openshift/graph-image",
			UnconstrainedRepo: unconstrained,
			DestRepo:          destRepo,
			DestRef:           destRef,
		}); err != nil {
			return err
		}
	}
	return nil
}
