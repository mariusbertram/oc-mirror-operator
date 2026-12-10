package manager

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/imagestate"
)

func newGraphStatusTestManager(t *testing.T, is *mirrorv1alpha1.ImageSet, mt *mirrorv1alpha1.MirrorTarget) (*MirrorManager, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = mirrorv1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(is, mt).WithStatusSubresource(is).Build()
	m := NewWithClients(c, k8sfake.NewSimpleClientset(), mt.Name, mt.Namespace, "img", "", scheme)
	m.lastDriftCheck = time.Now()
	return m, c
}

func TestUpdateImageSetStatusLocked_GenerationAndUIDGuard(t *testing.T) {
	ctx := context.Background()
	is := &mirrorv1alpha1.ImageSet{
		ObjectMeta: metav1.ObjectMeta{Name: "is", Namespace: "default", Generation: 2, UID: types.UID("uid-2")},
	}
	mt := &mirrorv1alpha1.MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.io", ImageSets: []string{"is"}},
	}
	m, c := newGraphStatusTestManager(t, is, mt)

	view := imagestate.ImageState{"reg.io/a:v1": {Source: "quay.io/a:v1", State: stateMirrored}}

	// Generation mismatch: caller holds stale gen 1 while API server has gen 2.
	staleGen := is.DeepCopy()
	staleGen.Generation = 1
	m.mu.Lock()
	ok := m.updateImageSetStatusLocked(ctx, mt, staleGen, view, true)
	m.mu.Unlock()
	if ok {
		t.Fatal("expected updateImageSetStatusLocked to fail when Generation changed")
	}

	got := &mirrorv1alpha1.ImageSet{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(is), got); err != nil {
		t.Fatal(err)
	}
	if ts := got.Status.TargetStatus("test"); ts != nil {
		t.Fatalf("expected status to remain untouched on generation mismatch, got %+v", ts)
	}

	// UID mismatch: same generation, different UID (deleted and recreated).
	staleUID := is.DeepCopy()
	staleUID.UID = types.UID("uid-1")
	m.mu.Lock()
	ok = m.updateImageSetStatusLocked(ctx, mt, staleUID, view, true)
	m.mu.Unlock()
	if ok {
		t.Fatal("expected updateImageSetStatusLocked to fail when UID changed")
	}

	// publishImageSetStatusLocked: an unpublished resolve for gen 1 must not
	// advance ObservedGeneration when publishing gen 2.
	m.mu.Lock()
	m.setUnpublishedResolveLocked("is", unpublishedResolve{generation: 1, clean: true})
	m.publishImageSetStatusLocked(ctx, mt, is.DeepCopy())
	m.mu.Unlock()

	if err := c.Get(ctx, client.ObjectKeyFromObject(is), got); err != nil {
		t.Fatal(err)
	}
	ts := got.Status.TargetStatus("test")
	if ts == nil {
		t.Fatal("expected target status to be written for matching generation/UID")
	}
	if ts.ObservedGeneration != 0 {
		t.Errorf("ObservedGeneration = %d, want 0 because unpublishedResolve was for generation 1", ts.ObservedGeneration)
	}
}

