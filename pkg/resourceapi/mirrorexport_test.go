package resourceapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	exportbuilder "github.com/mariusbertram/oc-mirror-operator/pkg/mirror/export/builder"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

type exportFixture struct {
	t      *testing.T
	c      client.WithWatch
	s      *Server
	router *mux.Router
}

func newExportFixture(t *testing.T, objs ...client.Object) *exportFixture {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := mirrorv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	s := NewServerForTest(c, "mirror-ns")
	router := mux.NewRouter()
	s.RegisterAPIRoutes(router)
	return &exportFixture{t: t, c: c, s: s, router: router}
}

func (f *exportFixture) seedCaller(token string, caller client.Client) {
	h := sha256.Sum256([]byte(token))
	f.s.tokenClients.Store(hex.EncodeToString(h[:]), &tokenClientEntry{c: caller, expiresAt: time.Now().Add(time.Hour)})
}

func (f *exportFixture) do(method, path, token string, body any) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		if raw, ok := body.(string); ok {
			buf.WriteString(raw)
		} else if err := json.NewEncoder(&buf).Encode(body); err != nil {
			f.t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rr := httptest.NewRecorder()
	f.router.ServeHTTP(rr, req)
	return rr
}

func renderedSignatureFor(t *testing.T, me *mirrorv1alpha1.MirrorExport) string {
	t.Helper()
	raw, err := json.Marshal(me.Spec.Mirror)
	if err != nil {
		t.Fatal(err)
	}
	return exportbuilder.Signature(me, string(raw))
}

func TestMirrorExport_UnauthorizedWithoutCallerToken(t *testing.T) {
	me := &mirrorv1alpha1.MirrorExport{
		ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "mirror-ns"},
		Spec: mirrorv1alpha1.MirrorExportSpec{
			Destination: mirrorv1alpha1.MirrorExportDestination{Registry: "registry.airgap.local/mirror"},
		},
	}
	f := newExportFixture(t, me)

	cases := []struct {
		method string
		path   string
		token  string
	}{
		{http.MethodGet, "/api/v1/exports", ""},
		{http.MethodGet, "/api/v1/exports", "unregistered-token"},
		{http.MethodPost, "/api/v1/exports", ""},
		{http.MethodGet, "/api/v1/exports/demo", ""},
		{http.MethodPut, "/api/v1/exports/demo", ""},
		{http.MethodPatch, "/api/v1/exports/demo", ""},
		{http.MethodDelete, "/api/v1/exports/demo", ""},
		{http.MethodGet, "/api/v1/exports/demo/artifacts/manifest.json", ""},
	}
	for _, tc := range cases {
		t.Run(tc.method+" "+tc.path+" token="+tc.token, func(t *testing.T) {
			rr := f.do(tc.method, tc.path, tc.token, nil)
			if rr.Code != http.StatusUnauthorized {
				t.Fatalf("got %d (%s), want 401", rr.Code, rr.Body.String())
			}
		})
	}
}

