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

const (
	inventoryPending = "pending"
	inventoryShared  = "shared"
	detachPath       = "/api/v1/targets/owned/first/imagesets/shared/detach"
)

// inventoryFixture serves the resource API for namespace "owned" with:
//   - target owned/first → [shared, pending], plus a stale status entry
//   - target owned/second → [shared]
//   - target other/first → [shared] (outside the deployment scope)
//   - ImageSets owned/{shared,pending,unbound} and other/shared
type inventoryFixture struct {
	c      client.Client
	s      *Server
	router *mux.Router
	first  *mirrorv1alpha1.MirrorTarget
	second *mirrorv1alpha1.MirrorTarget
}

func newInventoryFixture(t *testing.T) *inventoryFixture {
	t.Helper()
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
	first := target("owned", "first", inventoryShared, inventoryPending)
	first.Status.ImageSetStatuses = []mirrorv1alpha1.ImageSetStatusSummary{
		{Name: inventoryShared, Found: true, Total: 8, Mirrored: 8},
		{Name: "stale", Found: true},
	}
	second := target("owned", "second", inventoryShared)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(first, second, target("other", "first", inventoryShared),
		set("owned", inventoryShared), set("owned", inventoryPending), set("owned", "unbound"), set("other", inventoryShared)).Build()
	s := NewServerForTest(c, "owned")
	router := mux.NewRouter()
	s.RegisterAPIRoutes(router)
	return &inventoryFixture{c: c, s: s, router: router, first: first, second: second}
}

// seedCaller makes requests carrying token use caller as their Kubernetes client.
func (f *inventoryFixture) seedCaller(token string, caller client.Client) {
	hash := sha256.Sum256([]byte(token))
	f.s.tokenClients.Store(hex.EncodeToString(hash[:]), &tokenClientEntry{c: caller, expiresAt: time.Now().Add(time.Hour)})
}

func (f *inventoryFixture) run(method, path, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rr := httptest.NewRecorder()
	f.router.ServeHTTP(rr, req)
	return rr
}

func TestImageSetInventory(t *testing.T) {
	f := newInventoryFixture(t)
	rr := f.run(http.MethodGet, "/api/v1/imagesets", "")
	var rows []imageSetInventoryRow
	if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &rows) != nil || len(rows) != 4 {
		t.Fatalf("unexpected inventory: %d %s", rr.Code, rr.Body.String())
	}
	if rows[0].Name != inventoryPending || !rows[0].AwaitingReconcile || !rows[0].Found ||
		rows[1].Name != inventoryShared || rows[1].TargetName != "first" || rows[1].Mirrored != 8 ||
		rows[2].TargetName != "second" || rows[3].Name != "unbound" || rows[3].TargetName != "" {
		t.Fatalf("incorrect inventory: %+v", rows)
	}
}

func TestDetachImageSet_RequiresCallerClient(t *testing.T) {
	f := newInventoryFixture(t)
	for _, token := range []string{"", "no-caller-client"} {
		if rr := f.run(http.MethodPatch, detachPath, token); rr.Code != http.StatusUnauthorized {
			t.Fatalf("detach must not fall back to the server's client, got %d", rr.Code)
		}
	}
}

func TestDetachImageSet_CallerForbidden(t *testing.T) {
	f := newInventoryFixture(t)
	f.seedCaller("denied", interceptor.NewClient(f.c.(client.WithWatch), interceptor.Funcs{
		Update: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.UpdateOption) error {
			return apierrors.NewForbidden(mirrorv1alpha1.GroupVersion.WithResource("mirrortargets").GroupResource(), obj.GetName(), nil)
		},
	}))
	if rr := f.run(http.MethodPatch, detachPath, "denied"); rr.Code != http.StatusForbidden {
		t.Fatalf("expected forbidden from caller RBAC, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestDetachImageSet_OutsideNamespaceScope(t *testing.T) {
	f := newInventoryFixture(t)
	f.seedCaller("allowed", f.c)
	if rr := f.run(http.MethodPatch, "/api/v1/targets/other/first/imagesets/shared/detach", "allowed"); rr.Code != http.StatusNotFound {
		t.Fatalf("expected namespace outside the deployment scope to be rejected, got %d", rr.Code)
	}
}

// A concurrent edit makes the first Update conflict; detach retries on the
// fresh object, keeps the concurrent reference and is idempotent afterwards.
func TestDetachImageSet_RetriesConflictAndPreservesReferences(t *testing.T) {
	f := newInventoryFixture(t)
	updates := 0
	f.seedCaller("allowed", interceptor.NewClient(f.c.(client.WithWatch), interceptor.Funcs{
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
	}))
	if rr := f.run(http.MethodPatch, detachPath, "allowed"); rr.Code != http.StatusNoContent || updates != 2 {
		t.Fatalf("detach did not retry and succeed: %d %s (%d updates)", rr.Code, rr.Body.String(), updates)
	}
	if rr := f.run(http.MethodPatch, detachPath, "allowed"); rr.Code != http.StatusNoContent || updates != 2 {
		t.Fatalf("detach retry should be idempotent: %d (%d updates)", rr.Code, updates)
	}
	assertRefs(t, f.c, f.first, inventoryPending, "concurrent-edit")
	assertRefs(t, f.c, f.second, inventoryShared)
	if err := f.c.Get(context.Background(), client.ObjectKey{Namespace: "owned", Name: inventoryShared}, &mirrorv1alpha1.ImageSet{}); err != nil {
		t.Fatalf("detach removed the ImageSet: %v", err)
	}

	rr := f.run(http.MethodGet, "/api/v1/targets/first", "")
	var detail TargetDetail
	if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &detail) != nil || len(detail.ImageSets) != 2 ||
		detail.ImageSets[0].Name != inventoryPending || !detail.ImageSets[0].AwaitingReconcile ||
		detail.ImageSets[1].Name != "concurrent-edit" {
		t.Fatalf("target detail should follow desired refs, not stale statuses: %d %s", rr.Code, rr.Body.String())
	}
}

func assertRefs(t *testing.T, c client.Client, mt *mirrorv1alpha1.MirrorTarget, want ...string) {
	t.Helper()
	stored := &mirrorv1alpha1.MirrorTarget{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(mt), stored); err != nil {
		t.Fatal(err)
	}
	got := stored.Spec.ImageSets
	if len(got) != len(want) {
		t.Fatalf("%s: references = %v, want %v", mt.Name, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s: references = %v, want %v", mt.Name, got, want)
		}
	}
}
