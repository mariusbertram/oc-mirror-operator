package controller

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
)

// TestWarnShortIntervalsEvents guards the argument order of Eventf: with the
// message passed as the action, the API server rejects the event.
func TestWarnShortIntervalsEvents(t *testing.T) {
	rec := events.NewFakeRecorder(4)
	r := &MirrorTargetReconciler{Record: rec}
	r.warnShortIntervals(&mirrorv1alpha1.MirrorTarget{Spec: mirrorv1alpha1.MirrorTargetSpec{
		PollInterval:       &metav1.Duration{Duration: 10 * time.Minute},
		CheckExistInterval: &metav1.Duration{Duration: 20 * time.Minute},
	}})

	for _, want := range []string{
		"Warning ShortPollInterval pollInterval 10m0s is below",
		"Warning ShortCheckExistInterval checkExistInterval 20m0s is below",
	} {
		select {
		case got := <-rec.Events:
			if !strings.HasPrefix(got, want) {
				t.Errorf("event %q does not start with %q", got, want)
			}
		default:
			t.Errorf("missing event %q", want)
		}
	}
}