func TestMirrorExport_CRUDAndSecretsNeverRead(t *testing.T) {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "source-creds", Namespace: "mirror-ns"},
		Data:       map[string][]byte{".dockerconfigjson": []byte(`{"auths":{"secret":"super-secret-value"}}`)},
	}
	otherNS := &mirrorv1alpha1.MirrorExport{
		ObjectMeta: metav1.ObjectMeta{Name: "other-export", Namespace: "other-ns"},
		Spec: mirrorv1alpha1.MirrorExportSpec{
			Destination: mirrorv1alpha1.MirrorExportDestination{Registry: "other.example.com/m"},
		},
	}
	f := newExportFixture(t, secret, otherNS)

	noSecretClient := interceptor.NewClient(f.c, interceptor.Funcs{
		Get: func(ctx context.Context, delegate client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Secret); ok {
				t.Fatalf("resource API must never read Secret %s/%s", key.Namespace, key.Name)
			}
			return delegate.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, delegate client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*corev1.SecretList); ok {
				t.Fatalf("resource API must never list Secrets")
			}
			return delegate.List(ctx, list, opts...)
		},
	})
	f.seedCaller("editor", noSecretClient)

	// 1. Create export with source credentials ref + CA bundle ref + mirror content
	createBody := map[string]any{
		"name": "airgap-4-18",
		"spec": map[string]any{
			"destination": map[string]any{
				"registry": "registry.airgap.example.com/mirror",
				"insecure": true,
			},
			"source": map[string]any{
				"registry":   "registry.local:5000",
				"insecure":   true,
				"authSecret": "source-creds",
				"caBundle": map[string]any{
					"configMapName": "corp-ca",
					"key":           "ca.crt",
				},
			},
			"mirror": map[string]any{
				"platform": map[string]any{
					"graph":         true,
					"architectures": []string{"amd64"},
					"channels": []map[string]any{
						{"name": "stable-4.18", "type": "ocp", "minVersion": "4.18.1", "maxVersion": "4.18.3", "shortestPath": true},
					},
				},
				"operators": []map[string]any{
					{
						"catalog": "registry.redhat.io/redhat/redhat-operator-index:v4.18",
						"packages": []map[string]any{
							{"name": "web-terminal"},
						},
					},
				},
				"additionalImages": []map[string]any{
					{"name": "quay.io/example/tool:v1"},
				},
				"blockedImages": []map[string]any{
					{"name": "quay.io/bad/img", "matchMode": "Literal"},
					{"name": "^quay\\.io/tmp/", "matchMode": "Regex"},
				},
			},
		},
	}
	rr := f.do(http.MethodPost, "/api/v1/exports", "editor", createBody)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create failed: %d %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "super-secret-value") {
		t.Fatalf("response leaked secret contents: %s", rr.Body.String())
	}
	var created MirrorExportDetail
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Name != "airgap-4-18" || created.Namespace != "mirror-ns" || created.ArtifactStatus != exportArtifactStatusMissing || created.RenderState != exportRenderStatePending {
		t.Fatalf("unexpected created detail: %+v", created)
	}
	if created.Spec.Source == nil || created.Spec.Source.AuthSecret != "source-creds" || created.Spec.Source.CABundle == nil || created.Spec.Source.CABundle.ConfigMapName != "corp-ca" {
		t.Fatalf("source refs not preserved: %+v", created.Spec.Source)
	}

	// Duplicate create -> 409 Conflict
	if rr := f.do(http.MethodPost, "/api/v1/exports", "editor", createBody); rr.Code != http.StatusConflict {
		t.Fatalf("duplicate create: got %d, want 409", rr.Code)
	}

	// 2. List only returns exports in deployment namespace
	rr = f.do(http.MethodGet, "/api/v1/exports", "editor", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("list failed: %d %s", rr.Code, rr.Body.String())
	}
	var list []MirrorExportSummary
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Name != "airgap-4-18" || list[0].SourceRegistry != "registry.local:5000" {
		t.Fatalf("unexpected list: %+v", list)
	}

	// 3. Update via PATCH (clears source, updates destination)
	patchBody := map[string]any{
		"spec": map[string]any{
			"destination": map[string]any{"registry": "registry.airgap.example.com/updated"},
			"source":      map[string]any{"registry": "", "insecure": false, "authSecret": ""},
			"mirror": map[string]any{
				"additionalImages": []map[string]any{{"name": "quay.io/example/tool:v2"}},
			},
		},
	}
	rr = f.do(http.MethodPatch, "/api/v1/exports/airgap-4-18", "editor", patchBody)
	if rr.Code != http.StatusOK {
		t.Fatalf("patch failed: %d %s", rr.Code, rr.Body.String())
	}
	var updated MirrorExportDetail
	if err := json.Unmarshal(rr.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if updated.DestinationRegistry != "registry.airgap.example.com/updated" || updated.Spec.Source != nil {
		t.Fatalf("expected updated destination and nil source, got %+v", updated)
	}

	// Optimistic concurrency mismatch -> 409 Conflict
	rr = f.do(http.MethodPut, "/api/v1/exports/airgap-4-18", "editor", map[string]any{
		"resourceVersion": "stale-rv-999",
		"spec":            updated.Spec,
	})
	if rr.Code != http.StatusConflict {
		t.Fatalf("stale resourceVersion: got %d (%s), want 409", rr.Code, rr.Body.String())
	}

	// A stale generation is rejected, the current one accepted.
	rr = f.do(http.MethodPut, "/api/v1/exports/airgap-4-18", "editor", map[string]any{
		"expectedGeneration": updated.Generation + 1,
		"spec":               updated.Spec,
	})
	if rr.Code != http.StatusConflict {
		t.Fatalf("stale generation: got %d (%s), want 409", rr.Code, rr.Body.String())
	}
	rr = f.do(http.MethodPut, "/api/v1/exports/airgap-4-18", "editor", map[string]any{
		"expectedGeneration": updated.Generation,
		"spec":               updated.Spec,
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("current generation: got %d (%s), want 200", rr.Code, rr.Body.String())
	}

	// 4. Delete export
	rr = f.do(http.MethodDelete, "/api/v1/exports/airgap-4-18", "editor", nil)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("delete failed: %d %s", rr.Code, rr.Body.String())
	}
	rr = f.do(http.MethodGet, "/api/v1/exports/airgap-4-18", "editor", nil)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("get after delete: got %d, want 404", rr.Code)
	}
}

