package resourceapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/mux"
	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const pendingSetName = "pending"

func TestImageSetInventoryAndDetach(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := mirrorv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	set := func(ns, name string) *mirrorv1alpha1.ImageSet {
		return &mirrorv1alpha1.ImageSet{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}
	}
	target := func(ns, name string, refs ...string) *mirrorv1alpha1.MirrorTarget {
		return &mirrorv1alpha1.MirrorTarget{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
			Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "registry.example/mirror", ImageSets: refs},
		}
	}
	first := target("owned", "first", "shared", pendingSetName)
	first.Status.ImageSetStatuses = []mirrorv1alpha1.ImageSetStatusSummary{
		{Name: "shared", Found: true, Total: 8, Mirrored: 8},
		{Name: "stale", Found: true},
	}
	second := target("owned", "second", "shared")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(first, second, target("other", "first", "shared"),
		set("owned", "shared"), set("owned", pendingSetName), set("owned", "unbound"), set("other", "shared")).Build()
	s := NewServerForTest(c, "owned")
	router := mux.NewRouter()
	s.RegisterAPIRoutes(router)
	seedCaller := func(token string, caller client.Client) {
		hash := sha256.Sum256([]byte(token))
		s.tokenClients.Store(hex.EncodeToString(hash[:]), &tokenClientEntry{c: caller, expiresAt: time.Now().Add(time.Hour)})
	}
	run := func(method, path, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		return rr
	}

	rr := run(http.MethodGet, "/api/v1/imagesets", "")
	checkInventoryRows(t, rr)

	const path = "/api/v1/targets/owned/first/imagesets/shared/detach"
	for _, token := range []string{"", "no-caller-client"} {
		if rr := run(http.MethodPatch, path, token); rr.Code != http.StatusUnauthorized {
			t.Fatalf("detach must not fall back to the server's client, got %d", rr.Code)
		}
	}
	denied := interceptor.NewClient(c, interceptor.Funcs{
		Update: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.UpdateOption) error {
			return apierrors.NewForbidden(mirrorv1alpha1.GroupVersion.WithResource("mirrortargets").GroupResource(), obj.GetName(), nil)
		},
	})
	seedCaller("denied", denied)
	if rr := run(http.MethodPatch, path, "denied"); rr.Code != http.StatusForbidden {
		t.Fatalf("expected forbidden from caller RBAC, got %d: %s", rr.Code, rr.Body.String())
	}

	updates := 0
	concurrent := interceptor.NewClient(c, interceptor.Funcs{
		Update: func(ctx context.Context, delegate client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			updates++
			if updates == 1 {
				var fresh mirrorv1alpha1.MirrorTarget
				if err := delegate.Get(ctx, client.ObjectKeyFromObject(obj), &fresh); err != nil {
					return err
				}
				fresh.Spec.ImageSets = append(fresh.Spec.ImageSets, "concurrent-edit")
				if err := delegate.Update(ctx, &fresh); err != nil {
					return err
				}
			}
			return delegate.Update(ctx, obj, opts...)
		},
	})
	seedCaller("allowed", concurrent)
	if rr := run(http.MethodPatch, "/api/v1/targets/other/first/imagesets/shared/detach", "allowed"); rr.Code != http.StatusNotFound {
		t.Fatalf("expected namespace outside the deployment scope to be rejected, got %d", rr.Code)
	}
	if rr := run(http.MethodPatch, path, "allowed"); rr.Code != http.StatusNoContent || updates != 2 {
		t.Fatalf("detach did not retry and succeed: %d %s (%d updates)", rr.Code, rr.Body.String(), updates)
	}
	if rr := run(http.MethodPatch, path, "allowed"); rr.Code != http.StatusNoContent || updates != 2 {
		t.Fatalf("detach retry should be idempotent: %d (%d updates)", rr.Code, updates)
	}

	checkDetachedObjects(t, c, first, second)

	rr = run(http.MethodGet, "/api/v1/targets/first", "")
	var detail TargetDetail
	if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &detail) != nil || len(detail.ImageSets) != 2 ||
		detail.ImageSets[0].Name != pendingSetName || !detail.ImageSets[0].AwaitingReconcile ||
		detail.ImageSets[1].Name != "concurrent-edit" {
		t.Fatalf("target detail should follow desired refs, not stale statuses: %d %s", rr.Code, rr.Body.String())
	}
}

func checkInventoryRows(t *testing.T, rr *httptest.ResponseRecorder) {
	t.Helper()
	var rows []imageSetInventoryRow
	if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &rows) != nil || len(rows) != 4 {
		t.Fatalf("unexpected inventory: %d %s", rr.Code, rr.Body.String())
	}
	if rows[0].Name != pendingSetName || !rows[0].AwaitingReconcile || !rows[0].Found ||
		rows[1].Name != "shared" || rows[1].TargetName != "first" || rows[1].Mirrored != 8 ||
		rows[2].TargetName != "second" || rows[3].Name != "unbound" || rows[3].TargetName != "" {
		t.Fatalf("incorrect inventory: %+v", rows)
	}
}

func checkDetachedObjects(t *testing.T, c client.Client, first, second *mirrorv1alpha1.MirrorTarget) {
	t.Helper()
	ctx := context.Background()
	stored := &mirrorv1alpha1.MirrorTarget{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(first), stored); err != nil {
		t.Fatal(err)
	}
	if refs := stored.Spec.ImageSets; len(refs) != 2 || refs[0] != pendingSetName || refs[1] != "concurrent-edit" {
		t.Fatalf("detach did not preserve the other references: %v", refs)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(second), stored); err != nil {
		t.Fatal(err)
	}
	if refs := stored.Spec.ImageSets; len(refs) != 1 || refs[0] != "shared" {
		t.Fatalf("detach changed a different target: %v", refs)
	}
	if err := c.Get(ctx, client.ObjectKey{Namespace: "owned", Name: "shared"}, &mirrorv1alpha1.ImageSet{}); err != nil {
		t.Fatalf("detach removed the ImageSet: %v", err)
	}
}
