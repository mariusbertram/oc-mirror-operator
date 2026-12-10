package resourceapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/gorilla/mux"
	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	mirrorresources "github.com/mariusbertram/oc-mirror-operator/pkg/mirror/resources"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestCatalogResourcesAreScopedToImageSet(t *testing.T) {
	links := buildResourceLinks("shared", &corev1.ConfigMap{
		Data: map[string]string{
			"idms.yaml":                "target",
			"catalogsource-one.yaml":   "one",
			"clustercatalog-one.yaml":  "one",
			"catalogsource-two.yaml":   "two",
			"catalogsource-v4.16.yaml": "current",
			"catalogsource-old.yaml":   "legacy",
		},
	})

	tests := []struct {
		name              string
		configured        []configuredCatalog
		wantCount         int
		wantLinkSlug      string
		wantConfiguredOut []string
	}{
		{
			name:              "matches both manifests for slug",
			configured:        []configuredCatalog{{cmSlug: "one", currentSlug: "one"}},
			wantCount:         2,
			wantLinkSlug:      "one",
			wantConfiguredOut: []string{"one"},
		},
		{
			name:              "matches single manifest for slug",
			configured:        []configuredCatalog{{cmSlug: "two", currentSlug: "two"}},
			wantCount:         1,
			wantLinkSlug:      "two",
			wantConfiguredOut: []string{"two"},
		},
		{
			name:              "waiting catalog has no links yet",
			configured:        []configuredCatalog{{cmSlug: "waiting", currentSlug: "waiting"}},
			wantCount:         0,
			wantConfiguredOut: []string{"waiting"},
		},
		{
			name:              "legacy packages label matches current resources key",
			configured:        []configuredCatalog{{cmSlug: "v4-16-legacy", currentSlug: "v4.16"}},
			wantCount:         1,
			wantLinkSlug:      "v4.16",
			wantConfiguredOut: []string{"v4.16"},
		},
		{
			name:              "legacy packages label matches legacy resources key",
			configured:        []configuredCatalog{{cmSlug: "old", currentSlug: "new-slug"}},
			wantCount:         1,
			wantLinkSlug:      "old",
			wantConfiguredOut: []string{"old"},
		},
		{
			name:              "legacy packages label waiting falls back to current slug",
			configured:        []configuredCatalog{{cmSlug: "missing-legacy", currentSlug: "missing-current"}},
			wantCount:         0,
			wantConfiguredOut: []string{"missing-current"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			selected, configuredOut := catalogResourcesForImageSet(links, tc.configured)
			if len(selected) != tc.wantCount {
				t.Fatalf("got %d links (%+v), want %d", len(selected), selected, tc.wantCount)
			}
			for _, link := range selected {
				if link.CatalogSlug != tc.wantLinkSlug {
					t.Fatalf("unexpected link slug %q, want %q (link=%+v)", link.CatalogSlug, tc.wantLinkSlug, link)
				}
			}
			if !slices.Equal(configuredOut, tc.wantConfiguredOut) {
				t.Fatalf("configured slugs = %v, want %v", configuredOut, tc.wantConfiguredOut)
			}
		})
	}
}

func newTargetDetailTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	sc := runtime.NewScheme()
	if err := corev1.AddToScheme(sc); err != nil {
		t.Fatalf("add corev1 to scheme: %v", err)
	}
	if err := mirrorv1alpha1.AddToScheme(sc); err != nil {
		t.Fatalf("add mirrorv1alpha1 to scheme: %v", err)
	}
	return sc
}