func TestMirrorExport_ValidationErrors(t *testing.T) {
	f := newExportFixture(t)
	f.seedCaller("editor", f.c)

	cases := []struct {
		name string
		body map[string]any
	}{
		{
			name: "invalid DNS name",
			body: map[string]any{
				"name": "INVALID_NAME",
				"spec": map[string]any{"destination": map[string]any{"registry": "reg.example.com"}},
			},
		},
		{
			name: "missing destination registry",
			body: map[string]any{
				"name": "valid-name",
				"spec": map[string]any{"destination": map[string]any{"registry": "   "}},
			},
		},
		{
			name: "caBundle key without configMapName",
			body: map[string]any{
				"name": "valid-name",
				"spec": map[string]any{
					"destination": map[string]any{"registry": "reg.example.com"},
					"source":      map[string]any{"caBundle": map[string]any{"key": "ca.crt"}},
				},
			},
		},
		{
			name: "invalid blockedImages regex",
			body: map[string]any{
				"name": "valid-name",
				"spec": map[string]any{
					"destination": map[string]any{"registry": "reg.example.com"},
					"mirror":      map[string]any{"blockedImages": []map[string]any{{"name": "[unclosed", "matchMode": "Regex"}}},
				},
			},
		},
		{
			name: "invalid helm imagePath",
			body: map[string]any{
				"name": "valid-name",
				"spec": map[string]any{
					"destination": map[string]any{"registry": "reg.example.com"},
					"mirror": map[string]any{
						"helm": map[string]any{
							"repositories": []map[string]any{{
								"name": "repo", "url": "https://charts.example.com",
								"charts": []map[string]any{{"name": "app", "imagePaths": []string{"no-braces"}}},
							}},
						},
					},
				},
			},
		},
		{
			name: "operator package bundles combined with channels",
			body: map[string]any{
				"name": "valid-name",
				"spec": map[string]any{
					"destination": map[string]any{"registry": "reg.example.com"},
					"mirror": map[string]any{
						"operators": []map[string]any{{
							"catalog": "registry.redhat.io/redhat/redhat-operator-index:v4.18",
							"packages": []map[string]any{{
								"name":     "web-terminal",
								"channels": []map[string]any{{"name": "fast"}},
								"bundles":  []map[string]any{{"name": "web-terminal.v1.0.0"}},
							}},
						}},
					},
				},
			},
		},
		{
			name: "wrong namespace",
			body: map[string]any{
				"name":      "valid-name",
				"namespace": "other-ns",
				"spec":      map[string]any{"destination": map[string]any{"registry": "reg.example.com"}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rr := f.do(http.MethodPost, "/api/v1/exports", "editor", tc.body)
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("got %d (%s), want 400", rr.Code, rr.Body.String())
			}
		})
	}
}

