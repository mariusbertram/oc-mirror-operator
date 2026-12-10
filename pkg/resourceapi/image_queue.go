package resourceapi

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/imagestate"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	queueStateQueued    = "queued"
	queueStateRetry     = "retry"
	queueStatePermanent = "permanent"
)

type queueRow struct {
	FailedImageDetail
	Target     string `json:"target"`
	Namespace  string `json:"namespace"`
	QueueState string `json:"queueState"`
}

type imageQueueCounts struct {
	Queued    int `json:"queued"`
	Retry     int `json:"retry"`
	Permanent int `json:"permanent"`
}

type imageQueuePage struct {
	Rows        []queueRow       `json:"rows"`
	Total       int              `json:"total"`
	Counts      imageQueueCounts `json:"counts"`
	Unavailable []string         `json:"unavailable"`
}

func queueDetail(destination, imageSet string, entry *imagestate.ImageEntry) FailedImageDetail {
	detail := FailedImageDetail{Destination: destination, ImageSet: imageSet, Source: entry.Source, State: entry.State, LastError: entry.LastError, RetryCount: entry.RetryCount, PermanentlyFailed: entry.PermanentlyFailed}
	if entry.State == "Failed" && entry.NextRetryAt != nil {
		detail.NextRetryAt = entry.NextRetryAt.UTC().Format(time.RFC3339)
	}
	return detail
}

func (d FailedImageDetail) queueState() string {
	if d.PermanentlyFailed {
		return queueStatePermanent
	}
	if d.NextRetryAt != "" {
		return queueStateRetry
	}
	return queueStateQueued
}

func (s *Server) handleImageQueue(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, offset := 50, 0
	var err error
	if q.Has("limit") {
		limit, err = strconv.Atoi(q.Get("limit"))
	}
	if err != nil || limit < 1 || limit > 100 {
		http.Error(w, "limit must be 1–100", http.StatusBadRequest)
		return
	}
	if q.Has("offset") {
		offset, err = strconv.Atoi(q.Get("offset"))
	}
	if err != nil || offset < 0 {
		http.Error(w, "offset must be non-negative", http.StatusBadRequest)
		return
	}
	switch q.Get("state") {
	case "", queueStateQueued, queueStateRetry, queueStatePermanent:
	default:
		http.Error(w, "invalid state", http.StatusBadRequest)
		return
	}
	c := s.clientForToken(requestToken(r))
	if c == nil {
		http.Error(w, "caller credentials required", http.StatusUnauthorized)
		return
	}
	var targets mirrorv1alpha1.MirrorTargetList
	if err := c.List(r.Context(), &targets, client.InNamespace(s.namespace)); err != nil {
		status := http.StatusInternalServerError
		if apierrors.IsForbidden(err) {
			status = http.StatusForbidden
		}
		http.Error(w, err.Error(), status)
		return
	}
	sort.Slice(targets.Items, func(i, j int) bool {
		a, b := targets.Items[i], targets.Items[j]
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		return a.Name < b.Name
	})
	page := imageQueuePage{Rows: []queueRow{}, Unavailable: []string{}}
	for _, mt := range targets.Items {
		if target := q.Get("target"); target != "" && target != mt.Name {
			continue
		}
		sets := append([]string(nil), mt.Spec.ImageSets...)
		sort.Strings(sets)
		for _, name := range sets {
			if filter := q.Get("imageSet"); filter != "" && filter != name {
				continue
			}
			state, err := imagestate.Load(r.Context(), c, mt.Namespace, mt.Name, name)
			if err != nil {
				page.Unavailable = append(page.Unavailable, fmt.Sprintf("%s/%s/%s", mt.Namespace, mt.Name, name))
				continue
			}
			page.addPartition(mt.Namespace, mt.Name, name, state, q.Get("state"), strings.ToLower(q.Get("q")), offset, limit)
		}
	}
	writeJSON(w, page)
}

func (p *imageQueuePage) addPartition(namespace, target, imageSet string, state imagestate.ImageState, filter, search string, offset, limit int) {
	keys := make([]string, 0, len(state))
	for dest, entry := range state {
		if entry == nil || entry.State == "Mirrored" {
			continue
		}
		row := queueDetail(dest, imageSet, entry)
		if search != "" && !strings.Contains(strings.ToLower(dest+" "+row.Source+" "+row.LastError+" "+imageSet), search) {
			continue
		}
		qs := row.queueState()
		switch qs {
		case queueStatePermanent:
			p.Counts.Permanent++
		case queueStateRetry:
			p.Counts.Retry++
		default:
			p.Counts.Queued++
		}
		if filter != "" && qs != filter {
			continue
		}
		keys = append(keys, dest)
	}
	first := max(0, offset-p.Total)
	p.Total += len(keys)
	if first >= len(keys) || len(p.Rows) >= limit {
		return
	}
	sort.Strings(keys)
	count := min(limit-len(p.Rows), len(keys)-first)
	for _, dest := range keys[first : first+count] {
		d := queueDetail(dest, imageSet, state[dest])
		p.Rows = append(p.Rows, queueRow{FailedImageDetail: d, Target: target, Namespace: namespace, QueueState: d.queueState()})
	}
}
