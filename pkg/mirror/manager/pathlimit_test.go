package manager

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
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

func TestManagerReconcile_CrossImageSetCollisionClearsOnDetach(t *testing.T) {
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
		t.Fatalf("initial reconcile: %v", err)
	}

	gotB := &mirrorv1alpha1.ImageSet{}
	if err := fc.Get(ctx, client.ObjectKeyFromObject(isB), gotB); err != nil {
		t.Fatal(err)
	}
	cond := apimeta.FindStatusCondition(gotB.Status.TargetStatus("mt").Conditions, conditionReady)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != reasonPathCollision {
		t.Fatalf("is-b Ready condition = %+v, want False/%s", cond, reasonPathCollision)
	}

	if _, cached := m.pathPolicyFailures["is-b"]; !cached {
		t.Fatal("a collision must be remembered instead of re-resolving upstream every tick")
	}

	// Detach is-a from the MirrorTarget; is-b must clear PathCollision on the
	// next reconcile without any spec change on is-b itself.
	if err := fc.Get(ctx, client.ObjectKeyFromObject(mt), mt); err != nil {
		t.Fatal(err)
	}
	mt.Spec.ImageSets = []string{"is-b"}
	if err := fc.Update(ctx, mt); err != nil {
		t.Fatal(err)
	}
	if err := m.reconcile(ctx); err != nil {
		t.Fatalf("reconcile after detaching is-a: %v", err)
	}

	const destB = "reg.io/mirror/quay.io-a-b-c:v2"
	if _, ok := m.imageState[destB]; !ok {
		t.Fatalf("expected is-b destination %q to be committed after detaching is-a", destB)
	}
	if err := fc.Get(ctx, client.ObjectKeyFromObject(isB), gotB); err != nil {
		t.Fatal(err)
	}
	cond = apimeta.FindStatusCondition(gotB.Status.TargetStatus("mt").Conditions, conditionReady)
	if cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("is-b Ready condition after detaching is-a = %+v, want True", cond)
	}
}

