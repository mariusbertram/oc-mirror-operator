package manager

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/imagestate"
)

// Regression tests for #296: a failed state or orphan-snapshot write must
// neither publish progress that was not saved nor lose cleanup candidates.

var errInjected = errors.New("injected write failure")

// failingWrites fails the next n Create/Update calls on the ConfigMap named
// by name (re-read on every call, so tests can target a ConfigMap whose
// name they only know later).
type failingWrites struct {
	name atomic.Value // string
	n    atomic.Int32
}

func (f *failingWrites) fail(name string, n int32) {
	f.name.Store(name)
	f.n.Store(n)
}

func (f *failingWrites) hit(obj client.Object) bool {
	name, _ := f.name.Load().(string)
	if _, ok := obj.(*corev1.ConfigMap); !ok || obj.GetName() != name {
		return false
	}
	return f.n.Add(-1) >= 0
}

func (f *failingWrites) funcs() interceptor.Funcs {
	return interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if f.hit(obj) {
				return errInjected
			}
			return c.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if f.hit(obj) {
				return errInjected
			}
			return c.Update(ctx, obj, opts...)
		},
	}
}

// newSaveFailureSetup returns a client holding MirrorTarget "test" (polling
// disabled) listing ImageSet "is" with the given additional images.
func newSaveFailureSetup(t *testing.T, images ...string) (client.Client, *failingWrites, *runtime.Scheme) {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = mirrorv1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	is := &mirrorv1alpha1.ImageSet{
		ObjectMeta: metav1.ObjectMeta{Name: "is", Namespace: "default", Generation: 1},
		Spec:       mirrorv1alpha1.ImageSetSpec{Mirror: mirrorv1alpha1.Mirror{AdditionalImages: additional(images...)}},
	}
	mt := &mirrorv1alpha1.MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", Annotations: map[string]string{
			mirrorv1alpha1.CleanupPolicyAnnotation: mirrorv1alpha1.CleanupPolicyDelete,
		}},
		Spec: mirrorv1alpha1.MirrorTargetSpec{
			Registry: "reg.io", ImageSets: []string{"is"}, PollInterval: &metav1.Duration{Duration: 0},
		},
	}
	f := &failingWrites{}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(is, mt).WithStatusSubresource(is).
		WithInterceptorFuncs(f.funcs()).Build()
	return c, f, scheme
}

func additional(images ...string) []mirrorv1alpha1.AdditionalImage {
	out := make([]mirrorv1alpha1.AdditionalImage, 0, len(images))
	for _, img := range images {
		out = append(out, mirrorv1alpha1.AdditionalImage{Name: img})
	}
	return out
}

func newSaveFailureManager(c client.Client, scheme *runtime.Scheme) *MirrorManager {
	m := NewWithClients(c, k8sfake.NewSimpleClientset(), "test", "default", "img", "", scheme)
	m.lastDriftCheck = time.Now()
	return m
}

func mustReconcile(t *testing.T, m *MirrorManager) {
	t.Helper()
	if err := m.reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func targetStatus(t *testing.T, c client.Client) *mirrorv1alpha1.ImageSetTargetStatus {
	t.Helper()
	is := &mirrorv1alpha1.ImageSet{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: "is", Namespace: "default"}, is); err != nil {
		t.Fatal(err)
	}
	ts := is.Status.TargetStatus("test")
	if ts == nil {
		t.Fatal("no status entry for target test")
	}
	return ts
}

func readyReason(ts *mirrorv1alpha1.ImageSetTargetStatus) string {
	if c := apimeta.FindStatusCondition(ts.Conditions, conditionReady); c != nil {
		return c.Reason
	}
	return ""
}

func summaryMirrored(t *testing.T, c client.Client) int {
	t.Helper()
	s, ok, err := imagestate.LoadSummary(context.Background(), c, "default", "test")
	if err != nil || !ok {
		t.Fatalf("summary: ok=%v err=%v", ok, err)
	}
	return s.Mirrored
}

const (
	imgA = "quay.io/org/a:v1"
	imgB = "quay.io/org/b:v1"
)

func TestReconcile_StateSaveFailureKeepsLastSavedSummary(t *testing.T) {
	c, f, scheme := newSaveFailureSetup(t, imgA)
	m := newSaveFailureManager(c, scheme)
	mustReconcile(t, m)
	if summaryMirrored(t, c) != 0 || targetStatus(t, c).ObservedGeneration != 1 {
		t.Fatal("setup: want a resolved, unmirrored ImageSet")
	}

	// The image is mirrored, but the state write fails once.
	f.fail(imagestate.ConfigMapName("test", "is"), 1)
	m.mu.Lock()
	m.applyStatusLocked(WorkerStatusRequest{Destination: "reg.io/" + imgA, Digest: "sha256:1"})
	m.mu.Unlock()
	mustReconcile(t, m)

	if got := summaryMirrored(t, c); got != 0 {
		t.Errorf("summary mirrored = %d, want the last saved 0", got)
	}
	ts := targetStatus(t, c)
	if readyReason(ts) != reasonStateSaveFailed || ts.MirroredImages != 0 {
		t.Errorf("status = %+v, want StateSaveFailed and the last saved counts", ts)
	}
	if st, _ := imagestate.Load(context.Background(), c, "default", "test", "is"); st["reg.io/"+imgA].State == stateMirrored {
		t.Fatal("setup: the failed write must not have saved the state")
	}

	// The next write succeeds and everything is published.
	mustReconcile(t, m)
	if got := summaryMirrored(t, c); got != 1 {
		t.Errorf("summary mirrored = %d, want 1 once the state is saved", got)
	}
	ts = targetStatus(t, c)
	if readyReason(ts) != "Collected" || ts.MirroredImages != 1 {
		t.Errorf("status = %+v, want Collected with the saved counts", ts)
	}
}