func buildReadyExportFixture(t *testing.T, now metav1.Time) (*mirrorv1alpha1.MirrorExport, *corev1.ConfigMap) {
	t.Helper()
	readyExport := &mirrorv1alpha1.MirrorExport{
		ObjectMeta: metav1.ObjectMeta{Name: "ready-exp", Namespace: "mirror-ns", Generation: 2},
		Spec: mirrorv1alpha1.MirrorExportSpec{
			Destination: mirrorv1alpha1.MirrorExportDestination{Registry: "registry.airgap.local/mirror"},
			Mirror: mirrorv1alpha1.Mirror{
				AdditionalImages: []mirrorv1alpha1.AdditionalImage{{Name: "quay.io/foo/bar:v1"}},
			},
		},
	}
	readyExport.Status = mirrorv1alpha1.MirrorExportStatus{
		ObservedGeneration:    2,
		TotalImages:           3,
		ArtifactsConfigMap:    "ready-exp-artifacts",
		LastRenderedSignature: renderedSignatureFor(t, readyExport),
		Conditions: []metav1.Condition{{
			Type:               "Ready",
			Status:             metav1.ConditionTrue,
			Reason:             "Rendered",
			Message:            "content resolved and artifacts published",
			ObservedGeneration: 2,
			LastTransitionTime: now,
		}},
	}
	readyCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "ready-exp-artifacts", Namespace: "mirror-ns"},
		Data: map[string]string{
			"clustercatalog-redhat-v4-18.yaml": "kind: ClusterCatalog\n",
			"catalogsource-redhat-v4-18.yaml":  "kind: CatalogSource\n",
			"update-service.yaml":              "kind: UpdateService\n",
			"itms.yaml":                        "kind: ImageTagMirrorSet\n",
			"idms.yaml":                        "kind: ImageDigestMirrorSet\n",
			"buildspec.json":                   `{"catalogs":[]}`,
			"manifest.json":                    `{"images":[{"source":"quay.io/foo/bar:v1","destination":"registry.airgap.local/mirror/foo/bar:v1"}]}`,
		},
	}
	return readyExport, readyCM
}

