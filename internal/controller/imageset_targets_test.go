package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
)

func TestCatalogPollInterval(t *testing.T) {
	d := func(v time.Duration) *metav1.Duration { return &metav1.Duration{Duration: v} }
	tests := []struct {
		name    string
		in      *metav1.Duration
		want    time.Duration
		enabled bool
	}{
		{"default", nil, 24 * time.Hour, true},
		{"disabled", d(0), 0, false},
		{"negative disables", d(-time.Hour), 0, false},
		{"clamped to 10m", d(time.Minute), 10 * time.Minute, true},
		{"as configured", d(3 * time.Hour), 3 * time.Hour, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mt := &mirrorv1alpha1.MirrorTarget{Spec: mirrorv1alpha1.MirrorTargetSpec{PollInterval: tt.in}}
			got, enabled := catalogPollInterval(mt)
			if got != tt.want || enabled != tt.enabled {
				t.Errorf("catalogPollInterval = (%v, %v), want (%v, %v)", got, enabled, tt.want, tt.enabled)
			}
		})
	}
}

// The catalog-build markers that used to live on the ImageSet are removed:
// they are kept per MirrorTarget in status.targets now.
func TestRemoveLegacyCatalogBuildAnnotations(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = mirrorv1alpha1.AddToScheme(scheme)
	is := &mirrorv1alpha1.ImageSet{ObjectMeta: metav1.ObjectMeta{Name: "is", Namespace: "ns", Annotations: map[string]string{
		"mirror.openshift.io/catalog-build-sig":   "sig",
		mirrorv1alpha1.RecollectHonoredAnnotation: "x",
		"keep": "me",
	}}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(is).Build()
	r := &ImageSetReconciler{Client: c, Scheme: scheme}
	ctx := context.Background()

	if err := r.removeLegacyCatalogBuildAnnotations(ctx, is); err != nil {
		t.Fatal(err)
	}
	got := &mirrorv1alpha1.ImageSet{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(is), got); err != nil {
		t.Fatal(err)
	}
	if len(got.Annotations) != 1 || got.Annotations["keep"] != "me" {
		t.Errorf("annotations = %v, want only the unrelated one", got.Annotations)
	}
	// Nothing left to remove: no write.
	rv := got.ResourceVersion
	if err := r.removeLegacyCatalogBuildAnnotations(ctx, got); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(is), got); err != nil {
		t.Fatal(err)
	}
	if got.ResourceVersion != rv {
		t.Error("an ImageSet without legacy markers must not be updated")
	}
}

func TestSummarizeTargets(t *testing.T) {
	now := metav1.Now()
	older := metav1.NewTime(now.Add(-time.Hour))
	ready := func(s metav1.ConditionStatus, reason string) []metav1.Condition {
		return []metav1.Condition{{Type: conditionTypeReady, Status: s, Reason: reason, Message: reason}}
	}
	manyFailures := make([]mirrorv1alpha1.FailedImageDetail, 0, 15)
	for i := range 15 {
		manyFailures = append(manyFailures, mirrorv1alpha1.FailedImageDetail{Destination: fmt.Sprintf("d%d", i)})
	}
	is := &mirrorv1alpha1.ImageSet{
		ObjectMeta: metav1.ObjectMeta{Name: "is", Generation: 4},
		Status: mirrorv1alpha1.ImageSetStatus{Targets: []mirrorv1alpha1.ImageSetTargetStatus{
			{MirrorTarget: "a", TotalImages: 3, MirroredImages: 2, FailedImages: 1, ObservedGeneration: 4,
				LastSuccessfulPollTime: &now, FailedImageDetails: manyFailures, Conditions: ready(metav1.ConditionTrue, "Collected")},
			{MirrorTarget: "b", TotalImages: 3, PendingImages: 3, ObservedGeneration: 3,
				LastSuccessfulPollTime: &older, FailedImageDetails: manyFailures, Conditions: ready(metav1.ConditionFalse, "Mirroring")},
		}},
	}
	summarizeTargets(is)
	st := is.Status
	if st.TotalImages != 6 || st.MirroredImages != 2 || st.PendingImages != 3 || st.FailedImages != 1 {
		t.Errorf("counts = %+v", st)
	}
	if st.ObservedGeneration != 3 {
		t.Errorf("ObservedGeneration = %d, want the oldest target's (3)", st.ObservedGeneration)
	}
	if st.LastSuccessfulPollTime == nil || !st.LastSuccessfulPollTime.Equal(&older) {
		t.Errorf("LastSuccessfulPollTime = %v, want the oldest", st.LastSuccessfulPollTime)
	}
	if len(st.FailedImageDetails) != 20 {
		t.Errorf("FailedImageDetails = %d entries, want capped at 20", len(st.FailedImageDetails))
	}
	c := apimeta.FindStatusCondition(st.Conditions, conditionTypeReady)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != "Mirroring" || c.Message != "b: Mirroring" {
		t.Errorf("Ready = %+v, want False from target b", c)
	}
	if apimeta.FindStatusCondition(st.Conditions, conditionCatalogReady) != nil {
		t.Error("CatalogReady must be absent while no target reports it")
	}

	// A target that never polled leaves the summary without a poll time.
	is.Status.Targets[1].LastSuccessfulPollTime = nil
	summarizeTargets(is)
	if is.Status.LastSuccessfulPollTime != nil {
		t.Errorf("LastSuccessfulPollTime = %v, want nil while a target has not polled", is.Status.LastSuccessfulPollTime)
	}

	// UpgradePathReady=False (NoUpgradePath) on any target is promoted to top-level status.
	is.Status.Targets[0].Conditions = append(is.Status.Targets[0].Conditions, metav1.Condition{
		Type:    conditionTypeUpgradePathReady,
		Status:  metav1.ConditionFalse,
		Reason:  "NoUpgradePath",
		Message: "NoUpgradePath: no unconditional path from 4.22.0 to 5.0.0",
	})
	summarizeTargets(is)
	up := apimeta.FindStatusCondition(is.Status.Conditions, conditionTypeUpgradePathReady)
	if up == nil || up.Status != metav1.ConditionFalse || up.Reason != "NoUpgradePath" {
		t.Errorf("UpgradePathReady = %+v, want False/NoUpgradePath", up)
	}
}

