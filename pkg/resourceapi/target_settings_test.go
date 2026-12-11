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
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
)

const testTargetSpecURL = "/api/v1/targets/ns/prod/spec"

func newTargetSettingsTestServer(t *testing.T, objs ...client.Object) (*Server, *mux.Router, client.Client) {
	t.Helper()
	sc := runtime.NewScheme()
	_ = corev1.AddToScheme(sc)
	_ = batchv1.AddToScheme(sc)
	_ = networkingv1.AddToScheme(sc)
	_ = mirrorv1alpha1.AddToScheme(sc)
	c := fake.NewClientBuilder().WithScheme(sc).WithObjects(objs...).Build()
	s := NewServerForTest(c, "ns")
	registerTokenClient(s, "admin", c)
	r := mux.NewRouter()
	s.RegisterAPIRoutes(r)
	return s, r, c
}

func registerTokenClient(s *Server, token string, c client.Client) {
	h := sha256.Sum256([]byte(token))
	s.tokenClients.Store(hex.EncodeToString(h[:]), &tokenClientEntry{
		c:         c,
		expiresAt: time.Now().Add(time.Hour),
	})
}

func doAuthedJSON(r http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	var bodyReader *bytes.Buffer
	if body != "" {
		bodyReader = bytes.NewBufferString(body)
	} else {
		bodyReader = bytes.NewBuffer(nil)
	}
	req := httptest.NewRequest(method, path, bodyReader)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	return rr
}

func TestTargetCABundle(t *testing.T) {
	caSecretCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "corp-ca", Namespace: "ns"},
		Data:       map[string]string{"ca-bundle.crt": "-----BEGIN CERTIFICATE-----\nTOPSECRET\n-----END CERTIFICATE-----"},
	}
	mt := &mirrorv1alpha1.MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "prod", Namespace: "ns"},
		Spec: mirrorv1alpha1.MirrorTargetSpec{
			Registry:    "registry.example.com/mirror",
			Concurrency: 15,
			Expose: &mirrorv1alpha1.ExposeConfig{
				Type:       mirrorv1alpha1.ExposeTypeGatewayAPI,
				GatewayRef: &mirrorv1alpha1.GatewayReference{Name: "gw", Namespace: "gw-ns"},
			},
		},
	}

	_, r, c := newTargetSettingsTestServer(t, mt, caSecretCM)
	specURL := testTargetSpecURL

	// Editing an unrelated field (caBundle) must preserve existing YAML-only GatewayAPI expose config.
	t.Run("caBundle set and never exposes ConfigMap contents while preserving GatewayAPI", func(t *testing.T) {
		rr := doAuthedJSON(r, http.MethodPatch, specURL, "admin", `{"caBundle":{"configMapName":"corp-ca"}}`)
		if rr.Code != http.StatusNoContent {
			t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
		}
		getRR := doAuthedJSON(r, http.MethodGet, specURL, "admin", "")
		if getRR.Code != http.StatusOK {
			t.Fatalf("GET status = %d: %s", getRR.Code, getRR.Body.String())
		}
		if strings.Contains(getRR.Body.String(), "TOPSECRET") {
			t.Fatalf("response leaked ConfigMap contents: %s", getRR.Body.String())
		}
		var got mirrorTargetSpecWire
		if err := json.Unmarshal(getRR.Body.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if got.CABundle == nil || got.CABundle.ConfigMapName != "corp-ca" || got.CABundle.Key != "" {
			t.Fatalf("unexpected caBundle: %+v", got.CABundle)
		}
		if got.Expose == nil || got.Expose.Type != "GatewayAPI" || got.Expose.GatewayRef == nil || got.Expose.GatewayRef.Name != "gw" {
			t.Fatalf("GatewayAPI expose should be preserved when untouched: %+v", got.Expose)
		}
		if got.Defaults == nil || got.Defaults.GatewayAPISupported || got.Defaults.DefaultCABundleKey != "ca-bundle.crt" {
			t.Fatalf("unexpected defaults: %+v", got.Defaults)
		}
	})

	t.Run("caBundle explicit key and reset", func(t *testing.T) {
		if rr := doAuthedJSON(r, http.MethodPatch, specURL, "admin", `{"caBundle":{"configMapName":"corp-ca","key":"custom.pem"}}`); rr.Code != http.StatusNoContent {
			t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
		}
		if rr := doAuthedJSON(r, http.MethodPatch, specURL, "admin", `{"caBundle":{"configMapName":""}}`); rr.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for empty configMapName, got %d", rr.Code)
		}
		if rr := doAuthedJSON(r, http.MethodPatch, specURL, "admin", `{"caBundle":null}`); rr.Code != http.StatusNoContent {
			t.Fatalf("reset status = %d: %s", rr.Code, rr.Body.String())
		}
		var stored mirrorv1alpha1.MirrorTarget
		_ = c.Get(context.Background(), client.ObjectKey{Namespace: "ns", Name: "prod"}, &stored)
		if stored.Spec.CABundle != nil {
			t.Fatalf("expected caBundle to be nil after reset, got %+v", stored.Spec.CABundle)
		}
	})
}

