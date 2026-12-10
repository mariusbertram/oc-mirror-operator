package controller

import (
	"testing"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestMirrorCompletion(t *testing.T) {
	now := metav1.Now()
	for _, tc := range []struct {
		name            string
		gen             int64
		annotations     map[string]string
		recollectDone   string
		resyncDone      string
		readyStatus     metav1.ConditionStatus
		readyReason     string
		mirrored        int
		pending, failed int
		catalog, graph  bool
		catalogReady    bool
		graphReady      bool
		upgradePath     metav1.ConditionStatus
		wantStatus      metav1.ConditionStatus
		wantReason      string
	}{
		{
			name:        "empty with Collected",
			gen:         2,
			readyStatus: metav1.ConditionTrue,
			readyReason: "Collected",
			wantStatus:  metav1.ConditionTrue,
			wantReason:  "EmptyPlan",
		},
		{
			name:        "empty with Empty reason",
			gen:         2,
			readyStatus: metav1.ConditionFalse,
			readyReason: mirrorv1alpha1.ReasonEmpty,
			wantStatus:  metav1.ConditionTrue,
			wantReason:  "EmptyPlan",
		},
		{
			name:        "ready false non-empty propagates reason",
			gen:         2,
			readyStatus: metav1.ConditionFalse,
			readyReason: "StateSaveFailed",
			mirrored:    2,
			wantStatus:  metav1.ConditionFalse,
			wantReason:  "StateSaveFailed",
		},
		{
			name:        "stale generation",
			gen:         1,
			readyStatus: metav1.ConditionTrue,
			readyReason: "Collected",
			wantStatus:  metav1.ConditionFalse,
			wantReason:  "AwaitingResolution",
		},
		{
			name:        "recollect pending",
			gen:         2,
			annotations: map[string]string{mirrorv1alpha1.RecollectAnnotation: "2026-12-10T10:00:00Z"},
			readyStatus: metav1.ConditionTrue,
			readyReason: "Collected",
			mirrored:    2,
			wantStatus:  metav1.ConditionFalse,
			wantReason:  "RecollectPending",
		},
		{
			name:          "recollect already handled",
			gen:           2,
			annotations:   map[string]string{mirrorv1alpha1.RecollectAnnotation: "2026-12-10T10:00:00Z"},
			recollectDone: "2026-12-10T10:00:00Z",
			readyStatus:   metav1.ConditionTrue,
			readyReason:   "Collected",
			mirrored:      2,
			wantStatus:    metav1.ConditionTrue,
			wantReason:    "MirroringComplete",
		},
		{
			name:        "resync pending",
			gen:         2,
			annotations: map[string]string{mirrorv1alpha1.ForceResyncAnnotation: "2026-12-10T10:00:00Z"},
			readyStatus: metav1.ConditionTrue,
			readyReason: "Collected",
			mirrored:    2,
			wantStatus:  metav1.ConditionFalse,
			wantReason:  "ResyncPending",
		},
		{
			name:        "resync already handled",
			gen:         2,
			annotations: map[string]string{mirrorv1alpha1.ForceResyncAnnotation: "2026-12-10T10:00:00Z"},
			resyncDone:  "2026-12-10T10:00:00Z",
			readyStatus: metav1.ConditionTrue,
			readyReason: "Collected",
			mirrored:    2,
			wantStatus:  metav1.ConditionTrue,
			wantReason:  "MirroringComplete",
		},
		{
			name:        "retry pending",
			gen:         2,
			readyStatus: metav1.ConditionTrue,
			readyReason: "Collected",
			pending:     1,
			wantStatus:  metav1.ConditionFalse,
			wantReason:  "CopiesPending",
		},
		{
			name:        "terminal failure",
			gen:         2,
			readyStatus: metav1.ConditionTrue,
			readyReason: "Collected",
			failed:      1,
			wantStatus:  metav1.ConditionFalse,
			wantReason:  "ImagesFailed",
		},
		{
			name:        "catalog pending",
			gen:         2,
			readyStatus: metav1.ConditionTrue,
			readyReason: "Collected",
			mirrored:    2,
			catalog:     true,
			wantStatus:  metav1.ConditionFalse,
			wantReason:  "ArtifactsPending",
		},
		{
			name:        "graph pending",
			gen:         2,
			readyStatus: metav1.ConditionTrue,
			readyReason: "Collected",
			mirrored:    2,
			graph:       true,
			wantStatus:  metav1.ConditionFalse,
			wantReason:  "ArtifactsPending",
		},
		{
			name:         "mirroring complete non-empty with catalog and graph",
			gen:          2,
			readyStatus:  metav1.ConditionTrue,
			readyReason:  "Collected",
			mirrored:     3,
			catalog:      true,
			graph:        true,
			catalogReady: true,
			graphReady:   true,
			wantStatus:   metav1.ConditionTrue,
			wantReason:   "MirroringComplete",
		},
		{
			name:        "cross-major selection without upgrade path",
			gen:         2,
			readyStatus: metav1.ConditionTrue,
			readyReason: "CollectedWithWarnings",
			mirrored:    2,
			upgradePath: metav1.ConditionFalse,
			wantStatus:  metav1.ConditionFalse,
			wantReason:  "NoUpgradePath",
		},
		{
			name:        "cross-major selection with resolved upgrade path",
			gen:         2,
			readyStatus: metav1.ConditionTrue,
			readyReason: "Collected",
			mirrored:    2,
			upgradePath: metav1.ConditionTrue,
			wantStatus:  metav1.ConditionTrue,
			wantReason:  "MirroringComplete",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			is := &mirrorv1alpha1.ImageSet{}
			is.Generation = 2
			is.Annotations = tc.annotations
			is.Spec.Mirror.Platform.Graph = tc.graph
			if tc.catalog {
				is.Spec.Mirror.Operators = []mirrorv1alpha1.Operator{{Catalog: "cat"}}
			}
			ts := is.Status.EnsureTargetStatus("one")
			ts.ObservedGeneration = tc.gen
			ts.LastSuccessfulPollTime = &now
			ts.RecollectHandled = tc.recollectDone
			ts.ForceResyncHandled = tc.resyncDone
			ts.MirroredImages = tc.mirrored
			ts.PendingImages = tc.pending
			ts.FailedImages = tc.failed
			ts.TotalImages = tc.mirrored + tc.pending + tc.failed
			setCondition(&ts.Conditions, conditionTypeReady, tc.readyStatus, tc.readyReason, "resolved", tc.gen)
			if tc.catalogReady {
				setCondition(&ts.Conditions, conditionCatalogReady, metav1.ConditionTrue, "CatalogBuildSucceeded", "built", tc.gen)
			}
			if tc.graphReady {
				setCondition(&ts.Conditions, mirrorv1alpha1.ConditionTypeGraphReady, metav1.ConditionTrue, "GraphPublished", "published", tc.gen)
			}
			switch tc.upgradePath {
			case metav1.ConditionFalse:
				setCondition(&ts.Conditions, conditionTypeUpgradePathReady, metav1.ConditionFalse, "NoUpgradePath", "no path", tc.gen)
			case metav1.ConditionTrue:
				setCondition(&ts.Conditions, conditionTypeUpgradePathReady, metav1.ConditionTrue, "UpgradePathResolved", "resolved", tc.gen)
			}

			gotStatus, gotReason, _ := mirrorCompletion(is, ts)
			if gotStatus != tc.wantStatus || gotReason != tc.wantReason {
				t.Fatalf("got (%s, %s), want (%s, %s)", gotStatus, gotReason, tc.wantStatus, tc.wantReason)
			}

			// Single-target summarizeTargets publishes the exact target status.
			summarizeTargets(is)
			agg := apimeta.FindStatusCondition(is.Status.Conditions, conditionMirrorComplete)
			if agg == nil || agg.Status != tc.wantStatus || agg.Reason != tc.wantReason || agg.ObservedGeneration != 2 {
				t.Fatalf("single-target aggregate = %+v, want (%s, %s, gen=2)", agg, tc.wantStatus, tc.wantReason)
			}

			// Adding a second target that hasn't resolved keeps aggregate MirrorComplete False.
			is.Status.EnsureTargetStatus("waiting")
			summarizeTargets(is)
			agg = apimeta.FindStatusCondition(is.Status.Conditions, conditionMirrorComplete)
			if agg == nil || agg.Status != metav1.ConditionFalse || agg.ObservedGeneration != 2 {
				t.Fatalf("multi-target aggregate = %+v, want False at gen 2", agg)
			}
		})
	}
}
