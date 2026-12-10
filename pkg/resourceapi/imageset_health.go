package resourceapi

import (
	"net/http"
	"slices"
	"sort"

	"github.com/gorilla/mux"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
)

type imageSetTargetHealth struct {
	Name                   string             `json:"name"`
	ObservedGeneration     int64              `json:"observedGeneration"`
	Conditions             []metav1.Condition `json:"conditions"`
	LastSuccessfulPollTime *metav1.Time       `json:"lastSuccessfulPollTime,omitempty"`
	RecollectPending       bool               `json:"recollectPending"`
	ForceResyncPending     bool               `json:"forceResyncPending"`
}

func (s *Server) handleImageSetHealth(w http.ResponseWriter, r *http.Request) {
	v := mux.Vars(r)
	ns := v["namespace"]
	if s.namespace != "" && s.namespace != ns {
		http.NotFound(w, r)
		return
	}
	c := s.clientForToken(requestToken(r))
	if c == nil {
		http.Error(w, "caller credentials required", http.StatusUnauthorized)
		return
	}
	var is mirrorv1alpha1.ImageSet
	var targets mirrorv1alpha1.MirrorTargetList
	err := c.Get(r.Context(), client.ObjectKey{Namespace: ns, Name: v["name"]}, &is)
	if err == nil {
		err = c.List(r.Context(), &targets, client.InNamespace(ns))
	}
	if err != nil {
		switch {
		case apierrors.IsForbidden(err):
			http.Error(w, "cannot read ImageSet or list its targets", http.StatusForbidden)
		case apierrors.IsNotFound(err):
			http.NotFound(w, r)
		default:
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}
	rows := []imageSetTargetHealth{}
	for _, mt := range targets.Items {
		if !slices.Contains(mt.Spec.ImageSets, is.Name) {
			continue
		}
		ts := is.Status.EnsureTargetStatus(mt.Name)
		recollect, rc := is.Annotations[mirrorv1alpha1.RecollectAnnotation]
		resync, rs := is.Annotations[mirrorv1alpha1.ForceResyncAnnotation]
		rows = append(rows, imageSetTargetHealth{Name: mt.Name, ObservedGeneration: ts.ObservedGeneration, Conditions: ts.Conditions, LastSuccessfulPollTime: ts.LastSuccessfulPollTime, RecollectPending: rc && ts.RecollectHandled != recollect, ForceResyncPending: rs && ts.ForceResyncHandled != resync})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Name < rows[j].Name })
	writeJSON(w, map[string]any{"generation": is.Generation, "conditions": is.Status.Conditions, "targets": rows})
}
