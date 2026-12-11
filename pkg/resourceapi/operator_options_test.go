package resourceapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	"github.com/mariusbertram/oc-mirror-operator/pkg/resourceapi"
)

const (
	operatorOptionsCatalog = "registry.redhat.io/redhat/redhat-operator-index:v4.16"
	operatorOptionsSlug    = "redhat-operator-index-v4.16"
	operatorOptionsOpsURL  = "/api/v1/imagesets/ns/is/operators"
	operatorOptionsPkgsURL = "/api/v1/imagesets/ns/is/catalogs/" + operatorOptionsSlug + "/packages"
	secretContentsSentinel = "SUPER-SECRET-PEM-KEY-DO-NOT-EXPOSE"
	testChannelStableV1    = "stable-v1"
	testChannelFast        = "fast"
)

func newOperatorOptionsServer(t *testing.T, ops []mirrorv1alpha1.Operator, extraObjs ...client.Object) (http.Handler, client.Client, *int) {
	t.Helper()
	sc := runtime.NewScheme()
	_ = corev1.AddToScheme(sc)
	_ = mirrorv1alpha1.AddToScheme(sc)
	is := &mirrorv1alpha1.ImageSet{
		ObjectMeta: metav1.ObjectMeta{Name: "is", Namespace: "ns"},
		Spec: mirrorv1alpha1.ImageSetSpec{
			Mirror: mirrorv1alpha1.Mirror{Operators: ops},
		},
	}
	secretReads := 0
	objs := append([]client.Object{is}, extraObjs...)
	c := fake.NewClientBuilder().
		WithScheme(sc).
		WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, isSecret := obj.(*corev1.Secret); isSecret {
					secretReads++
				}
				return cl.Get(ctx, key, obj, opts...)
			},
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, isSecretList := list.(*corev1.SecretList); isSecretList {
					secretReads++
				}
				return cl.List(ctx, list, opts...)
			},
		}).
		Build()
	r := mux.NewRouter()
	resourceapi.NewServerForTest(c, "ns").RegisterAPIRoutes(r)
	return r, c, &secretReads
}

