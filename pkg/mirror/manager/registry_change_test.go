package manager

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/imagestate"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/release"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/resources"
)

// Regression tests for #297: changing MirrorTarget.spec.registry must queue
// every image at the new destination, without a recollect, with polling
// disabled, warm resolve caches and unchanged upstream digests.

const (
	oldRegistry = "old.io/mirror"
	newRegistry = "new.io/mirror"
	appImage    = "quay.io/org/app:v1"
)

func TestHasForeignDestinations(t *testing.T) {
	tests := []struct {
		name     string
		registry string
		state    imagestate.ImageState
		want     bool
	}{
		{"empty state", newRegistry, imagestate.ImageState{}, false},
		{"all in registry", newRegistry, imagestate.ImageState{
			newRegistry + "/" + appImage: {Origin: imagestate.OriginAdditional},
		}, false},
		{"trailing slash on the registry", newRegistry + "/", imagestate.ImageState{
			newRegistry + "/" + appImage: {Origin: imagestate.OriginAdditional},
		}, false},
		{"entry in the old registry", newRegistry, imagestate.ImageState{
			newRegistry + "/" + appImage: {Origin: imagestate.OriginAdditional},
			oldRegistry + "/" + appImage: {Origin: imagestate.OriginRelease},
		}, true},
		{"a registry that only shares the prefix", "new.io/mirror", imagestate.ImageState{
			"new.io/mirror-b/org/app:v1": {Origin: imagestate.OriginOperator},
		}, true},
		{"legacy origins are carried over, not re-resolved", newRegistry, imagestate.ImageState{
			oldRegistry + "/" + appImage: {Origin: ""},
		}, false},
		{"nil entry", newRegistry, imagestate.ImageState{oldRegistry + "/" + appImage: nil}, false},
		{"no registry", "", imagestate.ImageState{
			oldRegistry + "/" + appImage: {Origin: imagestate.OriginAdditional},
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hasForeignDestinations(tt.state, tt.registry); got != tt.want {
				t.Errorf("hasForeignDestinations() = %v, want %v", got, tt.want)
			}
		})
	}
}

// With polling disabled and the generation already observed, only the
// changed registry can make shouldResolve resolve again.
func TestShouldResolve_RegistryChanged(t *testing.T) {
	now := metav1.Now()
	is := &mirrorv1alpha1.ImageSet{
		ObjectMeta: metav1.ObjectMeta{Name: "is", Generation: 3},
		Status:     mirrorv1alpha1.ImageSetStatus{ObservedGeneration: 3, LastSuccessfulPollTime: &now},
	}
	mt := &mirrorv1alpha1.MirrorTarget{Spec: mirrorv1alpha1.MirrorTargetSpec{
		Registry: newRegistry, PollInterval: &metav1.Duration{Duration: 0},
	}}

	current := imagestate.ImageState{newRegistry + "/" + appImage: {State: stateMirrored, Origin: imagestate.OriginAdditional}}
	if shouldResolve(is, mt, current) {
		t.Fatal("state in the current registry must not be resolved again")
	}
	moved := imagestate.ImageState{oldRegistry + "/" + appImage: {State: stateMirrored, Origin: imagestate.OriginAdditional}}
	if !shouldResolve(is, mt, moved) {
		t.Fatal("state in the old registry must be resolved again")
	}
}

// serveReleaseGraph points the Cincinnati client at a local graph with one
// node (empty image, so nothing else is fetched) for the test's duration.
func serveReleaseGraph(t *testing.T) release.Node {
	t.Helper()
	node := release.Node{Version: "4.18.1", Image: ""}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(release.Graph{Nodes: []release.Node{node}})
	}))
	t.Cleanup(srv.Close)
	orig := release.OcpUpdateURL
	release.OcpUpdateURL = srv.URL
	t.Cleanup(func() { release.OcpUpdateURL = orig })
	return node
}

