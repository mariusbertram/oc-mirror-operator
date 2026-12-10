package resourceapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/gorilla/mux"
	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror"
	exportbuilder "github.com/mariusbertram/oc-mirror-operator/pkg/mirror/export/builder"
	"github.com/mariusbertram/oc-mirror-operator/pkg/oclog"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	exportRenderStateRendered  = "rendered"
	exportRenderStateRendering = "rendering"
	exportRenderStateFailed    = "failed"
	exportRenderStatePending   = "pending"

	exportArtifactStatusReady     = "ready"
	exportArtifactStatusMissing   = "missing"
	exportArtifactStatusForbidden = "forbidden"
	exportArtifactStatusFailed    = "failed"

	exportArtifactCategoryMirror = "mirror"

	exportConditionReady = "Ready"
)

// MirrorExportCondition describes a status condition on a MirrorExport.
type MirrorExportCondition struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	Reason             string `json:"reason,omitempty"`
	Message            string `json:"message,omitempty"`
	ObservedGeneration int64  `json:"observedGeneration,omitempty"`
	LastTransitionTime string `json:"lastTransitionTime,omitempty"`
}

// MirrorExportSummary is returned in list responses and embedded in detail responses.
type MirrorExportSummary struct {
	Name                  string                  `json:"name"`
	Namespace             string                  `json:"namespace"`
	Generation            int64                   `json:"generation"`
	ObservedGeneration    int64                   `json:"observedGeneration"`
	Stale                 bool                    `json:"stale"`
	RenderState           string                  `json:"renderState"`
	TotalImages           int                     `json:"totalImages"`
	DestinationRegistry   string                  `json:"destinationRegistry"`
	DestinationInsecure   bool                    `json:"destinationInsecure,omitempty"`
	SourceRegistry        string                  `json:"sourceRegistry,omitempty"`
	ArtifactsConfigMap    string                  `json:"artifactsConfigMap,omitempty"`
	LastRenderedSignature string                  `json:"lastRenderedSignature,omitempty"`
	LastTransitionTime    string                  `json:"lastTransitionTime,omitempty"`
	Conditions            []MirrorExportCondition `json:"conditions"`
}

// MirrorExportArtifact describes a single downloadable entry in the export's artifacts ConfigMap.
type MirrorExportArtifact struct {
	Key         string `json:"key"`
	Label       string `json:"label"`
	Category    string `json:"category"`
	MediaType   string `json:"mediaType"`
	Format      string `json:"format"`
	SizeBytes   int    `json:"sizeBytes"`
	URL         string `json:"url"`
	DownloadURL string `json:"downloadUrl"`
}

// MirrorExportDetail is returned by GET /api/v1/exports/{name}.
type MirrorExportDetail struct {
	MirrorExportSummary
	ResourceVersion          string                          `json:"resourceVersion,omitempty"`
	ArtifactsResourceVersion string                          `json:"artifactsResourceVersion,omitempty"`
	Spec                     mirrorv1alpha1.MirrorExportSpec `json:"spec"`
	ArtifactStatus           string                          `json:"artifactStatus"`
	ArtifactError            string                          `json:"artifactError,omitempty"`
	Artifacts                []MirrorExportArtifact          `json:"artifacts"`
}

type createMirrorExportRequest struct {
	Name      string                          `json:"name"`
	Namespace string                          `json:"namespace,omitempty"`
	Spec      mirrorv1alpha1.MirrorExportSpec `json:"spec"`
}

type updateMirrorExportRequest struct {
	ResourceVersion string `json:"resourceVersion,omitempty"`
	// ExpectedGeneration rejects the update if the spec changed since the caller
	// read it. Unlike resourceVersion it ignores status updates.
	ExpectedGeneration *int64                          `json:"expectedGeneration,omitempty"`
	Spec               mirrorv1alpha1.MirrorExportSpec `json:"spec"`
}

type exportValidationError struct {
	msg string
}

func (e *exportValidationError) Error() string { return e.msg }

func (s *Server) requireCallerClient(w http.ResponseWriter, r *http.Request) client.Client {
	c := s.clientForToken(requestToken(r))
	if c == nil {
		http.Error(w, "caller credentials required", http.StatusUnauthorized)
		return nil
	}
	return c
}

