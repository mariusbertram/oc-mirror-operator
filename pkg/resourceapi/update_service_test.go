package resourceapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	mirrorresources "github.com/mariusbertram/oc-mirror-operator/pkg/mirror/resources"
)

func TestUpdateServiceEndpoints_Present(t *testing.T) {
	sc := runtime.NewScheme()
	_ = corev1.AddToScheme(sc)
	_ = mirrorv1alpha1.AddToScheme(sc)

	const usYAML = "apiVersion: updateservice.operator.openshift.io/v1\nkind: UpdateService\nmetadata:\n  name: update-service-oc-mirror\nspec:\n  graphDataImage: registry.example.com/mirror/openshift/graph-image:latest\n  releases: registry.example.com/mirror/openshift/release-images\n  replicas: 2\n"

	mt := &mirrorv1alpha1.MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "mt", Namespace: "ns"},
		Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "registry.example.com/mirror"},
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "oc-mirror-mt-resources", Namespace: "ns"},
		Data: map[string]string{
			"idms.yaml":                              "kind: ImageDigestMirrorSet\n",
			"itms.yaml":                              "kind: ImageTagMirrorSet\n",
			mirrorresources.UpdateServiceResourceKey: usYAML,
		},
	}

	c := fake.NewClientBuilder().WithScheme(sc).WithObjects(mt, cm).Build()
	r := mux.NewRouter()
	NewServerForTest(c, "ns").RegisterAPIRoutes(r)

	// Target detail exposes the UpdateService link alongside IDMS/ITMS.
	detailRR := httptest.NewRecorder()
	r.ServeHTTP(detailRR, httptest.NewRequest(http.MethodGet, "/api/v1/targets/mt", nil))
	if detailRR.Code != http.StatusOK {
		t.Fatalf("GET target detail status = %d: %s", detailRR.Code, detailRR.Body.String())
	}

	var detail TargetDetail
	if err := json.Unmarshal(detailRR.Body.Bytes(), &detail); err != nil {
		t.Fatalf("unmarshal TargetDetail: %v", err)
	}
	if len(detail.ResourceDiagnostics) != 0 {
		t.Fatalf("expected no resourceDiagnostics, got %+v", detail.ResourceDiagnostics)
	}

	var found *ResourceLink
	for i := range detail.Resources {
		if detail.Resources[i].Name == mirrorresources.UpdateServiceKind {
			found = &detail.Resources[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("UpdateService link missing from resources: %+v", detail.Resources)
	}
	if found.URL != "/api/v1/targets/mt/update-service.yaml" || found.Type != "yaml" {
		t.Errorf("unexpected UpdateService link: %+v", found)
	}

	// Both canonical target-level and legacy imageset-scoped endpoints return YAML.
	for _, path := range []string{
		"/api/v1/targets/mt/update-service.yaml",
		"/api/v1/targets/mt/imagesets/latest/update-service.yaml",
	} {
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d: %s", path, rr.Code, rr.Body.String())
		}
		if ct := rr.Header().Get("Content-Type"); ct != "text/yaml" {
			t.Errorf("GET %s Content-Type = %q, want text/yaml", path, ct)
		}
		if rr.Body.String() != usYAML {
			t.Errorf("GET %s body = %q, want %q", path, rr.Body.String(), usYAML)
		}
	}
}

func TestUpdateServiceEndpoints_DiagnosticWhenOmitted(t *testing.T) {
	sc := runtime.NewScheme()
	_ = corev1.AddToScheme(sc)
	_ = mirrorv1alpha1.AddToScheme(sc)

	const diagMsg = "cannot generate UpdateService: ambiguous release payload repositories: reg.io/a/openshift/release-images, reg.io/b/openshift/release-images"

	mt := &mirrorv1alpha1.MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "mt", Namespace: "ns"},
		Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.io/a"},
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "oc-mirror-mt-resources",
			Namespace: "ns",
			Annotations: map[string]string{
				mirrorresources.UpdateServiceDiagnosticAnnotation: diagMsg,
			},
		},
		Data: map[string]string{
			"idms.yaml": "kind: ImageDigestMirrorSet\n",
			"itms.yaml": "kind: ImageTagMirrorSet\n",
		},
	}

	c := fake.NewClientBuilder().WithScheme(sc).WithObjects(mt, cm).Build()
	r := mux.NewRouter()
	NewServerForTest(c, "ns").RegisterAPIRoutes(r)

	detailRR := httptest.NewRecorder()
	r.ServeHTTP(detailRR, httptest.NewRequest(http.MethodGet, "/api/v1/targets/mt", nil))
	if detailRR.Code != http.StatusOK {
		t.Fatalf("GET target detail status = %d: %s", detailRR.Code, detailRR.Body.String())
	}

	var detail TargetDetail
	if err := json.Unmarshal(detailRR.Body.Bytes(), &detail); err != nil {
		t.Fatalf("unmarshal TargetDetail: %v", err)
	}
	for _, res := range detail.Resources {
		if res.Name == mirrorresources.UpdateServiceKind {
			t.Fatalf("UpdateService should not be listed when omitted: %+v", detail.Resources)
		}
	}
	if len(detail.ResourceDiagnostics) != 1 ||
		detail.ResourceDiagnostics[0].Resource != mirrorresources.UpdateServiceKind ||
		detail.ResourceDiagnostics[0].Message != diagMsg {
		t.Fatalf("resourceDiagnostics = %+v, want UpdateService diagnostic %q", detail.ResourceDiagnostics, diagMsg)
	}

	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/targets/mt/update-service.yaml", nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("GET update-service.yaml status = %d, want 404", rr.Code)
	}
	if !strings.Contains(rr.Body.String(), "ambiguous release payload repositories") {
		t.Errorf("404 body = %q, expected diagnostic message", rr.Body.String())
	}
}
