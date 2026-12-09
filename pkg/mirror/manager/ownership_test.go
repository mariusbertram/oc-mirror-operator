package manager

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/imagestate"
)

const (
	recollectRun1 = "run-1"
	forceResync1  = "sync-1"
)

// testTarget is the MirrorTarget of the managers built by
// NewWithClients(…, "test", …) in these tests.
var testTarget = &mirrorv1alpha1.MirrorTarget{
	ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
	Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.io"},
}

// Two MirrorTargets mirroring the same ImageSet into different registries
// keep separate state, separate status entries and their own destinations —
// before, both wrote "<imageset>-images" and the ImageSet status, so the
// second target took over the first one's destinations and status.
func TestReconcile_SharedImageSetIsMirroredPerTarget(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = mirrorv1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	is := &mirrorv1alpha1.ImageSet{
		ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: "default", Generation: 1},
		Spec: mirrorv1alpha1.ImageSetSpec{Mirror: mirrorv1alpha1.Mirror{
			AdditionalImages: []mirrorv1alpha1.AdditionalImage{{Name: "quay.io/org/app:v1"}},
		}},
	}
	targets := map[string]string{"mt-a": "reg-a.io/mirror", "mt-b": "reg-b.io/mirror"}
	objs := make([]client.Object, 0, 1+len(targets))
	objs = append(objs, is)
	for name, registry := range targets {
		objs = append(objs, &mirrorv1alpha1.MirrorTarget{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: mirrorv1alpha1.MirrorTargetSpec{
				Registry: registry, ImageSets: []string{"shared"},
				PollInterval: &metav1.Duration{Duration: -1},
			},
		})
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithStatusSubresource(is).Build()
	ctx := context.Background()

	for name := range targets {
		m := NewWithClients(c, k8sfake.NewSimpleClientset(), name, "default", "img", "", scheme)
		if err := m.reconcile(ctx); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}

	got := &mirrorv1alpha1.ImageSet{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(is), got); err != nil {
		t.Fatal(err)
	}
	if len(got.Status.Targets) != 2 {
		t.Fatalf("status.targets = %+v, want one entry per MirrorTarget", got.Status.Targets)
	}
	for name, registry := range targets {
		state, err := imagestate.Load(ctx, c, "default", name, "shared")
		if err != nil {
			t.Fatal(err)
		}
		if len(state) != 1 {
			t.Fatalf("%s state = %v, want exactly its own destination", name, state)
		}
		for dest := range state {
			if !strings.HasPrefix(dest, registry+"/") {
				t.Errorf("%s state holds %s, want a destination in %s", name, dest, registry)
			}
		}
		ts := got.Status.TargetStatus(name)
		if ts == nil || ts.TotalImages != 1 || ts.Registry != registry || ts.ObservedGeneration != 1 {
			t.Errorf("%s status entry = %+v", name, ts)
		}
	}
	if _, ok := got.Annotations[mirrorv1alpha1.CatalogDigestAnnotationPrefix]; ok {
		t.Error("resolve-cache annotations must not be written to the shared ImageSet")
	}
}

