package controller

import (
	"context"
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	catalogbuilder "github.com/mariusbertram/oc-mirror-operator/pkg/mirror/catalog/builder"
	exportbuilder "github.com/mariusbertram/oc-mirror-operator/pkg/mirror/export/builder"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/imagestate"
)

func newControllerTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		mirrorv1alpha1.AddToScheme,
		corev1.AddToScheme,
		appsv1.AddToScheme,
		batchv1.AddToScheme,
		rbacv1.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			t.Fatalf("AddToScheme: %v", err)
		}
	}
	return scheme
}

func TestMirrorTargetReconciler_MaxNestedPathsValidationAndScannerDB(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerTestScheme(t)

	t.Run("rejects registry prefix depth >= maxNestedPaths with Ready=False/InvalidMaxNestedPaths", func(t *testing.T) {
		mt := &mirrorv1alpha1.MirrorTarget{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "bad-depth",
				Namespace:  "ns",
				Finalizers: []string{mirrorTargetFinalizer},
			},
			Spec: mirrorv1alpha1.MirrorTargetSpec{
				Registry:       "registry.example.com/org/team",
				MaxNestedPaths: 2,
			},
		}
		fc := fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(&mirrorv1alpha1.MirrorTarget{}).
			WithObjects(mt).Build()
		r := &MirrorTargetReconciler{Client: fc, Scheme: scheme}

		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: mt.Name, Namespace: mt.Namespace}}); err != nil {
			t.Fatalf("Reconcile returned unexpected error: %v", err)
		}
		got := &mirrorv1alpha1.MirrorTarget{}
		if err := fc.Get(ctx, client.ObjectKeyFromObject(mt), got); err != nil {
			t.Fatal(err)
		}
		cond := apimeta.FindStatusCondition(got.Status.Conditions, conditionTypeReady)
		if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "InvalidMaxNestedPaths" {
			t.Fatalf("Ready condition = %+v, want False/InvalidMaxNestedPaths", cond)
		}
	})

	t.Run("passes --max-nested-paths to acs-scanner-db deployment", func(t *testing.T) {
		t.Setenv("WORKER_IMAGE", "worker:test")
		mt := &mirrorv1alpha1.MirrorTarget{
			ObjectMeta: metav1.ObjectMeta{Name: "mt", Namespace: "ns"},
			Spec: mirrorv1alpha1.MirrorTargetSpec{
				Registry:       "registry.example.com/mirror",
				MaxNestedPaths: 2,
				ACSScannerDB:   &mirrorv1alpha1.ACSScannerDB{Version: "4.11.0"},
			},
		}
		fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mt).Build()
		r := &MirrorTargetReconciler{Client: fc, Scheme: scheme}
		if err := r.reconcileScannerDB(ctx, mt); err != nil {
			t.Fatalf("reconcileScannerDB: %v", err)
		}
		deploy := &appsv1.Deployment{}
		if err := fc.Get(ctx, types.NamespacedName{Name: "mt-acs-scanner-db", Namespace: "ns"}, deploy); err != nil {
			t.Fatal(err)
		}
		args := deploy.Spec.Template.Spec.Containers[0].Args
		want := []string{"acs-scanner-db", "--registry", "registry.example.com/mirror", "--max-nested-paths", "2", "--version", "4.11.0"}
		if !slices.Equal(args, want) {
			t.Errorf("scanner-db args = %v, want %v", args, want)
		}
	})
}

