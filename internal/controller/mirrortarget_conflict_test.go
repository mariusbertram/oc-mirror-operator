package controller

import (
	"context"
	"errors"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
)

// A lost update race is retried soon instead of being reported as an error.
func TestReconcile_ConflictIsNoError(t *testing.T) {
	mt := &mirrorv1alpha1.MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "mt", Namespace: "ns"},
		Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.io"},
	}
	for name, updateErr := range map[string]error{
		"conflict": apierrors.NewConflict(schema.GroupResource{Resource: "mirrortargets"}, "mt", errors.New("modified")),
		"other":    errors.New("boom"),
	} {
		t.Run(name, func(t *testing.T) {
			c := newTargetsFakeClient(t, interceptor.Funcs{
				Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error { return updateErr },
			}, mt.DeepCopy())
			r := &MirrorTargetReconciler{Client: c, Scheme: c.Scheme()}
			res, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(mt)})
			if name == "conflict" {
				if err != nil || res.RequeueAfter == 0 {
					t.Errorf("Reconcile() = %+v, %v, want a requeue without error", res, err)
				}
			} else if !errors.Is(err, updateErr) {
				t.Errorf("Reconcile() error = %v, want %v", err, updateErr)
			}
		})
	}
}
