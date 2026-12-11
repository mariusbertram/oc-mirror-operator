package catalog

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/operator-framework/operator-registry/alpha/declcfg"
	"github.com/operator-framework/operator-registry/alpha/property"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
)

// TestFilterFBCSkipDependencies covers all three ways a package can pull in
// another one: olm.package.required, olm.gvk.required and companion packages.
func TestFilterFBCSkipDependencies(t *testing.T) {
	cfg := &declcfg.DeclarativeConfig{}
	add := func(pkg string, props ...property.Property) {
		cfg.Packages = append(cfg.Packages, declcfg.Package{Schema: declcfg.SchemaPackage, Name: pkg, DefaultChannel: "stable"})
		cfg.Channels = append(cfg.Channels, declcfg.Channel{Schema: declcfg.SchemaChannel, Package: pkg, Name: "stable",
			Entries: []declcfg.ChannelEntry{{Name: pkg + ".v1.0.0"}}})
		cfg.Bundles = append(cfg.Bundles, declcfg.Bundle{Schema: declcfg.SchemaBundle, Package: pkg, Name: pkg + ".v1.0.0",
			Image: "example.com/" + pkg + ":v1", Properties: props})
	}
	gvk := json.RawMessage(`{"group":"example.com","kind":"Widget","version":"v1"}`)
	add("app",
		property.Property{Type: olmPackageRequired, Value: json.RawMessage(`{"packageName":"by-package","versionRange":">=1.0.0"}`)},
		property.Property{Type: olmGVKRequired, Value: gvk})
	add("by-package")
	add("by-gvk", property.Property{Type: olmGVK, Value: gvk})
	add("app-dependencies")

	for _, tc := range []struct {
		name string
		opts []FilterOption
		want []string
	}{
		{"default", nil, []string{"app", "app-dependencies", "by-gvk", "by-package"}},
		{"skip false", []FilterOption{SkipDependencies(false)}, []string{"app", "app-dependencies", "by-gvk", "by-package"}},
		{"skip true", []FilterOption{SkipDependencies(true)}, []string{"app"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := (&CatalogResolver{}).FilterFBC(context.Background(), cfg, []mirrorv1alpha1.IncludePackage{{Name: "app"}}, tc.opts...)
			if err != nil {
				t.Fatal(err)
			}
			pkgs := make([]string, 0, len(got.Packages))
			bundles := make([]string, 0, len(got.Bundles))
			for _, p := range got.Packages {
				pkgs = append(pkgs, p.Name)
			}
			for _, b := range got.Bundles {
				bundles = append(bundles, b.Package)
			}
			slices.Sort(pkgs)
			slices.Sort(bundles)
			if !slices.Equal(pkgs, tc.want) || !slices.Equal(bundles, tc.want) {
				t.Errorf("packages %v, bundles %v, want %v", pkgs, bundles, tc.want)
			}
		})
	}
}