func newTargetsFakeClient(t *testing.T, funcs interceptor.Funcs, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = mirrorv1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = batchv1.AddToScheme(scheme)
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithStatusSubresource(&mirrorv1alpha1.ImageSet{}).WithInterceptorFuncs(funcs).Build()
}

// A failing catalog step of one target is reported on that target's entry and
// retried soon; it does not abort the reconcile of the ImageSet.
func TestReconcile_CatalogErrorIsReportedPerTarget(t *testing.T) {
	op := mirrorv1alpha1.Operator{Catalog: "quay.io/redhat/broken:v1"}
	is := &mirrorv1alpha1.ImageSet{
		ObjectMeta: metav1.ObjectMeta{Name: "is", Namespace: "ns"},
		Spec:       mirrorv1alpha1.ImageSetSpec{Mirror: mirrorv1alpha1.Mirror{Operators: []mirrorv1alpha1.Operator{op}}},
	}
	mt := &mirrorv1alpha1.MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "mt", Namespace: "ns"},
		Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.io", ImageSets: []string{"is"}},
	}
	c := newTargetsFakeClient(t, interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*batchv1.Job); ok {
				return errors.New("job lookup failed")
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	}, is, mt)
	r := &ImageSetReconciler{Client: c, Scheme: c.Scheme()}

	res, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(is)})
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter != 30*time.Second {
		t.Errorf("RequeueAfter = %v, want 30s", res.RequeueAfter)
	}
	got := &mirrorv1alpha1.ImageSet{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(is), got); err != nil {
		t.Fatal(err)
	}
	ts := got.Status.TargetStatus("mt")
	if ts == nil {
		t.Fatal("no status entry for mt")
	}
	cond := apimeta.FindStatusCondition(ts.Conditions, conditionCatalogReady)
	if cond == nil || cond.Reason != "CatalogBuildFailed" {
		t.Errorf("CatalogReady = %+v, want CatalogBuildFailed", cond)
	}
}

func TestReconcile_ListMirrorTargetsFails(t *testing.T) {
	is := &mirrorv1alpha1.ImageSet{ObjectMeta: metav1.ObjectMeta{Name: "is", Namespace: "ns"}}
	c := newTargetsFakeClient(t, interceptor.Funcs{
		List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*mirrorv1alpha1.MirrorTargetList); ok {
				return errors.New("list failed")
			}
			return cl.List(ctx, list, opts...)
		},
	}, is)
	r := &ImageSetReconciler{Client: c, Scheme: c.Scheme()}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(is)}); err == nil {
		t.Fatal("expected the list error")
	}
}

// Removing a handled trigger survives a concurrent write to the ImageSet.
func TestReconcile_RemovesHandledTriggerDespiteConflict(t *testing.T) {
	is := &mirrorv1alpha1.ImageSet{
		ObjectMeta: metav1.ObjectMeta{Name: "is", Namespace: "ns", Annotations: map[string]string{
			mirrorv1alpha1.RecollectAnnotation: recollectRun1,
		}},
		Status: mirrorv1alpha1.ImageSetStatus{Targets: []mirrorv1alpha1.ImageSetTargetStatus{
			{MirrorTarget: "mt", RecollectHandled: recollectRun1},
		}},
	}
	mt := &mirrorv1alpha1.MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "mt", Namespace: "ns"},
		Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.io", ImageSets: []string{"is"}},
	}
	conflicts := 0
	c := newTargetsFakeClient(t, interceptor.Funcs{
		Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*mirrorv1alpha1.ImageSet); ok && conflicts == 0 {
				conflicts++
				return apierrors.NewConflict(schema.GroupResource{Resource: "imagesets"}, obj.GetName(), errors.New("modified"))
			}
			return cl.Update(ctx, obj, opts...)
		},
	}, is, mt)
	r := &ImageSetReconciler{Client: c, Scheme: c.Scheme()}

	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(is)}); err != nil {
		t.Fatal(err)
	}
	got := &mirrorv1alpha1.ImageSet{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(is), got); err != nil {
		t.Fatal(err)
	}
	if conflicts != 1 {
		t.Errorf("conflicts = %d, want the update to have been retried once", conflicts)
	}
	if _, ok := got.Annotations[mirrorv1alpha1.RecollectAnnotation]; ok {
		t.Error("the recollect handled by every target must be removed")
	}
	if ts := got.Status.TargetStatus("mt"); ts == nil || ts.RecollectHandled != "" {
		t.Errorf("status entry = %+v, want the handled value forgotten with the annotation", ts)
	}
}