func TestUpdateImageSetStatusLocked_GraphReadyCondition(t *testing.T) {
	ctx := context.Background()
	is := &mirrorv1alpha1.ImageSet{
		ObjectMeta: metav1.ObjectMeta{Name: "is", Namespace: "default", Generation: 3, UID: types.UID("uid-3")},
		Spec:       mirrorv1alpha1.ImageSetSpec{Mirror: mirrorv1alpha1.Mirror{Platform: mirrorv1alpha1.Platform{Graph: true}}},
	}
	mt := &mirrorv1alpha1.MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.io", ImageSets: []string{"is"}},
	}
	m, c := newGraphStatusTestManager(t, is, mt)
	view := imagestate.ImageState{"reg.io/a:v1": {Source: "quay.io/a:v1", State: stateMirrored}}

	// 1. Graph enabled, annotation missing -> GraphReady=False (GraphPending).
	m.mu.Lock()
	ok := m.updateImageSetStatusLocked(ctx, mt, is.DeepCopy(), view, true)
	m.mu.Unlock()
	if !ok {
		t.Fatal("expected status update to succeed")
	}
	got := &mirrorv1alpha1.ImageSet{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(is), got); err != nil {
		t.Fatal(err)
	}
	cond := apimeta.FindStatusCondition(got.Status.TargetStatus("test").Conditions, mirrorv1alpha1.ConditionTypeGraphReady)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "GraphPending" || cond.ObservedGeneration != 3 {
		t.Fatalf("GraphReady = %+v, want False/GraphPending at gen 3", cond)
	}

	// 2. Graph annotation recorded -> GraphReady=True (GraphPublished).
	m.mu.Lock()
	m.setCatalogDigestsLocked("is", map[string]string{
		mirrorv1alpha1.GraphImageBuiltAnnotation: time.Now().UTC().Format(time.RFC3339),
	})
	ok = m.updateImageSetStatusLocked(ctx, mt, is.DeepCopy(), view, false)
	m.mu.Unlock()
	if !ok {
		t.Fatal("expected status update to succeed")
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(is), got); err != nil {
		t.Fatal(err)
	}
	cond = apimeta.FindStatusCondition(got.Status.TargetStatus("test").Conditions, mirrorv1alpha1.ConditionTypeGraphReady)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != "GraphPublished" || cond.ObservedGeneration != 3 {
		t.Fatalf("GraphReady = %+v, want True/GraphPublished at gen 3", cond)
	}

	// 3. Platform.Graph disabled -> GraphReady condition removed.
	got.Spec.Mirror.Platform.Graph = false
	got.Generation = 4
	if err := c.Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	ok = m.updateImageSetStatusLocked(ctx, mt, got.DeepCopy(), view, true)
	m.mu.Unlock()
	if !ok {
		t.Fatal("expected status update to succeed")
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(is), got); err != nil {
		t.Fatal(err)
	}
	if cond := apimeta.FindStatusCondition(got.Status.TargetStatus("test").Conditions, mirrorv1alpha1.ConditionTypeGraphReady); cond != nil {
		t.Fatalf("expected GraphReady to be removed when platform.graph is false, got %+v", cond)
	}
}

func TestResolveGraphImage_BacksOffOnPersistentFailure(t *testing.T) {
	ctx := context.Background()
	is := &mirrorv1alpha1.ImageSet{
		ObjectMeta: metav1.ObjectMeta{Name: "is", Namespace: "default"},
		Spec:       mirrorv1alpha1.ImageSetSpec{Mirror: mirrorv1alpha1.Mirror{Platform: mirrorv1alpha1.Platform{Graph: true}}},
	}
	mt := &mirrorv1alpha1.MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.io"},
	}
	m := NewWithClients(nil, nil, "test", "default", "img", "", runtime.NewScheme())

	var calls atomic.Int32
	var shouldFail atomic.Bool
	shouldFail.Store(true)
	m.buildGraphImage = func(_ context.Context, _ *mirrorv1alpha1.MirrorTarget) (string, error) {
		calls.Add(1)
		if shouldFail.Load() {
			return "", errors.New("cincinnati unreachable")
		}
		return "sha256:graphdigest", nil
	}

	annotations := map[string]string{}
	before := time.Now()
	if m.resolveGraphImage(ctx, is, mt, annotations, false) {
		t.Fatal("expected first attempt to fail")
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}
	if !m.inGraphBackoff("is", before) {
		t.Fatal("expected ImageSet to be in graph retry backoff after failure")
	}

	// Second call within backoff must not call buildGraphImage.
	if m.resolveGraphImage(ctx, is, mt, annotations, false) {
		t.Fatal("expected call during backoff to return false")
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1 (must skip during backoff)", calls.Load())
	}

	// Explicit recollect bypasses backoff.
	if m.resolveGraphImage(ctx, is, mt, annotations, true) {
		t.Fatal("expected recollect attempt to fail while shouldFail=true")
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2 (recollect must bypass backoff)", calls.Load())
	}

	// Expire backoff and allow build to succeed.
	m.graphMu.Lock()
	st := m.graphRetries["is"]
	st.nextRetryAt = time.Now().Add(-time.Second)
	m.graphRetries["is"] = st
	m.graphMu.Unlock()
	shouldFail.Store(false)

	if !m.resolveGraphImage(ctx, is, mt, annotations, false) {
		t.Fatal("expected retry after backoff to succeed")
	}
	if calls.Load() != 3 {
		t.Fatalf("calls = %d, want 3", calls.Load())
	}
	if annotations[mirrorv1alpha1.GraphImageBuiltAnnotation] == "" {
		t.Fatal("expected GraphImageBuiltAnnotation to be set on success")
	}
	if m.inGraphBackoff("is", time.Now()) {
		t.Fatal("expected backoff state to be cleared after success")
	}
}

