package controller

import (
	"testing"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestMirrorCompletion(t *testing.T) {
	now := metav1.Now()
	for _, tc := range []struct {
		name            string
		gen             int64
		pending, failed int
		catalog, graph  bool
		want            string
	}{
		{"empty", 2, 0, 0, false, false, "EmptyPlan"}, {"stale", 1, 0, 0, false, false, "AwaitingResolution"},
		{"retry", 2, 1, 0, false, false, "CopiesPending"}, {"terminal", 2, 0, 1, false, false, "ImagesFailed"},
		{"catalog", 2, 0, 0, true, false, "ArtifactsPending"}, {"graph", 2, 0, 0, false, true, "ArtifactsPending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			is := &mirrorv1alpha1.ImageSet{}
			is.Generation = 2
			is.Spec.Mirror.Platform.Graph = tc.graph
			if tc.catalog {
				is.Spec.Mirror.Operators = []mirrorv1alpha1.Operator{{Catalog: "cat"}}
			}
			ts := is.Status.EnsureTargetStatus("one")
			ts.ObservedGeneration = tc.gen
			ts.LastSuccessfulPollTime = &now
			ts.PendingImages = tc.pending
			ts.FailedImages = tc.failed
			ts.TotalImages = tc.pending + tc.failed
			setCondition(&ts.Conditions, conditionTypeReady, metav1.ConditionTrue, "Collected", "resolved", tc.gen)
			_, reason, _ := mirrorCompletion(is, ts)
			if reason != tc.want {
				t.Fatalf("got %s, want %s", reason, tc.want)
			}
			is.Status.EnsureTargetStatus("waiting")
			summarizeTargets(is)
			for _, c := range is.Status.Conditions {
				if c.Type == conditionMirrorComplete && c.Status == metav1.ConditionFalse && c.ObservedGeneration == 2 {
					return
				}
			}
			t.Fatalf("unexpected aggregate: %+v", is.Status.Conditions)
		})
	}
}
