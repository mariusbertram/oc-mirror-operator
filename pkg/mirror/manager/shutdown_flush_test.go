package manager

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/imagestate"
)

// savedState returns the state saved for ImageSet "is" of MirrorTarget "test".
func savedState(t *testing.T, c client.Client) imagestate.ImageState {
	t.Helper()
	st, err := imagestate.Load(context.Background(), c, "default", "test", "is")
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func cancelled() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// report queues a successful worker report for imgA without reconciling.
func report(m *MirrorManager) {
	m.enqueueStatus(WorkerStatusRequest{Destination: "reg.io/" + imgA, Digest: "sha256:1"})
}

func TestRun_SavesStateOnShutdown(t *testing.T) {
	c, _, scheme := newSaveFailureSetup(t, imgA)
	m := newSaveFailureManager(c, scheme)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx) }()

	dest := "reg.io/" + imgA
	for deadline := time.Now().Add(20 * time.Second); savedState(t, c)[dest] == nil; {
		if time.Now().After(deadline) {
			t.Fatal("the first reconcile did not save any state")
		}
		time.Sleep(20 * time.Millisecond)
	}
	report(m)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Run did not return")
	}
	if got := savedState(t, c)[dest].State; got != stateMirrored {
		t.Errorf("saved state = %s, want the report received before shutdown", got)
	}
}

func TestFlushOnShutdown_Guards(t *testing.T) {
	dest := "reg.io/" + imgA
	tests := []struct {
		name  string
		setup func(t *testing.T, c client.Client, m *MirrorManager)
	}{
		{"state not loaded", func(_ *testing.T, _ client.Client, m *MirrorManager) { m.stateLoaded = false }},
		{"unstaged orphan", func(_ *testing.T, _ client.Client, m *MirrorManager) {
			m.imageState["reg.io/orphan"] = &imagestate.ImageEntry{State: stateMirrored}
		}},
		{"MirrorTarget gone", func(t *testing.T, c client.Client, _ *MirrorManager) {
			mt := &mirrorv1alpha1.MirrorTarget{}
			mt.Name, mt.Namespace = "test", "default"
			if err := c.Delete(context.Background(), mt); err != nil {
				t.Fatal(err)
			}
		}},
		{"MirrorTarget being deleted", func(t *testing.T, c client.Client, _ *MirrorManager) {
			mt := &mirrorv1alpha1.MirrorTarget{}
			if err := c.Get(context.Background(), client.ObjectKey{Name: "test", Namespace: "default"}, mt); err != nil {
				t.Fatal(err)
			}
			mt.Finalizers = []string{"mirror.openshift.io/cleanup"}
			if err := errors.Join(c.Update(context.Background(), mt), c.Delete(context.Background(), mt)); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _, scheme := newSaveFailureSetup(t, imgA)
			m := newSaveFailureManager(c, scheme)
			mustReconcile(t, m)
			report(m)
			tt.setup(t, c, m)
			m.flushOnShutdown(cancelled())
			if got := savedState(t, c)[dest].State; got != statePending {
				t.Errorf("saved state = %s, want it unchanged", got)
			}
		})
	}
}

// An ImageSet added to the MirrorTarget after the last reconcile has no state
// in memory; writing an empty ConfigMap would block adopting legacy state.
func TestFlushOnShutdown_IgnoresImageSetNotReconciledYet(t *testing.T) {
	c, _, scheme := newSaveFailureSetup(t, imgA)
	m := newSaveFailureManager(c, scheme)
	mustReconcile(t, m)
	report(m)
	mt := &mirrorv1alpha1.MirrorTarget{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: "test", Namespace: "default"}, mt); err != nil {
		t.Fatal(err)
	}
	mt.Spec.ImageSets = append(mt.Spec.ImageSets, "new")
	if err := c.Update(context.Background(), mt); err != nil {
		t.Fatal(err)
	}
	m.flushOnShutdown(cancelled())
	if got := savedState(t, c)["reg.io/"+imgA].State; got != stateMirrored {
		t.Errorf("saved state = %s, want Mirrored", got)
	}
	err := c.Get(context.Background(), client.ObjectKey{Name: imagestate.ConfigMapName("test", "new"), Namespace: "default"}, &corev1.ConfigMap{})
	if client.IgnoreNotFound(err) != nil || err == nil {
		t.Errorf("state ConfigMap of the new ImageSet: err = %v, want NotFound", err)
	}
}

// A state ConfigMap that could not be read must survive a shutdown.
func TestFlushOnShutdown_KeepsStateThatFailedToLoad(t *testing.T) {
	base, _, scheme := newSaveFailureSetup(t, imgA)
	mustReconcile(t, newSaveFailureManager(base, scheme))

	name := imagestate.ConfigMapName("test", "is")
	var failing client.Client = interceptor.NewClient(base.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if key.Name == name {
				return errInjected
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	m := newSaveFailureManager(failing, scheme)
	_ = m.reconcile(context.Background())
	m.Client = base
	m.stateDirty = true
	m.imageState, m.owners = make(imagestate.ImageState), make(map[string][]string)
	m.flushOnShutdown(cancelled())
	if savedState(t, base)["reg.io/"+imgA] == nil {
		t.Error("the state that could not be loaded was overwritten")
	}
}

func TestSetImageState_TruncatesLongErrorOnce(t *testing.T) {
	m := &MirrorManager{imageState: imagestate.ImageState{"d": {State: statePending}}, mirrored: map[string]bool{}}
	long := strings.Repeat("x", 5000)
	m.setImageStateLocked("d", stateFailed, long)
	m.setImageStateLocked("d", stateFailed, long) // duplicate report
	e := m.imageState["d"]
	if len(e.LastError) > imagestate.MaxErrorLength || e.RetryCount != 1 {
		t.Errorf("len(LastError) = %d, RetryCount = %d", len(e.LastError), e.RetryCount)
	}
}
