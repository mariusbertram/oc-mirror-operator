package resourceapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const testAllowedToken = "allowed"

type createTestCase struct {
	name           string
	token          string
	body           any
	intercept      interceptor.Funcs
	wantStatus     int
	wantBodySubstr string
	verify         func(t *testing.T, c client.Client)
}

func (f *inventoryFixture) runJSON(method, path, token string, body any) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		if s, ok := body.(string); ok {
			buf.WriteString(s)
		} else {
			_ = json.NewEncoder(&buf).Encode(body)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rr := httptest.NewRecorder()
	f.router.ServeHTTP(rr, req)
	return rr
}

func runCreateCases(t *testing.T, endpoint string, tests []createTestCase) {
	t.Helper()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newInventoryFixture(t)
			if tt.token == testAllowedToken {
				caller := f.c
				if tt.intercept.Create != nil {
					caller = interceptor.NewClient(f.c.(client.WithWatch), tt.intercept)
				}
				f.seedCaller(testAllowedToken, caller)
			}
			rr := f.runJSON(http.MethodPost, endpoint, tt.token, tt.body)
			if rr.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body = %s", rr.Code, tt.wantStatus, rr.Body.String())
			}
			if tt.wantBodySubstr != "" && !strings.Contains(rr.Body.String(), tt.wantBodySubstr) {
				t.Fatalf("body %q does not contain %q", rr.Body.String(), tt.wantBodySubstr)
			}
			if tt.verify != nil {
				tt.verify(t, f.c)
			}
		})
	}
}

func TestCreateMirrorTarget(t *testing.T) {
	runCreateCases(t, "/api/v1/targets", []createTestCase{
		{
			name:       "unauthorized without token",
			token:      "",
			body:       map[string]any{"namespace": "owned", "name": "new-mt", "registry": "registry.example/mirror"},
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "unauthorized without caller client",
			token:      "unknown-token",
			body:       map[string]any{"namespace": "owned", "name": "new-mt", "registry": "registry.example/mirror"},
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "invalid json",
			token:      testAllowedToken,
			body:       "{not-json",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:           "namespace outside scope",
			token:          testAllowedToken,
			body:           map[string]any{"namespace": "other", "name": "new-mt", "registry": "registry.example/mirror"},
			wantStatus:     http.StatusForbidden,
			wantBodySubstr: "outside this server's scope",
		},
		{
			name:           "missing name",
			token:          testAllowedToken,
			body:           map[string]any{"namespace": "owned", "registry": "registry.example/mirror"},
			wantStatus:     http.StatusBadRequest,
			wantBodySubstr: "name is required",
		},
		{
			name:           "invalid DNS name",
			token:          testAllowedToken,
			body:           map[string]any{"namespace": "owned", "name": "Bad_Name", "registry": "registry.example/mirror"},
			wantStatus:     http.StatusBadRequest,
			wantBodySubstr: "invalid name",
		},
		{
			name:           "missing registry",
			token:          testAllowedToken,
			body:           map[string]any{"namespace": "owned", "name": "new-mt"},
			wantStatus:     http.StatusBadRequest,
			wantBodySubstr: "registry is required",
		},
		{
			name:           "invalid pollInterval below 10m",
			token:          testAllowedToken,
			body:           map[string]any{"namespace": "owned", "name": "new-mt", "registry": "registry.example/mirror", "pollInterval": "5m"},
			wantStatus:     http.StatusBadRequest,
			wantBodySubstr: "pollInterval",
		},
		{
			name:       "already exists returns 409",
			token:      testAllowedToken,
			body:       map[string]any{"namespace": "owned", "name": "first", "registry": "registry.example/mirror"},
			wantStatus: http.StatusConflict,
		},
		{
			name:  "caller RBAC forbidden returns 403",
			token: testAllowedToken,
			body:  map[string]any{"namespace": "owned", "name": "new-mt", "registry": "registry.example/mirror"},
			intercept: interceptor.Funcs{
				Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
					return apierrors.NewForbidden(mirrorv1alpha1.GroupVersion.WithResource("mirrortargets").GroupResource(), obj.GetName(), nil)
				},
			},
			wantStatus: http.StatusForbidden,
		},
		{
			name:  "admission Invalid error surfaces 400 inline",
			token: testAllowedToken,
			body:  map[string]any{"namespace": "owned", "name": "new-mt", "registry": "registry.example/mirror"},
			intercept: interceptor.Funcs{
				Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
					return apierrors.NewInvalid(
						schema.GroupKind{Group: mirrorv1alpha1.GroupVersion.Group, Kind: "MirrorTarget"},
						obj.GetName(),
						field.ErrorList{field.Invalid(field.NewPath("spec", "registry"), "bad", "admission rejected registry")},
					)
				},
			},
			wantStatus:     http.StatusBadRequest,
			wantBodySubstr: "admission rejected registry",
		},
		{
			name:  "valid create with optional settings and deduplicated imageSets",
			token: testAllowedToken,
			body: map[string]any{
				"name":         "prod-eu",
				"registry":     "registry.eu.example/mirror",
				"insecure":     true,
				"authSecret":   "reg-creds",
				"concurrency":  12,
				"batchSize":    5,
				"pollInterval": "24h",
				"imageSets":    []string{inventoryShared, "unbound", inventoryShared},
			},
			wantStatus: http.StatusCreated,
			verify: func(t *testing.T, c client.Client) {
				t.Helper()
				var got mirrorv1alpha1.MirrorTarget
				if err := c.Get(context.Background(), client.ObjectKey{Namespace: "owned", Name: "prod-eu"}, &got); err != nil {
					t.Fatalf("expected created MirrorTarget: %v", err)
				}
				if got.Spec.Registry != "registry.eu.example/mirror" || !got.Spec.Insecure || got.Spec.AuthSecret != "reg-creds" {
					t.Fatalf("unexpected spec: %+v", got.Spec)
				}
				if got.Spec.Concurrency != 12 || got.Spec.BatchSize != 5 || got.Spec.PollInterval == nil || got.Spec.PollInterval.Duration != 24*time.Hour {
					t.Fatalf("unexpected tuning: %+v", got.Spec)
				}
				assertRefs(t, c, &got, inventoryShared, "unbound")
			},
		},
	})
}