func TestMirrorExport_ArtifactsAndStale(t *testing.T) {
	now := metav1.Now()
	readyExport, readyCM := buildReadyExportFixture(t, now)

	staleExport := readyExport.DeepCopy()
	staleExport.Name = "stale-exp"
	staleExport.Generation = 3
	staleExport.Status.ArtifactsConfigMap = "stale-exp-artifacts"
	staleExport.Spec.Destination.Registry = "registry.airgap.local/mirror-v2"
	staleCM := readyCM.DeepCopy()
	staleCM.Name = "stale-exp-artifacts"

	f := newExportFixture(t, readyExport, readyCM, staleExport, staleCM)
	f.seedCaller("viewer", f.c)

	t.Run("ready export returns sorted artifacts and clean download", func(t *testing.T) {
		rr := f.do(http.MethodGet, "/api/v1/exports/ready-exp", "viewer", nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("got %d: %s", rr.Code, rr.Body.String())
		}
		var detail MirrorExportDetail
		if err := json.Unmarshal(rr.Body.Bytes(), &detail); err != nil {
			t.Fatal(err)
		}
		if detail.Stale || detail.RenderState != exportRenderStateRendered || detail.ArtifactStatus != exportArtifactStatusReady || detail.TotalImages != 3 || detail.ObservedGeneration != 2 {
			t.Fatalf("unexpected ready detail: %+v", detail)
		}
		wantOrder := []string{
			"manifest.json",
			"buildspec.json",
			"idms.yaml",
			"itms.yaml",
			"update-service.yaml",
			"catalogsource-redhat-v4-18.yaml",
			"clustercatalog-redhat-v4-18.yaml",
		}
		if len(detail.Artifacts) != len(wantOrder) {
			t.Fatalf("artifacts len = %d, want %d: %+v", len(detail.Artifacts), len(wantOrder), detail.Artifacts)
		}
		for i, key := range wantOrder {
			if detail.Artifacts[i].Key != key {
				t.Fatalf("artifact[%d] = %q, want %q", i, detail.Artifacts[i].Key, key)
			}
		}

		dl := f.do(http.MethodGet, "/api/v1/exports/ready-exp/artifacts/manifest.json?download=1", "viewer", nil)
		if dl.Code != http.StatusOK {
			t.Fatalf("download failed: %d %s", dl.Code, dl.Body.String())
		}
		if !strings.HasPrefix(dl.Header().Get("Content-Type"), "application/json") {
			t.Fatalf("unexpected content-type: %q", dl.Header().Get("Content-Type"))
		}
		if !strings.Contains(dl.Header().Get("Content-Disposition"), "ready-exp-manifest.json") {
			t.Fatalf("unexpected content-disposition: %q", dl.Header().Get("Content-Disposition"))
		}
		if dl.Header().Get("X-Mirror-Export-Stale") != "false" {
			t.Fatalf("expected X-Mirror-Export-Stale=false, got %q", dl.Header().Get("X-Mirror-Export-Stale"))
		}
	})

	t.Run("stale export marks stale in detail and artifact download header", func(t *testing.T) {
		rr := f.do(http.MethodGet, "/api/v1/exports/stale-exp", "viewer", nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("got %d: %s", rr.Code, rr.Body.String())
		}
		var detail MirrorExportDetail
		if err := json.Unmarshal(rr.Body.Bytes(), &detail); err != nil {
			t.Fatal(err)
		}
		if !detail.Stale || detail.Generation != 3 || detail.ObservedGeneration != 2 || detail.ArtifactStatus != exportArtifactStatusReady {
			t.Fatalf("expected stale=true gen=3 obs=2 ready, got %+v", detail)
		}
		dl := f.do(http.MethodGet, "/api/v1/exports/stale-exp/artifacts/idms.yaml", "viewer", nil)
		if dl.Code != http.StatusOK || dl.Header().Get("X-Mirror-Export-Stale") != "true" {
			t.Fatalf("expected 200 with stale header, got %d header=%q", dl.Code, dl.Header().Get("X-Mirror-Export-Stale"))
		}
	})

	t.Run("invalid artifact key rejected with 400", func(t *testing.T) {
		for _, bad := range []string{"..manifest.json", "foo..bar", "%20bad"} {
			rr := f.do(http.MethodGet, "/api/v1/exports/ready-exp/artifacts/"+bad, "viewer", nil)
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("bad key %q: got %d, want 400", bad, rr.Code)
			}
		}
	})
}