func doOptionsRequest(h http.Handler, method, url, body string) *httptest.ResponseRecorder {
	var rdr *bytes.Buffer
	if body != "" {
		rdr = bytes.NewBufferString(body)
	} else {
		rdr = bytes.NewBuffer(nil)
	}
	req := httptest.NewRequest(method, url, rdr)
	if method != http.MethodGet {
		req.Header.Set("Authorization", "Bearer test-token")
		req.Header.Set("Content-Type", "application/json")
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func fetchImageSet(t *testing.T, c client.Client) *mirrorv1alpha1.ImageSet {
	t.Helper()
	is := &mirrorv1alpha1.ImageSet{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: "ns", Name: "is"}, is); err != nil {
		t.Fatalf("get ImageSet: %v", err)
	}
	return is
}

func TestPackagesAPI_RoundTripRetentionAndDefaultChannel(t *testing.T) {
	h, c, _ := newOperatorOptionsServer(t, []mirrorv1alpha1.Operator{{
		Catalog: operatorOptionsCatalog,
		IncludeConfig: mirrorv1alpha1.IncludeConfig{
			Packages: []mirrorv1alpha1.IncludePackage{
				{
					Name:             "cert-manager",
					DefaultChannel:   testChannelStableV1,
					PreviousVersions: 2,
				},
				{
					Name:           "web-terminal",
					DefaultChannel: testChannelFast,
					Bundles:        []mirrorv1alpha1.SelectedBundle{{Name: "web-terminal.v1.11.0"}},
				},
			},
		},
	}})

	rr := doOptionsRequest(h, http.MethodGet, operatorOptionsPkgsURL, "")
	if rr.Code != http.StatusOK {
		t.Fatalf("GET = %d: %s", rr.Code, rr.Body.String())
	}

	var got []struct {
		Name             string   `json:"name"`
		DefaultChannel   *string  `json:"defaultChannel"`
		PreviousVersions *int     `json:"previousVersions"`
		Bundles          []string `json:"bundles"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode GET: %v (%s)", err, rr.Body.String())
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 packages, got %+v", got)
	}
	if got[0].Name != "cert-manager" || got[0].DefaultChannel == nil || *got[0].DefaultChannel != testChannelStableV1 || got[0].PreviousVersions == nil || *got[0].PreviousVersions != 2 {
		t.Fatalf("unexpected first package: %+v", got[0])
	}
	if got[1].Name != "web-terminal" || got[1].DefaultChannel == nil || *got[1].DefaultChannel != testChannelFast || len(got[1].Bundles) != 1 || got[1].Bundles[0] != "web-terminal.v1.11.0" {
		t.Fatalf("unexpected second package: %+v", got[1])
	}

	// Update cert-manager previousVersions only — defaultChannel and web-terminal bundles/defaultChannel must survive.
	patch := `{"packages":[{"name":"cert-manager","previousVersions":3},{"name":"web-terminal"}],"exclude":[]}`
	rr = doOptionsRequest(h, http.MethodPatch, operatorOptionsPkgsURL, patch)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("PATCH = %d: %s", rr.Code, rr.Body.String())
	}

	pkgs := fetchImageSet(t, c).Spec.Mirror.Operators[0].Packages
	if len(pkgs) != 2 {
		t.Fatalf("expected 2 packages after patch, got %+v", pkgs)
	}
	if pkgs[0].PreviousVersions != 3 || pkgs[0].DefaultChannel != testChannelStableV1 {
		t.Fatalf("cert-manager = %+v, want PreviousVersions=3 and DefaultChannel=stable-v1", pkgs[0])
	}
	if pkgs[1].DefaultChannel != testChannelFast || len(pkgs[1].Bundles) != 1 || pkgs[1].Bundles[0].Name != "web-terminal.v1.11.0" {
		t.Fatalf("web-terminal = %+v, want untouched defaultChannel and bundles", pkgs[1])
	}
}

func TestPackagesAPI_PartialEditPreservesUntouchedFieldsAndExplicitReset(t *testing.T) {
	t.Run("editing defaultChannel preserves package-level min/max and channels", func(t *testing.T) {
		h, c, _ := newOperatorOptionsServer(t, []mirrorv1alpha1.Operator{{
			Catalog: operatorOptionsCatalog,
			IncludeConfig: mirrorv1alpha1.IncludeConfig{
				Packages: []mirrorv1alpha1.IncludePackage{{
					Name:           "quay-operator",
					DefaultChannel: "stable-3.10",
					IncludeBundle:  mirrorv1alpha1.IncludeBundle{MinVersion: "3.10.0", MaxVersion: "3.12.0"},
					Channels:       []mirrorv1alpha1.IncludeChannel{{Name: "stable-3.10"}},
				}},
			},
		}})

		rr := doOptionsRequest(h, http.MethodPatch, operatorOptionsPkgsURL,
			`{"packages":[{"name":"quay-operator","defaultChannel":"stable-3.12"}],"exclude":[]}`)
		if rr.Code != http.StatusNoContent {
			t.Fatalf("PATCH = %d: %s", rr.Code, rr.Body.String())
		}

		pkg := fetchImageSet(t, c).Spec.Mirror.Operators[0].Packages[0]
		if pkg.DefaultChannel != "stable-3.12" {
			t.Fatalf("DefaultChannel = %q, want stable-3.12", pkg.DefaultChannel)
		}
		if pkg.MinVersion != "3.10.0" || pkg.MaxVersion != "3.12.0" {
			t.Fatalf("bounds = [%q, %q], want [3.10.0, 3.12.0]", pkg.MinVersion, pkg.MaxVersion)
		}
		if len(pkg.Channels) != 1 || pkg.Channels[0].Name != "stable-3.10" {
			t.Fatalf("channels = %+v, want [stable-3.10]", pkg.Channels)
		}
	})

	t.Run("editing defaultChannel on bundle-pinned package preserves bundles", func(t *testing.T) {
		h, c, _ := newOperatorOptionsServer(t, []mirrorv1alpha1.Operator{{
			Catalog: operatorOptionsCatalog,
			IncludeConfig: mirrorv1alpha1.IncludeConfig{
				Packages: []mirrorv1alpha1.IncludePackage{{
					Name:    "web-terminal",
					Bundles: []mirrorv1alpha1.SelectedBundle{{Name: "web-terminal.v1.10.1"}, {Name: "web-terminal.v1.11.0"}},
				}},
			},
		}})

		rr := doOptionsRequest(h, http.MethodPatch, operatorOptionsPkgsURL,
			`{"packages":[{"name":"web-terminal","defaultChannel":"fast"}],"exclude":[]}`)
		if rr.Code != http.StatusNoContent {
			t.Fatalf("PATCH = %d: %s", rr.Code, rr.Body.String())
		}

		pkg := fetchImageSet(t, c).Spec.Mirror.Operators[0].Packages[0]
		if pkg.DefaultChannel != testChannelFast || len(pkg.Bundles) != 2 {
			t.Fatalf("pkg = %+v, want defaultChannel=fast and 2 bundles preserved", pkg)
		}
	})

	resetCases := []struct {
		name     string
		body     string
		wantDC   string
		wantPrev int
	}{
		{
			name:     "explicit empty string resets defaultChannel while keeping previousVersions",
			body:     `{"packages":[{"name":"cert-manager","defaultChannel":""}],"exclude":[]}`,
			wantDC:   "",
			wantPrev: 2,
		},
		{
			name:     "explicit null resets defaultChannel while keeping previousVersions",
			body:     `{"packages":[{"name":"cert-manager","defaultChannel":null}],"exclude":[]}`,
			wantDC:   "",
			wantPrev: 2,
		},
		{
			name:     "explicit zero resets previousVersions while keeping defaultChannel",
			body:     `{"packages":[{"name":"cert-manager","previousVersions":0}],"exclude":[]}`,
			wantDC:   testChannelStableV1,
			wantPrev: 0,
		},
		{
			name:     "explicit null resets previousVersions while keeping defaultChannel",
			body:     `{"packages":[{"name":"cert-manager","previousVersions":null}],"exclude":[]}`,
			wantDC:   testChannelStableV1,
			wantPrev: 0,
		},
	}

	for _, tc := range resetCases {
		t.Run(tc.name, func(t *testing.T) {
			h, c, _ := newOperatorOptionsServer(t, []mirrorv1alpha1.Operator{{
				Catalog: operatorOptionsCatalog,
				IncludeConfig: mirrorv1alpha1.IncludeConfig{
					Packages: []mirrorv1alpha1.IncludePackage{{
						Name:             "cert-manager",
						DefaultChannel:   testChannelStableV1,
						PreviousVersions: 2,
					}},
				},
			}})

			rr := doOptionsRequest(h, http.MethodPatch, operatorOptionsPkgsURL, tc.body)
			if rr.Code != http.StatusNoContent {
				t.Fatalf("PATCH = %d: %s", rr.Code, rr.Body.String())
			}

			pkg := fetchImageSet(t, c).Spec.Mirror.Operators[0].Packages[0]
			if pkg.DefaultChannel != tc.wantDC || pkg.PreviousVersions != tc.wantPrev {
				t.Fatalf("got defaultChannel=%q previousVersions=%d, want %q / %d",
					pkg.DefaultChannel, pkg.PreviousVersions, tc.wantDC, tc.wantPrev)
			}
		})
	}
}

func TestPackagesAPI_RejectsIncompatibleCombinations(t *testing.T) {
	tests := []struct {
		name    string
		initial []mirrorv1alpha1.IncludePackage
		body    string
		wantSub string
	}{
		{
			name:    "bundles combined with channels",
			body:    `{"packages":[{"name":"op","bundles":["op.v1.0.0"],"channels":[{"name":"stable"}]}],"exclude":[]}`,
			wantSub: "bundles cannot be combined",
		},
		{
			name:    "bundles combined with minVersion",
			body:    `{"packages":[{"name":"op","bundles":["op.v1.0.0"],"minVersion":"1.0.0"}],"exclude":[]}`,
			wantSub: "bundles cannot be combined",
		},
		{
			name:    "bundles combined with maxVersion",
			body:    `{"packages":[{"name":"op","bundles":["op.v1.0.0"],"maxVersion":"2.0.0"}],"exclude":[]}`,
			wantSub: "bundles cannot be combined",
		},
		{
			name:    "bundles combined with previousVersions",
			body:    `{"packages":[{"name":"op","bundles":["op.v1.0.0"],"previousVersions":2}],"exclude":[]}`,
			wantSub: "bundles cannot be combined",
		},
		{
			name:    "bundles added without clearing existing previousVersions",
			initial: []mirrorv1alpha1.IncludePackage{{Name: "op", PreviousVersions: 2}},
			body:    `{"packages":[{"name":"op","bundles":["op.v1.0.0"]}],"exclude":[]}`,
			wantSub: "bundles cannot be combined",
		},
		{
			name:    "negative previousVersions",
			body:    `{"packages":[{"name":"op","previousVersions":-1}],"exclude":[]}`,
			wantSub: "previousVersions must be 0 or greater",
		},
		{
			name:    "previousVersions combined with channels",
			body:    `{"packages":[{"name":"op","channels":[{"name":"stable"}],"previousVersions":1}],"exclude":[]}`,
			wantSub: "previousVersions only applies in heads-only mode",
		},
		{
			name:    "previousVersions combined with minVersion",
			body:    `{"packages":[{"name":"op","minVersion":"1.0.0","previousVersions":1}],"exclude":[]}`,
			wantSub: "previousVersions only applies in heads-only mode",
		},
		{
			name:    "empty bundle name",
			body:    `{"packages":[{"name":"op","bundles":["  "]}],"exclude":[]}`,
			wantSub: "bundle name must not be empty",
		},
		{
			name:    "empty channel name",
			body:    `{"packages":[{"name":"op","channels":[{"name":""}]}],"exclude":[]}`,
			wantSub: "channel name must not be empty",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h, _, _ := newOperatorOptionsServer(t, []mirrorv1alpha1.Operator{{
				Catalog:       operatorOptionsCatalog,
				IncludeConfig: mirrorv1alpha1.IncludeConfig{Packages: tc.initial},
			}})

			rr := doOptionsRequest(h, http.MethodPatch, operatorOptionsPkgsURL, tc.body)
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("PATCH = %d, want 400 (body: %s)", rr.Code, rr.Body.String())
			}
			if !strings.Contains(rr.Body.String(), tc.wantSub) {
				t.Fatalf("error body %q does not contain %q", rr.Body.String(), tc.wantSub)
			}
		})
	}
}

func TestOperatorsAPI_SignatureVerificationRefOnlyAndPreservation(t *testing.T) {
	poll := int32(15)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "acme-catalog-key", Namespace: "ns"},
		Data:       map[string][]byte{"cosign.pub": []byte(secretContentsSentinel)},
	}
	h, c, secretReads := newOperatorOptionsServer(t, []mirrorv1alpha1.Operator{{
		Catalog: operatorOptionsCatalog,
		CatalogSource: &mirrorv1alpha1.CatalogSourceOptions{
			PollIntervalMinutes:   &poll,
			SecurityContextConfig: "restricted",
		},
		IncludeConfig: mirrorv1alpha1.IncludeConfig{
			Packages: []mirrorv1alpha1.IncludePackage{{
				Name:             "cert-manager",
				DefaultChannel:   testChannelStableV1,
				PreviousVersions: 1,
			}},
		},
		SignatureVerification: &mirrorv1alpha1.CosignVerification{
			PublicKeySecretRef: corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "acme-catalog-key"},
				Key:                  "cosign.pub",
			},
		},
	}}, secret)

	// GET exposes only Secret reference (name/key), never reads or exposes Secret data.
	rr := doOptionsRequest(h, http.MethodGet, operatorOptionsOpsURL, "")
	if rr.Code != http.StatusOK {
		t.Fatalf("GET = %d: %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), secretContentsSentinel) {
		t.Fatalf("GET response leaked Secret contents")
	}
	if *secretReads != 0 {
		t.Fatalf("expected 0 Secret reads on GET, got %d", *secretReads)
	}
	var got struct {
		Operators []struct {
			Catalog                         string `json:"catalog"`
			PackagesConfigured              bool   `json:"packagesConfigured"`
			CatalogSourceConfigured         bool   `json:"catalogSourceConfigured"`
			SignatureVerificationConfigured bool   `json:"signatureVerificationConfigured"`
			SignatureVerification           *struct {
				PublicKeySecretRef struct {
					Name string `json:"name"`
					Key  string `json:"key"`
				} `json:"publicKeySecretRef"`
			} `json:"signatureVerification"`
		} `json:"operators"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode GET: %v", err)
	}
	if len(got.Operators) != 1 || !got.Operators[0].SignatureVerificationConfigured || got.Operators[0].SignatureVerification == nil {
		t.Fatalf("unexpected GET payload: %+v", got)
	}
	if got.Operators[0].SignatureVerification.PublicKeySecretRef.Name != "acme-catalog-key" ||
		got.Operators[0].SignatureVerification.PublicKeySecretRef.Key != "cosign.pub" {
		t.Fatalf("unexpected secret ref: %+v", got.Operators[0].SignatureVerification)
	}

	// PATCH omitting signatureVerification preserves it, along with packages and catalogSource.
	rr = doOptionsRequest(h, http.MethodPatch, operatorOptionsOpsURL,
		`{"operators":[{"catalog":"`+operatorOptionsCatalog+`","targetTag":"v4.16-custom"}]}`)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("PATCH (omit sig) = %d: %s", rr.Code, rr.Body.String())
	}
	op := fetchImageSet(t, c).Spec.Mirror.Operators[0]
	if op.SignatureVerification == nil || op.SignatureVerification.PublicKeySecretRef.Name != "acme-catalog-key" {
		t.Fatalf("expected SignatureVerification preserved, got %+v", op.SignatureVerification)
	}
	if op.CatalogSource == nil || op.CatalogSource.SecurityContextConfig != "restricted" || len(op.Packages) != 1 {
		t.Fatalf("expected CatalogSource and Packages preserved, got cs=%+v pkgs=%+v", op.CatalogSource, op.Packages)
	}

	// PATCH updating signatureVerification updates ref and keeps packages & catalogSource.
	rr = doOptionsRequest(h, http.MethodPatch, operatorOptionsOpsURL,
		`{"operators":[{"catalog":"`+operatorOptionsCatalog+`","targetTag":"v4.16-custom","signatureVerification":{"publicKeySecretRef":{"name":"new-key-secret","key":"public.pem"}}}]}`)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("PATCH (update sig) = %d: %s", rr.Code, rr.Body.String())
	}
	op = fetchImageSet(t, c).Spec.Mirror.Operators[0]
	if op.SignatureVerification == nil || op.SignatureVerification.PublicKeySecretRef.Name != "new-key-secret" || op.SignatureVerification.PublicKeySecretRef.Key != "public.pem" {
		t.Fatalf("unexpected updated SignatureVerification: %+v", op.SignatureVerification)
	}
	if len(op.Packages) != 1 || op.Packages[0].PreviousVersions != 1 || op.Packages[0].DefaultChannel != testChannelStableV1 {
		t.Fatalf("packages clobbered on operator update: %+v", op.Packages)
	}

	// PATCH with explicit null clears signatureVerification while keeping packages & catalogSource.
	rr = doOptionsRequest(h, http.MethodPatch, operatorOptionsOpsURL,
		`{"operators":[{"catalog":"`+operatorOptionsCatalog+`","signatureVerification":null}]}`)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("PATCH (clear sig) = %d: %s", rr.Code, rr.Body.String())
	}
	op = fetchImageSet(t, c).Spec.Mirror.Operators[0]
	if op.SignatureVerification != nil {
		t.Fatalf("expected SignatureVerification cleared, got %+v", op.SignatureVerification)
	}
	if op.CatalogSource == nil || len(op.Packages) != 1 {
		t.Fatalf("expected CatalogSource and Packages preserved on sig clear")
	}
	if *secretReads != 0 {
		t.Fatalf("expected 0 Secret reads across all operations, got %d", *secretReads)
	}
}