func TestTargetExposeModes(t *testing.T) {
	mt := &mirrorv1alpha1.MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "prod", Namespace: "ns"},
		Spec: mirrorv1alpha1.MirrorTargetSpec{
			Registry:    "registry.example.com/mirror",
			Concurrency: 15,
		},
	}
	_, r, c := newTargetSettingsTestServer(t, mt)
	specURL := testTargetSpecURL

	exposeCases := []struct {
		name       string
		body       string
		wantStatus int
		check      func(t *testing.T, e *mirrorv1alpha1.ExposeConfig)
	}{
		{
			name:       "reject GatewayAPI selection",
			body:       `{"expose":{"type":"GatewayAPI","gatewayRef":{"name":"gw"}}}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "reject unknown expose type",
			body:       `{"expose":{"type":"LoadBalancer"}}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "Route with host",
			body:       `{"expose":{"type":"Route","host":"mirror.apps.example.com"}}`,
			wantStatus: http.StatusNoContent,
			check: func(t *testing.T, e *mirrorv1alpha1.ExposeConfig) {
				if e == nil || e.Type != mirrorv1alpha1.ExposeTypeRoute || e.Host != "mirror.apps.example.com" || e.IngressClassName != "" {
					t.Fatalf("unexpected Route expose: %+v", e)
				}
			},
		},
		{
			name:       "Ingress with host and class",
			body:       `{"expose":{"type":"Ingress","host":"mirror.example.com","ingressClassName":"nginx"}}`,
			wantStatus: http.StatusNoContent,
			check: func(t *testing.T, e *mirrorv1alpha1.ExposeConfig) {
				if e == nil || e.Type != mirrorv1alpha1.ExposeTypeIngress || e.Host != "mirror.example.com" || e.IngressClassName != "nginx" {
					t.Fatalf("unexpected Ingress expose: %+v", e)
				}
			},
		},
		{
			name:       "Service clears host and class",
			body:       `{"expose":{"type":"Service","host":"ignored.example.com","ingressClassName":"nginx"}}`,
			wantStatus: http.StatusNoContent,
			check: func(t *testing.T, e *mirrorv1alpha1.ExposeConfig) {
				if e == nil || e.Type != mirrorv1alpha1.ExposeTypeService || e.Host != "" || e.IngressClassName != "" {
					t.Fatalf("unexpected Service expose: %+v", e)
				}
			},
		},
		{
			name:       "Automatic with null clears expose",
			body:       `{"expose":null}`,
			wantStatus: http.StatusNoContent,
			check: func(t *testing.T, e *mirrorv1alpha1.ExposeConfig) {
				if e != nil {
					t.Fatalf("expected nil expose for automatic, got %+v", e)
				}
			},
		},
		{
			name:       "Automatic with host keeps host",
			body:       `{"expose":{"type":"","host":"auto.apps.example.com"}}`,
			wantStatus: http.StatusNoContent,
			check: func(t *testing.T, e *mirrorv1alpha1.ExposeConfig) {
				if e == nil || e.Type != "" || e.Host != "auto.apps.example.com" {
					t.Fatalf("unexpected automatic expose with host: %+v", e)
				}
			},
		},
	}

	for _, tc := range exposeCases {
		t.Run("expose/"+tc.name, func(t *testing.T) {
			rr := doAuthedJSON(r, http.MethodPatch, specURL, "admin", tc.body)
			if rr.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d: %s", rr.Code, tc.wantStatus, rr.Body.String())
			}
			if tc.check != nil {
				var stored mirrorv1alpha1.MirrorTarget
				_ = c.Get(context.Background(), client.ObjectKey{Namespace: "ns", Name: "prod"}, &stored)
				tc.check(t, stored.Spec.Expose)
				if stored.Spec.Concurrency != 15 {
					t.Fatalf("concurrency clobbered: got %d", stored.Spec.Concurrency)
				}
			}
		})
	}

	t.Run("expose/done", func(t *testing.T) {})
}