func TestCreateImageSet(t *testing.T) {
	runCreateCases(t, "/api/v1/imagesets", []createTestCase{
		{
			name:       "unauthorized without token",
			token:      "",
			body:       map[string]any{"namespace": "owned", "name": "new-is"},
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:           "namespace outside scope",
			token:          testAllowedToken,
			body:           map[string]any{"namespace": "other", "name": "new-is"},
			wantStatus:     http.StatusForbidden,
			wantBodySubstr: "outside this server's scope",
		},
		{
			name:           "invalid name",
			token:          testAllowedToken,
			body:           map[string]any{"namespace": "owned", "name": "INVALID"},
			wantStatus:     http.StatusBadRequest,
			wantBodySubstr: "invalid name",
		},
		{
			name:           "empty additional image entry",
			token:          testAllowedToken,
			body:           map[string]any{"namespace": "owned", "name": "new-is", "additionalImages": []map[string]string{{"name": "  "}}},
			wantStatus:     http.StatusBadRequest,
			wantBodySubstr: "non-empty name",
		},
		{
			name:       "already exists returns 409",
			token:      testAllowedToken,
			body:       map[string]any{"namespace": "owned", "name": inventoryShared},
			wantStatus: http.StatusConflict,
		},
		{
			name:  "caller RBAC forbidden returns 403",
			token: testAllowedToken,
			body:  map[string]any{"namespace": "owned", "name": "new-is"},
			intercept: interceptor.Funcs{
				Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
					return apierrors.NewForbidden(mirrorv1alpha1.GroupVersion.WithResource("imagesets").GroupResource(), obj.GetName(), nil)
				},
			},
			wantStatus: http.StatusForbidden,
		},
		{
			name:  "admission Invalid error surfaces 400 inline",
			token: testAllowedToken,
			body:  map[string]any{"namespace": "owned", "name": "new-is"},
			intercept: interceptor.Funcs{
				Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
					return apierrors.NewInvalid(
						schema.GroupKind{Group: mirrorv1alpha1.GroupVersion.Group, Kind: "ImageSet"},
						obj.GetName(),
						field.ErrorList{field.Invalid(field.NewPath("spec", "mirror"), "", "admission policy violation")},
					)
				},
			},
			wantStatus:     http.StatusBadRequest,
			wantBodySubstr: "admission policy violation",
		},
		{
			name:  "valid create with additional images and settings",
			token: testAllowedToken,
			body: map[string]any{
				"name":                "apps-ubi",
				"architectures":       []string{"amd64", "arm64", "amd64"},
				"requireSignedImages": true,
				"additionalImages": []map[string]string{
					{"name": "registry.redhat.io/ubi9/ubi:latest"},
				},
			},
			wantStatus: http.StatusCreated,
			verify: func(t *testing.T, c client.Client) {
				t.Helper()
				var got mirrorv1alpha1.ImageSet
				if err := c.Get(context.Background(), client.ObjectKey{Namespace: "owned", Name: "apps-ubi"}, &got); err != nil {
					t.Fatalf("expected created ImageSet: %v", err)
				}
				if !got.Spec.Mirror.RequireSignedImages || len(got.Spec.Mirror.Architectures) != 2 || len(got.Spec.Mirror.AdditionalImages) != 1 {
					t.Fatalf("unexpected mirror spec: %+v", got.Spec.Mirror)
				}
				if got.Spec.Mirror.AdditionalImages[0].Name != "registry.redhat.io/ubi9/ubi:latest" {
					t.Fatalf("unexpected additional image: %+v", got.Spec.Mirror.AdditionalImages[0])
				}
			},
		},
	})
}