func TestMirrorExport_ArtifactPermissionsAndFailures(t *testing.T) {
	now := metav1.Now()
	readyExport, readyCM := buildReadyExportFixture(t, now)

	failedExport := &mirrorv1alpha1.MirrorExport{
		ObjectMeta: metav1.ObjectMeta{Name: "failed-exp", Namespace: "mirror-ns", Generation: 1},
		Spec: mirrorv1alpha1.MirrorExportSpec{
			Destination: mirrorv1alpha1.MirrorExportDestination{Registry: "registry.airgap.local/mirror"},
		},
		Status: mirrorv1alpha1.MirrorExportStatus{
			Conditions: []metav1.Condition{{
				Type:               "Ready",
				Status:             metav1.ConditionFalse,
				Reason:             "ExportBuildFailed",
				Message:            "export build Job failed; see Job/Pod logs for details",
				ObservedGeneration: 1,
				LastTransitionTime: now,
			}},
		},
	}

	missingExport := &mirrorv1alpha1.MirrorExport{
		ObjectMeta: metav1.ObjectMeta{Name: "missing-exp", Namespace: "mirror-ns", Generation: 1},
		Spec: mirrorv1alpha1.MirrorExportSpec{
			Destination: mirrorv1alpha1.MirrorExportDestination{Registry: "registry.airgap.local/mirror"},
		},
		Status: mirrorv1alpha1.MirrorExportStatus{
			Conditions: []metav1.Condition{{
				Type:               "Ready",
				Status:             metav1.ConditionFalse,
				Reason:             "ExportBuildRunning",
				Message:            "export build Job is resolving content",
				ObservedGeneration: 1,
				LastTransitionTime: now,
			}},
		},
	}
	missingCM := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "missing-exp-artifacts", Namespace: "mirror-ns"}}

	failedAfterSuccess := readyExport.DeepCopy()
	failedAfterSuccess.Name = "failed-after-ok"
	failedAfterSuccess.Generation = 3
	failedAfterSuccess.Status.ArtifactsConfigMap = "failed-after-ok-artifacts"
	failedAfterSuccess.Status.Conditions = []metav1.Condition{{
		Type:               "Ready",
		Status:             metav1.ConditionFalse,
		Reason:             "ExportBuildFailed",
		Message:            "export build Job failed; see Job/Pod logs for details",
		ObservedGeneration: 3,
		LastTransitionTime: now,
	}}
	priorCM := readyCM.DeepCopy()
	priorCM.Name = "failed-after-ok-artifacts"

	f := newExportFixture(t, readyExport, readyCM, failedExport, missingExport, missingCM, failedAfterSuccess, priorCM)
	f.seedCaller("viewer", f.c)

	f.seedCaller("no-cm", interceptor.NewClient(f.c, interceptor.Funcs{
		Get: func(ctx context.Context, delegate client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.ConfigMap); ok {
				return apierrors.NewForbidden(corev1.Resource("configmaps"), key.Name, nil)
			}
			return delegate.Get(ctx, key, obj, opts...)
		},
	}))

	f.seedCaller("denied", interceptor.NewClient(f.c, interceptor.Funcs{
		Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
			return apierrors.NewForbidden(mirrorv1alpha1.GroupVersion.WithResource("mirrorexports").GroupResource(), key.Name, nil)
		},
		List: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
			return apierrors.NewForbidden(mirrorv1alpha1.GroupVersion.WithResource("mirrorexports").GroupResource(), "", nil)
		},
	}))

	t.Run("failed render reported separately from missing and forbidden", func(t *testing.T) {
		rr := f.do(http.MethodGet, "/api/v1/exports/failed-exp", "viewer", nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("got %d: %s", rr.Code, rr.Body.String())
		}
		var detail MirrorExportDetail
		if err := json.Unmarshal(rr.Body.Bytes(), &detail); err != nil {
			t.Fatal(err)
		}
		if detail.RenderState != exportRenderStateFailed || detail.ArtifactStatus != exportArtifactStatusFailed || detail.Stale {
			t.Fatalf("unexpected failed detail: %+v", detail)
		}
	})

	t.Run("missing artifacts reported separately from failed and forbidden", func(t *testing.T) {
		rr := f.do(http.MethodGet, "/api/v1/exports/missing-exp", "viewer", nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("got %d: %s", rr.Code, rr.Body.String())
		}
		var detail MirrorExportDetail
		if err := json.Unmarshal(rr.Body.Bytes(), &detail); err != nil {
			t.Fatal(err)
		}
		if detail.RenderState != exportRenderStateRendering || detail.ArtifactStatus != exportArtifactStatusMissing || detail.Stale {
			t.Fatalf("unexpected missing detail: %+v", detail)
		}
		dl := f.do(http.MethodGet, "/api/v1/exports/missing-exp/artifacts/manifest.json", "viewer", nil)
		if dl.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for missing artifact key, got %d", dl.Code)
		}
	})

	t.Run("forbidden artifacts ConfigMap handled separately on detail and download", func(t *testing.T) {
		rr := f.do(http.MethodGet, "/api/v1/exports/ready-exp", "no-cm", nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("detail should succeed when MirrorExport is readable: got %d %s", rr.Code, rr.Body.String())
		}
		var detail MirrorExportDetail
		if err := json.Unmarshal(rr.Body.Bytes(), &detail); err != nil {
			t.Fatal(err)
		}
		if detail.ArtifactStatus != exportArtifactStatusForbidden || len(detail.Artifacts) != 0 || detail.ArtifactError == "" {
			t.Fatalf("expected forbidden artifact status, got %+v", detail)
		}
		dl := f.do(http.MethodGet, "/api/v1/exports/ready-exp/artifacts/manifest.json", "no-cm", nil)
		if dl.Code != http.StatusForbidden {
			t.Fatalf("expected 403 on forbidden artifact download, got %d", dl.Code)
		}
	})

	t.Run("forbidden MirrorExport returns 403", func(t *testing.T) {
		if rr := f.do(http.MethodGet, "/api/v1/exports", "denied", nil); rr.Code != http.StatusForbidden {
			t.Fatalf("list expected 403, got %d", rr.Code)
		}
		if rr := f.do(http.MethodGet, "/api/v1/exports/ready-exp", "denied", nil); rr.Code != http.StatusForbidden {
			t.Fatalf("detail expected 403, got %d", rr.Code)
		}
	})

	t.Run("failed rerender after prior success marks failed and stale while keeping prior artifacts visible", func(t *testing.T) {
		rr := f.do(http.MethodGet, "/api/v1/exports/failed-after-ok", "viewer", nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("got %d: %s", rr.Code, rr.Body.String())
		}
		var detail MirrorExportDetail
		if err := json.Unmarshal(rr.Body.Bytes(), &detail); err != nil {
			t.Fatal(err)
		}
		if detail.RenderState != exportRenderStateFailed || detail.ArtifactStatus != exportArtifactStatusFailed || !detail.Stale || len(detail.Artifacts) == 0 {
			t.Fatalf("expected failed + stale + prior artifacts, got %+v", detail)
		}
	})
}

