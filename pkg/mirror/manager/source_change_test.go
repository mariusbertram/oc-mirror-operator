package manager

import (
	"context"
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
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/imagestate"
)

// Regression tests for #298: an additional image re-pinned from digest A to
// digest B behind a fixed targetRepo/targetTag keeps its destination, but
// the destination must be mirrored again.

var (
	sourceA     = "quay.io/org/example@sha256:" + strings.Repeat("a", 64)
	sourceB     = "quay.io/org/example@sha256:" + strings.Repeat("b", 64)
	stableDest  = "reg.io/apps/example:stable"
	retryLater  = metav1.NewTime(time.Now().Add(time.Hour))
	mirroredOfA = func() *imagestate.ImageEntry {
		return &imagestate.ImageEntry{
			Source: sourceA, State: stateMirrored, Origin: imagestate.OriginAdditional,
			RetryCount: 2, LastError: "old", SignatureVerified: true, SourceDigest: "sha256:" + strings.Repeat("a", 64),
			Architectures: []string{"amd64"}, ArchRetryCount: 1, ArchNextRetryAt: &retryLater,
		}
	}
)

func TestMergeIntoStateWithSig_SourceChange(t *testing.T) {
	for _, tt := range []struct {
		name      string
		source    string
		wantState string
	}{
		{"unchanged source keeps its progress", sourceA, stateMirrored},
		{"changed source starts over", sourceB, statePending},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dst := imagestate.ImageState{}
			mergeIntoStateWithSig(dst, []mirror.TargetImage{{Source: tt.source, Destination: stableDest}},
				imagestate.OriginAdditional, "", "additional", imagestate.ImageState{stableDest: mirroredOfA()})
			if e := dst[stableDest]; e == nil || e.State != tt.wantState || e.Source != tt.source {
				t.Fatalf("entry = %+v, want %s with source %s", e, tt.wantState, tt.source)
			}
		})
	}
}

func TestMergeWorkerUpdates_IgnoresResultsForReplacedSource(t *testing.T) {
	resolved := imagestate.ImageState{stableDest: {Source: sourceB, State: statePending, Origin: imagestate.OriginAdditional}}
	got := mergeWorkerUpdates(resolved, imagestate.ImageState{stableDest: mirroredOfA()})
	if e := got[stableDest]; e.State != statePending || e.RetryCount != 0 {
		t.Fatalf("entry = %+v, a result for the old source must not apply", e)
	}

	resolved = imagestate.ImageState{stableDest: {Source: sourceA, State: statePending, Origin: imagestate.OriginAdditional}}
	if e := mergeWorkerUpdates(resolved, imagestate.ImageState{stableDest: mirroredOfA()})[stableDest]; e.State != stateMirrored {
		t.Fatalf("entry = %+v, a result for the same source must apply", e)
	}
}

func TestMergeResolvedIntoConsolidated_SourceChangeResetsLifecycle(t *testing.T) {
	state := imagestate.ImageState{stableDest: mirroredOfA()}
	owners := map[string][]string{stableDest: {"is"}}
	_ = mergeResolvedIntoConsolidated(state, owners, imagestate.ImageState{
		stableDest: {Source: sourceB, State: statePending, Origin: imagestate.OriginAdditional},
	}, "is")
	e := state[stableDest]
	if e.Source != sourceB || e.State != statePending || e.RetryCount != 0 || e.LastError != "" ||
		e.SignatureVerified || e.SourceDigest != "" || e.Architectures != nil || e.ArchRetryCount != 0 || e.ArchNextRetryAt != nil {
		t.Fatalf("entry = %+v, want a fresh Pending entry for the new source", e)
	}

	// Same source: progress is kept.
	state = imagestate.ImageState{stableDest: mirroredOfA()}
	_ = mergeResolvedIntoConsolidated(state, owners, imagestate.ImageState{
		stableDest: {Source: sourceA, State: statePending, Origin: imagestate.OriginAdditional},
	}, "is")
	if e := state[stableDest]; e.State != stateMirrored || !e.SignatureVerified || e.SourceDigest == "" {
		t.Fatalf("entry = %+v, want its progress kept", e)
	}
}

func TestSourceReplaced(t *testing.T) {
	digest := "@sha256:" + strings.Repeat("d", 64)
	entry := func(src string) *imagestate.ImageEntry { return &imagestate.ImageEntry{Source: src} }
	for _, tt := range []struct {
		name       string
		prev, next *imagestate.ImageEntry
		want       bool
	}{
		{"same reference", entry(sourceA), entry(sourceA), false},
		{"other digest", entry(sourceA), entry(sourceB), true},
		{"same digest, other spelling", entry("quay.io/org/img:v1" + digest), entry("quay.io/org/img" + digest), false},
		{"other tag", entry("quay.io/org/img:v1"), entry("quay.io/org/img:v2"), true},
		{"tag replaced by a digest", entry("quay.io/org/img:v1"), entry("quay.io/org/img" + digest), true},
		{"source not recorded", entry(""), entry(sourceB), false},
		{"no previous entry", nil, entry(sourceB), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := sourceReplaced(tt.prev, tt.next); got != tt.want {
				t.Errorf("sourceReplaced() = %v, want %v", got, tt.want)
			}
		})
	}
}

