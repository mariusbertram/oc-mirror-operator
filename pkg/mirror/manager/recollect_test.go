package manager

import (
	"testing"

	"k8s.io/apimachinery/pkg/runtime"

	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/imagestate"
)

// A honored recollect gives failed images — including permanently failed
// ones — a fresh retry cycle (#135).
func TestResetFailedForRecollectLocked(t *testing.T) {
	m := NewWithClients(nil, nil, "t", "default", "img", "", runtime.NewScheme())
	m.imageState = imagestate.ImageState{
		"perm":     {State: stateFailed, RetryCount: 10, PermanentlyFailed: true, LastError: "unauthorized"},
		"failed":   {State: stateFailed, RetryCount: 3, LastError: "timeout"},
		"mirrored": {State: stateMirrored},
		"busy":     {State: stateFailed, RetryCount: 2},
		"other-is": {State: stateFailed, RetryCount: 10, PermanentlyFailed: true},
	}
	m.owners = map[string][]string{
		"perm": {"my-is"}, "failed": {"my-is"}, "mirrored": {"my-is"}, "busy": {"my-is"}, "other-is": {"other"},
	}
	m.inProgress["busy"] = "worker-1"

	if !m.resetFailedForRecollectLocked("my-is") {
		t.Fatal("expected changes")
	}

	for _, dest := range []string{"perm", "failed"} {
		e := m.imageState[dest]
		if e.State != statePending || e.RetryCount != 0 || e.LastError != "" {
			t.Errorf("%s: got state=%q retry=%d err=%q, want a fresh Pending entry", dest, e.State, e.RetryCount, e.LastError)
		}
	}
	if !m.imageState["perm"].PermanentlyFailed {
		t.Error("PermanentlyFailed is a sticky history marker and must stay set")
	}
	if m.imageState["mirrored"].State != stateMirrored {
		t.Error("recollect must not touch Mirrored images")
	}
	if m.imageState["busy"].State != stateFailed {
		t.Error("entries with an in-flight worker must be left alone")
	}
	if m.imageState["other-is"].State != stateFailed {
		t.Error("entries of other ImageSets must be left alone")
	}
	if m.resetFailedForRecollectLocked("my-is") {
		t.Error("second call must report no changes")
	}
}