func TestTargetProxyRedaction(t *testing.T) {
	mt := &mirrorv1alpha1.MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "prod", Namespace: "ns"},
		Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "registry.example.com/mirror"},
	}
	_, r, c := newTargetSettingsTestServer(t, mt)
	specURL := testTargetSpecURL

	t.Run("proxy redacts credentials on GET and preserves them when editing noProxy", func(t *testing.T) {
		rr := doAuthedJSON(r, http.MethodPatch, specURL, "admin",
			`{"proxy":{"httpProxy":"http://alice:s3cr3t@proxy.corp:8080","httpsProxy":"https://bob:p4ss@proxy.corp:8443","noProxy":"10.0.0.0/8"}}`)
		if rr.Code != http.StatusNoContent {
			t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
		}

		getRR := doAuthedJSON(r, http.MethodGet, specURL, "admin", "")
		if getRR.Code != http.StatusOK {
			t.Fatalf("GET status = %d", getRR.Code)
		}
		if strings.Contains(getRR.Body.String(), "s3cr3t") || strings.Contains(getRR.Body.String(), "p4ss") {
			t.Fatalf("proxy credentials leaked in GET response: %s", getRR.Body.String())
		}
		var got mirrorTargetSpecWire
		_ = json.Unmarshal(getRR.Body.Bytes(), &got)
		if got.Proxy == nil || !got.Proxy.HTTPProxyHasCredentials || !got.Proxy.HTTPSProxyHasCredentials {
			t.Fatalf("expected credential flags, got %+v", got.Proxy)
		}
		if got.Proxy.HTTPProxy != "http://alice:xxxxx@proxy.corp:8080" {
			t.Fatalf("unexpected redacted httpProxy: %q", got.Proxy.HTTPProxy)
		}

		// Re-sending the redacted URLs with an updated noProxy preserves the stored credentials.
		patchBody, _ := json.Marshal(map[string]any{
			"proxy": map[string]any{
				"httpProxy":  got.Proxy.HTTPProxy,
				"httpsProxy": got.Proxy.HTTPSProxy,
				"noProxy":    "10.0.0.0/8,172.30.0.0/16",
			},
		})
		if rr := doAuthedJSON(r, http.MethodPatch, specURL, "admin", string(patchBody)); rr.Code != http.StatusNoContent {
			t.Fatalf("update noProxy status = %d: %s", rr.Code, rr.Body.String())
		}
		var stored mirrorv1alpha1.MirrorTarget
		_ = c.Get(context.Background(), client.ObjectKey{Namespace: "ns", Name: "prod"}, &stored)
		if stored.Spec.Proxy.HTTPProxy != "http://alice:s3cr3t@proxy.corp:8080" || stored.Spec.Proxy.NoProxy != "10.0.0.0/8,172.30.0.0/16" {
			t.Fatalf("credentials not preserved on noProxy edit: %+v", stored.Spec.Proxy)
		}

		// Changing only the proxy host/port while keeping the redacted password placeholder must preserve
		// the stored password and must never overwrite it with "xxxxx".
		hostChangeBody := `{"proxy":{"httpProxy":"http://alice:xxxxx@newproxy.corp:9090","httpsProxy":"https://bob:xxxxx@newproxy.corp:9443","noProxy":"10.0.0.0/8,172.30.0.0/16"}}`
		if rr := doAuthedJSON(r, http.MethodPatch, specURL, "admin", hostChangeBody); rr.Code != http.StatusNoContent {
			t.Fatalf("update proxy host status = %d: %s", rr.Code, rr.Body.String())
		}
		_ = c.Get(context.Background(), client.ObjectKey{Namespace: "ns", Name: "prod"}, &stored)
		if stored.Spec.Proxy.HTTPProxy != "http://alice:s3cr3t@newproxy.corp:9090" {
			t.Fatalf("httpProxy password lost or overwritten on host change: got %q", stored.Spec.Proxy.HTTPProxy)
		}
		if stored.Spec.Proxy.HTTPSProxy != "https://bob:p4ss@newproxy.corp:9443" {
			t.Fatalf("httpsProxy password lost or overwritten on host change: got %q", stored.Spec.Proxy.HTTPSProxy)
		}

		// Explicitly replacing the password updates it, and removing userinfo clears credentials.
		replacePassBody := `{"proxy":{"httpProxy":"http://alice:n3wp4ss@newproxy.corp:9090","httpsProxy":"https://newproxy.corp:9443"}}`
		if rr := doAuthedJSON(r, http.MethodPatch, specURL, "admin", replacePassBody); rr.Code != http.StatusNoContent {
			t.Fatalf("replace password status = %d: %s", rr.Code, rr.Body.String())
		}
		_ = c.Get(context.Background(), client.ObjectKey{Namespace: "ns", Name: "prod"}, &stored)
		if stored.Spec.Proxy.HTTPProxy != "http://alice:n3wp4ss@newproxy.corp:9090" {
			t.Fatalf("httpProxy password not updated: got %q", stored.Spec.Proxy.HTTPProxy)
		}
		if stored.Spec.Proxy.HTTPSProxy != "https://newproxy.corp:9443" {
			t.Fatalf("httpsProxy credentials not cleared: got %q", stored.Spec.Proxy.HTTPSProxy)
		}

		// Invalid proxy URL returns 400.
		if rr := doAuthedJSON(r, http.MethodPatch, specURL, "admin", `{"proxy":{"httpProxy":"not-a-url"}}`); rr.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for invalid proxy URL, got %d", rr.Code)
		}

		// Reset with null.
		if rr := doAuthedJSON(r, http.MethodPatch, specURL, "admin", `{"proxy":null}`); rr.Code != http.StatusNoContent {
			t.Fatalf("reset proxy status = %d", rr.Code)
		}
		_ = c.Get(context.Background(), client.ObjectKey{Namespace: "ns", Name: "prod"}, &stored)
		if stored.Spec.Proxy != nil {
			t.Fatalf("expected proxy to be nil after reset, got %+v", stored.Spec.Proxy)
		}
	})
}