func TestAttachImageSet(t *testing.T) {
	tests := []struct {
		name           string
		path           string
		token          string
		body           any
		intercept      interceptor.Funcs
		wantStatus     int
		wantBodySubstr string
		verify         func(t *testing.T, f *inventoryFixture)
	}{
		{
			name:       "unauthorized without token",
			path:       "/api/v1/targets/owned/first/imagesets/unbound/attach",
			token:      "",
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "outside namespace scope returns 404",
			path:       "/api/v1/targets/other/first/imagesets/shared/attach",
			token:      testAllowedToken,
			wantStatus: http.StatusNotFound,
		},
		{
			name:           "missing ImageSet in namespace returns 404",
			path:           "/api/v1/targets/owned/first/imagesets/does-not-exist/attach",
			token:          testAllowedToken,
			wantStatus:     http.StatusNotFound,
			wantBodySubstr: "not found",
		},
		{
			name:       "missing MirrorTarget returns 404",
			path:       "/api/v1/targets/owned/missing-mt/imagesets/unbound/attach",
			token:      testAllowedToken,
			wantStatus: http.StatusNotFound,
		},
		{
			name:  "caller RBAC forbidden returns 403",
			path:  "/api/v1/targets/owned/first/imagesets/unbound/attach",
			token: testAllowedToken,
			intercept: interceptor.Funcs{
				Update: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.UpdateOption) error {
					return apierrors.NewForbidden(mirrorv1alpha1.GroupVersion.WithResource("mirrortargets").GroupResource(), obj.GetName(), nil)
				},
			},
			wantStatus: http.StatusForbidden,
		},
		{
			name:           "stale resourceVersion returns 409 without overwriting",
			path:           "/api/v1/targets/owned/first/imagesets/unbound/attach",
			token:          testAllowedToken,
			body:           map[string]any{"resourceVersion": "stale-rv"},
			wantStatus:     http.StatusConflict,
			wantBodySubstr: "refresh and try again",
			verify: func(t *testing.T, f *inventoryFixture) {
				assertRefs(t, f.c, f.first, inventoryShared, inventoryPending)
			},
		},
		{
			name:  "concurrent update conflict returns 409 without overwriting",
			path:  "/api/v1/targets/owned/first/imagesets/unbound/attach",
			token: testAllowedToken,
			intercept: interceptor.Funcs{
				Update: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.UpdateOption) error {
					return apierrors.NewConflict(mirrorv1alpha1.GroupVersion.WithResource("mirrortargets").GroupResource(), obj.GetName(), nil)
				},
			},
			wantStatus:     http.StatusConflict,
			wantBodySubstr: "refresh and try again",
			verify: func(t *testing.T, f *inventoryFixture) {
				assertRefs(t, f.c, f.first, inventoryShared, inventoryPending)
			},
		},
		{
			name:  "admission Invalid error surfaces 400 without saving",
			path:  "/api/v1/targets/owned/first/imagesets/unbound/attach",
			token: testAllowedToken,
			intercept: interceptor.Funcs{
				Update: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.UpdateOption) error {
					return apierrors.NewInvalid(
						schema.GroupKind{Group: mirrorv1alpha1.GroupVersion.Group, Kind: "MirrorTarget"},
						obj.GetName(),
						field.ErrorList{field.Invalid(field.NewPath("spec", "imageSets"), "unbound", "webhook rejected binding")},
					)
				},
			},
			wantStatus:     http.StatusBadRequest,
			wantBodySubstr: "webhook rejected binding",
			verify: func(t *testing.T, f *inventoryFixture) {
				assertRefs(t, f.c, f.first, inventoryShared, inventoryPending)
			},
		},
		{
			name:       "already attached is idempotent and does not duplicate",
			path:       "/api/v1/targets/owned/first/imagesets/shared/attach",
			token:      testAllowedToken,
			wantStatus: http.StatusNoContent,
			verify: func(t *testing.T, f *inventoryFixture) {
				assertRefs(t, f.c, f.first, inventoryShared, inventoryPending)
			},
		},
		{
			name:       "attach preserves unrelated bindings and other targets",
			path:       "/api/v1/targets/owned/first/imagesets/unbound/attach",
			token:      testAllowedToken,
			wantStatus: http.StatusNoContent,
			verify: func(t *testing.T, f *inventoryFixture) {
				assertRefs(t, f.c, f.first, inventoryShared, inventoryPending, "unbound")
				assertRefs(t, f.c, f.second, inventoryShared)
			},
		},
		{
			name:       "attach shared ImageSet to second target preserves both targets",
			path:       "/api/v1/targets/owned/second/imagesets/pending/attach",
			token:      testAllowedToken,
			wantStatus: http.StatusNoContent,
			verify: func(t *testing.T, f *inventoryFixture) {
				assertRefs(t, f.c, f.second, inventoryShared, inventoryPending)
				assertRefs(t, f.c, f.first, inventoryShared, inventoryPending)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newInventoryFixture(t)
			if tt.token == testAllowedToken {
				caller := f.c
				if tt.intercept.Update != nil {
					caller = interceptor.NewClient(f.c.(client.WithWatch), tt.intercept)
				}
				f.seedCaller(testAllowedToken, caller)
			}
			rr := f.runJSON(http.MethodPatch, tt.path, tt.token, tt.body)
			if rr.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body = %s", rr.Code, tt.wantStatus, rr.Body.String())
			}
			if tt.wantBodySubstr != "" && !strings.Contains(rr.Body.String(), tt.wantBodySubstr) {
				t.Fatalf("body %q does not contain %q", rr.Body.String(), tt.wantBodySubstr)
			}
			if tt.verify != nil {
				tt.verify(t, f)
			}
		})
	}
}