func (s *Server) exportNamespaceForRequest(r *http.Request, bodyNS string) (string, int, string) {
	queryNS := strings.TrimSpace(r.URL.Query().Get("namespace"))
	bodyNS = strings.TrimSpace(bodyNS)
	if s.namespace != "" {
		if queryNS != "" && queryNS != s.namespace {
			return "", http.StatusNotFound, "MirrorExport not found in deployment namespace"
		}
		if bodyNS != "" && bodyNS != s.namespace {
			return "", http.StatusBadRequest, fmt.Sprintf("namespace must match deployment namespace %q", s.namespace)
		}
		return s.namespace, 0, ""
	}
	if bodyNS != "" {
		return bodyNS, 0, ""
	}
	return queryNS, 0, ""
}

func (s *Server) lookupMirrorExport(ctx context.Context, c client.Client, namespace, name string) (*mirrorv1alpha1.MirrorExport, error) {
	if namespace != "" {
		me := &mirrorv1alpha1.MirrorExport{}
		return me, c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, me)
	}
	list := &mirrorv1alpha1.MirrorExportList{}
	if err := c.List(ctx, list); err != nil {
		return nil, err
	}
	var matches []mirrorv1alpha1.MirrorExport
	for _, item := range list.Items {
		if item.Name == name {
			matches = append(matches, item)
		}
	}
	if len(matches) == 0 {
		return nil, apierrors.NewNotFound(mirrorv1alpha1.GroupVersion.WithResource("mirrorexports").GroupResource(), name)
	}
	if len(matches) > 1 {
		return nil, apierrors.NewConflict(mirrorv1alpha1.GroupVersion.WithResource("mirrorexports").GroupResource(), name,
			fmt.Errorf("multiple MirrorExports named %q exist; specify namespace query parameter", name))
	}
	return &matches[0], nil
}

func mirrorExportSignature(me *mirrorv1alpha1.MirrorExport) string {
	mirrorSpecJSON, err := json.Marshal(me.Spec.Mirror)
	if err != nil {
		return ""
	}
	return exportbuilder.Signature(me, string(mirrorSpecJSON))
}

func findReadyCondition(conditions []metav1.Condition) *metav1.Condition {
	for i := range conditions {
		if conditions[i].Type == exportConditionReady {
			return &conditions[i]
		}
	}
	return nil
}

func effectiveObservedGeneration(me *mirrorv1alpha1.MirrorExport) int64 {
	if me.Status.ObservedGeneration > 0 {
		return me.Status.ObservedGeneration
	}
	if ready := findReadyCondition(me.Status.Conditions); ready != nil && ready.Status == metav1.ConditionTrue && ready.ObservedGeneration > 0 {
		return ready.ObservedGeneration
	}
	return 0
}

func classifyExportRenderState(me *mirrorv1alpha1.MirrorExport) string {
	ready := findReadyCondition(me.Status.Conditions)
	if ready == nil {
		if me.Status.LastRenderedSignature != "" && me.Status.ArtifactsConfigMap != "" {
			return exportRenderStateRendered
		}
		return exportRenderStatePending
	}
	if ready.Status == metav1.ConditionTrue {
		return exportRenderStateRendered
	}
	if ready.Reason == "ExportBuildRunning" {
		return exportRenderStateRendering
	}
	return exportRenderStateFailed
}

func isMirrorExportStale(me *mirrorv1alpha1.MirrorExport, hasArtifactData bool) bool {
	observed := effectiveObservedGeneration(me)
	hasRendered := me.Status.LastRenderedSignature != "" || observed > 0 || hasArtifactData
	if !hasRendered {
		return false
	}
	if me.Generation > 0 && observed > 0 && me.Generation != observed {
		return true
	}
	if me.Status.LastRenderedSignature != "" {
		if cur := mirrorExportSignature(me); cur != "" && cur != me.Status.LastRenderedSignature {
			return true
		}
	}
	if hasArtifactData {
		if ready := findReadyCondition(me.Status.Conditions); ready != nil && ready.Status != metav1.ConditionTrue {
			return true
		}
	}
	return false
}