func TestTargetSchedulingStorageAndRetries(t *testing.T) {
	mt := &mirrorv1alpha1.MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "prod", Namespace: "ns"},
		Spec: mirrorv1alpha1.MirrorTargetSpec{
			Registry:           "registry.example.com/mirror",
			Concurrency:        8,
			BatchSize:          12,
			PollInterval:       &metav1.Duration{Duration: 6 * time.Hour},
			CheckExistInterval: &metav1.Duration{Duration: 2 * time.Hour},
			Manager: mirrorv1alpha1.PodConfig{
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceEphemeralStorage: resource.MustParse("2Gi"),
					},
					Claims: []corev1.ResourceClaim{{Name: "gpu-claim"}},
				},
			},
		},
	}

	_, r, c := newTargetSettingsTestServer(t, mt)
	specURL := testTargetSpecURL

	t.Run("manager and worker podConfig update, preserve YAML-only subfields, and reset", func(t *testing.T) {
		body := `{
			"manager": {
				"resources": {"requests": {"cpu": "250m", "memory": "512Mi"}, "limits": {"cpu": "1", "memory": "1Gi"}},
				"nodeSelector": {"node-role.kubernetes.io/infra": ""},
				"tolerations": [{"key": "infra", "operator": "Exists", "effect": "NoSchedule"}]
			},
			"worker": {
				"resources": {"requests": {"cpu": "500m", "memory": "1Gi"}, "limits": {"cpu": "2", "memory": "4Gi"}},
				"nodeSelector": {"workload": "mirror"},
				"tolerations": [{"key": "spot", "operator": "Equal", "value": "true", "effect": "NoExecute", "tolerationSeconds": 300}]
			},
			"maxRetries": 5
		}`
		if rr := doAuthedJSON(r, http.MethodPatch, specURL, "admin", body); rr.Code != http.StatusNoContent {
			t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
		}

		var stored mirrorv1alpha1.MirrorTarget
		_ = c.Get(context.Background(), client.ObjectKey{Namespace: "ns", Name: "prod"}, &stored)

		// Existing polling & concurrency settings must remain untouched.
		if stored.Spec.Concurrency != 8 || stored.Spec.BatchSize != 12 || stored.Spec.PollInterval.Duration != 6*time.Hour {
			t.Fatalf("existing settings clobbered: %+v", stored.Spec)
		}
		if stored.Spec.MaxRetries != 5 {
			t.Fatalf("maxRetries = %d, want 5", stored.Spec.MaxRetries)
		}
		// YAML-only subfields on manager.resources must survive!
		if _, ok := stored.Spec.Manager.Resources.Requests[corev1.ResourceEphemeralStorage]; !ok {
			t.Fatalf("ephemeral-storage request was dropped: %+v", stored.Spec.Manager.Resources.Requests)
		}
		if len(stored.Spec.Manager.Resources.Claims) != 1 || stored.Spec.Manager.Resources.Claims[0].Name != "gpu-claim" {
			t.Fatalf("resource claims were dropped: %+v", stored.Spec.Manager.Resources.Claims)
		}

		// GET must signal hasExtraFields=true on manager and false on worker.
		getRR := doAuthedJSON(r, http.MethodGet, specURL, "admin", "")
		var got mirrorTargetSpecWire
		_ = json.Unmarshal(getRR.Body.Bytes(), &got)
		if got.Manager == nil || got.Manager.Resources == nil || !got.Manager.Resources.HasExtraFields {
			t.Fatalf("expected manager.resources.hasExtraFields=true, got %+v", got.Manager)
		}
		if got.Worker == nil || got.Worker.Resources == nil || got.Worker.Resources.HasExtraFields {
			t.Fatalf("expected worker.resources.hasExtraFields=false, got %+v", got.Worker)
		}
		if got.MaxRetries != 5 || got.Defaults == nil || got.Defaults.DefaultMaxRetries != 10 {
			t.Fatalf("unexpected retries/defaults: maxRetries=%d defaults=%+v", got.MaxRetries, got.Defaults)
		}

		// Reset manager to null must still preserve YAML-only Claims and ephemeral-storage.
		if rr := doAuthedJSON(r, http.MethodPatch, specURL, "admin", `{"manager":null,"maxRetries":null}`); rr.Code != http.StatusNoContent {
			t.Fatalf("reset status = %d: %s", rr.Code, rr.Body.String())
		}
		_ = c.Get(context.Background(), client.ObjectKey{Namespace: "ns", Name: "prod"}, &stored)
		if stored.Spec.MaxRetries != 0 {
			t.Fatalf("expected maxRetries=0 after reset, got %d", stored.Spec.MaxRetries)
		}
		if _, ok := stored.Spec.Manager.Resources.Requests[corev1.ResourceCPU]; ok {
			t.Fatalf("expected manager cpu request cleared")
		}
		if _, ok := stored.Spec.Manager.Resources.Requests[corev1.ResourceEphemeralStorage]; !ok {
			t.Fatalf("ephemeral-storage should survive manager reset")
		}
		if len(stored.Spec.Manager.Resources.Claims) != 1 {
			t.Fatalf("claims should survive manager reset")
		}
	})
}