func TestReconcile_RetriesOnlyGraphBuildAfterBackoff(t *testing.T) {
	ctx := context.Background()
	is := &mirrorv1alpha1.ImageSet{
		ObjectMeta: metav1.ObjectMeta{Name: "is", Namespace: "default", Generation: 1, UID: types.UID("uid-1")},
		Spec: mirrorv1alpha1.ImageSetSpec{
			Mirror: mirrorv1alpha1.Mirror{
				Platform:         mirrorv1alpha1.Platform{Graph: true},
				AdditionalImages: []mirrorv1alpha1.AdditionalImage{{Name: "quay.io/org/app:v1"}},
			},
		},
	}
	mt := &mirrorv1alpha1.MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec: mirrorv1alpha1.MirrorTargetSpec{
			Registry:     "reg.io",
			ImageSets:    []string{"is"},
			PollInterval: &metav1.Duration{Duration: 0}, // polling disabled
		},
	}
	m, c := newGraphStatusTestManager(t, is, mt)

	var graphCalls atomic.Int32
	var graphFail atomic.Bool
	graphFail.Store(true)
	m.buildGraphImage = func(_ context.Context, _ *mirrorv1alpha1.MirrorTarget) (string, error) {
		graphCalls.Add(1)
		if graphFail.Load() {
			return "", errors.New("registry unavailable")
		}
		return "sha256:graphok", nil
	}

	// Tick 1: initial resolve collects image cleanly, graph build fails and enters backoff.
	if err := m.reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if graphCalls.Load() != 1 {
		t.Fatalf("tick 1 graphCalls = %d, want 1", graphCalls.Load())
	}

	got := &mirrorv1alpha1.ImageSet{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(is), got); err != nil {
		t.Fatal(err)
	}
	ts := got.Status.TargetStatus("test")
	if ts == nil || ts.ObservedGeneration != 1 || ts.LastSuccessfulPollTime == nil {
		t.Fatalf("tick 1 status = %+v, want ObservedGeneration=1 and LastSuccessfulPollTime set", ts)
	}
	cond := apimeta.FindStatusCondition(ts.Conditions, mirrorv1alpha1.ConditionTypeGraphReady)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "GraphPending" {
		t.Fatalf("tick 1 GraphReady = %+v, want False/GraphPending", cond)
	}

	// Verify shouldResolve is false even though GraphImageBuiltAnnotation is missing
	// (no full release/catalog re-resolution on every tick).
	m.mu.Lock()
	view := m.filterByImageSetLocked("is")
	targetView := m.targetViewLocked(got)
	m.mu.Unlock()
	if shouldResolve(targetView, mt, view) {
		t.Fatal("shouldResolve must be false when only graph build is missing")
	}

	// Tick 2 (within backoff): graph build must not run.
	if err := m.reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if graphCalls.Load() != 1 {
		t.Fatalf("tick 2 graphCalls = %d, want 1 (still in backoff)", graphCalls.Load())
	}

	// Expire backoff and allow graph build to succeed on Tick 3 (graph-only retry).
	m.graphMu.Lock()
	st := m.graphRetries["is"]
	st.nextRetryAt = time.Now().Add(-time.Second)
	m.graphRetries["is"] = st
	m.graphMu.Unlock()
	graphFail.Store(false)

	if err := m.reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if graphCalls.Load() != 2 {
		t.Fatalf("tick 3 graphCalls = %d, want 2", graphCalls.Load())
	}

	if err := c.Get(ctx, client.ObjectKeyFromObject(is), got); err != nil {
		t.Fatal(err)
	}
	cond = apimeta.FindStatusCondition(got.Status.TargetStatus("test").Conditions, mirrorv1alpha1.ConditionTypeGraphReady)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != "GraphPublished" {
		t.Fatalf("tick 3 GraphReady = %+v, want True/GraphPublished", cond)
	}
	_, digests, err := imagestate.LoadWithCatalogDigests(ctx, c, "default", "test", "is")
	if err != nil {
		t.Fatal(err)
	}
	if digests[mirrorv1alpha1.GraphImageBuiltAnnotation] == "" {
		t.Fatalf("expected GraphImageBuiltAnnotation to be persisted in state ConfigMap, got %v", digests)
	}
}