func summarizeMirrorExport(me *mirrorv1alpha1.MirrorExport, hasArtifactData bool) MirrorExportSummary {
	conditions := make([]MirrorExportCondition, 0, len(me.Status.Conditions))
	var lastTransition string
	for _, c := range me.Status.Conditions {
		ts := ""
		if !c.LastTransitionTime.IsZero() {
			ts = c.LastTransitionTime.UTC().Format(time.RFC3339)
		}
		if c.Type == exportConditionReady {
			lastTransition = ts
		}
		conditions = append(conditions, MirrorExportCondition{
			Type:               c.Type,
			Status:             string(c.Status),
			Reason:             c.Reason,
			Message:            c.Message,
			ObservedGeneration: c.ObservedGeneration,
			LastTransitionTime: ts,
		})
	}
	sourceRegistry := ""
	if me.Spec.Source != nil {
		sourceRegistry = me.Spec.Source.Registry
	}
	return MirrorExportSummary{
		Name:                  me.Name,
		Namespace:             me.Namespace,
		Generation:            me.Generation,
		ObservedGeneration:    effectiveObservedGeneration(me),
		Stale:                 isMirrorExportStale(me, hasArtifactData),
		RenderState:           classifyExportRenderState(me),
		TotalImages:           me.Status.TotalImages,
		DestinationRegistry:   me.Spec.Destination.Registry,
		DestinationInsecure:   me.Spec.Destination.Insecure,
		SourceRegistry:        sourceRegistry,
		ArtifactsConfigMap:    me.Status.ArtifactsConfigMap,
		LastRenderedSignature: me.Status.LastRenderedSignature,
		LastTransitionTime:    lastTransition,
		Conditions:            conditions,
	}
}

func artifactsConfigMapName(me *mirrorv1alpha1.MirrorExport) string {
	if me.Status.ArtifactsConfigMap != "" {
		return me.Status.ArtifactsConfigMap
	}
	return me.Name + "-artifacts"
}

func isValidArtifactKey(key string) bool {
	if key == "" || strings.Contains(key, "/") || strings.Contains(key, "\\") ||
		strings.Contains(key, "..") || strings.ContainsRune(key, '\x00') ||
		strings.TrimSpace(key) != key {
		return false
	}
	return true
}

func classifyArtifact(exportName, namespace, key string, includeNS bool, size int) MirrorExportArtifact {
	escapedName := url.PathEscape(exportName)
	escapedKey := url.PathEscape(key)
	baseURL := fmt.Sprintf("/api/v1/exports/%s/artifacts/%s", escapedName, escapedKey)
	if includeNS && namespace != "" {
		baseURL += "?namespace=" + url.QueryEscape(namespace)
	}
	downloadURL := baseURL + "?download=1"
	if strings.Contains(baseURL, "?") {
		downloadURL = baseURL + "&download=1"
	}

	mediaType, format := artifactMediaType(key)
	category := "other"
	label := key
	switch {
	case key == "manifest.json":
		category = "manifest"
		label = "Resolved image manifest (manifest.json)"
	case key == "buildspec.json":
		category = "buildspec"
		label = "Catalog & graph build spec (buildspec.json)"
	case key == "idms.yaml":
		category = exportArtifactCategoryMirror
		label = "ImageDigestMirrorSet (idms.yaml)"
	case key == "itms.yaml":
		category = exportArtifactCategoryMirror
		label = "ImageTagMirrorSet (itms.yaml)"
	case key == "update-service.yaml":
		category = exportArtifactCategoryMirror
		label = "UpdateService (update-service.yaml)"
	case strings.HasPrefix(key, "catalogsource-") && strings.HasSuffix(key, ".yaml"):
		category = "catalog"
		slug := strings.TrimSuffix(strings.TrimPrefix(key, "catalogsource-"), ".yaml")
		label = fmt.Sprintf("CatalogSource (%s)", slug)
	case strings.HasPrefix(key, "clustercatalog-") && strings.HasSuffix(key, ".yaml"):
		category = "catalog"
		slug := strings.TrimSuffix(strings.TrimPrefix(key, "clustercatalog-"), ".yaml")
		label = fmt.Sprintf("ClusterCatalog (%s)", slug)
	}
	return MirrorExportArtifact{
		Key:         key,
		Label:       label,
		Category:    category,
		MediaType:   mediaType,
		Format:      format,
		SizeBytes:   size,
		URL:         baseURL,
		DownloadURL: downloadURL,
	}
}

