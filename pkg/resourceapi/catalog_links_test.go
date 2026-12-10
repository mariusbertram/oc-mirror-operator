package resourceapi

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func TestCatalogResourcesAreScopedToImageSet(t *testing.T) {
	links := buildResourceLinks("shared", &corev1.ConfigMap{Data: map[string]string{"idms.yaml": "target", "catalogsource-one.yaml": "one", "clustercatalog-one.yaml": "one", "catalogsource-two.yaml": "two"}})
	for _, tc := range []struct {
		slug  string
		count int
	}{{"one", 2}, {"two", 1}, {"waiting", 0}} {
		selected := catalogLinksForImageSet(links, []string{tc.slug})
		if len(selected) != tc.count {
			t.Fatalf("%s: %+v", tc.slug, selected)
		}
		for _, link := range selected {
			if link.CatalogSlug != tc.slug {
				t.Fatalf("unexpected link: %+v", link)
			}
		}
	}
}