// A warm release cache (unchanged upstream signature) must not carry the old
// destinations over once the registry changed.
func TestResolveImageSet_RegistryChangeBypassesWarmCaches(t *testing.T) {
	node := serveReleaseGraph(t)
	ch := mirrorv1alpha1.ReleaseChannel{Name: "stable-4.18", SkipSignatureVerification: true}
	sig := mirrorv1alpha1.ReleaseChannelSignature(ch, []string{"amd64"}, false)
	warmCache := map[string]string{
		mirrorv1alpha1.ReleaseDigestAnnotationKey(sig): release.ResolvedSignature([]string{node.Image}),
	}
	newIS := func() *mirrorv1alpha1.ImageSet {
		return &mirrorv1alpha1.ImageSet{
			ObjectMeta: metav1.ObjectMeta{Name: "is", Namespace: "default", Annotations: copyMap(warmCache)},
			Spec: mirrorv1alpha1.ImageSetSpec{Mirror: mirrorv1alpha1.Mirror{
				Platform:         mirrorv1alpha1.Platform{Channels: []mirrorv1alpha1.ReleaseChannel{ch}},
				AdditionalImages: []mirrorv1alpha1.AdditionalImage{{Name: appImage}},
			}},
		}
	}
	releaseDest := func(registry string) string { return registry + "/openshift/release-images:4.18.1-x86_64" }
	savedState := func() imagestate.ImageState {
		return imagestate.ImageState{
			releaseDest(oldRegistry): {Source: "quay.io/openshift-release-dev/ocp-release:4.18.1-x86_64", State: stateMirrored,
				Origin: imagestate.OriginRelease, EntrySig: sig},
			oldRegistry + "/" + appImage: {Source: appImage, State: stateMirrored, Origin: imagestate.OriginAdditional},
		}
	}
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = mirrorv1alpha1.AddToScheme(scheme)
	m := NewWithClients(fake.NewClientBuilder().WithScheme(scheme).Build(), k8sfake.NewSimpleClientset(), "test", "default", "img", "", scheme)

	// Control: in the unchanged registry the warm cache is used.
	mtOld := &mirrorv1alpha1.MirrorTarget{Spec: mirrorv1alpha1.MirrorTargetSpec{Registry: oldRegistry}}
	got, _, hadError, err := m.resolveImageSet(context.Background(), newIS(), mtOld, savedState())
	if err != nil || hadError {
		t.Fatalf("unchanged registry: err=%v hadError=%v", err, hadError)
	}
	if e := got[releaseDest(oldRegistry)]; e == nil || e.State != stateMirrored {
		t.Fatalf("unchanged registry: release entry = %+v, want it carried over as Mirrored", e)
	}

	mtNew := &mirrorv1alpha1.MirrorTarget{Spec: mirrorv1alpha1.MirrorTargetSpec{Registry: newRegistry}}
	got, changed, hadError, err := m.resolveImageSet(context.Background(), newIS(), mtNew, savedState())
	if err != nil || hadError || !changed {
		t.Fatalf("changed registry: err=%v hadError=%v changed=%v", err, hadError, changed)
	}
	for dest := range got {
		if !strings.HasPrefix(dest, newRegistry+"/") {
			t.Errorf("destination %s is still outside %s", dest, newRegistry)
		}
	}
	for _, dest := range []string{releaseDest(newRegistry), newRegistry + "/" + appImage} {
		if e := got[dest]; e == nil || e.State != statePending {
			t.Errorf("%s = %+v, want Pending", dest, e)
		}
	}
}

// A warm catalog cache is bypassed as well: the catalog is collected again
// (here it cannot be pulled, which shows as hadError) instead of the cache
// hit carrying the old destinations over.
func TestResolveImageSet_RegistryChangeBypassesCatalogCache(t *testing.T) {
	digest := "sha256:" + strings.Repeat("c", 64)
	op := mirrorv1alpha1.Operator{Catalog: "127.0.0.1:1/catalog@" + digest}
	sig := mirrorv1alpha1.OperatorEntrySignature(op)
	is := func() *mirrorv1alpha1.ImageSet {
		return &mirrorv1alpha1.ImageSet{
			ObjectMeta: metav1.ObjectMeta{Name: "is", Namespace: "default", Annotations: map[string]string{
				mirrorv1alpha1.CatalogDigestAnnotationKey(sig): mirrorv1alpha1.OperatorCacheValue(digest),
			}},
			Spec: mirrorv1alpha1.ImageSetSpec{Mirror: mirrorv1alpha1.Mirror{Operators: []mirrorv1alpha1.Operator{op}}},
		}
	}
	state := func() imagestate.ImageState {
		return imagestate.ImageState{oldRegistry + "/org/op:v1": {
			Source: "quay.io/org/op:v1", State: stateMirrored, Origin: imagestate.OriginOperator, EntrySig: sig,
		}}
	}
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = mirrorv1alpha1.AddToScheme(scheme)
	m := NewWithClients(fake.NewClientBuilder().WithScheme(scheme).Build(), k8sfake.NewSimpleClientset(), "test", "default", "img", "", scheme)

	_, _, hadError, err := m.resolveImageSet(context.Background(), is(),
		&mirrorv1alpha1.MirrorTarget{Spec: mirrorv1alpha1.MirrorTargetSpec{Registry: oldRegistry}}, state())
	if err != nil || hadError {
		t.Fatalf("unchanged registry: err=%v hadError=%v, want a cache hit", err, hadError)
	}
	_, _, hadError, err = m.resolveImageSet(context.Background(), is(),
		&mirrorv1alpha1.MirrorTarget{Spec: mirrorv1alpha1.MirrorTargetSpec{Registry: newRegistry}}, state())
	if err != nil || !hadError {
		t.Fatalf("changed registry: err=%v hadError=%v, want the catalog collected again", err, hadError)
	}
}

