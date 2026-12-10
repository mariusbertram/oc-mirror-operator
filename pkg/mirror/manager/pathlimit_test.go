package manager

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/imagestate"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/resources"
)

func newPathLimitTestManager(t *testing.T, mt *mirrorv1alpha1.MirrorTarget, isList ...*mirrorv1alpha1.ImageSet) (*MirrorManager, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := mirrorv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("corev1 AddToScheme: %v", err)
	}
	objs := make([]client.Object, 0, 1+len(isList))
	objs = append(objs, mt)
	for _, is := range isList {
		objs = append(objs, is)
	}
	fc := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&mirrorv1alpha1.ImageSet{}, &mirrorv1alpha1.MirrorTarget{}).
		WithObjects(objs...).
		Build()
	m := NewWithClients(fc, k8sfake.NewClientset(), mt.Name, mt.Namespace, "worker:test", "", scheme)
	m.lastDriftCheck = time.Now()
	return m, fc
}

func TestShouldResolve_MaxNestedPathsChanged(t *testing.T) {
	now := metav1.Now()
	baseIS := func(resolvedDepth string) *mirrorv1alpha1.ImageSet {
		ann := map[string]string{}
		if resolvedDepth != "" {
			ann[mirrorv1alpha1.ResolvedMaxNestedPathsAnnotation] = resolvedDepth
		}
		return &mirrorv1alpha1.ImageSet{
			ObjectMeta: metav1.ObjectMeta{Name: "is", Generation: 1, Annotations: ann},
			Status:     mirrorv1alpha1.ImageSetStatus{ObservedGeneration: 1, LastSuccessfulPollTime: &now},
		}
	}

	mt := func(depth int) *mirrorv1alpha1.MirrorTarget {
		return &mirrorv1alpha1.MirrorTarget{
			Spec: mirrorv1alpha1.MirrorTargetSpec{
				Registry:       "reg.io/mirror",
				MaxNestedPaths: depth,
				PollInterval:   &metav1.Duration{Duration: 0},
			},
		}
	}

	unconstrainedState := imagestate.ImageState{
		"reg.io/mirror/quay.io/org/app:v1": {State: stateMirrored, Origin: imagestate.OriginAdditional},
	}
	collapsedState := imagestate.ImageState{
		"reg.io/mirror/quay.io-org-app:v1": {State: stateMirrored, Origin: imagestate.OriginAdditional},
	}

	if shouldResolve(baseIS(""), mt(0), unconstrainedState) {
		t.Error("matching unset policy must not trigger re-resolve")
	}
	if !shouldResolve(baseIS(""), mt(2), unconstrainedState) {
		t.Error("enabling maxNestedPaths=2 must trigger re-resolve")
	}
	if shouldResolve(baseIS("2"), mt(2), collapsedState) {
		t.Error("matching maxNestedPaths=2 must not trigger re-resolve")
	}
	if !shouldResolve(baseIS("2"), mt(0), collapsedState) {
		t.Error("disabling maxNestedPaths (2 -> 0) must trigger re-resolve")
	}
	if !shouldResolve(baseIS("2"), mt(3), collapsedState) {
		t.Error("changing maxNestedPaths (2 -> 3) must trigger re-resolve")
	}
}

func TestManagerReconcile_InvalidRegistryPrefixDepth(t *testing.T) {
	ctx := context.Background()
	mt := &mirrorv1alpha1.MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "mt", Namespace: "ns"},
		Spec: mirrorv1alpha1.MirrorTargetSpec{
			Registry:       "reg.io/org/team",
			MaxNestedPaths: 2,
			ImageSets:      []string{"is-a"},
		},
	}
	is := &mirrorv1alpha1.ImageSet{
		ObjectMeta: metav1.ObjectMeta{Name: "is-a", Namespace: "ns", Generation: 1},
		Spec: mirrorv1alpha1.ImageSetSpec{
			Mirror: mirrorv1alpha1.Mirror{
				AdditionalImages: []mirrorv1alpha1.AdditionalImage{{Name: "quay.io/foo/bar:v1"}},
			},
		},
	}
	m, fc := newPathLimitTestManager(t, mt, is)
	if err := m.reconcile(ctx); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(m.imageState) != 0 {
		t.Fatalf("expected 0 queued images, got %d", len(m.imageState))
	}
	got := &mirrorv1alpha1.ImageSet{}
	if err := fc.Get(ctx, client.ObjectKeyFromObject(is), got); err != nil {
		t.Fatal(err)
	}
	ts := got.Status.TargetStatus("mt")
	if ts == nil {
		t.Fatal("missing target status")
	}
	cond := apimeta.FindStatusCondition(ts.Conditions, conditionReady)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != reasonInvalidPathPolicy {
		t.Fatalf("Ready condition = %+v, want False/%s", cond, reasonInvalidPathPolicy)
	}
}