func artifactMediaType(key string) (string, string) {
	lower := strings.ToLower(key)
	switch {
	case strings.HasSuffix(lower, ".json"):
		return "application/json", "json"
	case strings.HasSuffix(lower, ".yaml"), strings.HasSuffix(lower, ".yml"):
		return "application/yaml", "yaml"
	default:
		return "text/plain", "text"
	}
}

func artifactSortRank(key string) int {
	switch {
	case key == "manifest.json":
		return 0
	case key == "buildspec.json":
		return 1
	case key == "idms.yaml":
		return 2
	case key == "itms.yaml":
		return 3
	case key == "update-service.yaml":
		return 4
	case strings.HasPrefix(key, "catalogsource-"):
		return 5
	case strings.HasPrefix(key, "clustercatalog-"):
		return 6
	default:
		return 7
	}
}

func (s *Server) buildMirrorExportDetail(ctx context.Context, c client.Client, me *mirrorv1alpha1.MirrorExport) MirrorExportDetail {
	cmName := artifactsConfigMapName(me)
	cm := &corev1.ConfigMap{}
	artifacts := make([]MirrorExportArtifact, 0)
	var artifactStatus string
	artifactError := ""
	artifactsResourceVersion := ""
	hasArtifactData := false

	renderState := classifyExportRenderState(me)
	ready := findReadyCondition(me.Status.Conditions)

	// Only ever read the MirrorExport's artifacts ConfigMap — never Secrets or CA ConfigMaps.
	err := c.Get(ctx, client.ObjectKey{Namespace: me.Namespace, Name: cmName}, cm)
	switch {
	case err == nil:
		artifactsResourceVersion = cm.ResourceVersion
		keys := make([]string, 0, len(cm.Data))
		for k := range cm.Data {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			ri, rj := artifactSortRank(keys[i]), artifactSortRank(keys[j])
			if ri != rj {
				return ri < rj
			}
			return keys[i] < keys[j]
		})
		for _, k := range keys {
			artifacts = append(artifacts, classifyArtifact(me.Name, me.Namespace, k, s.namespace == "", len(cm.Data[k])))
		}
		hasArtifactData = len(artifacts) > 0
		switch {
		case renderState == exportRenderStateFailed:
			artifactStatus = exportArtifactStatusFailed
			if ready != nil && ready.Message != "" {
				artifactError = ready.Message
			}
		case hasArtifactData:
			artifactStatus = exportArtifactStatusReady
		default:
			artifactStatus = exportArtifactStatusMissing
		}
	case apierrors.IsForbidden(err):
		artifactStatus = exportArtifactStatusForbidden
		artifactError = fmt.Sprintf("caller lacks permission to read artifacts ConfigMap %q", cmName)
	case apierrors.IsNotFound(err):
		if renderState == exportRenderStateFailed {
			artifactStatus = exportArtifactStatusFailed
			if ready != nil && ready.Message != "" {
				artifactError = ready.Message
			}
		} else {
			artifactStatus = exportArtifactStatusMissing
		}
	default:
		artifactStatus = exportArtifactStatusFailed
		artifactError = err.Error()
	}

	summary := summarizeMirrorExport(me, hasArtifactData)
	if summary.ArtifactsConfigMap == "" {
		summary.ArtifactsConfigMap = cmName
	}

	return MirrorExportDetail{
		MirrorExportSummary:      summary,
		ResourceVersion:          me.ResourceVersion,
		ArtifactsResourceVersion: artifactsResourceVersion,
		Spec:                     me.Spec,
		ArtifactStatus:           artifactStatus,
		ArtifactError:            artifactError,
		Artifacts:                artifacts,
	}
}

