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
	"fmt"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/destpath"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/resources"
)

// Resources holds the rendered IDMS/ITMS/CatalogSource/ClusterCatalog/
// UpdateService YAML documents for a MirrorExport, keyed the same way the live
// resource server (pkg/resourceapi) keys them in its "<name>-resources"
// ConfigMap, so the artifact layout is familiar to existing
// MirrorTarget/ImageSet users:
// "idms.yaml", "itms.yaml", "catalogsource-<slug>.yaml",
// "clustercatalog-<slug>.yaml", and (when platform.graph is enabled and the
// release payload repository is unambiguous) "update-service.yaml".
type Resources map[string][]byte

// RenderDiagnostics maps an omitted optional resource filename (for example,
// "update-service.yaml") to a human-readable explanation of why it was not
// generated.
type RenderDiagnostics map[string]string

// RenderResources generates IDMS, ITMS, per-operator-entry
// CatalogSource/ClusterCatalog, and (when platform.graph is enabled and the
// export plan has the required unambiguous paths) UpdateService YAML from the
// resolved manifest, reusing pkg/mirror/resources' generation logic unchanged
// (the same functions the live resource server calls for a connected
// MirrorTarget) against a synthetic imagestate.ImageState built from the
// manifest.
//
// name is used as the IDMS/ITMS object name and as the "<name>-<slug>"
// CatalogSource/ClusterCatalog object name, matching the manager's
// "<targetName>-<slug>" convention (pkg/mirror/manager/manager.go).
// namespace is used for CatalogSource's metadata.namespace — typically the
// MirrorExport's own namespace; edit it if the disconnected cluster's
// namespace differs before applying.
func RenderResources(name, namespace string, spec *mirrorv1alpha1.ImageSetSpec, manifest Manifest, destRegistry string) (Resources, error) {
	out, _, err := RenderResourcesWithDiagnostics(name, namespace, spec, manifest, destRegistry)
	return out, err
}

// RenderResourcesWithDiagnostics is like RenderResources, and additionally
// reports diagnostics for optional resources (such as UpdateService) that were
// omitted because required resolved paths were absent or ambiguous.
func RenderResourcesWithDiagnostics(name, namespace string, spec *mirrorv1alpha1.ImageSetSpec, manifest Manifest, destRegistry string) (Resources, RenderDiagnostics, error) {
	return RenderResourcesWithPolicy(name, namespace, spec, manifest, destpath.Policy{Registry: destRegistry})
}

// RenderResourcesWithPolicy renders export resources under policy, applying
// MaxNestedPaths consistently to CatalogSource, ClusterCatalog, and
// UpdateService references.
func RenderResourcesWithPolicy(name, namespace string, spec *mirrorv1alpha1.ImageSetSpec, manifest Manifest, policy destpath.Policy) (Resources, RenderDiagnostics, error) {
	if err := policy.Validate(); err != nil {
		return nil, nil, err
	}
	out := make(Resources)
	var diagnostics RenderDiagnostics

	state := manifest.ToImageState()

	idms, err := resources.GenerateIDMS(name, state)
	if err != nil {
		return nil, nil, fmt.Errorf("generate IDMS: %w", err)
	}
	out["idms.yaml"] = idms

	itms, err := resources.GenerateITMS(name, state)
	if err != nil {
		return nil, nil, fmt.Errorf("generate ITMS: %w", err)
	}
	out["itms.yaml"] = itms

	for _, op := range spec.Mirror.Operators {
		if op.Catalog == "" {
			continue
		}
		targetImage, _, err := resources.CatalogTargetImageWithPolicy(policy, op)
		if err != nil {
			return nil, nil, fmt.Errorf("compute target image for catalog %s: %w", op.Catalog, err)
		}
		slug := resources.CatalogSlug(op.Catalog)
		cat := resources.CatalogInfo{
			Options:       op.CatalogSource,
			SourceCatalog: op.Catalog,
			TargetImage:   targetImage,
			DisplayName:   op.Catalog,
		}

		cs, err := resources.GenerateCatalogSource(name+"-"+slug, namespace, cat, "")
		if err != nil {
			return nil, nil, fmt.Errorf("generate CatalogSource for %s: %w", op.Catalog, err)
		}
		out[fmt.Sprintf("catalogsource-%s.yaml", slug)] = cs

		cc, err := resources.GenerateClusterCatalog(name+"-"+slug, cat)
		if err != nil {
			return nil, nil, fmt.Errorf("generate ClusterCatalog for %s: %w", op.Catalog, err)
		}
		out[fmt.Sprintf("clustercatalog-%s.yaml", slug)] = cc
	}

	if spec.Mirror.Platform.Graph {
		buildSpec, err := BuildSpecForPolicy(spec, policy)
		if err != nil {
			return nil, nil, fmt.Errorf("build graph spec: %w", err)
		}
		var graphImage string
		if buildSpec.Graph != nil && buildSpec.Graph.Enabled {
			graphImage = buildSpec.Graph.TargetRef
		}
		us, usErr := resources.GenerateUpdateServiceFromState(resources.DefaultUpdateServiceName, graphImage, state)
		if usErr != nil {
			diagnostics = RenderDiagnostics{
				resources.UpdateServiceResourceKey: usErr.Error(),
			}
		} else {
			out[resources.UpdateServiceResourceKey] = us
		}
	}

	return out, diagnostics, nil
}