func TestTargetWorkerStorageModes(t *testing.T) {
	mt := &mirrorv1alpha1.MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "prod", Namespace: "ns"},
		Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "registry.example.com/mirror"},
	}
	_, r, c := newTargetSettingsTestServer(t, mt)
	specURL := testTargetSpecURL

	t.Run("workerStorage preserves omitted vs explicit empty string vs named storageClassName", func(t *testing.T) {
		// 1. Omitted storageClassName -> emptyDir with custom size
		if rr := doAuthedJSON(r, http.MethodPatch, specURL, "admin", `{"workerStorage":{"size":"50Gi"}}`); rr.Code != http.StatusNoContent {
			t.Fatalf("emptyDir status = %d: %s", rr.Code, rr.Body.String())
		}
		var stored mirrorv1alpha1.MirrorTarget
		_ = c.Get(context.Background(), client.ObjectKey{Namespace: "ns", Name: "prod"}, &stored)
		if stored.Spec.WorkerStorage == nil || stored.Spec.WorkerStorage.StorageClassName != nil || stored.Spec.WorkerStorage.Size.String() != "50Gi" {
			t.Fatalf("unexpected emptyDir workerStorage: %+v", stored.Spec.WorkerStorage)
		}
		getRR := doAuthedJSON(r, http.MethodGet, specURL, "admin", "")
		if strings.Contains(getRR.Body.String(), `"storageClassName"`) {
			t.Fatalf("omitted storageClassName should not appear in GET JSON: %s", getRR.Body.String())
		}

		// 2. Explicit empty string "" -> ephemeral PVC with cluster default StorageClass
		if rr := doAuthedJSON(r, http.MethodPatch, specURL, "admin", `{"workerStorage":{"size":"100Gi","storageClassName":""}}`); rr.Code != http.StatusNoContent {
			t.Fatalf("default PVC status = %d: %s", rr.Code, rr.Body.String())
		}
		_ = c.Get(context.Background(), client.ObjectKey{Namespace: "ns", Name: "prod"}, &stored)
		if stored.Spec.WorkerStorage == nil || stored.Spec.WorkerStorage.StorageClassName == nil || *stored.Spec.WorkerStorage.StorageClassName != "" {
			t.Fatalf("expected non-nil empty storageClassName, got %+v", stored.Spec.WorkerStorage)
		}
		getRR = doAuthedJSON(r, http.MethodGet, specURL, "admin", "")
		if !strings.Contains(getRR.Body.String(), `"storageClassName":""`) {
			t.Fatalf("explicit empty storageClassName must be preserved in GET JSON: %s", getRR.Body.String())
		}

		// 3. Named StorageClass
		if rr := doAuthedJSON(r, http.MethodPatch, specURL, "admin", `{"workerStorage":{"size":"200Gi","storageClassName":"gp3-csi"}}`); rr.Code != http.StatusNoContent {
			t.Fatalf("named PVC status = %d: %s", rr.Code, rr.Body.String())
		}
		_ = c.Get(context.Background(), client.ObjectKey{Namespace: "ns", Name: "prod"}, &stored)
		if stored.Spec.WorkerStorage == nil || stored.Spec.WorkerStorage.StorageClassName == nil || *stored.Spec.WorkerStorage.StorageClassName != "gp3-csi" {
			t.Fatalf("unexpected named PVC workerStorage: %+v", stored.Spec.WorkerStorage)
		}

		// 4. Reset to null
		if rr := doAuthedJSON(r, http.MethodPatch, specURL, "admin", `{"workerStorage":null}`); rr.Code != http.StatusNoContent {
			t.Fatalf("reset status = %d", rr.Code)
		}
		_ = c.Get(context.Background(), client.ObjectKey{Namespace: "ns", Name: "prod"}, &stored)
		if stored.Spec.WorkerStorage != nil {
			t.Fatalf("expected nil workerStorage after reset, got %+v", stored.Spec.WorkerStorage)
		}
	})
}