func normalizeAndValidateExportSpec(spec *mirrorv1alpha1.MirrorExportSpec, existingHelm []mirrorv1alpha1.Repository) error {
	spec.Destination.Registry = strings.TrimSpace(spec.Destination.Registry)
	if spec.Destination.Registry == "" {
		return &exportValidationError{msg: "destination.registry is required"}
	}

	if spec.Source != nil {
		spec.Source.Registry = strings.TrimSpace(spec.Source.Registry)
		spec.Source.AuthSecret = strings.TrimSpace(spec.Source.AuthSecret)
		if spec.Source.CABundle != nil {
			spec.Source.CABundle.ConfigMapName = strings.TrimSpace(spec.Source.CABundle.ConfigMapName)
			spec.Source.CABundle.Key = strings.TrimSpace(spec.Source.CABundle.Key)
			if spec.Source.CABundle.ConfigMapName == "" && spec.Source.CABundle.Key == "" {
				spec.Source.CABundle = nil
			} else if spec.Source.CABundle.ConfigMapName == "" {
				return &exportValidationError{msg: "source.caBundle.configMapName is required when caBundle.key is set"}
			}
		}
		if spec.Source.Registry == "" && !spec.Source.Insecure && spec.Source.AuthSecret == "" && spec.Source.CABundle == nil {
			spec.Source = nil
		}
	}

	if _, err := mirror.CompileBlockedImages(spec.Mirror.BlockedImages); err != nil {
		return &exportValidationError{msg: err.Error()}
	}
	if err := validateChangedHelmImagePaths(existingHelm, spec.Mirror.Helm.Repositories); err != nil {
		return &exportValidationError{msg: err.Error()}
	}
	for _, op := range spec.Mirror.Operators {
		if strings.TrimSpace(op.Catalog) == "" {
			return &exportValidationError{msg: "each operator entry must specify a catalog image"}
		}
		for _, pkg := range op.Packages {
			if strings.TrimSpace(pkg.Name) == "" {
				return &exportValidationError{msg: fmt.Sprintf("operator %q has a package entry with an empty name", op.Catalog)}
			}
			if len(pkg.Bundles) > 0 && (len(pkg.Channels) > 0 || pkg.MinVersion != "" || pkg.MaxVersion != "" || pkg.PreviousVersions != 0) {
				return &exportValidationError{msg: fmt.Sprintf("package %q: bundles cannot be combined with channels, minVersion, maxVersion or previousVersions", pkg.Name)}
			}
		}
	}
	for _, ch := range spec.Mirror.Platform.Channels {
		if strings.TrimSpace(ch.Name) == "" {
			return &exportValidationError{msg: "each release channel must specify a name"}
		}
	}
	for _, img := range spec.Mirror.AdditionalImages {
		if strings.TrimSpace(img.Name) == "" {
			return &exportValidationError{msg: "each additional image must specify a name"}
		}
	}
	return nil
}

func writeExportK8sError(w http.ResponseWriter, action string, err error) {
	var valErr *exportValidationError
	var helmErr *helmValidationError
	switch {
	case errors.As(err, &valErr):
		http.Error(w, valErr.Error(), http.StatusBadRequest)
	case errors.As(err, &helmErr):
		http.Error(w, helmErr.Error(), http.StatusBadRequest)
	case apierrors.IsInvalid(err):
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
	case apierrors.IsBadRequest(err):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case apierrors.IsAlreadyExists(err):
		http.Error(w, err.Error(), http.StatusConflict)
	case apierrors.IsConflict(err):
		http.Error(w, err.Error(), http.StatusConflict)
	case apierrors.IsNotFound(err):
		http.Error(w, "MirrorExport not found", http.StatusNotFound)
	case apierrors.IsForbidden(err):
		http.Error(w, fmt.Sprintf("forbidden: %v", err), http.StatusForbidden)
	default:
		oclog.Printf("%s: %v\n", action, err)
		http.Error(w, fmt.Sprintf("%s: %v", action, err), http.StatusInternalServerError)
	}
}