func TestOperatorsAPI_RejectsIncompleteSignatureVerification(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantSub string
	}{
		{
			name:    "missing secret name",
			body:    `{"operators":[{"catalog":"` + operatorOptionsCatalog + `","signatureVerification":{"publicKeySecretRef":{"name":"","key":"cosign.pub"}}}]}`,
			wantSub: "publicKeySecretRef.name must not be empty",
		},
		{
			name:    "missing secret key",
			body:    `{"operators":[{"catalog":"` + operatorOptionsCatalog + `","signatureVerification":{"publicKeySecretRef":{"name":"acme-key","key":""}}}]}`,
			wantSub: "publicKeySecretRef.key must not be empty",
		},
		{
			name:    "empty signatureVerification object",
			body:    `{"operators":[{"catalog":"` + operatorOptionsCatalog + `","signatureVerification":{}}]}`,
			wantSub: "publicKeySecretRef.name must not be empty",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h, _, _ := newOperatorOptionsServer(t, []mirrorv1alpha1.Operator{{Catalog: operatorOptionsCatalog}})
			rr := doOptionsRequest(h, http.MethodPatch, operatorOptionsOpsURL, tc.body)
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("PATCH = %d, want 400 (body: %s)", rr.Code, rr.Body.String())
			}
			if !strings.Contains(rr.Body.String(), tc.wantSub) {
				t.Fatalf("error body %q does not contain %q", rr.Body.String(), tc.wantSub)
			}
		})
	}
}