func TestTargetSchedulingValidation(t *testing.T) {
	mt := &mirrorv1alpha1.MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "prod", Namespace: "ns"},
		Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "registry.example.com/mirror"},
	}
	_, r, _ := newTargetSettingsTestServer(t, mt)
	specURL := testTargetSpecURL

	invalidCases := []struct {
		name string
		body string
	}{
		{"invalid cpu quantity", `{"worker":{"resources":{"requests":{"cpu":"not-a-qty"}}}}`},
		{"negative memory quantity", `{"manager":{"resources":{"limits":{"memory":"-512Mi"}}}}`},
		{"cpu request exceeds limit", `{"worker":{"resources":{"requests":{"cpu":"4"},"limits":{"cpu":"2"}}}}`},
		{"memory request exceeds limit", `{"manager":{"resources":{"requests":{"memory":"2Gi"},"limits":{"memory":"1Gi"}}}}`},
		{"invalid workerStorage size", `{"workerStorage":{"size":"huge"}}`},
		{"zero workerStorage size", `{"workerStorage":{"size":"0"}}`},
		{"negative maxRetries", `{"maxRetries":-1}`},
		{"invalid toleration operator", `{"worker":{"tolerations":[{"key":"k","operator":"Contains"}]}}`},
		{"toleration Exists with value", `{"worker":{"tolerations":[{"key":"k","operator":"Exists","value":"v"}]}}`},
		{"invalid toleration effect", `{"worker":{"tolerations":[{"key":"k","effect":"Evict"}]}}`},
		{"tolerationSeconds with NoSchedule", `{"worker":{"tolerations":[{"key":"k","effect":"NoSchedule","tolerationSeconds":60}]}}`},
		{"negative tolerationSeconds", `{"worker":{"tolerations":[{"key":"k","effect":"NoExecute","tolerationSeconds":-5}]}}`},
		{"empty nodeSelector key", `{"worker":{"nodeSelector":{"":"val"}}}`},
	}
	for _, tc := range invalidCases {
		t.Run("validation/"+tc.name, func(t *testing.T) {
			rr := doAuthedJSON(r, http.MethodPatch, specURL, "admin", tc.body)
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body=%s)", rr.Code, rr.Body.String())
			}
		})
	}
}

