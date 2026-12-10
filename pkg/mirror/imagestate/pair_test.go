package imagestate

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestConfigMapName(t *testing.T) {
	if ConfigMapName("a-b", "c") == ConfigMapName("a", "b-c") {
		t.Fatal("distinct pairs must not share a name")
	}
	if got := ConfigMapName("mt", "is"); !strings.HasPrefix(got, "mt-is-") || !strings.HasSuffix(got, "-imagestate") || len(got) != len("mt-is--imagestate")+8 {
		t.Fatalf("ConfigMapName = %q, want mt-is-<8 hex>-imagestate", got)
	}
	if strings.HasSuffix(ConfigMapName("mt", "is"), "-images") {
		t.Fatal("pair names must not collide with legacy <name>-images ConfigMaps")
	}
	long := strings.Repeat("x", 253)
	name := ConfigMapName(long, long)
	if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
		t.Fatalf("invalid name %q: %v", name, errs)
	}
	if name == ConfigMapName(long, long[:200]) {
		t.Fatal("truncation must not make distinct pairs collide")
	}
}

func TestAdoptLegacyImageSetState(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	// Any controller-capable object works as owner; a ConfigMap stands in for
	// the MirrorTarget so the test needs no CRD scheme.
	mtA := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "mt-a", Namespace: "ns", UID: types.UID("uid-a")}}
	mtB := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "mt-b", Namespace: "ns", UID: types.UID("uid-b")}}
	byUID := func(uid types.UID) func(*metav1.OwnerReference) bool {
		return func(ref *metav1.OwnerReference) bool { return ref != nil && ref.UID == uid }
	}
	keepAll := func(string) bool { return true }
	writeLegacy := func(c client.Client, owner metav1.Object) {
		t.Helper()
		if err := saveRaw(ctx, c, "ns", LegacyConfigMapName("is"), ImageState{"reg-a/img": {Source: "s", State: "Mirrored"}},
			map[string]string{CatalogDigestsAnnotation: `{"k":"v"}`}, owner, scheme); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("no legacy state", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(scheme).Build()
		if adopted, err := AdoptLegacyImageSetState(ctx, c, "ns", "mt-a", "is", byUID("uid-a"), keepAll, mtA, scheme); err != nil || adopted {
			t.Fatalf("adopted=%v err=%v", adopted, err)
		}
	})

	t.Run("writer adopts and the legacy ConfigMap goes", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(scheme).Build()
		writeLegacy(c, mtA)
		if adopted, err := AdoptLegacyImageSetState(ctx, c, "ns", "mt-b", "is", byUID("uid-b"), keepAll, mtB, scheme); err != nil || adopted {
			t.Fatalf("other target: adopted=%v err=%v", adopted, err)
		}
		adopted, err := AdoptLegacyImageSetState(ctx, c, "ns", "mt-a", "is", byUID("uid-a"), keepAll, mtA, scheme)
		if err != nil || !adopted {
			t.Fatalf("writer: adopted=%v err=%v", adopted, err)
		}
		state, digests, err := LoadWithCatalogDigests(ctx, c, "ns", "mt-a", "is")
		if err != nil || state["reg-a/img"] == nil || digests["k"] != "v" {
			t.Fatalf("adopted state=%v digests=%v err=%v", state, digests, err)
		}
		cm := &corev1.ConfigMap{}
		if err := c.Get(ctx, types.NamespacedName{Namespace: "ns", Name: ConfigMapName("mt-a", "is")}, cm); err != nil {
			t.Fatal(err)
		}
		if cm.Annotations[MirrorTargetAnnotation] != "mt-a" || cm.Annotations[ImageSetAnnotation] != "is" {
			t.Fatalf("annotations = %v", cm.Annotations)
		}
		if err := c.Get(ctx, types.NamespacedName{Namespace: "ns", Name: LegacyConfigMapName("is")}, cm); err == nil {
			t.Fatal("legacy ConfigMap must be deleted after adoption")
		}
		// Already adopted: no-op.
		if adopted, err := AdoptLegacyImageSetState(ctx, c, "ns", "mt-a", "is", byUID("uid-a"), keepAll, mtA, scheme); err != nil || adopted {
			t.Fatalf("second call: adopted=%v err=%v", adopted, err)
		}
	})

	// Both targets wrote the one legacy ConfigMap: its content may be the
	// other target's even though the controller reference names this one.
	// Those entries are dropped (never orphaned, so never deleted from the
	// other registry), and so are the digests of the resolve behind them.
	t.Run("foreign-registry entries are not adopted", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(scheme).Build()
		if err := saveRaw(ctx, c, "ns", LegacyConfigMapName("is"), ImageState{
			"reg-a/img":  {Source: "s", State: "Mirrored"},
			"reg-b/img":  {Source: "s", State: "Mirrored"},
			"reg-ab/img": {Source: "s", State: "Mirrored"},
		}, map[string]string{CatalogDigestsAnnotation: `{"k":"v"}`}, mtA, scheme); err != nil {
			t.Fatal(err)
		}
		inA := func(dest string) bool { return strings.HasPrefix(dest, "reg-a/") }
		if adopted, err := AdoptLegacyImageSetState(ctx, c, "ns", "mt-a", "is", byUID("uid-a"), inA, mtA, scheme); err != nil || !adopted {
			t.Fatalf("adopted=%v err=%v", adopted, err)
		}
		state, digests, err := LoadWithCatalogDigests(ctx, c, "ns", "mt-a", "is")
		if err != nil {
			t.Fatal(err)
		}
		if len(state) != 1 || state["reg-a/img"] == nil {
			t.Errorf("adopted state = %v, want only reg-a's entry", state)
		}
		if len(digests) != 0 {
			t.Errorf("digests = %v, want them dropped with the foreign entries", digests)
		}
	})

	t.Run("legacy consolidated ConfigMap is not per-ImageSet state", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: LegacyConfigMapName("is"), Namespace: "ns"},
		}).Build()
		if adopted, err := AdoptLegacyImageSetState(ctx, c, "ns", "mt-a", "is", func(*metav1.OwnerReference) bool { return true }, keepAll, mtA, scheme); err != nil || adopted {
			t.Fatalf("adopted=%v err=%v", adopted, err)
		}
	})

	t.Run("errors", func(t *testing.T) {
		failing := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return context.DeadlineExceeded
			},
		}).Build()
		if _, err := AdoptLegacyImageSetState(ctx, failing, "ns", "mt-a", "is", byUID("uid-a"), keepAll, mtA, scheme); err == nil {
			t.Fatal("expected error from failing Get")
		}
		legacyGetFails := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if key.Name == LegacyConfigMapName("is") {
					return context.DeadlineExceeded
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).Build()
		if _, err := AdoptLegacyImageSetState(ctx, legacyGetFails, "ns", "mt-a", "is", byUID("uid-a"), keepAll, mtA, scheme); err == nil {
			t.Fatal("expected error from failing legacy Get")
		}
	})
}