func TestHandleTargetDetailImageSetResourcesAndLegacySlug(t *testing.T) {
	const (
		ns              = "oc-mirror"
		mtName          = "shared"
		legacySource    = "registry.redhat.io/redhat/redhat-operator-index:v4.16"
		legacyLabelSlug = "redhat-operator-index-v4-16-legacy"
		otherSource     = "registry.redhat.io/redhat/certified-operator-index:v4.16"
		waitingSource   = "registry.redhat.io/redhat/community-operator-index:v4.16"
	)
	currentSlug := mirrorresources.CatalogSlug(legacySource)
	if currentSlug == legacyLabelSlug {
		t.Fatalf("test setup invalid: currentSlug and legacyLabelSlug must differ")
	}
	otherSlug := mirrorresources.CatalogSlug(otherSource)
	waitingSlug := mirrorresources.CatalogSlug(waitingSource)

	mt := &mirrorv1alpha1.MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{Name: mtName, Namespace: ns},
		Spec: mirrorv1alpha1.MirrorTargetSpec{
			Registry:  "registry.example.com/mirror",
			ImageSets: []string{"is-legacy", "is-other", "is-waiting", "is-no-ops"},
		},
		Status: mirrorv1alpha1.MirrorTargetStatus{
			ImageSetStatuses: []mirrorv1alpha1.ImageSetStatusSummary{
				{Name: "is-legacy", Found: true},
				{Name: "is-other", Found: true},
				{Name: "is-waiting", Found: true},
				{Name: "is-no-ops", Found: true},
			},
		},
	}

	objs := []client.Object{
		mt,
		&mirrorv1alpha1.ImageSet{
			ObjectMeta: metav1.ObjectMeta{Name: "is-legacy", Namespace: ns},
			Spec: mirrorv1alpha1.ImageSetSpec{
				Mirror: mirrorv1alpha1.Mirror{
					Operators: []mirrorv1alpha1.Operator{{Catalog: legacySource}},
				},
			},
		},
		&mirrorv1alpha1.ImageSet{
			ObjectMeta: metav1.ObjectMeta{Name: "is-other", Namespace: ns},
			Spec: mirrorv1alpha1.ImageSetSpec{
				Mirror: mirrorv1alpha1.Mirror{
					Operators: []mirrorv1alpha1.Operator{{Catalog: otherSource}},
				},
			},
		},
		&mirrorv1alpha1.ImageSet{
			ObjectMeta: metav1.ObjectMeta{Name: "is-waiting", Namespace: ns},
			Spec: mirrorv1alpha1.ImageSetSpec{
				Mirror: mirrorv1alpha1.Mirror{
					Operators: []mirrorv1alpha1.Operator{{Catalog: waitingSource}},
				},
			},
		},
		&mirrorv1alpha1.ImageSet{
			ObjectMeta: metav1.ObjectMeta{Name: "is-no-ops", Namespace: ns},
		},
		// Resources ConfigMap written by saveGlobalResources using current CatalogSlug.
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "oc-mirror-" + mtName + "-resources", Namespace: ns},
			Data: map[string]string{
				"idms.yaml":                              "kind: ImageDigestMirrorSet",
				"itms.yaml":                              "kind: ImageTagMirrorSet",
				"catalogsource-" + currentSlug + ".yaml": "kind: CatalogSource",
				"clustercatalog-" + currentSlug + ".yaml": "kind: ClusterCatalog",
				"catalogsource-" + otherSlug + ".yaml":    "kind: CatalogSource",
			},
		},
		// Packages ConfigMap carrying an older/legacy slug format in its label.
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "oc-mirror-" + mtName + "-" + legacyLabelSlug + "-packages",
				Namespace: ns,
				Labels: map[string]string{
					"oc-mirror.openshift.io/mirrortarget":     mtName,
					"oc-mirror.openshift.io/catalog-packages": legacyLabelSlug,
				},
			},
			Data: map[string]string{
				"packages.json": `{"catalog":"` + legacySource + `","packages":[]}`,
			},
		},
	}

	c := fake.NewClientBuilder().WithScheme(newTargetDetailTestScheme(t)).WithObjects(objs...).Build()
	srv := NewServerForTest(c, ns)
	router := mux.NewRouter()
	srv.RegisterRoutes(router)

	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/targets/"+mtName, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}

	var detail TargetDetail
	if err := json.Unmarshal(rr.Body.Bytes(), &detail); err != nil {
		t.Fatalf("unmarshal TargetDetail: %v", err)
	}
	if detail.ResourceLookupIncomplete {
		t.Fatalf("expected ResourceLookupIncomplete=false, got true")
	}

	byName := make(map[string]ImageSetSummaryJSON, len(detail.ImageSets))
	for _, is := range detail.ImageSets {
		byName[is.Name] = is
	}

	// is-legacy: packages CM has legacy label, resources CM has current slug.
	legacyIS := byName["is-legacy"]
	if len(legacyIS.Resources) != 2 {
		t.Fatalf("is-legacy resources = %+v, want 2 manifests", legacyIS.Resources)
	}
	for _, link := range legacyIS.Resources {
		if link.CatalogSlug != currentSlug {
			t.Fatalf("is-legacy link slug = %q, want %q", link.CatalogSlug, currentSlug)
		}
	}
	if !slices.Equal(legacyIS.ConfiguredCatalogs, []string{currentSlug}) {
		t.Fatalf("is-legacy configuredCatalogs = %v, want [%s]", legacyIS.ConfiguredCatalogs, currentSlug)
	}
	if !slices.Equal(legacyIS.Catalogs, []string{legacyLabelSlug}) {
		t.Fatalf("is-legacy catalogs = %v, want [%s]", legacyIS.Catalogs, legacyLabelSlug)
	}

	// is-other: scoped to otherSlug only.
	otherIS := byName["is-other"]
	if len(otherIS.Resources) != 1 || otherIS.Resources[0].CatalogSlug != otherSlug {
		t.Fatalf("is-other resources = %+v, want 1 link for %q", otherIS.Resources, otherSlug)
	}
	if !slices.Equal(otherIS.ConfiguredCatalogs, []string{otherSlug}) {
		t.Fatalf("is-other configuredCatalogs = %v, want [%s]", otherIS.ConfiguredCatalogs, otherSlug)
	}

	// is-waiting: configured catalog has no manifests yet.
	waitingIS := byName["is-waiting"]
	if len(waitingIS.Resources) != 0 {
		t.Fatalf("is-waiting resources = %+v, want empty", waitingIS.Resources)
	}
	if !slices.Equal(waitingIS.ConfiguredCatalogs, []string{waitingSlug}) {
		t.Fatalf("is-waiting configuredCatalogs = %v, want [%s]", waitingIS.ConfiguredCatalogs, waitingSlug)
	}

	// is-no-ops: no operators configured.
	noOpsIS := byName["is-no-ops"]
	if len(noOpsIS.Resources) != 0 {
		t.Fatalf("is-no-ops resources = %+v, want empty", noOpsIS.Resources)
	}
	if len(noOpsIS.ConfiguredCatalogs) != 0 {
		t.Fatalf("is-no-ops configuredCatalogs = %v, want empty", noOpsIS.ConfiguredCatalogs)
	}
}