func (s *Server) handleExportsList(w http.ResponseWriter, r *http.Request) {
	c := s.requireCallerClient(w, r)
	if c == nil {
		return
	}
	ns, errCode, errMsg := s.exportNamespaceForRequest(r, "")
	if errCode != 0 {
		http.Error(w, errMsg, errCode)
		return
	}

	list := &mirrorv1alpha1.MirrorExportList{}
	opts := []client.ListOption{}
	if ns != "" {
		opts = append(opts, client.InNamespace(ns))
	}
	if err := c.List(r.Context(), list, opts...); err != nil {
		writeExportK8sError(w, "list MirrorExports", err)
		return
	}

	summaries := make([]MirrorExportSummary, 0, len(list.Items))
	for i := range list.Items {
		summaries = append(summaries, summarizeMirrorExport(&list.Items[i], false))
	}
	sort.Slice(summaries, func(i, j int) bool {
		if summaries[i].Namespace != summaries[j].Namespace {
			return summaries[i].Namespace < summaries[j].Namespace
		}
		return summaries[i].Name < summaries[j].Name
	})
	writeJSON(w, summaries)
}

func (s *Server) handleExportCreate(w http.ResponseWriter, r *http.Request) {
	c := s.requireCallerClient(w, r)
	if c == nil {
		return
	}
	defer func() { _ = r.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}
	var req createMirrorExportRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}

	req.Name = strings.TrimSpace(req.Name)
	if errs := validation.IsDNS1123Subdomain(req.Name); len(errs) > 0 {
		http.Error(w, fmt.Sprintf("invalid MirrorExport name %q: %s", req.Name, strings.Join(errs, "; ")), http.StatusBadRequest)
		return
	}

	ns, errCode, errMsg := s.exportNamespaceForRequest(r, req.Namespace)
	if errCode != 0 {
		http.Error(w, errMsg, errCode)
		return
	}
	if ns == "" {
		http.Error(w, "namespace is required", http.StatusBadRequest)
		return
	}

	if err := normalizeAndValidateExportSpec(&req.Spec, nil); err != nil {
		writeExportK8sError(w, "validate MirrorExport", err)
		return
	}

	me := &mirrorv1alpha1.MirrorExport{
		ObjectMeta: metav1.ObjectMeta{
			Name:      req.Name,
			Namespace: ns,
		},
		Spec: req.Spec,
	}
	if err := c.Create(r.Context(), me); err != nil {
		writeExportK8sError(w, "create MirrorExport", err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(s.buildMirrorExportDetail(r.Context(), c, me))
}

func (s *Server) handleExportDetail(w http.ResponseWriter, r *http.Request) {
	c := s.requireCallerClient(w, r)
	if c == nil {
		return
	}
	ns, errCode, errMsg := s.exportNamespaceForRequest(r, "")
	if errCode != 0 {
		http.Error(w, errMsg, errCode)
		return
	}
	name := mux.Vars(r)["name"]
	me, err := s.lookupMirrorExport(r.Context(), c, ns, name)
	if err != nil {
		writeExportK8sError(w, "get MirrorExport", err)
		return
	}
	writeJSON(w, s.buildMirrorExportDetail(r.Context(), c, me))
}

func (s *Server) handleExportUpdate(w http.ResponseWriter, r *http.Request) {
	c := s.requireCallerClient(w, r)
	if c == nil {
		return
	}
	ns, errCode, errMsg := s.exportNamespaceForRequest(r, "")
	if errCode != 0 {
		http.Error(w, errMsg, errCode)
		return
	}
	name := mux.Vars(r)["name"]

	defer func() { _ = r.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}

	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(body, &rawMap); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	var req updateMirrorExportRequest
	if _, hasSpec := rawMap["spec"]; hasSpec {
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, "invalid JSON body", http.StatusBadRequest)
			return
		}
	} else {
		if err := json.Unmarshal(body, &req.Spec); err != nil {
			http.Error(w, "invalid JSON body", http.StatusBadRequest)
			return
		}
	}

	var updated *mirrorv1alpha1.MirrorExport
	updateOnce := func() error {
		me, err := s.lookupMirrorExport(r.Context(), c, ns, name)
		if err != nil {
			return err
		}
		if req.ResourceVersion != "" && me.ResourceVersion != "" && me.ResourceVersion != req.ResourceVersion {
			return apierrors.NewConflict(mirrorv1alpha1.GroupVersion.WithResource("mirrorexports").GroupResource(), name,
				errors.New("MirrorExport was modified concurrently; refresh and try again"))
		}
		if req.ExpectedGeneration != nil && me.Generation != *req.ExpectedGeneration {
			return apierrors.NewConflict(mirrorv1alpha1.GroupVersion.WithResource("mirrorexports").GroupResource(), name,
				errors.New("MirrorExport spec was modified concurrently; refresh and try again"))
		}
		specCopy := *req.Spec.DeepCopy()
		if err := normalizeAndValidateExportSpec(&specCopy, me.Spec.Mirror.Helm.Repositories); err != nil {
			return err
		}
		me.Spec = specCopy
		if err := c.Update(r.Context(), me); err != nil {
			return err
		}
		updated = me
		return nil
	}

	if req.ResourceVersion != "" {
		err = updateOnce()
	} else {
		err = retry.RetryOnConflict(retry.DefaultRetry, updateOnce)
	}
	if err != nil {
		writeExportK8sError(w, "update MirrorExport", err)
		return
	}

	writeJSON(w, s.buildMirrorExportDetail(r.Context(), c, updated))
}