// ImageSets that disagree about a shared destination do not restart its copy
// on each other's resolves.
func TestMergeResolvedIntoConsolidated_SharedSourceChangeKeepsProgress(t *testing.T) {
	state := imagestate.ImageState{stableDest: mirroredOfA()}
	owners := map[string][]string{stableDest: {"other-is", "is"}}
	_ = mergeResolvedIntoConsolidated(state, owners, imagestate.ImageState{
		stableDest: {Source: sourceB, State: statePending, Origin: imagestate.OriginAdditional},
	}, "is")
	if e := state[stableDest]; e.State != stateMirrored {
		t.Fatalf("entry = %+v, want its progress kept", e)
	}
}

func TestResetLifecycle_DefaultsToPending(t *testing.T) {
	e := mirroredOfA()
	e.PermanentlyFailed = true
	e.NextRetryAt = &retryLater
	resetLifecycle(e, "")
	if e.State != statePending || e.PermanentlyFailed || e.NextRetryAt != nil {
		t.Fatalf("entry = %+v", e)
	}
}

// A result for the previous copy that arrives after the destination got its
// new source must not mark the replacement as mirrored.
func TestApplyStatus_LateResultForReplacedSource(t *testing.T) {
	newManager := func() *MirrorManager {
		m := NewWithClients(nil, nil, "test", "default", "img", "", runtime.NewScheme())
		m.imageState = imagestate.ImageState{stableDest: {Source: sourceB, State: statePending, Origin: imagestate.OriginAdditional}}
		m.owners = map[string][]string{stableDest: {"is"}}
		m.inProgress = map[string]string{stableDest: "worker-1"}
		return m
	}

	m := newManager()
	m.applyStatusLocked(WorkerStatusRequest{Destination: stableDest, Source: sourceA, Digest: "sha256:aaa"})
	if e := m.imageState[stableDest]; e.State != statePending || m.mirrored[stableDest] {
		t.Fatalf("entry = %+v mirrored=%v, a late result for source A must be ignored", e, m.mirrored[stableDest])
	}
	if _, busy := m.inProgress[stableDest]; busy {
		t.Error("the destination must be free for the copy of the new source")
	}
	m.applyStatusLocked(WorkerStatusRequest{Destination: stableDest, Source: sourceA, Error: "boom"})
	if e := m.imageState[stableDest]; e.State != statePending || e.LastError != "" {
		t.Fatalf("entry = %+v, a late failure for source A must be ignored too", e)
	}

	for name, src := range map[string]string{"result for the current source": sourceB, "result without a source (older worker)": ""} {
		t.Run(name, func(t *testing.T) {
			m := newManager()
			m.applyStatusLocked(WorkerStatusRequest{Destination: stableDest, Source: src, Digest: "sha256:bbb"})
			if e := m.imageState[stableDest]; e.State != stateMirrored {
				t.Fatalf("entry = %+v, want Mirrored", e)
			}
		})
	}
}

// End to end: a running manager has the destination Mirrored for digest A;
// the ImageSet is re-pinned to digest B; the next reconcile queues it again.
func TestReconcile_RepinnedAdditionalImageIsRequeued(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = mirrorv1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	ctx := context.Background()

	image := func(src string) []mirrorv1alpha1.AdditionalImage {
		return []mirrorv1alpha1.AdditionalImage{{Name: src, TargetRepo: "apps/example", TargetTag: "stable"}}
	}
	is := &mirrorv1alpha1.ImageSet{
		ObjectMeta: metav1.ObjectMeta{Name: "is", Namespace: "default", Generation: 1},
		Spec:       mirrorv1alpha1.ImageSetSpec{Mirror: mirrorv1alpha1.Mirror{AdditionalImages: image(sourceA)}},
	}
	mt := &mirrorv1alpha1.MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec: mirrorv1alpha1.MirrorTargetSpec{
			Registry: "reg.io", ImageSets: []string{"is"}, PollInterval: &metav1.Duration{Duration: 0},
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(is, mt).WithStatusSubresource(is).Build()
	m := NewWithClients(c, k8sfake.NewSimpleClientset(), "test", "default", "img", "", scheme)
	m.lastDriftCheck = time.Now()
	if err := m.reconcile(ctx); err != nil {
		t.Fatal(err)
	}

	// The worker mirrors digest A.
	m.mu.Lock()
	if _, ok := m.imageState[stableDest]; !ok {
		m.mu.Unlock()
		t.Fatalf("state = %v, want %s", m.imageState, stableDest)
	}
	m.applyStatusLocked(WorkerStatusRequest{Destination: stableDest, Source: sourceA, Digest: "sha256:aaa"})
	m.mu.Unlock()
	if err := m.reconcile(ctx); err != nil {
		t.Fatal(err)
	}

	// The ImageSet is re-pinned to digest B.
	if err := c.Get(ctx, client.ObjectKeyFromObject(is), is); err != nil {
		t.Fatal(err)
	}
	is.Spec.Mirror.AdditionalImages = image(sourceB)
	is.Generation = 2
	if err := c.Update(ctx, is); err != nil {
		t.Fatal(err)
	}
	if err := m.reconcile(ctx); err != nil {
		t.Fatal(err)
	}

	m.mu.Lock()
	e := m.imageState[stableDest]
	mirroredFlag := m.mirrored[stableDest]
	m.mu.Unlock()
	if e == nil || e.Source != sourceB || e.State == stateMirrored || mirroredFlag {
		t.Fatalf("entry = %+v mirrored=%v, want digest B queued again", e, mirroredFlag)
	}
	saved, err := imagestate.Load(ctx, c, "default", "test", "is")
	if err != nil {
		t.Fatal(err)
	}
	if s := saved[stableDest]; s == nil || s.Source != sourceB || s.State == stateMirrored {
		t.Fatalf("saved entry = %+v, want digest B not mirrored yet", s)
	}
}