func TestHandleTargetDetailResourceLookupIncomplete(t *testing.T) {
	const (
		ns     = "oc-mirror"
		mtName = "shared"
	)
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, "denied", nil)

	tests := []struct {
		name           string
		funcs          interceptor.Funcs
		wantIncomplete bool
	}{
		{
			name:           "not found resources and signatures configmaps are not incomplete",
			funcs:          interceptor.Funcs{},
			wantIncomplete: false,
		},
		{
			name: "forbidden listing ImageSets marks lookup incomplete",
			funcs: interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*mirrorv1alpha1.ImageSetList); ok {
						return forbidden
					}
					return c.List(ctx, list, opts...)
				},
			},
			wantIncomplete: true,
		},
		{
			name: "forbidden listing catalog ConfigMaps marks lookup incomplete",
			funcs: interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*corev1.ConfigMapList); ok {
						return forbidden
					}
					return c.List(ctx, list, opts...)
				},
			},
			wantIncomplete: true,
		},
		{
			name: "forbidden getting resources ConfigMap marks lookup incomplete",
			funcs: interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.ConfigMap); ok && key.Name == "oc-mirror-"+mtName+"-resources" {
						return forbidden
					}
					return c.Get(ctx, key, obj, opts...)
				},
			},
			wantIncomplete: true,
		},
		{
			name: "forbidden getting signatures ConfigMap marks lookup incomplete",
			funcs: interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.ConfigMap); ok && key.Name == mtName+"-signatures" {
						return forbidden
					}
					return c.Get(ctx, key, obj, opts...)
				},
			},
			wantIncomplete: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: mtName, Namespace: ns},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry:  "registry.example.com/mirror",
					ImageSets: []string{"is-a"},
				},
			}
			c := fake.NewClientBuilder().
				WithScheme(newTargetDetailTestScheme(t)).
				WithObjects(mt).
				WithInterceptorFuncs(tc.funcs).
				Build()
			srv := NewServerForTest(c, ns)
			router := mux.NewRouter()
			srv.RegisterRoutes(router)

			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/targets/"+mtName, nil))
			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
			}

			var detail TargetDetail
			if err := json.Unmarshal(rr.Body.Bytes(), &detail); err != nil {
				t.Fatalf("unmarshal TargetDetail: %v", err)
			}
			if detail.ResourceLookupIncomplete != tc.wantIncomplete {
				t.Fatalf("ResourceLookupIncomplete = %v, want %v", detail.ResourceLookupIncomplete, tc.wantIncomplete)
			}
		})
	}
}