// A recollect is handled once per MirrorTarget: managers record the value
// they handled instead of removing the annotation, which would take the
// trigger away from every other target.
func TestReconcile_RecollectIsHandledPerTarget(t *testing.T) {
	m, _ := newReconcileTestManager(t, []string{"my-is"}, "my-is")
	ctx := context.Background()
	key := client.ObjectKey{Name: "my-is", Namespace: "default"}
	is := &mirrorv1alpha1.ImageSet{}
	if err := m.Client.Get(ctx, key, is); err != nil {
		t.Fatal(err)
	}
	is.Annotations = map[string]string{
		mirrorv1alpha1.RecollectAnnotation:   recollectRun1,
		mirrorv1alpha1.ForceResyncAnnotation: forceResync1,
	}
	if err := m.Client.Update(ctx, is); err != nil {
		t.Fatal(err)
	}

	if err := m.reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.Client.Get(ctx, key, is); err != nil {
		t.Fatal(err)
	}
	if is.Annotations[mirrorv1alpha1.RecollectAnnotation] != recollectRun1 || is.Annotations[mirrorv1alpha1.ForceResyncAnnotation] != forceResync1 {
		t.Errorf("annotations = %v, the manager must leave them for the other targets", is.Annotations)
	}
	ts := is.Status.TargetStatus("test")
	if ts == nil || ts.RecollectHandled != recollectRun1 || ts.ForceResyncHandled != forceResync1 || ts.RecollectHonored == "" {
		t.Fatalf("status entry = %+v, want both triggers recorded as handled", ts)
	}

	// Handled triggers are not acted on again.
	view := m.targetViewLocked(is)
	if _, ok := view.Annotations[mirrorv1alpha1.RecollectAnnotation]; ok {
		t.Error("a handled recollect must be hidden from this target")
	}
	if _, ok := view.Annotations[mirrorv1alpha1.ForceResyncAnnotation]; ok {
		t.Error("a handled force-resync must be hidden from this target")
	}

	// A new value is a new trigger.
	is.Annotations[mirrorv1alpha1.RecollectAnnotation] = "run-2"
	if _, ok := m.targetViewLocked(is).Annotations[mirrorv1alpha1.RecollectAnnotation]; !ok {
		t.Error("a new recollect value must be visible again")
	}

	// Once the annotation is gone, the same value set again later counts.
	delete(is.Annotations, mirrorv1alpha1.RecollectAnnotation)
	is.Status.Targets = nil
	m.targetViewLocked(is)
	is.Annotations[mirrorv1alpha1.RecollectAnnotation] = recollectRun1
	if _, ok := m.targetViewLocked(is).Annotations[mirrorv1alpha1.RecollectAnnotation]; !ok {
		t.Error("the same value after the annotation was removed must trigger again")
	}
}

func TestTargetViewLocked(t *testing.T) {
	m := NewWithClients(nil, nil, "test", "default", "img", "", runtime.NewScheme())
	now := metav1.Now()
	m.catalogDigests = map[string]map[string]string{"is": {mirrorv1alpha1.CatalogDigestAnnotationPrefix + "own": "mine"}}
	is := &mirrorv1alpha1.ImageSet{
		ObjectMeta: metav1.ObjectMeta{Name: "is", Annotations: map[string]string{
			mirrorv1alpha1.CatalogDigestAnnotationPrefix + "legacy": "on-imageset",
			mirrorv1alpha1.RecollectHonoredAnnotation:               "legacy",
			"keep": "me",
		}},
		Status: mirrorv1alpha1.ImageSetStatus{
			TotalImages: 99, ObservedGeneration: 7,
			Targets: []mirrorv1alpha1.ImageSetTargetStatus{
				{MirrorTarget: "other", TotalImages: 5, ObservedGeneration: 4},
				{MirrorTarget: "test", TotalImages: 2, ObservedGeneration: 3, LastSuccessfulPollTime: &now},
			},
		},
	}

	view := m.targetViewLocked(is)
	if view.Status.TotalImages != 2 || view.Status.ObservedGeneration != 3 || view.Status.LastSuccessfulPollTime == nil || view.Status.Targets != nil {
		t.Errorf("view status = %+v, want this target's own entry", view.Status)
	}
	want := map[string]string{mirrorv1alpha1.CatalogDigestAnnotationPrefix + "own": "mine", "keep": "me"}
	if len(view.Annotations) != len(want) {
		t.Errorf("view annotations = %v, want %v", view.Annotations, want)
	}
	for k, v := range want {
		if view.Annotations[k] != v {
			t.Errorf("view annotation %s = %q, want %q", k, view.Annotations[k], v)
		}
	}
	if is.Status.TotalImages != 99 || is.Annotations["keep"] != "me" {
		t.Error("the ImageSet itself must not be modified")
	}

	// Not yet resolved by this target: empty status.
	m.TargetName = "new"
	if v := m.targetViewLocked(is); v.Status.TotalImages != 0 || v.Status.ObservedGeneration != 0 {
		t.Errorf("view for a target without entry = %+v", v.Status)
	}
}