func TestManagerReconcile_IncompatibleTargetRepoOverride(t *testing.T) {
	ctx := context.Background()
	mt := &mirrorv1alpha1.MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "mt", Namespace: "ns"},
		Spec: mirrorv1alpha1.MirrorTargetSpec{
			Registry:       "reg.io/mirror",
			MaxNestedPaths: 2,
			ImageSets:      []string{"is-a"},
		},
	}
	is := &mirrorv1alpha1.ImageSet{
		ObjectMeta: metav1.ObjectMeta{Name: "is-a", Namespace: "ns", Generation: 1},
		Spec: mirrorv1alpha1.ImageSetSpec{
			Mirror: mirrorv1alpha1.Mirror{
				AdditionalImages: []mirrorv1alpha1.AdditionalImage{
					{Name: "quay.io/foo/bar:v1", TargetRepo: "nested/override", TargetTag: "v1"},
				},
			},
		},
	}
	m, fc := newPathLimitTestManager(t, mt, is)
	if err := m.reconcile(ctx); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(m.imageState) != 0 {
		t.Fatalf("expected 0 queued images, got %d", len(m.imageState))
	}
	got := &mirrorv1alpha1.ImageSet{}
	if err := fc.Get(ctx, client.ObjectKeyFromObject(is), got); err != nil {
		t.Fatal(err)
	}
	cond := apimeta.FindStatusCondition(got.Status.TargetStatus("mt").Conditions, conditionReady)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != reasonIncompatiblePathOverride {
		t.Fatalf("Ready condition = %+v, want False/%s", cond, reasonIncompatiblePathOverride)
	}
}

func TestManagerReconcile_CollapsedCollisionSingleImageSet(t *testing.T) {
	ctx := context.Background()
	mt := &mirrorv1alpha1.MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "mt", Namespace: "ns"},
		Spec: mirrorv1alpha1.MirrorTargetSpec{
			Registry:       "reg.io/mirror",
			MaxNestedPaths: 2,
			ImageSets:      []string{"is-a"},
		},
	}
	is := &mirrorv1alpha1.ImageSet{
		ObjectMeta: metav1.ObjectMeta{Name: "is-a", Namespace: "ns", Generation: 1},
		Spec: mirrorv1alpha1.ImageSetSpec{
			Mirror: mirrorv1alpha1.Mirror{
				AdditionalImages: []mirrorv1alpha1.AdditionalImage{
					{Name: "quay.io/a/b/c:v1"},
					{Name: "quay.io/a/b-c:v1"},
				},
			},
		},
	}
	m, fc := newPathLimitTestManager(t, mt, is)
	if err := m.reconcile(ctx); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(m.imageState) != 0 {
		t.Fatalf("expected 0 queued images on collision, got %d", len(m.imageState))
	}
	got := &mirrorv1alpha1.ImageSet{}
	if err := fc.Get(ctx, client.ObjectKeyFromObject(is), got); err != nil {
		t.Fatal(err)
	}
	cond := apimeta.FindStatusCondition(got.Status.TargetStatus("mt").Conditions, conditionReady)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != reasonPathCollision {
		t.Fatalf("Ready condition = %+v, want False/%s", cond, reasonPathCollision)
	}
}

