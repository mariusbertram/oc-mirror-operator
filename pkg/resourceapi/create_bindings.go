package resourceapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gorilla/mux"
	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	"github.com/mariusbertram/oc-mirror-operator/pkg/oclog"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const maxCreateBodyBytes = 1 << 20 // 1 MiB

type createMirrorTargetRequest struct {
	Namespace          string   `json:"namespace"`
	Name               string   `json:"name"`
	Registry           string   `json:"registry"`
	ImageSets          []string `json:"imageSets,omitempty"`
	Insecure           bool     `json:"insecure,omitempty"`
	AuthSecret         string   `json:"authSecret,omitempty"`
	Concurrency        int      `json:"concurrency,omitempty"`
	BatchSize          int      `json:"batchSize,omitempty"`
	PollInterval       string   `json:"pollInterval,omitempty"`
	CheckExistInterval string   `json:"checkExistInterval,omitempty"`
}

type createMirrorTargetResponse struct {
	Namespace string   `json:"namespace"`
	Name      string   `json:"name"`
	Registry  string   `json:"registry"`
	ImageSets []string `json:"imageSets,omitempty"`
}

type createAdditionalImageEntry struct {
	Name       string `json:"name"`
	TargetRepo string `json:"targetRepo,omitempty"`
	TargetTag  string `json:"targetTag,omitempty"`
}

type createImageSetRequest struct {
	Namespace           string                       `json:"namespace"`
	Name                string                       `json:"name"`
	AdditionalImages    []createAdditionalImageEntry `json:"additionalImages,omitempty"`
	Architectures       []string                     `json:"architectures,omitempty"`
	RequireSignedImages bool                         `json:"requireSignedImages,omitempty"`
}

type createImageSetResponse struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

type attachImageSetRequest struct {
	ExpectedGeneration *int64 `json:"expectedGeneration,omitempty"`
}

var errTargetGenerationMismatch = errors.New("mirror target generation changed")

func (s *Server) resolveCreateNamespace(raw string) (string, int, string) {
	ns := strings.TrimSpace(raw)
	if ns == "" && s.namespace != "" {
		ns = s.namespace
	}
	if ns == "" {
		return "", http.StatusBadRequest, "namespace is required"
	}
	if s.namespace != "" && ns != s.namespace {
		return "", http.StatusForbidden, fmt.Sprintf("namespace %q is outside this server's scope (%q)", ns, s.namespace)
	}
	if errs := validation.IsDNS1123Label(ns); len(errs) > 0 {
		return "", http.StatusBadRequest, fmt.Sprintf("invalid namespace %q: %s", ns, strings.Join(errs, "; "))
	}
	return ns, 0, ""
}

func writeWriteK8sError(w http.ResponseWriter, action string, err error) {
	switch {
	case apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case apierrors.IsForbidden(err):
		http.Error(w, err.Error(), http.StatusForbidden)
	case apierrors.IsNotFound(err):
		http.Error(w, err.Error(), http.StatusNotFound)
	case apierrors.IsAlreadyExists(err), apierrors.IsConflict(err):
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		oclog.Printf("%s: %v\n", action, err)
		http.Error(w, fmt.Sprintf("%s: %v", action, err), http.StatusInternalServerError)
	}
}