func (s *Server) handleExportDelete(w http.ResponseWriter, r *http.Request) {
	c := s.requireCallerClient(w, r)
	if c == nil {
		return
	}
	ns, errCode, errMsg := s.exportNamespaceForRequest(r, "")
	if errCode != 0 {
		http.Error(w, errMsg, errCode)
		return
	}
	name := mux.Vars(r)["name"]
	me, err := s.lookupMirrorExport(r.Context(), c, ns, name)
	if err != nil {
		writeExportK8sError(w, "delete MirrorExport", err)
		return
	}
	if err := c.Delete(r.Context(), me); err != nil {
		writeExportK8sError(w, "delete MirrorExport", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleExportArtifact(w http.ResponseWriter, r *http.Request) {
	c := s.requireCallerClient(w, r)
	if c == nil {
		return
	}
	ns, errCode, errMsg := s.exportNamespaceForRequest(r, "")
	if errCode != 0 {
		http.Error(w, errMsg, errCode)
		return
	}
	vars := mux.Vars(r)
	name, key := vars["name"], vars["key"]
	if !isValidArtifactKey(key) {
		http.Error(w, "invalid artifact key", http.StatusBadRequest)
		return
	}

	me, err := s.lookupMirrorExport(r.Context(), c, ns, name)
	if err != nil {
		writeExportK8sError(w, "get MirrorExport", err)
		return
	}

	cmName := artifactsConfigMapName(me)
	cm := &corev1.ConfigMap{}
	if err := c.Get(r.Context(), client.ObjectKey{Namespace: me.Namespace, Name: cmName}, cm); err != nil {
		if apierrors.IsForbidden(err) {
			http.Error(w, fmt.Sprintf("forbidden: cannot read artifacts ConfigMap %q", cmName), http.StatusForbidden)
			return
		}
		if apierrors.IsNotFound(err) {
			http.Error(w, fmt.Sprintf("artifacts ConfigMap %q not found", cmName), http.StatusNotFound)
			return
		}
		writeExportK8sError(w, "get artifacts ConfigMap", err)
		return
	}

	content, ok := cm.Data[key]
	if !ok {
		http.Error(w, fmt.Sprintf("artifact %q not found", key), http.StatusNotFound)
		return
	}

	mediaType, _ := artifactMediaType(key)
	w.Header().Set("Content-Type", mediaType+"; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if isMirrorExportStale(me, true) {
		w.Header().Set("X-Mirror-Export-Stale", "true")
	} else {
		w.Header().Set("X-Mirror-Export-Stale", "false")
	}
	if dl := r.URL.Query().Get("download"); dl == "1" || dl == "true" {
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", fmt.Sprintf("%s-%s", me.Name, key)))
	}
	_, _ = io.WriteString(w, content)
}