func TestManagerReconcile_CrossImageSetPathCollision(t *testing.T) {
	ctx := context.Background()
	mt := &mirrorv1alpha1.MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "mt", Namespace: "ns"},
		Spec: mirrorv1alpha1.MirrorTargetSpec{
			Registry:       "reg.io/mirror",
			MaxNestedPaths: 2,
			ImageSets:      []string{"is-a", "is-b"},
		},
	}
	isA := &mirrorv1alpha1.ImageSet{
		ObjectMeta: metav1.ObjectMeta{Name: "is-a", Namespace: "ns", Generation: 1},
		Spec: mirrorv1alpha1.ImageSetSpec{
			Mirror: mirrorv1alpha1.Mirror{
				AdditionalImages: []mirrorv1alpha1.AdditionalImage{{Name: "quay.io/a/b/c:v1"}},
			},
		},
	}
	isB := &mirrorv1alpha1.ImageSet{
		ObjectMeta: metav1.ObjectMeta{Name: "is-b", Namespace: "ns", Generation: 1},
		Spec: mirrorv1alpha1.ImageSetSpec{
			Mirror: mirrorv1alpha1.Mirror{
				AdditionalImages: []mirrorv1alpha1.AdditionalImage{{Name: "quay.io/a/b-c:v2"}},
			},
		},
	}
	m, fc := newPathLimitTestManager(t, mt, isA, isB)
	if err := m.reconcile(ctx); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	const destA = "reg.io/mirror/quay.io-a-b-c:v1"
	const destB = "reg.io/mirror/quay.io-a-b-c:v2"
	if _, ok := m.imageState[destA]; !ok {
		t.Fatalf("expected first ImageSet's destination %q to be committed", destA)
	}
	if _, ok := m.imageState[destB]; ok {
		t.Fatalf("colliding second ImageSet's destination %q must NOT be committed", destB)
	}

	gotB := &mirrorv1alpha1.ImageSet{}
	if err := fc.Get(ctx, client.ObjectKeyFromObject(isB), gotB); err != nil {
		t.Fatal(err)
	}
	cond := apimeta.FindStatusCondition(gotB.Status.TargetStatus("mt").Conditions, conditionReady)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != reasonPathCollision {
		t.Fatalf("is-b Ready condition = %+v, want False/%s", cond, reasonPathCollision)
	}
}

func TestManagerReconcile_ChangingMaxNestedPathsReResolves(t *testing.T) {
	ctx := context.Background()
	mt := &mirrorv1alpha1.MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "mt", Namespace: "ns"},
		Spec: mirrorv1alpha1.MirrorTargetSpec{
			Registry:       "reg.io/mirror",
			MaxNestedPaths: 0,
			PollInterval:   &metav1.Duration{Duration: 0},
			ImageSets:      []string{"is-a"},
		},
	}
	is := &mirrorv1alpha1.ImageSet{
		ObjectMeta: metav1.ObjectMeta{Name: "is-a", Namespace: "ns", Generation: 1},
		Spec: mirrorv1alpha1.ImageSetSpec{
			Mirror: mirrorv1alpha1.Mirror{
				AdditionalImages: []mirrorv1alpha1.AdditionalImage{{Name: "quay.io/org/sub/app:v1"}},
			},
		},
	}
	m, fc := newPathLimitTestManager(t, mt, is)
	if err := m.reconcile(ctx); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	const deepDest = "reg.io/mirror/quay.io/org/sub/app:v1"
	const collapsedDest = "reg.io/mirror/quay.io-org-sub-app:v1"
	if _, ok := m.imageState[deepDest]; !ok {
		t.Fatalf("expected unconstrained destination %q, got %v", deepDest, m.imageState)
	}

	if err := fc.Get(ctx, client.ObjectKeyFromObject(mt), mt); err != nil {
		t.Fatal(err)
	}
	mt.Spec.MaxNestedPaths = 2
	if err := fc.Update(ctx, mt); err != nil {
		t.Fatal(err)
	}
	if err := m.reconcile(ctx); err != nil {
		t.Fatalf("reconcile after maxNestedPaths=2: %v", err)
	}
	if _, ok := m.imageState[collapsedDest]; !ok {
		t.Fatalf("expected collapsed destination %q, got %v", collapsedDest, m.imageState)
	}
	if _, ok := m.imageState[deepDest]; ok {
		t.Fatalf("old unconstrained destination %q should have been replaced", deepDest)
	}
	if got := m.catalogDigests["is-a"][mirrorv1alpha1.ResolvedMaxNestedPathsAnnotation]; got != "2" {
		t.Errorf("resolved-max-nested-paths marker = %q, want 2", got)
	}
	if m.triggers["is-a"].recollectHonored == "" {
		t.Error("expected recollectHonored marker to trigger catalog rebuild after maxNestedPaths change")
	}
}