// A resolve whose state could not be saved is not published — neither the
// observed generation nor handled triggers — and not repeated every tick.
func TestReconcile_UnsavedResolveIsNotPublished(t *testing.T) {
	c, f, scheme := newSaveFailureSetup(t, imgA)
	m := newSaveFailureManager(c, scheme)
	mustReconcile(t, m)
	ctx := context.Background()

	is := &mirrorv1alpha1.ImageSet{}
	if err := c.Get(ctx, client.ObjectKey{Name: "is", Namespace: "default"}, is); err != nil {
		t.Fatal(err)
	}
	is.Spec.Mirror.AdditionalImages = additional(imgA, imgB)
	is.Generation = 2
	is.Annotations = map[string]string{mirrorv1alpha1.ForceResyncAnnotation: forceResync1}
	if err := c.Update(ctx, is); err != nil {
		t.Fatal(err)
	}
	f.fail(imagestate.ConfigMapName("test", "is"), 2)
	mustReconcile(t, m)

	ts := targetStatus(t, c)
	if ts.ObservedGeneration != 1 || ts.ForceResyncHandled != "" || ts.TotalImages != 1 || readyReason(ts) != reasonStateSaveFailed {
		t.Fatalf("status = %+v, want only the failure published", ts)
	}
	m.mu.Lock()
	if !m.awaitsSaveLocked(is) {
		t.Error("the resolved generation must wait for its save, not be resolved again")
	}
	m.mu.Unlock()

	mustReconcile(t, m) // second injected failure
	if ts := targetStatus(t, c); ts.ObservedGeneration != 1 {
		t.Fatalf("status = %+v, still unsaved", ts)
	}
	mustReconcile(t, m)
	ts = targetStatus(t, c)
	if ts.ObservedGeneration != 2 || ts.ForceResyncHandled != forceResync1 || ts.TotalImages != 2 || readyReason(ts) != "Collected" {
		t.Fatalf("status = %+v, want the resolve published once saved", ts)
	}
}

// narrowToA drops imgB from the ImageSet so it becomes a cleanup candidate.
func narrowToA(t *testing.T, c client.Client) {
	t.Helper()
	ctx := context.Background()
	is := &mirrorv1alpha1.ImageSet{}
	if err := c.Get(ctx, client.ObjectKey{Name: "is", Namespace: "default"}, is); err != nil {
		t.Fatal(err)
	}
	is.Spec.Mirror.AdditionalImages = additional(imgA)
	is.Generation = 2
	if err := c.Update(ctx, is); err != nil {
		t.Fatal(err)
	}
}

func orphans(t *testing.T, c client.Client) imagestate.ImageState {
	t.Helper()
	o, err := imagestate.LoadByConfigMapName(context.Background(), c, "default", imagestate.OrphansConfigMapName("test"))
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestReconcile_OrphanSnapshotFailureKeepsCleanupCandidates(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%v", restart), func(t *testing.T) {
			c, f, scheme := newSaveFailureSetup(t, imgA, imgB)
			m := newSaveFailureManager(c, scheme)
			mustReconcile(t, m)

			narrowToA(t, c)
			f.fail(imagestate.OrphansConfigMapName("test"), 1)
			mustReconcile(t, m)
			if len(orphans(t, c)) != 0 {
				t.Fatal("setup: the orphan snapshot write must have failed")
			}
			// The state was not saved without the candidate, and the
			// narrowed generation is not reported as resolved.
			st, _ := imagestate.Load(context.Background(), c, "default", "test", "is")
			if _, ok := st["reg.io/"+imgB]; !ok {
				t.Fatalf("saved state = %v, want the candidate kept until it is in the snapshot", st)
			}
			if ts := targetStatus(t, c); ts.ObservedGeneration != 1 || readyReason(ts) != reasonStateSaveFailed {
				t.Fatalf("status = %+v", ts)
			}

			if restart {
				m = newSaveFailureManager(c, scheme)
			}
			mustReconcile(t, m)
			mustReconcile(t, m)
			if _, ok := orphans(t, c)["reg.io/"+imgB]; !ok {
				t.Fatalf("orphans = %v, want the cleanup candidate", orphans(t, c))
			}
			st, _ = imagestate.Load(context.Background(), c, "default", "test", "is")
			if _, ok := st["reg.io/"+imgB]; ok || len(st) != 1 {
				t.Errorf("saved state = %v, want only the remaining image", st)
			}
			if ts := targetStatus(t, c); ts.ObservedGeneration != 2 || readyReason(ts) == reasonStateSaveFailed {
				t.Errorf("status = %+v, want the narrowed generation published", ts)
			}
		})
	}
}