// handleCreateMirrorTarget creates a namespace-scoped MirrorTarget using the
// caller's Bearer token RBAC.
func (s *Server) handleCreateMirrorTarget(w http.ResponseWriter, r *http.Request) {
	c := s.clientForToken(requestToken(r))
	if c == nil {
		http.Error(w, "could not establish a Kubernetes client for the caller", http.StatusUnauthorized)
		return
	}

	var req createMirrorTargetRequest
	r.Body = http.MaxBytesReader(w, r.Body, maxCreateBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid request body: %v", err), http.StatusBadRequest)
		return
	}

	ns, status, msg := s.resolveCreateNamespace(req.Namespace)
	if status != 0 {
		http.Error(w, msg, status)
		return
	}

	name := strings.TrimSpace(req.Name)
	if name == "" {
		http.Error(w, "name is required", http.StatusBadRequest)
		return
	}
	if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
		http.Error(w, fmt.Sprintf("invalid name %q: %s", name, strings.Join(errs, "; ")), http.StatusBadRequest)
		return
	}

	registry := strings.TrimSpace(req.Registry)
	if registry == "" {
		http.Error(w, "registry is required", http.StatusBadRequest)
		return
	}

	if req.Concurrency != 0 && (req.Concurrency < 1 || req.Concurrency > 100) {
		http.Error(w, "concurrency must be between 1 and 100", http.StatusBadRequest)
		return
	}
	if req.BatchSize != 0 && (req.BatchSize < 1 || req.BatchSize > 100) {
		http.Error(w, "batchSize must be between 1 and 100", http.StatusBadRequest)
		return
	}

	var pollInterval *metav1.Duration
	if raw := strings.TrimSpace(req.PollInterval); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			http.Error(w, fmt.Sprintf("invalid pollInterval %q: %v", raw, err), http.StatusBadRequest)
			return
		}
		if d != 0 && d < 10*time.Minute {
			http.Error(w, "pollInterval must be 0s (disabled) or at least 10m", http.StatusBadRequest)
			return
		}
		pollInterval = &metav1.Duration{Duration: d}
	}

	var checkExistInterval *metav1.Duration
	if raw := strings.TrimSpace(req.CheckExistInterval); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			http.Error(w, fmt.Sprintf("invalid checkExistInterval %q: %v", raw, err), http.StatusBadRequest)
			return
		}
		if d < 10*time.Minute {
			http.Error(w, "checkExistInterval must be at least 10m", http.StatusBadRequest)
			return
		}
		checkExistInterval = &metav1.Duration{Duration: d}
	}

	var imageSets []string
	seen := make(map[string]bool, len(req.ImageSets))
	for _, raw := range req.ImageSets {
		ref := strings.TrimSpace(raw)
		if ref == "" {
			http.Error(w, "imageSets entries must not be empty", http.StatusBadRequest)
			return
		}
		if errs := validation.IsDNS1123Subdomain(ref); len(errs) > 0 {
			http.Error(w, fmt.Sprintf("invalid imageSet reference %q: %s", ref, strings.Join(errs, "; ")), http.StatusBadRequest)
			return
		}
		if !seen[ref] {
			seen[ref] = true
			imageSets = append(imageSets, ref)
		}
	}

	mt := &mirrorv1alpha1.MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      name,
		},
		Spec: mirrorv1alpha1.MirrorTargetSpec{
			Registry:           registry,
			ImageSets:          imageSets,
			Insecure:           req.Insecure,
			AuthSecret:         strings.TrimSpace(req.AuthSecret),
			Concurrency:        req.Concurrency,
			BatchSize:          req.BatchSize,
			PollInterval:       pollInterval,
			CheckExistInterval: checkExistInterval,
		},
	}

	if err := c.Create(r.Context(), mt); err != nil {
		writeWriteK8sError(w, "create MirrorTarget", err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(createMirrorTargetResponse{
		Namespace: mt.Namespace,
		Name:      mt.Name,
		Registry:  mt.Spec.Registry,
		ImageSets: mt.Spec.ImageSets,
	})
}

// handleCreateImageSet creates a namespace-scoped ImageSet using the caller's
// Bearer token RBAC.
func (s *Server) handleCreateImageSet(w http.ResponseWriter, r *http.Request) {
	c := s.clientForToken(requestToken(r))
	if c == nil {
		http.Error(w, "could not establish a Kubernetes client for the caller", http.StatusUnauthorized)
		return
	}

	var req createImageSetRequest
	r.Body = http.MaxBytesReader(w, r.Body, maxCreateBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid request body: %v", err), http.StatusBadRequest)
		return
	}

	ns, status, msg := s.resolveCreateNamespace(req.Namespace)
	if status != 0 {
		http.Error(w, msg, status)
		return
	}

	name := strings.TrimSpace(req.Name)
	if name == "" {
		http.Error(w, "name is required", http.StatusBadRequest)
		return
	}
	if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
		http.Error(w, fmt.Sprintf("invalid name %q: %s", name, strings.Join(errs, "; ")), http.StatusBadRequest)
		return
	}

	var additionalImages []mirrorv1alpha1.AdditionalImage
	for _, entry := range req.AdditionalImages {
		imgName := strings.TrimSpace(entry.Name)
		if imgName == "" {
			http.Error(w, "additionalImages entries must have a non-empty name", http.StatusBadRequest)
			return
		}
		additionalImages = append(additionalImages, mirrorv1alpha1.AdditionalImage{
			Name:       imgName,
			TargetRepo: strings.TrimSpace(entry.TargetRepo),
			TargetTag:  strings.TrimSpace(entry.TargetTag),
		})
	}

	var architectures []string
	seenArch := make(map[string]bool, len(req.Architectures))
	for _, raw := range req.Architectures {
		arch := strings.TrimSpace(raw)
		if arch == "" || seenArch[arch] {
			continue
		}
		seenArch[arch] = true
		architectures = append(architectures, arch)
	}

	is := &mirrorv1alpha1.ImageSet{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      name,
		},
		Spec: mirrorv1alpha1.ImageSetSpec{
			Mirror: mirrorv1alpha1.Mirror{
				AdditionalImages:    additionalImages,
				Architectures:       architectures,
				RequireSignedImages: req.RequireSignedImages,
			},
		},
	}

	if err := c.Create(r.Context(), is); err != nil {
		writeWriteK8sError(w, "create ImageSet", err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(createImageSetResponse{
		Namespace: is.Namespace,
		Name:      is.Name,
	})
}

// handleAttachImageSet attaches an existing same-namespace ImageSet to a
// MirrorTarget without replacing unrelated bindings. Conflicts are surfaced as
// 409 Conflict instead of overwriting concurrent changes.
func (s *Server) handleAttachImageSet(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	namespace, name, imageSet := vars["namespace"], vars["name"], vars["imageSet"]
	if s.namespace != "" && namespace != s.namespace {
		http.Error(w, "MirrorTarget not found", http.StatusNotFound)
		return
	}
	c := s.clientForToken(requestToken(r))
	if c == nil {
		http.Error(w, "could not establish a Kubernetes client for the caller", http.StatusUnauthorized)
		return
	}

	var req attachImageSetRequest
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, maxCreateBodyBytes)
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			http.Error(w, fmt.Sprintf("invalid request body: %v", err), http.StatusBadRequest)
			return
		}
	}

	// Verify the ImageSet exists in the same namespace.
	if err := c.Get(r.Context(), client.ObjectKey{Namespace: namespace, Name: imageSet}, &mirrorv1alpha1.ImageSet{}); err != nil {
		if apierrors.IsNotFound(err) {
			http.Error(w, fmt.Sprintf("ImageSet %q not found in namespace %q", imageSet, namespace), http.StatusNotFound)
			return
		}
		writeWriteK8sError(w, "get ImageSet", err)
		return
	}

	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		mt := &mirrorv1alpha1.MirrorTarget{}
		if err := c.Get(r.Context(), client.ObjectKey{Namespace: namespace, Name: name}, mt); err != nil {
			return err
		}
		if req.ExpectedGeneration != nil && mt.Generation != *req.ExpectedGeneration {
			return errTargetGenerationMismatch
		}
		if slices.Contains(mt.Spec.ImageSets, imageSet) {
			return nil
		}
		mt.Spec.ImageSets = append(mt.Spec.ImageSets, imageSet)
		return c.Update(r.Context(), mt)
	})
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, errTargetGenerationMismatch), apierrors.IsConflict(err):
		http.Error(w, "MirrorTarget changed; refresh and try again", http.StatusConflict)
	case apierrors.IsNotFound(err):
		http.Error(w, "MirrorTarget not found", http.StatusNotFound)
	default:
		writeWriteK8sError(w, "attach ImageSet", err)
	}
}