// End to end through reconcile, starting from saved state as after a manager
// restart: the images are queued at the new registry, the old destinations
// are neither kept nor staged for cleanup, the IDMS/ITMS no longer point at
// the old registry, and the catalog is rebuilt once for this target.
func TestReconcile_RegistryChangeRequeuesAtNewDestinations(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = mirrorv1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	ctx := context.Background()

	polled := metav1.NewTime(time.Now().Add(-time.Minute))
	is := &mirrorv1alpha1.ImageSet{
		ObjectMeta: metav1.ObjectMeta{Name: "my-is", Namespace: "default", Generation: 2},
		Spec: mirrorv1alpha1.ImageSetSpec{Mirror: mirrorv1alpha1.Mirror{
			AdditionalImages: []mirrorv1alpha1.AdditionalImage{{Name: appImage}},
		}},
		Status: mirrorv1alpha1.ImageSetStatus{Targets: []mirrorv1alpha1.ImageSetTargetStatus{{
			MirrorTarget: "test", Registry: oldRegistry, ObservedGeneration: 2, LastSuccessfulPollTime: &polled,
		}}},
	}
	mt := &mirrorv1alpha1.MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", Annotations: map[string]string{
			mirrorv1alpha1.CleanupPolicyAnnotation: mirrorv1alpha1.CleanupPolicyDelete,
		}},
		Spec: mirrorv1alpha1.MirrorTargetSpec{
			Registry: newRegistry, ImageSets: []string{"my-is"},
			PollInterval: &metav1.Duration{Duration: 0},
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(is, mt).WithStatusSubresource(is).Build()
	saved := imagestate.ImageState{oldRegistry + "/" + appImage: {Source: appImage, State: stateMirrored, Origin: imagestate.OriginAdditional}}
	if err := imagestate.Save(ctx, c, "default", "test", "my-is", saved, mt, scheme); err != nil {
		t.Fatal(err)
	}

	m := NewWithClients(c, k8sfake.NewSimpleClientset(), "test", "default", "img", "", scheme)
	m.lastDriftCheck = time.Now()
	if err := m.reconcile(ctx); err != nil {
		t.Fatal(err)
	}

	state, err := imagestate.Load(ctx, c, "default", "test", "my-is")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := state[oldRegistry+"/"+appImage]; ok || len(state) != 1 {
		t.Fatalf("state = %v, want only the new destination", state)
	}
	if e := state[newRegistry+"/"+appImage]; e == nil || e.State == stateMirrored {
		t.Fatalf("new destination = %+v, want it queued", e)
	}
	orphans, err := imagestate.LoadByConfigMapName(ctx, c, "default", imagestate.OrphansConfigMapName("test"))
	if err != nil {
		t.Fatal(err)
	}
	if len(orphans) != 0 {
		t.Errorf("orphans = %v, the old registry must not be cleaned up", orphans)
	}

	// Once the copy has landed, the mirror sets point at the new registry.
	m.mu.Lock()
	for dest, e := range m.imageState {
		if strings.HasPrefix(dest, newRegistry+"/") {
			e.State = stateMirrored
		}
	}
	idms, idmsErr := resources.GenerateIDMS("test", m.imageState)
	itms, itmsErr := resources.GenerateITMS("test", m.imageState)
	m.mu.Unlock()
	if idmsErr != nil || itmsErr != nil {
		t.Fatal(idmsErr, itmsErr)
	}
	// A tag reference is mapped by the ITMS.
	mirrors := string(idms) + string(itms)
	if strings.Contains(mirrors, "old.io") || !strings.Contains(mirrors, "new.io/mirror/quay.io/org/app") {
		t.Errorf("IDMS/ITMS = %s, want only the new registry", mirrors)
	}

	got := &mirrorv1alpha1.ImageSet{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(is), got); err != nil {
		t.Fatal(err)
	}
	ts := got.Status.TargetStatus("test")
	if ts == nil || ts.RecollectHonored == "" || ts.RecollectHandled != "" || ts.Registry != newRegistry {
		t.Fatalf("status entry = %+v, want a catalog rebuild marker without a handled recollect", ts)
	}

	// Resolved once: the next tick neither resolves nor marks a rebuild again.
	honored := ts.RecollectHonored
	if err := m.reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(is), got); err != nil {
		t.Fatal(err)
	}
	if ts := got.Status.TargetStatus("test"); ts == nil || ts.RecollectHonored != honored {
		t.Errorf("status entry = %+v, want the rebuild marker unchanged", ts)
	}
}