func buildPathLimitTestHelmArchive(t *testing.T, image string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	files := map[string]string{
		"mychart/Chart.yaml":            "apiVersion: v2\nname: mychart\nversion: 1.0.0\n",
		"mychart/templates/deploy.yaml": "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: app\nspec:\n  template:\n    spec:\n      containers:\n        - name: app\n          image: " + image + "\n",
	}
	for name, content := range files {
		hdr := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     name,
			Size:     int64(len(content)),
			Mode:     0644,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("tar header %s: %v", name, err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatalf("tar write %s: %v", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func TestManagerReconcile_TransientHelmFailureAfterMaxNestedPathsRecovers(t *testing.T) {
	ctx := context.Background()
	archive := buildPathLimitTestHelmArchive(t, "quay.io/org/sub/app:v1")

	var unavailable atomic.Bool
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if unavailable.Load() {
			http.Error(w, "upstream unavailable", http.StatusServiceUnavailable)
			return
		}
		switch r.URL.Path {
		case "/index.yaml":
			w.Header().Set("Content-Type", "application/x-yaml")
			_, _ = w.Write([]byte("apiVersion: v1\nentries:\n  mychart:\n    - name: mychart\n      version: 1.0.0\n      urls:\n        - " + srv.URL + "/mychart-1.0.0.tgz\n"))
		case "/mychart-1.0.0.tgz":
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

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
				AdditionalImages: []mirrorv1alpha1.AdditionalImage{{Name: "quay.io/keep/app:v1"}},
				Helm: mirrorv1alpha1.Helm{
					Repositories: []mirrorv1alpha1.Repository{{
						Name: "myrepo",
						URL:  srv.URL,
						Charts: []mirrorv1alpha1.Chart{{
							Name:    "mychart",
							Version: "1.0.0",
						}},
					}},
				},
			},
		},
	}
	m, fc := newPathLimitTestManager(t, mt, is)

	// 1. Initial resolve with maxNestedPaths=0 produces deep Helm destinations.
	if err := m.reconcile(ctx); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	const deepHelmImg = "reg.io/mirror/quay.io/org/sub/app:v1"
	const deepHelmChart = "reg.io/mirror/charts/myrepo/mychart:1.0.0"
	if _, ok := m.imageState[deepHelmImg]; !ok {
		t.Fatalf("expected initial deep helm image %q, got %v", deepHelmImg, m.imageState)
	}
	if _, ok := m.imageState[deepHelmChart]; !ok {
		t.Fatalf("expected initial deep helm chart %q, got %v", deepHelmChart, m.imageState)
	}

	// 2. Tighten maxNestedPaths=2 while the Helm repository is transiently down.
	unavailable.Store(true)
	if err := fc.Get(ctx, client.ObjectKeyFromObject(mt), mt); err != nil {
		t.Fatal(err)
	}
	mt.Spec.MaxNestedPaths = 2
	if err := fc.Update(ctx, mt); err != nil {
		t.Fatal(err)
	}
	if err := m.reconcile(ctx); err != nil {
		t.Fatalf("reconcile during transient outage: %v", err)
	}

	got := &mirrorv1alpha1.ImageSet{}
	if err := fc.Get(ctx, client.ObjectKeyFromObject(is), got); err != nil {
		t.Fatal(err)
	}
	cond := apimeta.FindStatusCondition(got.Status.TargetStatus("mt").Conditions, conditionReady)
	if cond != nil && cond.Reason == reasonInvalidPathPolicy {
		t.Fatalf("transient fetch failure must not become %s: %+v", reasonInvalidPathPolicy, cond)
	}
	if _, cached := m.pathPolicyFailures["is-a"]; cached {
		t.Fatalf("transient fetch failure must not be cached in pathPolicyFailures")
	}
	if _, ok := m.imageState[deepHelmImg]; ok {
		t.Fatalf("over-depth carried-over helm image %q should have been skipped", deepHelmImg)
	}
	if _, ok := m.imageState[deepHelmChart]; ok {
		t.Fatalf("over-depth carried-over helm chart %q should have been skipped", deepHelmChart)
	}
	if gotMarker := m.catalogDigests["is-a"][mirrorv1alpha1.ResolvedMaxNestedPathsAnnotation]; gotMarker != "pending:2" {
		t.Fatalf("resolved-max-nested-paths marker = %q, want pending:2 while hadError=true", gotMarker)
	}
	// A source that stays broken must not rebuild the catalogs on every tick.
	if err := m.reconcile(ctx); err != nil {
		t.Fatalf("second reconcile during outage: %v", err)
	}
	if h := m.triggers["is-a"].recollectHonored; h != "" {
		t.Fatalf("catalog rebuild requested during the outage: %q", h)
	}

	// 3. Once the Helm repository recovers, the next reconcile resolves cleanly
	//    under maxNestedPaths=2 without any spec change or recollect annotation.
	unavailable.Store(false)
	if err := m.reconcile(ctx); err != nil {
		t.Fatalf("reconcile after recovery: %v", err)
	}
	const collapsedHelmImg = "reg.io/mirror/quay.io-org-sub-app:v1"
	const collapsedHelmChart = "reg.io/mirror/charts-myrepo-mychart:1.0.0"
	if _, ok := m.imageState[collapsedHelmImg]; !ok {
		t.Fatalf("expected collapsed helm image %q after recovery, got %v", collapsedHelmImg, m.imageState)
	}
	if _, ok := m.imageState[collapsedHelmChart]; !ok {
		t.Fatalf("expected collapsed helm chart %q after recovery, got %v", collapsedHelmChart, m.imageState)
	}
	if gotMarker := m.catalogDigests["is-a"][mirrorv1alpha1.ResolvedMaxNestedPathsAnnotation]; gotMarker != "2" {
		t.Fatalf("resolved-max-nested-paths marker = %q, want 2 after clean recovery", gotMarker)
	}
	if err := fc.Get(ctx, client.ObjectKeyFromObject(is), got); err != nil {
		t.Fatal(err)
	}
	cond = apimeta.FindStatusCondition(got.Status.TargetStatus("mt").Conditions, conditionReady)
	if cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("Ready condition after recovery = %+v, want True", cond)
	}
}

func TestCarryOverByOriginAndSigWithLimit_SkipsOverDepth(t *testing.T) {
	src := imagestate.ImageState{
		"reg.io/mirror/openshift/release-images:4.16.1-x86_64": {
			Source:   "quay.io/openshift-release-dev/ocp-release@sha256:1111",
			State:    stateMirrored,
			Origin:   imagestate.OriginRelease,
			EntrySig: "sig1",
		},
		"reg.io/mirror/openshift-release-images:4.16.2-x86_64": {
			Source:   "quay.io/openshift-release-dev/ocp-release@sha256:2222",
			State:    stateMirrored,
			Origin:   imagestate.OriginRelease,
			EntrySig: "sig1",
		},
	}
	dst := imagestate.ImageState{}
	carryOverByOriginAndSigWithLimit(src, dst, imagestate.OriginRelease, "sig1", "stable-4.16 [amd64]", 2)

	if _, ok := dst["reg.io/mirror/openshift/release-images:4.16.1-x86_64"]; ok {
		t.Error("depth-3 entry should be skipped under maxNestedPaths=2")
	}
	if _, ok := dst["reg.io/mirror/openshift-release-images:4.16.2-x86_64"]; !ok {
		t.Error("depth-2 entry should be preserved under maxNestedPaths=2")
	}
}

func TestMaxNestedPathsMarker(t *testing.T) {
	const key = mirrorv1alpha1.ResolvedMaxNestedPathsAnnotation
	for _, tc := range []struct {
		name     string
		before   string
		depth    int
		hadError bool
		want     string
	}{
		{"clean change", "", 2, false, "2"},
		{"failed change is pending", "", 2, true, "pending:2"},
		{"pending resolves", "pending:2", 2, false, "2"},
		{"pending stays pending", "pending:2", 2, true, "pending:2"},
		{"unrelated error keeps marker", "2", 2, true, "2"},
		{"unlimited with error stays unset", "", 0, true, ""},
		{"disabling with error is pending", "2", 0, true, "pending:0"},
		{"disabling", "pending:0", 0, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			annotations := map[string]string{}
			if tc.before != "" {
				annotations[key] = tc.before
			}
			setMaxNestedPathsMarker(annotations, tc.depth, tc.hadError)
			if got := annotations[key]; got != tc.want {
				t.Errorf("marker = %q, want %q", got, tc.want)
			}
		})
	}

	state := imagestate.ImageState{"reg.io/mirror/a:v1": {Origin: imagestate.OriginAdditional}}
	mt := &mirrorv1alpha1.MirrorTarget{Spec: mirrorv1alpha1.MirrorTargetSpec{MaxNestedPaths: 2}}
	is := &mirrorv1alpha1.ImageSet{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{key: "pending:2"}}}
	if !maxNestedPathsChanged(is, mt, state) || maxNestedPathsNeedsCollect(is, mt, state) {
		t.Error("a pending change must be retried, but not collected again in full")
	}
	mt.Spec.MaxNestedPaths = 3
	if !maxNestedPathsNeedsCollect(is, mt, state) {
		t.Error("another depth must be collected in full")
	}
}