// A buffered orphan that is needed again before it was saved is never
// handed to cleanup.
func TestSavePendingOrphans_DropsReaddedDestinations(t *testing.T) {
	c, _, scheme := newSaveFailureSetup(t)
	m := newSaveFailureManager(c, scheme)
	mt := &mirrorv1alpha1.MirrorTarget{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"}}
	m.imageState = imagestate.ImageState{"reg.io/back": {Source: "s", State: stateMirrored}}
	m.pendingOrphans = imagestate.ImageState{
		"reg.io/back": {Source: "s", State: stateMirrored},
		"reg.io/gone": {Source: "g", State: stateMirrored},
	}
	if err := m.savePendingOrphansLocked(context.Background(), mt); err != nil {
		t.Fatal(err)
	}
	got := orphans(t, c)
	if _, ok := got["reg.io/back"]; ok || len(got) != 1 {
		t.Fatalf("orphans = %v, want only reg.io/gone", got)
	}
	if len(m.pendingOrphans) != 0 {
		t.Errorf("pending orphans = %v, want them forgotten once saved", m.pendingOrphans)
	}
}

func TestSaveFailureMessage(t *testing.T) {
	msg := saveFailureMessage(fmt.Errorf("save: %w", imagestate.ErrStateTooLarge))
	if !strings.Contains(msg, "split the ImageSet") {
		t.Errorf("message = %q, want the remedy for an oversized state", msg)
	}
	if msg := saveFailureMessage(errInjected); strings.Contains(msg, "split") || !strings.Contains(msg, errInjected.Error()) {
		t.Errorf("message = %q", msg)
	}
}

func TestAwaitsSaveLocked(t *testing.T) {
	is := &mirrorv1alpha1.ImageSet{ObjectMeta: metav1.ObjectMeta{Name: "is", Generation: 3}}
	m := &MirrorManager{}
	if m.awaitsSaveLocked(is) {
		t.Fatal("nothing failed")
	}
	m.saveFailures = map[string]string{"is": "boom"}
	m.setUnpublishedResolveLocked("is", unpublishedResolve{generation: 3, clean: true})
	if !m.awaitsSaveLocked(is) {
		t.Fatal("a clean resolve of this generation awaits its save")
	}
	// An unclean resolve of the same generation does not replace it.
	m.setUnpublishedResolveLocked("is", unpublishedResolve{generation: 3})
	if !m.awaitsSaveLocked(is) {
		t.Fatal("the clean resolve must be kept")
	}
	is.Annotations = map[string]string{mirrorv1alpha1.RecollectAnnotation: "now"}
	if m.awaitsSaveLocked(is) {
		t.Error("a recollect resolves again")
	}
	is.Annotations = nil
	is.Generation = 4
	if m.awaitsSaveLocked(is) {
		t.Error("a new generation (e.g. a narrowed ImageSet) resolves again")
	}
}

func TestInvalidRegexPreservesLastSavedStateUntilCorrected(t *testing.T) {
	ctx := context.Background()
	c, _, scheme := newSaveFailureSetup(t, imgA)
	m := newSaveFailureManager(c, scheme)
	mustReconcile(t, m)
	edit := func(pattern string) {
		t.Helper()
		var is mirrorv1alpha1.ImageSet
		if err := c.Get(ctx, client.ObjectKey{Namespace: "default", Name: "is"}, &is); err != nil {
			t.Fatal(err)
		}
		is.Spec.Mirror.BlockedImages = []mirrorv1alpha1.BlockedImage{{Name: pattern, MatchMode: "Regex"}}
		is.Generation++
		if err := c.Update(ctx, &is); err != nil {
			t.Fatal(err)
		}
	}
	edit("[")
	for i := 0; i < 2; i++ {
		mustReconcile(t, m)
		ts := targetStatus(t, c)
		ready := apimeta.FindStatusCondition(ts.Conditions, conditionReady)
		if ready == nil || ready.Reason != reasonInvalidBlockedImages || ready.Status != metav1.ConditionFalse || ready.ObservedGeneration != 2 || ts.ObservedGeneration != 1 || ts.TotalImages != 1 {
			t.Fatalf("invalid rules status: %+v", ts)
		}
	}
	edit("^other")
	mustReconcile(t, m)
	if ts := targetStatus(t, c); ts.ObservedGeneration != 3 || readyReason(ts) == reasonInvalidBlockedImages {
		t.Fatalf("corrected status: %+v", ts)
	}
}