func TestManagerSaveGlobalResources_MaxNestedPaths(t *testing.T) {
	ctx := context.Background()
	mt := &mirrorv1alpha1.MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "mt", Namespace: "ns"},
		Spec: mirrorv1alpha1.MirrorTargetSpec{
			Registry:       "reg.io/mirror",
			MaxNestedPaths: 2,
			ImageSets:      []string{"is-a"},
		},
	}
	is := &mirrorv1alpha1.ImageSet{
		ObjectMeta: metav1.ObjectMeta{Name: "is-a", Namespace: "ns", Generation: 1},
		Spec: mirrorv1alpha1.ImageSetSpec{
			Mirror: mirrorv1alpha1.Mirror{
				Platform: mirrorv1alpha1.Platform{Graph: true},
				Operators: []mirrorv1alpha1.Operator{
					{Catalog: "registry.redhat.io/redhat/redhat-operator-index:v4.16"},
				},
			},
		},
	}
	m, fc := newPathLimitTestManager(t, mt, is)
	m.imageState = imagestate.ImageState{
		"reg.io/mirror/openshift-release-images:4.16.20-x86_64": {
			Source: "quay.io/openshift-release-dev/ocp-release@sha256:1111",
			State:  stateMirrored,
			Origin: imagestate.OriginRelease,
		},
		"reg.io/mirror/openshift4-ose-web-terminal-bundle:sha256-2222": {
			Source:  "registry.redhat.io/openshift4/ose-web-terminal-bundle@sha256:2222",
			State:   stateMirrored,
			Origin:  imagestate.OriginOperator,
			Catalog: "registry.redhat.io/redhat/redhat-operator-index:v4.16",
		},
	}
	m.catalogDigests = map[string]map[string]string{
		"is-a": {
			mirrorv1alpha1.GraphImageBuiltAnnotation: time.Now().UTC().Format(time.RFC3339),
		},
	}

	isList := &mirrorv1alpha1.ImageSetList{Items: []mirrorv1alpha1.ImageSet{*is}}
	if err := m.saveGlobalResources(ctx, mt, isList); err != nil {
		t.Fatalf("saveGlobalResources: %v", err)
	}

	cm := &corev1.ConfigMap{}
	if err := fc.Get(ctx, client.ObjectKey{Name: "oc-mirror-mt-resources", Namespace: "ns"}, cm); err != nil {
		t.Fatalf("get resources ConfigMap: %v", err)
	}
	if !strings.Contains(cm.Data["idms.yaml"], "reg.io/mirror/openshift-release-images") {
		t.Errorf("idms.yaml missing collapsed release repo:\n%s", cm.Data["idms.yaml"])
	}
	if !strings.Contains(cm.Data["idms.yaml"], "reg.io/mirror/openshift4-ose-web-terminal-bundle") {
		t.Errorf("idms.yaml missing collapsed operator repo:\n%s", cm.Data["idms.yaml"])
	}
	csKey := "catalogsource-redhat-operator-index-v4.16.yaml"
	if !strings.Contains(cm.Data[csKey], "reg.io/mirror/redhat-redhat-operator-index:v4.16") {
		t.Errorf("%s missing collapsed catalog target:\n%s", csKey, cm.Data[csKey])
	}
	usYAML := cm.Data[resources.UpdateServiceResourceKey]
	if !strings.Contains(usYAML, "releases: reg.io/mirror/openshift-release-images") ||
		!strings.Contains(usYAML, "graphDataImage: reg.io/mirror/openshift-graph-image:latest") {
		t.Errorf("update-service.yaml missing collapsed paths:\n%s", usYAML)
	}
}