func TestDropDigestCacheKeys(t *testing.T) {
	annotations := map[string]string{
		mirrorv1alpha1.CatalogDigestAnnotationKey("a"): "x",
		mirrorv1alpha1.ReleaseDigestAnnotationKey("b"): "y",
		mirrorv1alpha1.GraphImageBuiltAnnotation:       "z",
	}
	dropDigestCacheKeys(annotations)
	if len(annotations) != 1 || annotations[mirrorv1alpha1.GraphImageBuiltAnnotation] != "z" {
		t.Errorf("got %v, want only the graph annotation", annotations)
	}
}

func TestPathPolicyFailureMatches(t *testing.T) {
	mt := &mirrorv1alpha1.MirrorTarget{Spec: mirrorv1alpha1.MirrorTargetSpec{Registry: "r", MaxNestedPaths: 2, ImageSets: []string{"a", "b"}}}
	list := &mirrorv1alpha1.ImageSetList{Items: []mirrorv1alpha1.ImageSet{
		{ObjectMeta: metav1.ObjectMeta{Name: "a", Generation: 1}},
		{ObjectMeta: metav1.ObjectMeta{Name: "b", Generation: 1}},
	}}
	m := &MirrorManager{}
	m.recordPathPolicyFailureLocked(mt, &list.Items[0], pathPolicyPeers(mt, list), reasonPathCollision, "msg")
	f := m.pathPolicyFailures["a"]
	if !f.matches(&list.Items[0], mt, pathPolicyPeers(mt, list), time.Now()) {
		t.Error("unchanged specs must match")
	}
	if f.matches(&list.Items[0], mt, pathPolicyPeers(mt, list), time.Now().Add(pathPolicyRetryInterval)) {
		t.Error("an old failure must not match")
	}
	list.Items[1].Generation = 2
	if f.matches(&list.Items[0], mt, pathPolicyPeers(mt, list), time.Now()) {
		t.Error("a changed peer ImageSet must not match")
	}
}