func TestImageSetReconciler_CatalogBuildWithMaxNestedPaths(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerTestScheme(t)
	t.Setenv(catalogbuilder.OperatorImageEnvVar, "operator:test")
	bm, err := catalogbuilder.New()
	if err != nil {
		t.Fatalf("catalogbuilder.New: %v", err)
	}

	op := mirrorv1alpha1.Operator{
		Catalog:  "registry.redhat.io/redhat/redhat-operator-index:v4.16",
		Packages: []mirrorv1alpha1.IncludePackage{{Name: "web-terminal"}},
	}
	entrySig := mirrorv1alpha1.OperatorEntrySignature(op)
	digestKey := mirrorv1alpha1.CatalogDigestAnnotationKey(entrySig)
	digestVal := mirrorv1alpha1.OperatorCacheValue("sha256:1111111111111111111111111111111111111111111111111111111111111111")

	t.Run("creates catalog-builder Job with collapsed TARGET_REF and gates on matching depth marker", func(t *testing.T) {
		mt := &mirrorv1alpha1.MirrorTarget{
			ObjectMeta: metav1.ObjectMeta{Name: "mt", Namespace: "ns"},
			Spec: mirrorv1alpha1.MirrorTargetSpec{
				Registry:       "registry.example.com/mirror",
				MaxNestedPaths: 2,
				ImageSets:      []string{"is-a"},
			},
		}
		is := &mirrorv1alpha1.ImageSet{
			ObjectMeta: metav1.ObjectMeta{Name: "is-a", Namespace: "ns", Generation: 1},
			Spec: mirrorv1alpha1.ImageSetSpec{
				Mirror: mirrorv1alpha1.Mirror{Operators: []mirrorv1alpha1.Operator{op}},
			},
			Status: mirrorv1alpha1.ImageSetStatus{
				Targets: []mirrorv1alpha1.ImageSetTargetStatus{
					{MirrorTarget: "mt", ObservedGeneration: 1},
				},
			},
		}
		fc := fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(&mirrorv1alpha1.ImageSet{}).
			WithObjects(mt, is).Build()

		// Save state WITHOUT ResolvedMaxNestedPathsAnnotation: loadMirrorSnapshot must defer.
		state := imagestate.ImageState{
			"registry.example.com/mirror/openshift4-ose-web-terminal-bundle:sha256-2222": {
				Source:   "registry.redhat.io/openshift4/ose-web-terminal-bundle@sha256:2222",
				State:    "Mirrored",
				Origin:   imagestate.OriginOperator,
				EntrySig: entrySig,
			},
		}
		if err := imagestate.SaveWithCatalogDigests(ctx, fc, "ns", "mt", "is-a", state, map[string]string{digestKey: digestVal}, mt, scheme); err != nil {
			t.Fatal(err)
		}
		snap := loadMirrorSnapshot(ctx, fc, is, mt)
		if snap.complete {
			t.Fatal("expected loadMirrorSnapshot to defer when resolved-max-nested-paths marker is missing")
		}

		// Now save state WITH matching ResolvedMaxNestedPathsAnnotation=2.
		if err := imagestate.SaveWithCatalogDigests(ctx, fc, "ns", "mt", "is-a", state, map[string]string{
			digestKey: digestVal,
			mirrorv1alpha1.ResolvedMaxNestedPathsAnnotation: "2",
		}, mt, scheme); err != nil {
			t.Fatal(err)
		}
		snap = loadMirrorSnapshot(ctx, fc, is, mt)
		if !snap.complete {
			t.Fatal("expected loadMirrorSnapshot to be complete once resolved-max-nested-paths matches")
		}

		r := &ImageSetReconciler{Client: fc, Scheme: scheme, CatalogBuildMgr: bm}
		if err := r.reconcileCatalogBuildJobs(ctx, is, mt, false); err != nil {
			t.Fatalf("reconcileCatalogBuildJobs: %v", err)
		}

		job := &batchv1.Job{}
		jobName := catalogbuilder.JobName("mt", "is-a", op.Catalog)
		if err := fc.Get(ctx, types.NamespacedName{Name: jobName, Namespace: "ns"}, job); err != nil {
			t.Fatalf("expected CatalogBuildJob %s to be created: %v", jobName, err)
		}
		var targetRef string
		for _, env := range job.Spec.Template.Spec.Containers[0].Env {
			if env.Name == catalogbuilder.EnvTargetRef {
				targetRef = env.Value
			}
		}
		wantRef := "registry.example.com/mirror/redhat-redhat-operator-index:v4.16"
		if targetRef != wantRef {
			t.Errorf("catalog-builder TARGET_REF = %q, want %q", targetRef, wantRef)
		}

		// Changing maxNestedPaths must change BuildSignatureForTarget.
		if bm.BuildSignatureForTarget([]mirrorv1alpha1.Operator{op}, 2) == bm.BuildSignatureForTarget([]mirrorv1alpha1.Operator{op}, 0) {
			t.Error("BuildSignatureForTarget must differ between maxNestedPaths=0 and maxNestedPaths=2")
		}
	})

	t.Run("rejects incompatible targetCatalog override without creating Job", func(t *testing.T) {
		mt := &mirrorv1alpha1.MirrorTarget{
			ObjectMeta: metav1.ObjectMeta{Name: "mt", Namespace: "ns"},
			Spec: mirrorv1alpha1.MirrorTargetSpec{
				Registry:       "registry.example.com/mirror",
				MaxNestedPaths: 2,
				ImageSets:      []string{"is-bad"},
			},
		}
		badOp := op
		badOp.TargetCatalog = "custom/nested-index"
		is := &mirrorv1alpha1.ImageSet{
			ObjectMeta: metav1.ObjectMeta{Name: "is-bad", Namespace: "ns", Generation: 1},
			Spec: mirrorv1alpha1.ImageSetSpec{
				Mirror: mirrorv1alpha1.Mirror{Operators: []mirrorv1alpha1.Operator{badOp}},
			},
		}
		fc := fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(&mirrorv1alpha1.ImageSet{}).
			WithObjects(mt, is).Build()
		r := &ImageSetReconciler{Client: fc, Scheme: scheme, CatalogBuildMgr: bm}

		if err := r.reconcileCatalogBuildJobs(ctx, is, mt, false); err == nil {
			t.Fatal("expected error for incompatible targetCatalog override")
		}
		jobs := &batchv1.JobList{}
		if err := fc.List(ctx, jobs); err != nil {
			t.Fatal(err)
		}
		if len(jobs.Items) != 0 {
			t.Fatalf("expected 0 CatalogBuildJobs created, got %d", len(jobs.Items))
		}
	})
}