func TestMirrorExport_ArtifactsResourceVersionUpdates(t *testing.T) {
	me := &mirrorv1alpha1.MirrorExport{
		ObjectMeta: metav1.ObjectMeta{Name: "ready-exp", Namespace: "mirror-ns", Generation: 1},
		Spec: mirrorv1alpha1.MirrorExportSpec{
			Destination: mirrorv1alpha1.MirrorExportDestination{Registry: "registry.airgap.local/mirror"},
		},
		Status: mirrorv1alpha1.MirrorExportStatus{
			ObservedGeneration: 1,
			ArtifactsConfigMap: "ready-exp-artifacts",
			Conditions:         []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Rendered", ObservedGeneration: 1}},
		},
	}
	me.Status.LastRenderedSignature = renderedSignatureFor(t, me)
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "ready-exp-artifacts", Namespace: "mirror-ns"},
		Data:       map[string]string{"manifest.json": `{"images":[]}`},
	}
	f := newExportFixture(t, me, cm)
	f.seedCaller("viewer", f.c)

	rr1 := f.do(http.MethodGet, "/api/v1/exports/ready-exp", "viewer", nil)
	if rr1.Code != http.StatusOK {
		t.Fatalf("got %d: %s", rr1.Code, rr1.Body.String())
	}
	var d1 MirrorExportDetail
	if err := json.Unmarshal(rr1.Body.Bytes(), &d1); err != nil {
		t.Fatal(err)
	}
	if d1.ArtifactsResourceVersion == "" {
		t.Fatalf("expected non-empty artifactsResourceVersion, got %+v", d1)
	}

	gotCM := &corev1.ConfigMap{}
	if err := f.c.Get(context.Background(), client.ObjectKey{Namespace: "mirror-ns", Name: "ready-exp-artifacts"}, gotCM); err != nil {
		t.Fatal(err)
	}
	gotCM.Data["manifest.json"] = `{"images":[{"source":"a","destination":"b"}]}`
	if err := f.c.Update(context.Background(), gotCM); err != nil {
		t.Fatal(err)
	}

	rr2 := f.do(http.MethodGet, "/api/v1/exports/ready-exp", "viewer", nil)
	if rr2.Code != http.StatusOK {
		t.Fatalf("got %d: %s", rr2.Code, rr2.Body.String())
	}
	var d2 MirrorExportDetail
	if err := json.Unmarshal(rr2.Body.Bytes(), &d2); err != nil {
		t.Fatal(err)
	}
	if d2.ArtifactsResourceVersion == "" || d2.ArtifactsResourceVersion == d1.ArtifactsResourceVersion {
		t.Fatalf("expected artifactsResourceVersion to change after ConfigMap update: before=%q after=%q", d1.ArtifactsResourceVersion, d2.ArtifactsResourceVersion)
	}
}