func TestImageOriginResolved(t *testing.T) {
	for _, o := range []ImageOrigin{OriginRelease, OriginOperator, OriginAdditional, OriginHelm, OriginHelmChart} {
		if !o.Resolved() {
			t.Errorf("%q.Resolved() = false, want true", o)
		}
	}
	for _, o := range []ImageOrigin{"", "legacy"} {
		if o.Resolved() {
			t.Errorf("%q.Resolved() = true, want false", o)
		}
	}
}

// An image state too large for a ConfigMap is rejected with ErrStateTooLarge
// before anything is written (#296). 30 000 distinct digest references of
// realistic length compress to more than 1 MiB.
func TestSave_RejectsOversizedState(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	state := make(ImageState, 30000)
	digest := make([]byte, 32)
	for i := range 30000 {
		if _, err := rand.Read(digest); err != nil {
			t.Fatal(err)
		}
		src := fmt.Sprintf("quay.io/org/repo-%d@sha256:%s", i, hex.EncodeToString(digest))
		state[fmt.Sprintf("reg.io/mirror/org/repo-%d:sha256-%s", i, hex.EncodeToString(digest)[:20])] =
			&ImageEntry{Source: src, State: "Mirrored", Origin: OriginOperator, EntrySig: "sig"}
	}

	err := Save(context.Background(), c, "default", "mt", "is", state, nil, nil)
	if !errors.Is(err, ErrStateTooLarge) {
		t.Fatalf("Save() error = %v, want ErrStateTooLarge", err)
	}
	if !strings.Contains(err.Error(), "30000 images") || !strings.Contains(err.Error(), fmt.Sprint(MaxConfigMapDataBytes)) {
		t.Errorf("error = %v, want the image count and the limit", err)
	}
	cm := &corev1.ConfigMap{}
	if getErr := c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: ConfigMapName("mt", "is")}, cm); getErr == nil {
		t.Error("nothing must be written for an oversized state")
	}
}