func TestTargetCleanupPolicyAndStatus(t *testing.T) {
	now := metav1.Now()
	mt := &mirrorv1alpha1.MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "prod",
			Namespace: "ns",
		},
		Spec: mirrorv1alpha1.MirrorTargetSpec{
			Registry:  "registry.example.com/mirror",
			ImageSets: []string{"is-active"},
		},
		Status: mirrorv1alpha1.MirrorTargetStatus{
			KnownImageSets: []string{"is-active", "is-removed"},
			PendingCleanup: []string{"is-removed", "orphans"},
			Conditions: []metav1.Condition{
				{
					Type:    "Cleanup",
					Status:  metav1.ConditionFalse,
					Reason:  "CleanupInProgress",
					Message: "Cleaning up images for: is-removed, orphans",
				},
			},
		},
	}

	runningJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cleanup-prod-is-removed-12345678",
			Namespace: "ns",
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "oc-mirror-operator",
				"mirrortarget":                 "prod",
				"mirror.openshift.io/cleanup":  "is-removed",
			},
		},
		Status: batchv1.JobStatus{Active: 1, StartTime: &now},
	}
	failedJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cleanup-prod-orphans-abcdef12",
			Namespace: "ns",
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "oc-mirror-operator",
				"mirrortarget":                 "prod",
				"mirror.openshift.io/cleanup":  "orphans",
			},
		},
		Status: batchv1.JobStatus{Failed: 2, StartTime: &now},
	}

	s, r, c := newTargetSettingsTestServer(t, mt, runningJob, failedJob)
	cleanupURL := "/api/v1/targets/ns/prod/cleanup"

	t.Run("401 without caller token", func(t *testing.T) {
		if rr := doAuthedJSON(r, http.MethodGet, cleanupURL, "", ""); rr.Code != http.StatusUnauthorized {
			t.Fatalf("GET without token: got %d, want 401", rr.Code)
		}
		if rr := doAuthedJSON(r, http.MethodPatch, cleanupURL, "", `{"policy":"Delete"}`); rr.Code != http.StatusUnauthorized {
			t.Fatalf("PATCH without token: got %d, want 401", rr.Code)
		}
	})

	t.Run("GET returns Retain default, pending entries, condition, and jobs", func(t *testing.T) {
		rr := doAuthedJSON(r, http.MethodGet, cleanupURL, "admin", "")
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
		}
		var got targetCleanupResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if got.Policy != "Retain" || !got.JobsAuthorized {
			t.Fatalf("unexpected policy/auth: %+v", got)
		}
		if len(got.PendingCleanup) != 2 || len(got.KnownImageSets) != 2 {
			t.Fatalf("unexpected pending/known: %+v", got)
		}
		if got.CleanupCondition == nil || got.CleanupCondition.Reason != "CleanupInProgress" {
			t.Fatalf("unexpected condition: %+v", got.CleanupCondition)
		}
		if len(got.Jobs) != 2 {
			t.Fatalf("expected 2 jobs, got %+v", got.Jobs)
		}
		states := map[string]string{}
		for _, j := range got.Jobs {
			states[j.Entry] = j.State
			if !strings.Contains(j.ConsoleURL, "/k8s/ns/ns/batch~v1~Job/"+j.Name) {
				t.Fatalf("unexpected consoleUrl: %q", j.ConsoleURL)
			}
		}
		if states["is-removed"] != "running" || states["orphans"] != "failed" {
			t.Fatalf("unexpected job states: %+v", states)
		}
	})

	t.Run("PATCH enables Delete and disables back to Retain without creating jobs or mutating status", func(t *testing.T) {
		// Enable Delete
		if rr := doAuthedJSON(r, http.MethodPatch, cleanupURL, "admin", `{"policy":"Delete"}`); rr.Code != http.StatusNoContent {
			t.Fatalf("enable Delete status = %d: %s", rr.Code, rr.Body.String())
		}
		var stored mirrorv1alpha1.MirrorTarget
		_ = c.Get(context.Background(), client.ObjectKey{Namespace: "ns", Name: "prod"}, &stored)
		if stored.Annotations[mirrorv1alpha1.CleanupPolicyAnnotation] != mirrorv1alpha1.CleanupPolicyDelete {
			t.Fatalf("annotation not set to Delete: %+v", stored.Annotations)
		}
		// Must not have created any new Jobs
		var jobs batchv1.JobList
		_ = c.List(context.Background(), &jobs, client.InNamespace("ns"))
		if len(jobs.Items) != 2 {
			t.Fatalf("changing policy must never create cleanup jobs; got %d jobs", len(jobs.Items))
		}

		// Disable back to Retain
		if rr := doAuthedJSON(r, http.MethodPatch, cleanupURL, "admin", `{"policy":"Retain"}`); rr.Code != http.StatusNoContent {
			t.Fatalf("disable Delete status = %d: %s", rr.Code, rr.Body.String())
		}
		_ = c.Get(context.Background(), client.ObjectKey{Namespace: "ns", Name: "prod"}, &stored)
		if _, exists := stored.Annotations[mirrorv1alpha1.CleanupPolicyAnnotation]; exists {
			t.Fatalf("annotation should be removed on Retain: %+v", stored.Annotations)
		}

		// Invalid policy returns 400
		if rr := doAuthedJSON(r, http.MethodPatch, cleanupURL, "admin", `{"policy":"PurgeNow"}`); rr.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for invalid policy, got %d", rr.Code)
		}
	})

	t.Run("403 RBAC enforcement for cleanup and jobs visibility", func(t *testing.T) {
		sc := c.Scheme()
		// Caller who can read MirrorTarget but cannot list batch/v1 Jobs
		noJobsClient := fake.NewClientBuilder().WithScheme(sc).WithObjects(mt).WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*batchv1.JobList); ok {
					return apierrors.NewForbidden(schema.GroupResource{Group: "batch", Resource: "jobs"}, "", nil)
				}
				return cl.List(ctx, list, opts...)
			},
		}).Build()
		registerTokenClient(s, "viewer-no-jobs", noJobsClient)

		rr := doAuthedJSON(r, http.MethodGet, cleanupURL, "viewer-no-jobs", "")
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 when only job list is forbidden, got %d: %s", rr.Code, rr.Body.String())
		}
		var got targetCleanupResponse
		_ = json.Unmarshal(rr.Body.Bytes(), &got)
		if got.JobsAuthorized || len(got.Jobs) != 0 {
			t.Fatalf("expected jobsAuthorized=false and empty jobs, got %+v", got)
		}

		// Caller who cannot read or update MirrorTarget at all -> 403
		forbiddenClient := fake.NewClientBuilder().WithScheme(sc).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				return apierrors.NewForbidden(schema.GroupResource{Group: "mirror.openshift.io", Resource: "mirrortargets"}, key.Name, nil)
			},
			Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				return apierrors.NewForbidden(schema.GroupResource{Group: "mirror.openshift.io", Resource: "mirrortargets"}, obj.GetName(), nil)
			},
		}).Build()
		registerTokenClient(s, "unprivileged", forbiddenClient)

		if rr := doAuthedJSON(r, http.MethodGet, cleanupURL, "unprivileged", ""); rr.Code != http.StatusForbidden {
			t.Fatalf("GET forbidden: got %d, want 403", rr.Code)
		}
		if rr := doAuthedJSON(r, http.MethodPatch, cleanupURL, "unprivileged", `{"policy":"Delete"}`); rr.Code != http.StatusForbidden {
			t.Fatalf("PATCH cleanup forbidden: got %d, want 403", rr.Code)
		}
		if rr := doAuthedJSON(r, http.MethodPatch, testTargetSpecURL, "unprivileged", `{"maxRetries":5}`); rr.Code != http.StatusForbidden {
			t.Fatalf("PATCH spec forbidden: got %d, want 403", rr.Code)
		}
	})
}