func TestMirrorExportReconciler_MaxNestedPaths(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerTestScheme(t)
	t.Setenv(exportbuilder.OperatorImageEnvVar, "operator:test")
	ebm, err := exportbuilder.New()
	if err != nil {
		t.Fatalf("exportbuilder.New: %v", err)
	}

	t.Run("passes DEST_MAX_NESTED_PATHS to export-builder Job and reflects it in Signature", func(t *testing.T) {
		me := &mirrorv1alpha1.MirrorExport{
			ObjectMeta: metav1.ObjectMeta{Name: "exp-ok", Namespace: "ns", Generation: 1},
			Spec: mirrorv1alpha1.MirrorExportSpec{
				Mirror: mirrorv1alpha1.Mirror{
					AdditionalImages: []mirrorv1alpha1.AdditionalImage{{Name: "quay.io/org/sub/app:v1"}},
				},
				Destination: mirrorv1alpha1.MirrorExportDestination{
					Registry:       "registry.airgap.example.com/mirror",
					MaxNestedPaths: 2,
				},
			},
		}
		fc := fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(&mirrorv1alpha1.MirrorExport{}).
			WithObjects(me).Build()
		r := &MirrorExportReconciler{Client: fc, Scheme: scheme, ExportBuildMgr: ebm}

		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: me.Name, Namespace: me.Namespace}}); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		job := &batchv1.Job{}
		if err := fc.Get(ctx, types.NamespacedName{Name: exportbuilder.JobName(me.Name), Namespace: "ns"}, job); err != nil {
			t.Fatalf("expected export Job to be created: %v", err)
		}
		var maxDepthEnv string
		for _, env := range job.Spec.Template.Spec.Containers[0].Env {
			if env.Name == exportbuilder.EnvMaxNestedPaths {
				maxDepthEnv = env.Value
			}
		}
		if maxDepthEnv != "2" {
			t.Errorf("export Job %s = %q, want 2", exportbuilder.EnvMaxNestedPaths, maxDepthEnv)
		}

		meUnset := me.DeepCopy()
		meUnset.Spec.Destination.MaxNestedPaths = 0
		if exportbuilder.Signature(me, "{}") == exportbuilder.Signature(meUnset, "{}") {
			t.Error("exportbuilder.Signature must change when MaxNestedPaths changes")
		}
	})

	t.Run("rejects incompatible override before launching export-builder Job", func(t *testing.T) {
		me := &mirrorv1alpha1.MirrorExport{
			ObjectMeta: metav1.ObjectMeta{Name: "exp-bad", Namespace: "ns", Generation: 1},
			Spec: mirrorv1alpha1.MirrorExportSpec{
				Mirror: mirrorv1alpha1.Mirror{
					AdditionalImages: []mirrorv1alpha1.AdditionalImage{
						{Name: "quay.io/org/app:v1", TargetRepo: "team/app", TargetTag: "v1"},
					},
				},
				Destination: mirrorv1alpha1.MirrorExportDestination{
					Registry:       "registry.airgap.example.com/mirror",
					MaxNestedPaths: 2,
				},
			},
		}
		fc := fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(&mirrorv1alpha1.MirrorExport{}).
			WithObjects(me).Build()
		r := &MirrorExportReconciler{Client: fc, Scheme: scheme, ExportBuildMgr: ebm}

		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: me.Name, Namespace: me.Namespace}}); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		got := &mirrorv1alpha1.MirrorExport{}
		if err := fc.Get(ctx, client.ObjectKeyFromObject(me), got); err != nil {
			t.Fatal(err)
		}
		cond := apimeta.FindStatusCondition(got.Status.Conditions, conditionTypeReady)
		if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "InvalidPathPolicy" {
			t.Fatalf("Ready condition = %+v, want False/InvalidPathPolicy", cond)
		}
		jobs := &batchv1.JobList{}
		if err := fc.List(ctx, jobs); err != nil {
			t.Fatal(err)
		}
		if len(jobs.Items) != 0 {
			t.Fatalf("expected 0 export Jobs created for invalid policy, got %d", len(jobs.Items))
		}
	})
}
