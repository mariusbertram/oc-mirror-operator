package resourceapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mariusbertram/oc-mirror-operator/pkg/oclog"

	"github.com/gorilla/mux"
	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/imagestate"
	mirrorresources "github.com/mariusbertram/oc-mirror-operator/pkg/mirror/resources"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgorest "k8s.io/client-go/rest"
	"k8s.io/client-go/util/jsonpath"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
)

// Include webpack chunks whose generated names begin with an underscore.
//
//go:embed all:plugin
var pluginFS embed.FS

type tokenClientEntry struct {
	c         client.Client
	expiresAt time.Time
}

type Server struct {
	client       client.Client
	namespace    string // empty = cluster-wide mode
	scheme       *runtime.Scheme
	baseCfg      *clientgorest.Config
	tokenClients sync.Map // sha256(token) -> *tokenClientEntry, TTL 5 min
	channelCache channelCacheState
}

// channelCacheState holds the in-memory cache for the OCP channel list.
type channelCacheState struct {
	mu        sync.Mutex
	entries   []ocpChannelEntry
	fetchedAt time.Time
}

// ocpChannelEntry describes a single OCP/OKD release channel returned by the
// /api/v1/releases/channels endpoint.
type ocpChannelEntry struct {
	Name    string `json:"name"`    // e.g. "stable-4.18"
	Type    string `json:"type"`    // "ocp" or "okd"
	Version string `json:"version"` // e.g. "4.18"
}

// githubContentEntry is a single item from the GitHub Contents API response.
type githubContentEntry struct {
	Name string `json:"name"`
	Type string `json:"type"` // "file" or "dir"
}

const platformTypeOKD = "okd"

// openshift/cincinnati-graph-data channels directory.
// See: https://github.com/openshift/cincinnati-graph-data/tree/master/channels
// It is a var (not const) so tests can replace it with a local httptest server.
var githubGraphDataChannelsURL = "https://api.github.com/repos/openshift/cincinnati-graph-data/contents/channels"

// channelCacheTTL controls how long the OCP channel list is cached before
// re-fetching from the upstream source.
const channelCacheTTL = time.Hour

// defaultOCPChannels is the built-in fallback list used when both the GitHub
// API and the ConfigMap override are unavailable (e.g. air-gapped clusters).
var defaultOCPChannels = func() []ocpChannelEntry {
	types := []string{"stable", "fast", "eus", "candidate"}
	versions := []string{"4.14", "4.15", "4.16", "4.17", "4.18", "4.19", "4.20", "4.21"}
	entries := make([]ocpChannelEntry, 0, len(versions)*len(types))
	for _, ver := range versions {
		minor, _ := strconv.Atoi(strings.Split(ver, ".")[1])
		for _, t := range types {
			if t == "eus" && minor%2 != 0 {
				continue
			}
			entries = append(entries, ocpChannelEntry{
				Name:    t + "-" + ver,
				Type:    "ocp",
				Version: ver,
			})
		}
	}
	return entries
}()

func NewServer(c client.Client, namespace string) *Server {
	cfg, _ := config.GetConfig()
	return &Server{
		client:    c,
		namespace: namespace,
		scheme:    c.Scheme(),
		baseCfg:   cfg,
	}
}

// NewServerClusterWide creates a Server that lists MirrorTargets across all namespaces.
// Used by the standalone dashboard binary.
func NewServerClusterWide(c client.Client) *Server {
	cfg, _ := config.GetConfig()
	return &Server{
		client:  c,
		scheme:  c.Scheme(),
		baseCfg: cfg,
	}
}

// LookupMirrorTarget fetches a MirrorTarget by name. In namespace-bound mode the
// stored namespace is used; in cluster-wide mode all namespaces are searched.
func (s *Server) LookupMirrorTarget(ctx context.Context, c client.Client, name string) (*mirrorv1alpha1.MirrorTarget, error) {
	if s.namespace != "" {
		mt := &mirrorv1alpha1.MirrorTarget{}
		return mt, c.Get(ctx, client.ObjectKey{Name: name, Namespace: s.namespace}, mt)
	}

	// Cluster-wide search: find by name in any namespace.
	list := &mirrorv1alpha1.MirrorTargetList{}
	if err := c.List(ctx, list); err != nil {
		return nil, err
	}
	for i := range list.Items {
		if list.Items[i].Name == name {
			return &list.Items[i], nil
		}
	}
	return nil, apierrors.NewNotFound(mirrorv1alpha1.GroupVersion.WithResource("mirrortargets").GroupResource(), name)
}

// clientForRequest builds a K8s client scoped to the caller's Bearer token.
// The token is read from X-Forwarded-Access-Token (set by oauth-proxy) or from
// the Authorization header (used by the Console Plugin SDK via consoleFetch).
// If neither is present, the server's own service-account client is returned.
//
// Clients are cached by token hash for 5 minutes to avoid creating a new HTTP
// connection pool on every request (the UI polls every 30 seconds).
func (s *Server) clientForRequest(r *http.Request) client.Client {
	if c := s.clientForToken(requestToken(r)); c != nil {
		return c
	}
	return s.client
}

// clientForToken never falls back to the server's service account.
func (s *Server) clientForToken(token string) client.Client {
	if token == "" {
		return nil
	}

	h := sha256.Sum256([]byte(token))
	key := hex.EncodeToString(h[:])

	now := time.Now()
	if v, ok := s.tokenClients.Load(key); ok {
		entry := v.(*tokenClientEntry)
		if entry.expiresAt.After(now) {
			return entry.c
		}
		s.tokenClients.Delete(key)
	}

	if s.baseCfg == nil {
		return nil
	}
	oclog.Printf("clientForRequest: creating new client for token (%d bytes)\n", len(token))
	cfg := clientgorest.CopyConfig(s.baseCfg)
	cfg.BearerToken = token
	cfg.BearerTokenFile = ""
	c, err := client.New(cfg, client.Options{Scheme: s.scheme})
	if err != nil {
		oclog.Printf("clientForRequest: failed to create client from token: %v\n", err)
		return nil
	}

	s.tokenClients.Store(key, &tokenClientEntry{c: c, expiresAt: now.Add(5 * time.Minute)})
	return c
}

// requestToken returns the caller's Bearer token from X-Forwarded-Access-Token
// (oauth-proxy) or the Authorization header (Console Plugin SDK), or "".
func requestToken(r *http.Request) string {
	if token := r.Header.Get("X-Forwarded-Access-Token"); token != "" {
		return token
	}
	return strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
}

// requireTokenForWrites rejects mutating requests that carry no Bearer token
// with 401. Without it such a request would fall back to the server's own
// service-account client (see clientForRequest) and act with the server's
// permissions instead of the caller's — harmless for a read-only service
// account, but a privilege escalation wherever the server runs with write
// access. Read requests keep the service-account fallback.
func requireTokenForWrites(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
		default:
			if requestToken(r) == "" {
				http.Error(w, "a Bearer token is required for write requests", http.StatusUnauthorized)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// TargetSummary is the JSON response for the targets list endpoint.
type TargetSummary struct {
	Namespace      string `json:"namespace"`
	Name           string `json:"name"`
	Registry       string `json:"registry"`
	TotalImages    int    `json:"totalImages"`
	MirroredImages int    `json:"mirroredImages"`
	PendingImages  int    `json:"pendingImages"`
	FailedImages   int    `json:"failedImages"`
}

// ConditionSummary is a condensed view of a metav1.Condition for the API.
type ConditionSummary struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

// CatalogSummary describes a single operator catalog tracked by a MirrorTarget.
type CatalogSummary struct {
	Slug                string   `json:"slug"`
	Source              string   `json:"source"`
	TargetImage         string   `json:"targetImage"`
	FilteredPackagesURL string   `json:"filteredPackagesUrl"`
	UpstreamPackagesURL string   `json:"upstreamPackagesUrl"`
	ImageSets           []string `json:"imageSets"`
}

// TargetDetail is the JSON response for a single target detail endpoint.
type TargetDetail struct {
	ResourceLookupIncomplete bool                  `json:"resourceLookupIncomplete,omitempty"`
	Namespace                string                `json:"namespace"`
	Name                     string                `json:"name"`
	Generation               int64                 `json:"generation,omitempty"`
	Registry                 string                `json:"registry"`
	TotalImages              int                   `json:"totalImages"`
	MirroredImages           int                   `json:"mirroredImages"`
	PendingImages            int                   `json:"pendingImages"`
	FailedImages             int                   `json:"failedImages"`
	Conditions               []ConditionSummary    `json:"conditions"`
	ImageSets                []ImageSetSummaryJSON `json:"imageSets"`
	Resources                []ResourceLink        `json:"resources"`
	ResourceDiagnostics      []ResourceDiagnostic  `json:"resourceDiagnostics,omitempty"`
	Catalogs                 []CatalogSummary      `json:"catalogs"`
	DeleteOnDetach           bool                  `json:"deleteOnDetach"`
}

// ResourceDiagnostic describes why an optional generated resource (such as
// UpdateService) could not be emitted for a target.
type ResourceDiagnostic struct {
	Resource string `json:"resource"`
	Message  string `json:"message"`
}

// ImageSetSummaryJSON is the per-ImageSet status info returned in JSON.
type ImageSetSummaryJSON struct {
	ConfiguredCatalogs []string       `json:"configuredCatalogs,omitempty"`
	Name               string         `json:"name"`
	Found              bool           `json:"found"`
	Total              int            `json:"total"`
	Mirrored           int            `json:"mirrored"`
	Pending            int            `json:"pending"`
	Failed             int            `json:"failed"`
	Resources          []ResourceLink `json:"resources"`
	Catalogs           []string       `json:"catalogs"`
	HasPlatform        bool           `json:"hasPlatform"`
	AwaitingReconcile  bool           `json:"awaitingReconcile,omitempty"`
}

// ResourceLink describes a downloadable resource.
type ResourceLink struct {
	CatalogSlug string `json:"catalogSlug,omitempty"`
	Name        string `json:"name"`
	URL         string `json:"url"`
	Type        string `json:"type"`
}

// FailedImageDetail describes a single failed or pending image with full details.
type FailedImageDetail struct {
	Destination       string `json:"destination"`
	Source            string `json:"source"`
	State             string `json:"state"`
	LastError         string `json:"lastError,omitempty"`
	RetryCount        int    `json:"retryCount,omitempty"`
	PermanentlyFailed bool   `json:"permanentlyFailed,omitempty"`
	// NextRetryAt is when a failed image is retried next (RFC 3339), while
	// it waits out its retry backoff.
	NextRetryAt string `json:"nextRetryAt,omitempty"`
	ImageSet    string `json:"imageSet"`
}

// ImageFailuresResponse is the JSON response for the image failures endpoint.
type ImageFailuresResponse struct {
	Failed  []FailedImageDetail `json:"failed"`
	Pending []FailedImageDetail `json:"pending"`
}

// RegisterAPIRoutes registers all JSON API and raw-resource routes onto r.
// It does not add any static-asset handler, so callers can append their own.
func (s *Server) RegisterAPIRoutes(r *mux.Router) {
	// Legacy redirect
	r.PathPrefix("/resources/{imageset}/").HandlerFunc(s.handleLegacyRedirect)

	// API endpoints – JSON metadata
	api := r.PathPrefix("/api/v1").Subrouter()
	api.Use(requireTokenForWrites)
	api.HandleFunc("/targets", s.handleTargetsList).Methods("GET")
	api.HandleFunc("/targets", s.handleCreateMirrorTarget).Methods("POST")
	api.HandleFunc("/imagesets", s.handleImageSetsList).Methods("GET")
	api.HandleFunc("/exports", s.handleExportsList).Methods("GET")
	api.HandleFunc("/exports", s.handleExportCreate).Methods("POST")
	api.HandleFunc("/exports/{name}", s.handleExportDetail).Methods("GET")
	api.HandleFunc("/exports/{name}", s.handleExportUpdate).Methods("PUT", "PATCH")
	api.HandleFunc("/exports/{name}", s.handleExportDelete).Methods("DELETE")
	api.HandleFunc("/exports/{name}/artifacts/{key}", s.handleExportArtifact).Methods("GET")
	api.HandleFunc("/imagesets", s.handleCreateImageSet).Methods("POST")
	api.HandleFunc("/targets/{namespace}/{name}/imagesets/{imageSet}/attach", s.handleAttachImageSet).Methods("PATCH")
	api.HandleFunc("/targets/{namespace}/{name}/imagesets/{imageSet}/detach", s.handleDetachImageSet).Methods("PATCH")
	api.HandleFunc("/targets/{mt}", s.handleTargetDetail).Methods("GET")
	api.HandleFunc("/image-queue", s.handleImageQueue).Methods("GET")
	api.HandleFunc("/targets/{mt}/image-failures", s.handleImageFailures).Methods("GET")
	api.HandleFunc("/targets/{mt}/progress", s.handleTargetProgress).Methods("GET")
	api.HandleFunc("/targets/{namespace}/{name}/spec", s.handleGetMirrorTargetSpec).Methods("GET")
	api.HandleFunc("/targets/{namespace}/{name}/spec", s.handlePatchMirrorTargetSpec).Methods("PATCH")
	api.HandleFunc("/targets/{namespace}/{name}/cleanup", s.handleGetMirrorTargetCleanup).Methods("GET")
	api.HandleFunc("/targets/{namespace}/{name}/cleanup", s.handlePatchMirrorTargetCleanup).Methods("PATCH")

	// Edit endpoints (token-scoped writes — RBAC of the requesting user applies)
	api.HandleFunc("/imagesets/{namespace}/{name}/catalogs/{slug}/packages", s.handleGetPackageConstraints).Methods("GET")
	api.HandleFunc("/imagesets/{namespace}/{name}/catalogs/{slug}/packages", s.handlePatchCatalogPackages).Methods("PATCH")
	api.HandleFunc("/imagesets/{namespace}/{name}/operators", s.handleGetOperators).Methods("GET")
	api.HandleFunc("/imagesets/{namespace}/{name}/operators", s.handlePatchOperators).Methods("PATCH")
	api.HandleFunc("/imagesets/{namespace}/{name}/health", s.handleImageSetHealth).Methods("GET")
	api.HandleFunc("/imagesets/{namespace}/{name}/settings", s.handleGetImageSetSettings).Methods("GET")
	api.HandleFunc("/imagesets/{namespace}/{name}/settings", s.handlePatchImageSetSettings).Methods("PATCH")
	api.HandleFunc("/imagesets/{namespace}/{name}/recollect", s.handleTriggerRecollect).Methods("PATCH")
	api.HandleFunc("/imagesets/{namespace}/{name}/force-resync", s.handleTriggerForceResync).Methods("PATCH")
	api.HandleFunc("/releases/channels", s.handleGetOCPChannels).Methods("GET")
	api.HandleFunc("/imagesets/{namespace}/{name}/releases", s.handleGetReleases).Methods("GET")
	api.HandleFunc("/imagesets/{namespace}/{name}/releases", s.handlePatchReleases).Methods("PATCH")
	api.HandleFunc("/imagesets/{namespace}/{name}/helm", s.handleGetHelm).Methods("GET")
	api.HandleFunc("/imagesets/{namespace}/{name}/helm", s.handlePatchHelm).Methods("PATCH")
	api.HandleFunc("/imagesets/{namespace}/{name}/blocked-images", s.handleGetBlockedImages).Methods("GET")
	api.HandleFunc("/imagesets/{namespace}/{name}/blocked-images", s.handlePatchBlockedImages).Methods("PATCH")
	api.HandleFunc("/imagesets/{namespace}/{name}/additional-images", s.handleGetAdditionalImages).Methods("GET")
	api.HandleFunc("/imagesets/{namespace}/{name}/additional-images", s.handlePatchAdditionalImages).Methods("PATCH")
	api.HandleFunc("/imagesets/{namespace}/{name}", s.handleDeleteImageSet).Methods("DELETE")

	// Catalog browsing endpoints
	api.HandleFunc("/targets/{mt}/catalogs/{slug}/packages.json", s.handleFilteredCatalogPackages).Methods("GET")
	api.HandleFunc("/targets/{mt}/catalogs/{slug}/upstream-packages.json", s.handleUpstreamCatalogPackages).Methods("GET")

	// Release GPG signatures
	api.HandleFunc("/targets/{mt}/signatures.yaml", s.handleSignatures).Methods("GET")

	// OpenShift Update Service manifest
	api.HandleFunc("/targets/{mt}/update-service.yaml", s.handleUpdateService).Methods("GET")

	// Raw resource endpoints – YAML/JSON from ConfigMaps (legacy {is} segment kept for compat)
	api.HandleFunc("/targets/{mt}/imagesets/{is}/idms.yaml", s.handleIDMS).Methods("GET")
	api.HandleFunc("/targets/{mt}/imagesets/{is}/itms.yaml", s.handleITMS).Methods("GET")
	api.HandleFunc("/targets/{mt}/imagesets/{is}/update-service.yaml", s.handleUpdateService).Methods("GET")
	api.HandleFunc("/targets/{mt}/imagesets/{is}/catalogs/{slug}/catalogsource.yaml", s.handleCatalogSource).Methods("GET")
	api.HandleFunc("/targets/{mt}/imagesets/{is}/catalogs/{slug}/clustercatalog.yaml", s.handleClusterCatalog).Methods("GET")
	api.HandleFunc("/targets/{mt}/imagesets/{is}/catalogs/{slug}/upstream-packages.json", s.handleUpstreamCatalogPackages).Methods("GET")
	api.HandleFunc("/targets/{mt}/imagesets/{is}/catalogs/{slug}/packages.json", s.handleFilteredCatalogPackages).Methods("GET")
}

func (s *Server) RegisterRoutes(r *mux.Router) {
	s.RegisterAPIRoutes(r)
}

// RegisterPluginStaticRoutes appends a catch-all route that serves embedded
// Console Plugin static assets. Must be called after RegisterAPIRoutes so that
// the more-specific API routes take precedence.
func RegisterPluginStaticRoutes(r *mux.Router) {
	pluginSub, err := fs.Sub(pluginFS, "plugin")
	if err != nil {
		oclog.Printf("RegisterPluginStaticRoutes: failed to sub pluginFS: %v\n", err)
		return
	}
	r.PathPrefix("/").Handler(http.FileServer(http.FS(pluginSub)))
}

func (s *Server) Run(ctx context.Context) {
	s.RunOn(ctx, ":8081")
}

// RunOn starts the HTTP server on the given address and blocks until ctx is done.
func (s *Server) RunOn(ctx context.Context, addr string) {
	r := mux.NewRouter()
	s.RegisterRoutes(r)

	srv := &http.Server{
		Addr:              addr,
		Handler:           r,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			oclog.Printf("Resource API listen error: %v\n", err)
		}
	}()

	oclog.Printf("Resource API started on %s\n", addr)
	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}

// --- JSON API handlers ---

func (s *Server) handleTargetsList(w http.ResponseWriter, r *http.Request) {
	c := s.clientForRequest(r)
	list := &mirrorv1alpha1.MirrorTargetList{}
	listOpts := []client.ListOption{}
	if s.namespace != "" {
		listOpts = append(listOpts, client.InNamespace(s.namespace))
	}
	if err := c.List(r.Context(), list, listOpts...); err != nil {
		oclog.Printf("handleTargetsList: client.List failed: %v\n", err)
		if apierrors.IsForbidden(err) {
			http.Error(w, "forbidden: insufficient permissions", http.StatusForbidden)
		} else {
			http.Error(w, fmt.Sprintf("failed to list MirrorTargets: %v", err), http.StatusInternalServerError)
		}
		return
	}
	oclog.Printf("handleTargetsList: found %d targets\n", len(list.Items))

	targets := make([]TargetSummary, 0, len(list.Items))
	for _, mt := range list.Items {
		targets = append(targets, TargetSummary{
			Namespace:      mt.Namespace,
			Name:           mt.Name,
			Registry:       mt.Spec.Registry,
			TotalImages:    mt.Status.TotalImages,
			MirroredImages: mt.Status.MirroredImages,
			PendingImages:  mt.Status.PendingImages,
			FailedImages:   mt.Status.FailedImages,
		})
	}

	writeJSON(w, targets)
}

type imageSetInventoryRow struct {
	Namespace  string `json:"namespace"`
	TargetName string `json:"targetName,omitempty"`
	ImageSetSummaryJSON
}

// Build the inventory from the CRs and desired target bindings, not from stale status.
func inventoryRows(imageSets []mirrorv1alpha1.ImageSet, targets []mirrorv1alpha1.MirrorTarget) []imageSetInventoryRow {
	bindings := map[client.ObjectKey][]imageSetInventoryRow{}
	for _, mt := range targets {
		status := imageSetStatusByName(mt.Status.ImageSetStatuses)
		for _, name := range mt.Spec.ImageSets {
			key := client.ObjectKey{Namespace: mt.Namespace, Name: name}
			bindings[key] = append(bindings[key], imageSetInventoryRow{
				Namespace: mt.Namespace, TargetName: mt.Name,
				ImageSetSummaryJSON: summaryForImageSet(name, status),
			})
		}
	}
	rows := make([]imageSetInventoryRow, 0, len(imageSets))
	for _, is := range imageSets {
		attached := bindings[client.ObjectKeyFromObject(&is)]
		if len(attached) == 0 {
			rows = append(rows, imageSetInventoryRow{Namespace: is.Namespace, ImageSetSummaryJSON: ImageSetSummaryJSON{Name: is.Name, Found: true}})
			continue
		}
		for _, row := range attached {
			if !row.Found {
				// The CR exists; a missing summary can result from an earlier reconcile.
				row.AwaitingReconcile = true
				row.Found = true
			}
			rows = append(rows, row)
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.TargetName < b.TargetName
	})
	return rows
}

func imageSetStatusByName(statuses []mirrorv1alpha1.ImageSetStatusSummary) map[string]mirrorv1alpha1.ImageSetStatusSummary {
	out := make(map[string]mirrorv1alpha1.ImageSetStatusSummary, len(statuses))
	for _, item := range statuses {
		out[item.Name] = item
	}
	return out
}

func summaryForImageSet(name string, statuses map[string]mirrorv1alpha1.ImageSetStatusSummary) ImageSetSummaryJSON {
	status, observed := statuses[name]
	return ImageSetSummaryJSON{
		Name: name, Found: status.Found, Total: status.Total, Mirrored: status.Mirrored,
		Pending: status.Pending, Failed: status.Failed, AwaitingReconcile: !observed,
		Resources: []ResourceLink{}, Catalogs: []string{},
	}
}

func (s *Server) handleImageSetsList(w http.ResponseWriter, r *http.Request) {
	c := s.clientForRequest(r)
	opts := []client.ListOption{}
	if s.namespace != "" {
		opts = append(opts, client.InNamespace(s.namespace))
	}
	var sets mirrorv1alpha1.ImageSetList
	var targets mirrorv1alpha1.MirrorTargetList
	for _, list := range []client.ObjectList{&sets, &targets} {
		if err := c.List(r.Context(), list, opts...); err != nil {
			if apierrors.IsForbidden(err) {
				http.Error(w, "permission to list ImageSets and MirrorTargets is required", http.StatusForbidden)
			} else {
				http.Error(w, "failed to load ImageSet inventory", http.StatusInternalServerError)
			}
			return
		}
	}
	writeJSON(w, inventoryRows(sets.Items, targets.Items))
}

// handleDetachImageSet only removes the reference on the requested target. A
// Kubernetes Update with resourceVersion and a fresh retry preserves concurrent
// updates and does not modify or delete the referenced ImageSet.
func (s *Server) handleDetachImageSet(w http.ResponseWriter, r *http.Request) {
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
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		mt := &mirrorv1alpha1.MirrorTarget{}
		if err := c.Get(r.Context(), client.ObjectKey{Namespace: namespace, Name: name}, mt); err != nil {
			return err
		}
		remaining := make([]string, 0, len(mt.Spec.ImageSets))
		for _, ref := range mt.Spec.ImageSets {
			if ref != imageSet {
				remaining = append(remaining, ref)
			}
		}
		if len(remaining) == len(mt.Spec.ImageSets) {
			return nil
		}
		mt.Spec.ImageSets = remaining
		return c.Update(r.Context(), mt)
	})
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case apierrors.IsNotFound(err):
		http.Error(w, "MirrorTarget not found", http.StatusNotFound)
	case apierrors.IsForbidden(err):
		http.Error(w, "permission to update this MirrorTarget is required", http.StatusForbidden)
	case apierrors.IsConflict(err):
		http.Error(w, "MirrorTarget changed; refresh and try again", http.StatusConflict)
	default:
		oclog.Printf("detach ImageSet: %v\n", err)
		http.Error(w, "failed to update MirrorTarget", http.StatusInternalServerError)
	}
}

func (s *Server) handleTargetDetail(w http.ResponseWriter, r *http.Request) {
	c := s.clientForRequest(r)
	vars := mux.Vars(r)
	mtName := vars["mt"]

	mt, err := s.LookupMirrorTarget(r.Context(), c, mtName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			http.Error(w, "MirrorTarget not found", http.StatusNotFound)
		} else if apierrors.IsForbidden(err) {
			http.Error(w, "forbidden: insufficient permissions", http.StatusForbidden)
		} else {
			http.Error(w, fmt.Sprintf("get MirrorTarget: %v", err), http.StatusInternalServerError)
		}
		return
	}
	ns := mt.Namespace

	// Build resource links and diagnostics from the resources ConfigMap
	cmName := fmt.Sprintf("oc-mirror-%s-resources", mtName)
	cm := &corev1.ConfigMap{}
	resources := make([]ResourceLink, 0)
	var resourceDiagnostics []ResourceDiagnostic
	incomplete := false
	if err := c.Get(r.Context(), client.ObjectKey{Name: cmName, Namespace: ns}, cm); err == nil {
		resources = buildResourceLinks(mtName, cm)
		resourceDiagnostics = extractResourceDiagnostics(cm)
	} else if !apierrors.IsNotFound(err) {
		incomplete = true
	}

	// Add signature resource link if the signatures ConfigMap exists and has data.
	sigCM := &corev1.ConfigMap{}
	if err := c.Get(r.Context(), client.ObjectKey{Name: mtName + "-signatures", Namespace: ns}, sigCM); err == nil && len(sigCM.BinaryData) > 0 {
		resources = append(resources, ResourceLink{
			Name: fmt.Sprintf("Signatures (%d releases)", len(sigCM.BinaryData)),
			URL:  fmt.Sprintf("/api/v1/targets/%s/signatures.yaml", mtName),
			Type: "yaml",
		})
	} else if err != nil && !apierrors.IsNotFound(err) {
		incomplete = true
	}

	// Build catalog ↔ ImageSet ownership maps.
	// We derive this from the actual packages ConfigMaps (which store the source
	// catalog reference) so the slugs are always consistent with the stored CM labels,
	// regardless of any CatalogSlug format changes between operator versions.
	preCatalogCMs := &corev1.ConfigMapList{}
	if err := c.List(r.Context(), preCatalogCMs,
		client.InNamespace(ns),
		client.MatchingLabels{"oc-mirror.openshift.io/mirrortarget": mtName},
	); err != nil {
		incomplete = true
	}
	var isList mirrorv1alpha1.ImageSetList
	if err := c.List(r.Context(), &isList, client.InNamespace(ns)); err != nil {
		incomplete = true
	}
	catalogToISes, iseToCatalogs, iseToConfigured := buildCatalogOwnershipMaps(isList.Items, mt, preCatalogCMs.Items)

	// Discover per-catalog ConfigMaps to build catalog summaries (reuse the already-fetched list).
	catalogs := make([]CatalogSummary, 0)
	seen := make(map[string]bool)
	for _, pcm := range preCatalogCMs.Items {
		slug, ok := pcm.Labels["oc-mirror.openshift.io/catalog-packages"]
		if !ok || slug == "" {
			continue
		}
		if seen[slug] {
			continue
		}
		seen[slug] = true
		base := fmt.Sprintf("/api/v1/targets/%s/catalogs/%s", mtName, slug)
		isesForSlug := catalogToISes[slug]
		if isesForSlug == nil {
			isesForSlug = []string{}
		}
		var source, targetImage string
		if data, ok := pcm.Data["packages.json"]; ok {
			var pkgResp mirrorresources.CatalogPackagesResponse
			if err := json.Unmarshal([]byte(data), &pkgResp); err == nil {
				source = pkgResp.Catalog
				targetImage = pkgResp.TargetImage
			}
		}
		catalogs = append(catalogs, CatalogSummary{
			Slug:                slug,
			Source:              source,
			TargetImage:         targetImage,
			FilteredPackagesURL: base + "/packages.json",
			UpstreamPackagesURL: base + "/upstream-packages.json",
			ImageSets:           isesForSlug,
		})
		resources = append(resources, ResourceLink{
			Name: fmt.Sprintf("Packages (%s)", slug),
			URL:  base + "/packages.json",
			Type: "json",
		})
	}

	// Map CRD conditions to summary structs.
	conditions := make([]ConditionSummary, 0, len(mt.Status.Conditions))
	for _, c := range mt.Status.Conditions {
		conditions = append(conditions, ConditionSummary{
			Type:    c.Type,
			Status:  string(c.Status),
			Reason:  c.Reason,
			Message: c.Message,
		})
	}

	// Index every observed ImageSet in the namespace (not only this target's).
	// Key presence is also used below to determine entry.Found for ImageSets
	// that are still awaiting their first reconciliation.
	hasPlatformMap := make(map[string]bool, len(isList.Items))
	for _, is := range isList.Items {
		hasPlatformMap[is.Name] = len(is.Spec.Mirror.Platform.Channels) > 0
	}

	// Index which slugs have a backing packages ConfigMap so we can omit
	// "pending" entries (operator configured but not yet mirrored).
	slugsWithCM := make(map[string]bool, len(catalogs))
	for _, c := range catalogs {
		slugsWithCM[c.Slug] = true
	}

	statusByName := imageSetStatusByName(mt.Status.ImageSetStatuses)
	imageSets := make([]ImageSetSummaryJSON, 0, len(mt.Spec.ImageSets))
	for _, name := range mt.Spec.ImageSets {
		entry := summaryForImageSet(name, statusByName)
		entry.HasPlatform = hasPlatformMap[name]
		entry.Resources, entry.ConfiguredCatalogs = catalogResourcesForImageSet(resources, iseToConfigured[name])
		// Before the first reconciliation, an observed CR is already editable.
		if entry.AwaitingReconcile {
			_, entry.Found = hasPlatformMap[name]
		}
		for _, slug := range iseToCatalogs[name] {
			if slugsWithCM[slug] {
				entry.Catalogs = append(entry.Catalogs, slug)
			}
		}
		imageSets = append(imageSets, entry)
	}

	detail := TargetDetail{
		ResourceLookupIncomplete: incomplete,
		Namespace:                ns,
		Name:                     mt.Name,
		Generation:               mt.Generation,
		Registry:                 mt.Spec.Registry,
		TotalImages:              mt.Status.TotalImages,
		MirroredImages:           mt.Status.MirroredImages,
		PendingImages:            mt.Status.PendingImages,
		FailedImages:             mt.Status.FailedImages,
		Conditions:               conditions,
		ImageSets:                imageSets,
		Resources:                resources,
		ResourceDiagnostics:      resourceDiagnostics,
		Catalogs:                 catalogs,
		DeleteOnDetach:           mt.Annotations[mirrorv1alpha1.CleanupPolicyAnnotation] == mirrorv1alpha1.CleanupPolicyDelete,
	}

	writeJSON(w, detail)
}

// configuredCatalog tracks both slug forms for a single configured operator
// catalog: cmSlug from the packages ConfigMap label (which can be a legacy
// format) and currentSlug from mirrorresources.CatalogSlug(source), which
// saveGlobalResources uses for keys in the resources ConfigMap.
type configuredCatalog struct {
	cmSlug      string
	currentSlug string
}

// buildCatalogOwnershipMaps derives the catalog↔ImageSet association from the
// already-fetched packages ConfigMap list and the ImageSet operator specs.
// It returns three maps: slug→[]imageSetName, imageSetName→[]slug (keyed to
// packages ConfigMap slugs), and imageSetName→[]configuredCatalog (carrying
// both the packages label slug and the current CatalogSlug).
func buildCatalogOwnershipMaps(sets []mirrorv1alpha1.ImageSet, mt *mirrorv1alpha1.MirrorTarget, cms []corev1.ConfigMap) (map[string][]string, map[string][]string, map[string][]configuredCatalog) {
	catalogToISes := make(map[string][]string)
	iseToCatalogs := make(map[string][]string)
	iseToConfigured := make(map[string][]configuredCatalog)

	sourceCatalogToSlug := make(map[string]string)
	for _, pcm := range cms {
		slug, ok := pcm.Labels["oc-mirror.openshift.io/catalog-packages"]
		if !ok || slug == "" {
			continue
		}
		if data, ok := pcm.Data["packages.json"]; ok {
			var pkgResp mirrorresources.CatalogPackagesResponse
			if jsonErr := json.Unmarshal([]byte(data), &pkgResp); jsonErr == nil && pkgResp.Catalog != "" {
				sourceCatalogToSlug[pkgResp.Catalog] = slug
			}
		}
	}

	for _, is := range sets {
		if !slices.Contains(mt.Spec.ImageSets, is.Name) {
			continue
		}
		for _, op := range is.Spec.Mirror.Operators {
			currentSlug := mirrorresources.CatalogSlug(op.Catalog)
			slug := sourceCatalogToSlug[op.Catalog]
			if slug == "" {
				slug = currentSlug
			}
			catalogToISes[slug] = append(catalogToISes[slug], is.Name)
			iseToCatalogs[is.Name] = append(iseToCatalogs[is.Name], slug)
			iseToConfigured[is.Name] = append(iseToConfigured[is.Name], configuredCatalog{
				cmSlug:      slug,
				currentSlug: currentSlug,
			})
		}
	}
	return catalogToISes, iseToCatalogs, iseToConfigured
}

func (s *Server) handleImageFailures(w http.ResponseWriter, r *http.Request) {
	c := s.clientForRequest(r)
	vars := mux.Vars(r)
	mtName := vars["mt"]

	mt, err := s.LookupMirrorTarget(r.Context(), c, mtName)
	if err != nil {
		if apierrors.IsForbidden(err) {
			http.Error(w, "forbidden: insufficient permissions", http.StatusForbidden)
		} else if apierrors.IsNotFound(err) {
			http.Error(w, "MirrorTarget not found", http.StatusNotFound)
		} else {
			http.Error(w, fmt.Sprintf("failed to get MirrorTarget: %v", err), http.StatusInternalServerError)
		}
		return
	}

	var failed, pending []FailedImageDetail

	// Each ImageSet owns its own state ConfigMap; load them individually
	// rather than a consolidated per-target blob.
	for _, isName := range mt.Spec.ImageSets {
		state, err := imagestate.Load(r.Context(), c, mt.Namespace, mt.Name, isName)
		if err != nil {
			if apierrors.IsForbidden(err) {
				http.Error(w, "forbidden: insufficient permissions", http.StatusForbidden)
			} else {
				http.Error(w, fmt.Sprintf("Failed to load image state for imageset %s: %v", isName, err), http.StatusInternalServerError)
			}
			return
		}

		for destination, entry := range state {
			if entry == nil || entry.State == "Mirrored" {
				continue
			}

			detail := queueDetail(destination, isName, entry)

			if entry.PermanentlyFailed {
				failed = append(failed, detail)
			} else {
				pending = append(pending, detail)
			}
		}
	}

	response := ImageFailuresResponse{
		Failed:  failed,
		Pending: pending,
	}

	writeJSON(w, response)
}

// --- Raw resource handlers ---

// TargetProgress is the aggregated progress summary for a MirrorTarget.
type TargetProgress struct {
	ImageSets  []ImageSetProgress `json:"imageSets"`
	Total      int                `json:"total"`
	Mirrored   int                `json:"mirrored"`
	Pending    int                `json:"pending"`
	Failed     int                `json:"failed"`
	Percent    float64            `json:"percent"`
	EtaSeconds *float64           `json:"etaSeconds,omitempty"`
	LastErrors []string           `json:"lastErrors,omitempty"`
}

// ImageSetProgress is the per-ImageSet contribution to TargetProgress.
type ImageSetProgress struct {
	Name     string  `json:"name"`
	Total    int     `json:"total"`
	Mirrored int     `json:"mirrored"`
	Pending  int     `json:"pending"`
	Failed   int     `json:"failed"`
	Percent  float64 `json:"percent"`
}

// handleTargetProgress returns a single "how far along / what is failing
// right now" view for long-running first mirrors — the summary a console
// would show, exposed for vanilla-Kubernetes users via curl.
func (s *Server) handleTargetProgress(w http.ResponseWriter, r *http.Request) {
	c := s.clientForRequest(r)
	vars := mux.Vars(r)
	mt, err := s.LookupMirrorTarget(r.Context(), c, vars["mt"])
	if err != nil {
		if apierrors.IsForbidden(err) {
			http.Error(w, "forbidden: insufficient permissions", http.StatusForbidden)
		} else if apierrors.IsNotFound(err) {
			http.Error(w, "MirrorTarget not found", http.StatusNotFound)
		} else {
			http.Error(w, fmt.Sprintf("failed to get MirrorTarget: %v", err), http.StatusInternalServerError)
		}
		return
	}

	progress := TargetProgress{ImageSets: make([]ImageSetProgress, 0, len(mt.Spec.ImageSets))}
	now := time.Now()
	// Throughput baseline: the oldest ImageSet state ConfigMap creation time
	// gives a rough "since when has this been running". Anchored at 0 the ETA
	// would be nonsensical, so it is only computed with a positive baseline.
	var oldestCreated *time.Time
	for _, isName := range mt.Spec.ImageSets {
		isp := ImageSetProgress{Name: isName}
		state, err := imagestate.Load(r.Context(), c, mt.Namespace, mt.Name, isName)
		if err != nil {
			http.Error(w, fmt.Sprintf("Failed to load image state for imageset %s: %v", isName, err), http.StatusInternalServerError)
			return
		}
		isp.Total, isp.Mirrored, isp.Pending, isp.Failed = imagestate.Counts(state)

		cm := &corev1.ConfigMap{}
		if err := c.Get(r.Context(), client.ObjectKey{Name: imagestate.ConfigMapName(mt.Name, isName), Namespace: mt.Namespace}, cm); err == nil {
			created := cm.CreationTimestamp.Time
			if !created.IsZero() && (oldestCreated == nil || created.Before(*oldestCreated)) {
				oldestCreated = &created
			}
		}

		if isp.Total > 0 {
			isp.Percent = float64(isp.Mirrored) / float64(isp.Total) * 100
		}
		progress.ImageSets = append(progress.ImageSets, isp)
		progress.Total += isp.Total
		progress.Mirrored += isp.Mirrored
		progress.Pending += isp.Pending
		progress.Failed += isp.Failed

		// Collect the most recent error message per ImageSet for the summary.
		for _, entry := range state {
			if entry != nil && entry.LastError != "" && entry.State == "Failed" {
				progress.LastErrors = append(progress.LastErrors, fmt.Sprintf("%s: %s", isName, entry.LastError))
				break
			}
		}
	}

	if progress.Total > 0 {
		progress.Percent = float64(progress.Mirrored) / float64(progress.Total) * 100
	}
	// ETA from average throughput since the oldest state ConfigMap appeared.
	if oldestCreated != nil {
		elapsed := now.Sub(*oldestCreated).Seconds()
		if elapsed > 0 && progress.Mirrored > 0 && progress.Pending > 0 {
			rate := float64(progress.Mirrored) / elapsed
			if rate > 0 {
				eta := float64(progress.Pending) / rate
				progress.EtaSeconds = &eta
			}
		}
	}

	writeJSON(w, progress)
}

func (s *Server) handleLegacyRedirect(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusGone)
	_, _ = fmt.Fprintln(w, "Legacy /resources/ paths are deprecated. Please use the new /api/v1/targets/{mt}/imagesets/{is}/... API.")
}

func (s *Server) handleIDMS(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	mtName := vars["mt"]
	c := s.clientForRequest(r)
	ns := s.resolveNamespace(r, c, mtName)
	s.serveConfigMapResource(w, r, ns, fmt.Sprintf("oc-mirror-%s-resources", mtName), "idms.yaml")
}

func (s *Server) handleITMS(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	mtName := vars["mt"]
	c := s.clientForRequest(r)
	ns := s.resolveNamespace(r, c, mtName)
	s.serveConfigMapResource(w, r, ns, fmt.Sprintf("oc-mirror-%s-resources", mtName), "itms.yaml")
}

func (s *Server) handleUpdateService(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	mtName := vars["mt"]
	c := s.clientForRequest(r)
	ns := s.resolveNamespace(r, c, mtName)
	cmName := fmt.Sprintf("oc-mirror-%s-resources", mtName)

	cm := &corev1.ConfigMap{}
	if err := c.Get(r.Context(), client.ObjectKey{Name: cmName, Namespace: ns}, cm); err != nil {
		if apierrors.IsForbidden(err) {
			http.Error(w, "forbidden: insufficient permissions", http.StatusForbidden)
		} else {
			http.Error(w, "Resource not found", http.StatusNotFound)
		}
		return
	}

	data, ok := cm.Data[mirrorresources.UpdateServiceResourceKey]
	if !ok {
		if diag := updateServiceDiagnostic(cm); diag != "" {
			http.Error(w, diag, http.StatusNotFound)
			return
		}
		http.Error(w, "Resource key not found in ConfigMap", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "text/yaml")
	_, _ = w.Write([]byte(data))
}

func (s *Server) handleCatalogSource(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	mtName := vars["mt"]
	slug := vars["slug"]
	c := s.clientForRequest(r)
	ns := s.resolveNamespace(r, c, mtName)
	s.serveConfigMapResource(w, r, ns, fmt.Sprintf("oc-mirror-%s-resources", mtName), fmt.Sprintf("catalogsource-%s.yaml", slug))
}

func (s *Server) handleClusterCatalog(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	mtName := vars["mt"]
	slug := vars["slug"]
	c := s.clientForRequest(r)
	ns := s.resolveNamespace(r, c, mtName)
	s.serveConfigMapResource(w, r, ns, fmt.Sprintf("oc-mirror-%s-resources", mtName), fmt.Sprintf("clustercatalog-%s.yaml", slug))
}

func (s *Server) handleFilteredCatalogPackages(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	mtName := vars["mt"]
	slug := vars["slug"]
	c := s.clientForRequest(r)
	ns := s.resolveNamespace(r, c, mtName)
	s.serveConfigMapResource(w, r, ns, fmt.Sprintf("oc-mirror-%s-%s-packages", mtName, slug), "packages.json")
}

func (s *Server) handleUpstreamCatalogPackages(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	mtName := vars["mt"]
	slug := vars["slug"]
	c := s.clientForRequest(r)
	ns := s.resolveNamespace(r, c, mtName)
	s.serveConfigMapResource(w, r, ns, fmt.Sprintf("oc-mirror-%s-%s-upstream-packages", mtName, slug), "packages.json")
}

func (s *Server) handleSignatures(w http.ResponseWriter, r *http.Request) {
	c := s.clientForRequest(r)
	vars := mux.Vars(r)
	mtName := vars["mt"]

	mt, err := s.LookupMirrorTarget(r.Context(), c, mtName)
	if err != nil {
		if apierrors.IsForbidden(err) {
			http.Error(w, "forbidden: insufficient permissions", http.StatusForbidden)
		} else if apierrors.IsNotFound(err) {
			http.Error(w, "MirrorTarget not found", http.StatusNotFound)
		} else {
			http.Error(w, fmt.Sprintf("failed to get MirrorTarget: %v", err), http.StatusInternalServerError)
		}
		return
	}

	cm := &corev1.ConfigMap{}
	if err := c.Get(r.Context(), client.ObjectKey{Name: mtName + "-signatures", Namespace: mt.Namespace}, cm); err != nil {
		if apierrors.IsForbidden(err) {
			http.Error(w, "forbidden: insufficient permissions", http.StatusForbidden)
		} else {
			http.Error(w, "Signatures not found", http.StatusNotFound)
		}
		return
	}

	// BinaryData keys are stored as "sha256-<hex>" (colon replaced for ConfigMap compatibility).
	// GenerateSignatureConfigMapsBase64 expects "sha256:<hex>" keys and base64-encoded values.
	b64sigs := make(map[string]string, len(cm.BinaryData))
	for k, v := range cm.BinaryData {
		digest := strings.Replace(k, "sha256-", "sha256:", 1)
		b64sigs[digest] = base64.StdEncoding.EncodeToString(v)
	}

	out, err := mirrorresources.GenerateSignatureConfigMapsBase64(b64sigs)
	if err != nil {
		http.Error(w, "Failed to generate signatures YAML", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/yaml")
	_, _ = w.Write(out)
}

// resolveNamespace returns the server's fixed namespace, or looks up the
// MirrorTarget's namespace in cluster-wide mode. Falls back to "" on error so
// the downstream ConfigMap Get will fail naturally with a not-found response.
func (s *Server) resolveNamespace(r *http.Request, c client.Client, mtName string) string {
	if s.namespace != "" {
		return s.namespace
	}
	mt, err := s.LookupMirrorTarget(r.Context(), c, mtName)
	if err != nil {
		return ""
	}
	return mt.Namespace
}

func (s *Server) serveConfigMapResource(w http.ResponseWriter, r *http.Request, namespace, cmName, key string) {
	c := s.clientForRequest(r)
	cm := &corev1.ConfigMap{}
	err := c.Get(r.Context(), client.ObjectKey{Name: cmName, Namespace: namespace}, cm)
	if err != nil {
		if apierrors.IsForbidden(err) {
			http.Error(w, "forbidden: insufficient permissions", http.StatusForbidden)
		} else {
			http.Error(w, "Resource not found", http.StatusNotFound)
		}
		return
	}

	data, ok := cm.Data[key]
	if !ok {
		http.Error(w, "Resource key not found in ConfigMap", http.StatusNotFound)
		return
	}

	if strings.HasSuffix(key, ".json") {
		w.Header().Set("Content-Type", "application/json")
	} else {
		w.Header().Set("Content-Type", "text/yaml")
	}
	_, _ = w.Write([]byte(data))
}

// --- helpers ---

// catalogResourcesForImageSet returns the catalog manifest links belonging to
// an ImageSet and the resolved configured catalog slugs matching them. Both the
// packages ConfigMap label slug and the current CatalogSlug(source) are matched
// so legacy-format packages labels still resolve manifests written under the
// current slug format (and vice versa).
func catalogResourcesForImageSet(resources []ResourceLink, configured []configuredCatalog) ([]ResourceLink, []string) {
	resourceSlugs := make(map[string]bool)
	for _, link := range resources {
		if link.CatalogSlug != "" {
			resourceSlugs[link.CatalogSlug] = true
		}
	}

	allowed := make(map[string]bool, len(configured)*2)
	resolvedSlugs := make([]string, 0, len(configured))
	for _, cat := range configured {
		if cat.currentSlug != "" {
			allowed[cat.currentSlug] = true
		}
		if cat.cmSlug != "" {
			allowed[cat.cmSlug] = true
		}
		var chosen string
		switch {
		case cat.currentSlug != "" && resourceSlugs[cat.currentSlug]:
			chosen = cat.currentSlug
		case cat.cmSlug != "" && resourceSlugs[cat.cmSlug]:
			chosen = cat.cmSlug
		case cat.currentSlug != "":
			chosen = cat.currentSlug
		case cat.cmSlug != "":
			chosen = cat.cmSlug
		}
		if chosen != "" && !slices.Contains(resolvedSlugs, chosen) {
			resolvedSlugs = append(resolvedSlugs, chosen)
		}
	}

	out := []ResourceLink{}
	for _, link := range resources {
		if link.CatalogSlug != "" && allowed[link.CatalogSlug] {
			out = append(out, link)
		}
	}
	if len(resolvedSlugs) == 0 {
		return out, nil
	}
	return out, resolvedSlugs
}

func buildResourceLinks(mtName string, cm *corev1.ConfigMap) []ResourceLink {
	links := make([]ResourceLink, 0)
	base := fmt.Sprintf("/api/v1/targets/%s/imagesets/latest", mtName)

	if _, ok := cm.Data["idms.yaml"]; ok {
		links = append(links, ResourceLink{Name: "IDMS", URL: base + "/idms.yaml", Type: "yaml"})
	}
	if _, ok := cm.Data["itms.yaml"]; ok {
		links = append(links, ResourceLink{Name: "ITMS", URL: base + "/itms.yaml", Type: "yaml"})
	}
	if _, ok := cm.Data[mirrorresources.UpdateServiceResourceKey]; ok {
		links = append(links, ResourceLink{
			Name: "UpdateService",
			URL:  fmt.Sprintf("/api/v1/targets/%s/update-service.yaml", mtName),
			Type: "yaml",
		})
	}

	// Detect catalog resources by key pattern catalogsource-<slug>.yaml or clustercatalog-<slug>.yaml
	for key := range cm.Data {
		if strings.HasSuffix(key, ".yaml") {
			if strings.HasPrefix(key, "catalogsource-") {
				slug := strings.TrimSuffix(strings.TrimPrefix(key, "catalogsource-"), ".yaml")
				links = append(links, ResourceLink{
					CatalogSlug: slug, Name: fmt.Sprintf("CatalogSource (%s)", slug),
					URL:  fmt.Sprintf("%s/catalogs/%s/catalogsource.yaml", base, slug),
					Type: "yaml",
				})
			} else if strings.HasPrefix(key, "clustercatalog-") {
				slug := strings.TrimSuffix(strings.TrimPrefix(key, "clustercatalog-"), ".yaml")
				links = append(links, ResourceLink{
					CatalogSlug: slug, Name: fmt.Sprintf("ClusterCatalog (%s)", slug),
					URL:  fmt.Sprintf("%s/catalogs/%s/clustercatalog.yaml", base, slug),
					Type: "yaml",
				})
			}
		}
	}

	return links
}

func extractResourceDiagnostics(cm *corev1.ConfigMap) []ResourceDiagnostic {
	byResource := make(map[string]string)

	if raw, ok := cm.Data["index.json"]; ok {
		var idx struct {
			Diagnostics map[string]string `json:"diagnostics"`
		}
		if err := json.Unmarshal([]byte(raw), &idx); err == nil {
			for k, msg := range idx.Diagnostics {
				if msg == "" {
					continue
				}
				byResource[displayResourceName(k)] = msg
			}
		}
	}

	if diag := cm.Annotations[mirrorresources.UpdateServiceDiagnosticAnnotation]; diag != "" {
		byResource["UpdateService"] = diag
	}

	if len(byResource) == 0 {
		return nil
	}

	names := make([]string, 0, len(byResource))
	for name := range byResource {
		names = append(names, name)
	}
	sort.Strings(names)

	out := make([]ResourceDiagnostic, 0, len(names))
	for _, name := range names {
		out = append(out, ResourceDiagnostic{Resource: name, Message: byResource[name]})
	}
	return out
}

func updateServiceDiagnostic(cm *corev1.ConfigMap) string {
	if diag := cm.Annotations[mirrorresources.UpdateServiceDiagnosticAnnotation]; diag != "" {
		return diag
	}
	if raw, ok := cm.Data["index.json"]; ok {
		var idx struct {
			Diagnostics map[string]string `json:"diagnostics"`
		}
		if err := json.Unmarshal([]byte(raw), &idx); err == nil {
			return idx.Diagnostics[mirrorresources.UpdateServiceResourceKey]
		}
	}
	return ""
}

func displayResourceName(key string) string {
	if key == mirrorresources.UpdateServiceResourceKey {
		return "UpdateService"
	}
	return key
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		http.Error(w, "Failed to encode response", http.StatusInternalServerError)
	}
}

// --- Edit handlers ---

// errCatalogSlugNotFound is returned by handlePatchCatalogPackages' mutate
// callback when no operator in the ImageSet matches the requested catalog
// slug, so updateImageSetWithRetry's caller can map it to a 404 without
// retrying (retry.RetryOnConflict only retries actual conflicts).
var errCatalogSlugNotFound = errors.New("catalog slug not found in ImageSet")

// updateImageSetWithRetry re-fetches the ImageSet fresh on every attempt and
// applies mutate before calling Update, retrying on optimistic-concurrency
// conflicts (HTTP 409).
//
// The per-MirrorTarget Manager pod writes ImageSet status very frequently —
// every ~30s reconcile tick, or immediately after a worker status callback —
// and a Status().Update() bumps the object's resourceVersion the same as a
// spec/annotation edit would. A naive Get-then-mutate-then-Update from an
// HTTP handler therefore races the Manager: by the time the handler's Update
// call lands, the resourceVersion it read may already be stale, and the
// Update fails with a 409 even though nothing else touched the fields being
// edited. Without a retry here, edits made through the console/dashboard UI
// (the Recollect button in particular, whose failure is only
// `.catch(console.error)`'d and never shown to the user — see
// ImageSetDetail.tsx) can silently no-op, which is why the upstream catalog
// package list can appear to never refresh even after clicking Recollect.
func updateImageSetWithRetry(ctx context.Context, c client.Client, namespace, name string, mutate func(*mirrorv1alpha1.ImageSet) error) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		is := &mirrorv1alpha1.ImageSet{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, is); err != nil {
			return err
		}
		if err := mutate(is); err != nil {
			return err
		}
		return c.Update(ctx, is)
	})
}

// updateMirrorTargetWithRetry re-fetches the MirrorTarget fresh on every
// attempt and applies mutate before calling Update, retrying on
// optimistic-concurrency conflicts (HTTP 409) — same rationale as
// updateImageSetWithRetry.
func updateMirrorTargetWithRetry(ctx context.Context, c client.Client, namespace, name string, mutate func(*mirrorv1alpha1.MirrorTarget) error) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		mt := &mirrorv1alpha1.MirrorTarget{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, mt); err != nil {
			return err
		}
		if err := mutate(mt); err != nil {
			return err
		}
		return c.Update(ctx, mt)
	})
}

// mirrorTargetSpecWire is the JSON wire format for GET/PATCH
// /api/v1/targets/{namespace}/{name}/spec.
type mirrorTargetSpecWire struct {
	ACSScannerDB       *mirrorv1alpha1.ACSScannerDB `json:"acsScannerDB,omitempty"`
	Registry           string                       `json:"registry"`
	Insecure           bool                         `json:"insecure"`
	AuthSecret         string                       `json:"authSecret,omitempty"`
	Concurrency        int                          `json:"concurrency,omitempty"`
	BatchSize          int                          `json:"batchSize,omitempty"`
	PollInterval       string                       `json:"pollInterval,omitempty"`
	CheckExistInterval string                       `json:"checkExistInterval,omitempty"`
	MaxRetries         int                          `json:"maxRetries,omitempty"`
	Expose             *exposeConfigWire            `json:"expose,omitempty"`
	Proxy              *proxyConfigWire             `json:"proxy,omitempty"`
	CABundle           *caBundleWire                `json:"caBundle,omitempty"`
	Manager            *podConfigWire               `json:"manager,omitempty"`
	Worker             *podConfigWire               `json:"worker,omitempty"`
	WorkerStorage      *workerStorageWire           `json:"workerStorage,omitempty"`
	Defaults           *mirrorTargetDefaultsWire    `json:"defaults,omitempty"`
}

// parseMirrorTargetSpecPatch parses a PATCH body for the editable
// MirrorTarget spec subset with JSON merge-patch semantics (RFC 7396): a
// field that is absent is left unchanged, null resets it to its default, and
// any other value replaces it. Previously every field was replaced, so a
// client that sent only batchSize silently reset pollInterval,
// checkExistInterval, concurrency, … to their defaults. It returns the
// function applying the validated patch to a spec.
func parseMirrorTargetSpecPatch(body []byte) (func(*mirrorv1alpha1.MirrorTargetSpec), error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
		return nil, fmt.Errorf("invalid JSON body")
	}
	var steps []func(*mirrorv1alpha1.MirrorTargetSpec)
	isNull := isJSONNull

	if v, ok := raw["acsScannerDB"]; ok {
		var scanner *mirrorv1alpha1.ACSScannerDB
		if err := json.Unmarshal(v, &scanner); err != nil {
			return nil, fmt.Errorf("acsScannerDB: %w", err)
		}
		steps = append(steps, func(s *mirrorv1alpha1.MirrorTargetSpec) { s.ACSScannerDB = scanner })
	}
	if v, ok := raw["registry"]; ok {
		var registry string
		if isNull(v) || json.Unmarshal(v, &registry) != nil || registry == "" {
			return nil, fmt.Errorf("registry must be a non-empty string")
		}
		steps = append(steps, func(s *mirrorv1alpha1.MirrorTargetSpec) { s.Registry = registry })
	}
	if v, ok := raw["insecure"]; ok {
		var insecure bool
		if !isNull(v) && json.Unmarshal(v, &insecure) != nil {
			return nil, fmt.Errorf("invalid insecure: must be a boolean")
		}
		steps = append(steps, func(s *mirrorv1alpha1.MirrorTargetSpec) { s.Insecure = insecure })
	}
	if v, ok := raw["authSecret"]; ok {
		var secret string
		if !isNull(v) && json.Unmarshal(v, &secret) != nil {
			return nil, fmt.Errorf("invalid authSecret: must be a string")
		}
		steps = append(steps, func(s *mirrorv1alpha1.MirrorTargetSpec) { s.AuthSecret = secret })
	}
	for _, key := range []string{"concurrency", "batchSize"} {
		v, ok := raw[key]
		if !ok {
			continue
		}
		var n int
		if !isNull(v) && json.Unmarshal(v, &n) != nil {
			return nil, fmt.Errorf("invalid %s: must be an integer", key)
		}
		if key == "concurrency" {
			steps = append(steps, func(s *mirrorv1alpha1.MirrorTargetSpec) { s.Concurrency = n })
		} else {
			steps = append(steps, func(s *mirrorv1alpha1.MirrorTargetSpec) { s.BatchSize = n })
		}
	}
	for _, key := range []string{"pollInterval", "checkExistInterval"} {
		v, ok := raw[key]
		if !ok {
			continue
		}
		var text string
		if !isNull(v) && json.Unmarshal(v, &text) != nil {
			return nil, fmt.Errorf("invalid %s: must be a duration string", key)
		}
		var d *metav1.Duration
		if text != "" {
			parsed, err := time.ParseDuration(text)
			if err != nil {
				return nil, fmt.Errorf("invalid %s: %v", key, err)
			}
			d = &metav1.Duration{Duration: parsed}
		}
		if key == "pollInterval" {
			steps = append(steps, func(s *mirrorv1alpha1.MirrorTargetSpec) { s.PollInterval = d })
		} else {
			steps = append(steps, func(s *mirrorv1alpha1.MirrorTargetSpec) { s.CheckExistInterval = d })
		}
	}

	if err := parseMirrorTargetExtendedSpecPatch(raw, &steps); err != nil {
		return nil, err
	}

	return func(s *mirrorv1alpha1.MirrorTargetSpec) {
		for _, step := range steps {
			step(s)
		}
	}, nil
}

// handleGetMirrorTargetSpec returns the current editable subset of the
// MirrorTarget spec.
func (s *Server) handleGetMirrorTargetSpec(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	namespace, name := vars["namespace"], vars["name"]

	c := s.clientForRequest(r)
	mt := &mirrorv1alpha1.MirrorTarget{}
	if err := c.Get(r.Context(), client.ObjectKey{Namespace: namespace, Name: name}, mt); err != nil {
		if apierrors.IsNotFound(err) {
			http.Error(w, "MirrorTarget not found", http.StatusNotFound)
		} else if apierrors.IsForbidden(err) {
			http.Error(w, "forbidden: insufficient permissions", http.StatusForbidden)
		} else {
			http.Error(w, fmt.Sprintf("get MirrorTarget: %v", err), http.StatusInternalServerError)
		}
		return
	}

	resp := mirrorTargetSpecWire{
		ACSScannerDB: mt.Spec.ACSScannerDB,
		Registry:     mt.Spec.Registry,
		Insecure:     mt.Spec.Insecure,
		AuthSecret:   mt.Spec.AuthSecret,
		Concurrency:  mt.Spec.Concurrency,
		BatchSize:    mt.Spec.BatchSize,
	}
	if mt.Spec.PollInterval != nil {
		resp.PollInterval = mt.Spec.PollInterval.Duration.String()
	}
	if mt.Spec.CheckExistInterval != nil {
		resp.CheckExistInterval = mt.Spec.CheckExistInterval.Duration.String()
	}
	populateMirrorTargetExtendedSpec(r.Context(), c, mt, &resp)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// handlePatchMirrorTargetSpec updates the editable subset of the MirrorTarget
// spec. An empty pollInterval/checkExistInterval clears the field back to its
// controller-side default; a non-empty value must parse as a Go duration
// (e.g. "24h", "0s").
func (s *Server) handlePatchMirrorTargetSpec(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	namespace, name := vars["namespace"], vars["name"]

	defer func() { _ = r.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}
	apply, err := parseMirrorTargetSpecPatch(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	c := s.clientForRequest(r)
	err = updateMirrorTargetWithRetry(r.Context(), c, namespace, name, func(mt *mirrorv1alpha1.MirrorTarget) error {
		apply(&mt.Spec)
		return nil
	})
	if err != nil {
		if apierrors.IsNotFound(err) {
			http.Error(w, "MirrorTarget not found", http.StatusNotFound)
		} else if apierrors.IsForbidden(err) {
			http.Error(w, "forbidden: insufficient permissions", http.StatusForbidden)
		} else if apierrors.IsInvalid(err) {
			http.Error(w, fmt.Sprintf("invalid MirrorTarget spec: %v", err), http.StatusBadRequest)
		} else {
			http.Error(w, fmt.Sprintf("update MirrorTarget: %v", err), http.StatusInternalServerError)
		}
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// optionalField distinguishes between a JSON field being omitted, explicitly
// set to null (reset/clear), or set to a value.
type optionalField[T any] struct {
	Set   bool
	Value *T
}

func (o *optionalField[T]) UnmarshalJSON(data []byte) error {
	o.Set = true
	if string(bytes.TrimSpace(data)) == "null" {
		o.Value = nil
		return nil
	}
	var v T
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	o.Value = &v
	return nil
}

type requestValidationError struct {
	msg string
}

func (e *requestValidationError) Error() string { return e.msg }

type packageChannelConstraint struct {
	Name       string `json:"name"`
	MinVersion string `json:"minVersion,omitempty"`
	MaxVersion string `json:"maxVersion,omitempty"`
}

type packageConstraint struct {
	Name             string                     `json:"name"`
	MinVersion       string                     `json:"minVersion,omitempty"`
	MaxVersion       string                     `json:"maxVersion,omitempty"`
	Channels         []packageChannelConstraint `json:"channels,omitempty"`
	DefaultChannel   *string                    `json:"defaultChannel,omitempty"`
	PreviousVersions *int                       `json:"previousVersions,omitempty"`
	// Bundles selects individual bundles by name (IncludePackage.Bundles).
	// In a PATCH, an absent field keeps the package's current selection as
	// long as the package sets no channel/version/previousVersions constraints,
	// so clients that do not know about bundle selection don't clear it; an
	// explicit list (also empty) replaces it.
	Bundles *[]string `json:"bundles,omitempty"`
}

type packagePatchItem struct {
	Name             string                                    `json:"name"`
	MinVersion       optionalField[string]                     `json:"minVersion"`
	MaxVersion       optionalField[string]                     `json:"maxVersion"`
	Channels         optionalField[[]packageChannelConstraint] `json:"channels"`
	DefaultChannel   optionalField[string]                     `json:"defaultChannel"`
	PreviousVersions optionalField[int]                        `json:"previousVersions"`
	Bundles          optionalField[[]string]                   `json:"bundles"`
}

type packagePatchBody struct {
	// Packages carries per-package constraints (new format).
	Packages []packagePatchItem `json:"packages,omitempty"`
	// Include is the legacy simple-name list (no version constraints).
	Include []string `json:"include,omitempty"`
	Exclude []string `json:"exclude"`
}

func resolveOptionalString(opt optionalField[string], prev string, hasPrev bool) string {
	if opt.Set {
		if opt.Value == nil {
			return ""
		}
		return strings.TrimSpace(*opt.Value)
	}
	if hasPrev {
		return prev
	}
	return ""
}

func resolvePatchedChannels(pkgName string, opt optionalField[[]packageChannelConstraint], prev []mirrorv1alpha1.IncludeChannel, hasPrev bool) ([]mirrorv1alpha1.IncludeChannel, error) {
	if !opt.Set {
		if hasPrev {
			return prev, nil
		}
		return nil, nil
	}
	if opt.Value == nil {
		return nil, nil
	}
	out := make([]mirrorv1alpha1.IncludeChannel, 0, len(*opt.Value))
	for _, ch := range *opt.Value {
		chName := strings.TrimSpace(ch.Name)
		if chName == "" {
			return nil, &requestValidationError{
				msg: fmt.Sprintf("package %q: channel name must not be empty", pkgName),
			}
		}
		out = append(out, mirrorv1alpha1.IncludeChannel{
			Name: chName,
			IncludeBundle: mirrorv1alpha1.IncludeBundle{
				MinVersion: strings.TrimSpace(ch.MinVersion),
				MaxVersion: strings.TrimSpace(ch.MaxVersion),
			},
		})
	}
	return out, nil
}

func resolvePatchedBundles(pkgName string, opt optionalField[[]string], prev []mirrorv1alpha1.SelectedBundle, keepExisting bool) ([]mirrorv1alpha1.SelectedBundle, error) {
	if !opt.Set {
		if keepExisting {
			return prev, nil
		}
		return nil, nil
	}
	if opt.Value == nil {
		return nil, nil
	}
	out := make([]mirrorv1alpha1.SelectedBundle, 0, len(*opt.Value))
	for _, b := range *opt.Value {
		bName := strings.TrimSpace(b)
		if bName == "" {
			return nil, &requestValidationError{
				msg: fmt.Sprintf("package %q: bundle name must not be empty", pkgName),
			}
		}
		out = append(out, mirrorv1alpha1.SelectedBundle{Name: bName})
	}
	return out, nil
}

func buildPatchedIncludePackage(pc packagePatchItem, prev mirrorv1alpha1.IncludePackage, hasPrev bool) (mirrorv1alpha1.IncludePackage, error) {
	name := strings.TrimSpace(pc.Name)
	if name == "" {
		return mirrorv1alpha1.IncludePackage{}, &requestValidationError{msg: "package name must not be empty"}
	}
	p := mirrorv1alpha1.IncludePackage{
		Name:           name,
		DefaultChannel: resolveOptionalString(pc.DefaultChannel, prev.DefaultChannel, hasPrev),
		IncludeBundle: mirrorv1alpha1.IncludeBundle{
			MinVersion: resolveOptionalString(pc.MinVersion, prev.MinVersion, hasPrev),
			MaxVersion: resolveOptionalString(pc.MaxVersion, prev.MaxVersion, hasPrev),
		},
	}

	channels, err := resolvePatchedChannels(name, pc.Channels, prev.Channels, hasPrev)
	if err != nil {
		return mirrorv1alpha1.IncludePackage{}, err
	}
	p.Channels = channels

	if pc.PreviousVersions.Set {
		if pc.PreviousVersions.Value != nil {
			if *pc.PreviousVersions.Value < 0 {
				return mirrorv1alpha1.IncludePackage{}, &requestValidationError{
					msg: fmt.Sprintf("package %q: previousVersions must be 0 or greater", name),
				}
			}
			p.PreviousVersions = *pc.PreviousVersions.Value
		}
	} else if hasPrev {
		p.PreviousVersions = prev.PreviousVersions
	}

	hasChannelOrVersionFilter := len(p.Channels) > 0 || p.MinVersion != "" || p.MaxVersion != ""
	bundles, err := resolvePatchedBundles(name, pc.Bundles, prev.Bundles, hasPrev && !hasChannelOrVersionFilter && p.PreviousVersions == 0)
	if err != nil {
		return mirrorv1alpha1.IncludePackage{}, err
	}
	p.Bundles = bundles

	if len(p.Bundles) > 0 && (hasChannelOrVersionFilter || p.PreviousVersions > 0) {
		return mirrorv1alpha1.IncludePackage{}, &requestValidationError{
			msg: fmt.Sprintf("package %q: bundles cannot be combined with channels, minVersion, maxVersion or previousVersions", name),
		}
	}
	if pc.PreviousVersions.Set && p.PreviousVersions > 0 && hasChannelOrVersionFilter {
		return mirrorv1alpha1.IncludePackage{}, &requestValidationError{
			msg: fmt.Sprintf("package %q: previousVersions only applies in heads-only mode and cannot be combined with channels, minVersion or maxVersion", name),
		}
	}

	return p, nil
}

type releaseChannelConstraint struct {
	Name                      string `json:"name"`
	Type                      string `json:"type,omitempty"`
	MinVersion                string `json:"minVersion,omitempty"`
	MaxVersion                string `json:"maxVersion,omitempty"`
	ShortestPath              bool   `json:"shortestPath,omitempty"`
	Full                      bool   `json:"full,omitempty"`
	SkipSignatureVerification *bool  `json:"skipSignatureVerification,omitempty"`
}

type releaseSpec struct {
	Graph             bool                       `json:"graph"`
	KubeVirtContainer *bool                      `json:"kubeVirtContainer,omitempty"`
	Architectures     []string                   `json:"architectures,omitempty"`
	Channels          []releaseChannelConstraint `json:"channels"`
}

// handlePatchCatalogPackages updates the package filter for an operator catalog
// in the named ImageSet. The calling user's RBAC rights are enforced via the
// token-scoped client (see clientForRequest).
func (s *Server) handlePatchCatalogPackages(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	namespace, name, slug := vars["namespace"], vars["name"], vars["slug"]

	defer func() { _ = r.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}
	var patch packagePatchBody
	if err := json.Unmarshal(body, &patch); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}

	c := s.clientForRequest(r)

	// Resolve the source catalog ref from the packages CM so we can match
	// operators even when the stored CM label uses an older slug format.
	// This is independent of the ImageSet's resourceVersion, so it only
	// needs to run once, outside the retry loop below.
	sourceCatalog := ""
	{
		cmList := &corev1.ConfigMapList{}
		if err := c.List(r.Context(), cmList,
			client.InNamespace(namespace),
			client.MatchingLabels{"oc-mirror.openshift.io/catalog-packages": slug},
		); err == nil {
			for _, cm := range cmList.Items {
				if data, ok := cm.Data["packages.json"]; ok {
					var pkgResp mirrorresources.CatalogPackagesResponse
					if jsonErr := json.Unmarshal([]byte(data), &pkgResp); jsonErr == nil && pkgResp.Catalog != "" {
						sourceCatalog = pkgResp.Catalog
						break
					}
				}
			}
		}
	}

	err = updateImageSetWithRetry(r.Context(), c, namespace, name, func(is *mirrorv1alpha1.ImageSet) error {
		found := false
		for i, op := range is.Spec.Mirror.Operators {
			var match bool
			if sourceCatalog != "" {
				match = op.Catalog == sourceCatalog
			} else {
				match = mirrorresources.CatalogSlug(op.Catalog) == slug
			}
			if !match {
				continue
			}
			found = true
			// Rebuild the package list. Prefer the extended `packages` format
			// (which carries per-channel version constraints, retention, default
			// channel, and pinned bundles) over the legacy `include` string array.
			existingPkgs := make(map[string]mirrorv1alpha1.IncludePackage, len(op.Packages))
			for _, p := range op.Packages {
				existingPkgs[p.Name] = p
			}
			var packages []mirrorv1alpha1.IncludePackage
			if len(patch.Packages) > 0 {
				for _, pc := range patch.Packages {
					prev, hasPrev := existingPkgs[strings.TrimSpace(pc.Name)]
					p, err := buildPatchedIncludePackage(pc, prev, hasPrev)
					if err != nil {
						return err
					}
					packages = append(packages, p)
				}
			} else {
				for _, inc := range patch.Include {
					prev := existingPkgs[inc]
					packages = append(packages, mirrorv1alpha1.IncludePackage{
						Name:             inc,
						DefaultChannel:   prev.DefaultChannel,
						PreviousVersions: prev.PreviousVersions,
						Bundles:          prev.Bundles,
					})
				}
			}
			is.Spec.Mirror.Operators[i].Packages = packages
		}
		if !found {
			return errCatalogSlugNotFound
		}
		return nil
	})

	if err != nil {
		var valErr *requestValidationError
		switch {
		case errors.As(err, &valErr):
			http.Error(w, valErr.Error(), http.StatusBadRequest)
		case errors.Is(err, errCatalogSlugNotFound):
			http.Error(w, fmt.Sprintf("catalog slug %q not found in ImageSet", slug), http.StatusNotFound)
		case apierrors.IsInvalid(err):
			http.Error(w, fmt.Sprintf("invalid ImageSet spec: %v", err), http.StatusBadRequest)
		case apierrors.IsNotFound(err):
			http.Error(w, "ImageSet not found", http.StatusNotFound)
		case apierrors.IsForbidden(err):
			http.Error(w, "forbidden: insufficient permissions", http.StatusForbidden)
		default:
			http.Error(w, fmt.Sprintf("update ImageSet: %v", err), http.StatusInternalServerError)
		}
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// handleGetPackageConstraints returns the current per-package version constraints
// stored in the ImageSet spec for a given catalog slug.
func (s *Server) handleGetPackageConstraints(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	namespace, name, slug := vars["namespace"], vars["name"], vars["slug"]

	c := s.clientForRequest(r)
	is := &mirrorv1alpha1.ImageSet{}
	if err := c.Get(r.Context(), client.ObjectKey{Namespace: namespace, Name: name}, is); err != nil {
		if apierrors.IsNotFound(err) {
			http.Error(w, "ImageSet not found", http.StatusNotFound)
		} else {
			http.Error(w, fmt.Sprintf("get ImageSet: %v", err), http.StatusInternalServerError)
		}
		return
	}

	var result []packageConstraint
	for _, op := range is.Spec.Mirror.Operators {
		if mirrorresources.CatalogSlug(op.Catalog) != slug {
			continue
		}
		for _, pkg := range op.Packages {
			pc := packageConstraint{
				Name:       pkg.Name,
				MinVersion: pkg.MinVersion,
				MaxVersion: pkg.MaxVersion,
			}
			if pkg.DefaultChannel != "" {
				dc := pkg.DefaultChannel
				pc.DefaultChannel = &dc
			}
			if pkg.PreviousVersions > 0 {
				pv := pkg.PreviousVersions
				pc.PreviousVersions = &pv
			}
			for _, ch := range pkg.Channels {
				pc.Channels = append(pc.Channels, packageChannelConstraint{
					Name:       ch.Name,
					MinVersion: ch.MinVersion,
					MaxVersion: ch.MaxVersion,
				})
			}
			if len(pkg.Bundles) > 0 {
				names := make([]string, 0, len(pkg.Bundles))
				for _, b := range pkg.Bundles {
					names = append(names, b.Name)
				}
				pc.Bundles = &names
			}
			result = append(result, pc)
		}
	}
	if result == nil {
		result = []packageConstraint{}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

// secretKeyRefWire identifies a single key in a Secret in the ImageSet's
// namespace. Only the reference (name and key) is ever read or written — the
// Resource API never retrieves or exposes Secret contents.
type secretKeyRefWire struct {
	Name string `json:"name"`
	Key  string `json:"key"`
}

// catalogSignatureVerificationWire is the JSON wire format for
// Operator.SignatureVerification.
type catalogSignatureVerificationWire struct {
	PublicKeySecretRef secretKeyRefWire `json:"publicKeySecretRef"`
}

// operatorEntry is the JSON wire format for a single spec.mirror.operators
// entry. Package filters are edited separately via /catalogs/{slug}/packages,
// keyed by CatalogSlug(catalog). PackagesConfigured, CatalogSourceConfigured
// and SignatureVerificationConfigured remain as compatibility hints.
type operatorEntry struct {
	Catalog                         string                            `json:"catalog"`
	TargetCatalog                   string                            `json:"targetCatalog,omitempty"`
	TargetTag                       string                            `json:"targetTag,omitempty"`
	Full                            bool                              `json:"full,omitempty"`
	SkipDependencies                bool                              `json:"skipDependencies,omitempty"`
	PackagesConfigured              bool                              `json:"packagesConfigured,omitempty"`
	CatalogSourceConfigured         bool                              `json:"catalogSourceConfigured,omitempty"`
	SignatureVerificationConfigured bool                              `json:"signatureVerificationConfigured,omitempty"`
	SignatureVerification           *catalogSignatureVerificationWire `json:"signatureVerification,omitempty"`
}

// operatorsSpec is the JSON wire format for GET spec.mirror.operators.
type operatorsSpec struct {
	Operators []operatorEntry `json:"operators"`
}

// operatorPatchEntry is the JSON wire format for PATCH spec.mirror.operators.
// SignatureVerification uses optionalField so omitted fields preserve existing
// config while an explicit null clears it.
type operatorPatchEntry struct {
	Catalog               string                                          `json:"catalog"`
	TargetCatalog         string                                          `json:"targetCatalog,omitempty"`
	TargetTag             string                                          `json:"targetTag,omitempty"`
	Full                  bool                                            `json:"full,omitempty"`
	SkipDependencies      bool                                            `json:"skipDependencies,omitempty"`
	SignatureVerification optionalField[catalogSignatureVerificationWire] `json:"signatureVerification"`
}

type operatorsPatchSpec struct {
	Operators []operatorPatchEntry `json:"operators"`
}

// handleGetOperators returns the current spec.mirror.operators list.
func (s *Server) handleGetOperators(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	namespace, name := vars["namespace"], vars["name"]

	c := s.clientForRequest(r)
	is := &mirrorv1alpha1.ImageSet{}
	if err := c.Get(r.Context(), client.ObjectKey{Namespace: namespace, Name: name}, is); err != nil {
		if apierrors.IsNotFound(err) {
			http.Error(w, "ImageSet not found", http.StatusNotFound)
		} else {
			http.Error(w, fmt.Sprintf("get ImageSet: %v", err), http.StatusInternalServerError)
		}
		return
	}

	resp := operatorsSpec{Operators: []operatorEntry{}}
	for _, op := range is.Spec.Mirror.Operators {
		entry := operatorEntry{
			Catalog:                         op.Catalog,
			TargetCatalog:                   op.TargetCatalog,
			TargetTag:                       op.TargetTag,
			Full:                            op.Full,
			SkipDependencies:                op.SkipDependencies,
			PackagesConfigured:              len(op.Packages) > 0,
			CatalogSourceConfigured:         op.CatalogSource != nil,
			SignatureVerificationConfigured: op.SignatureVerification != nil,
		}
		if op.SignatureVerification != nil {
			entry.SignatureVerification = &catalogSignatureVerificationWire{
				PublicKeySecretRef: secretKeyRefWire{
					Name: op.SignatureVerification.PublicKeySecretRef.Name,
					Key:  op.SignatureVerification.PublicKeySecretRef.Key,
				},
			}
		}
		resp.Operators = append(resp.Operators, entry)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// handlePatchOperators replaces spec.mirror.operators. Entries whose catalog
// reference matches an existing entry keep their existing package filters
// (spec.mirror.operators[].packages, edited via .../catalogs/{slug}/packages),
// CatalogSource options, and — when signatureVerification is omitted — their
// existing cosign signature verification config. Sending signatureVerification
// as null explicitly clears it; sending an object validates and updates the
// Secret reference (name and key only; Secret contents are never fetched).
func (s *Server) handlePatchOperators(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	namespace, name := vars["namespace"], vars["name"]

	defer func() { _ = r.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}
	var patch operatorsPatchSpec
	if err := json.Unmarshal(body, &patch); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}

	c := s.clientForRequest(r)
	err = updateImageSetWithRetry(r.Context(), c, namespace, name, func(is *mirrorv1alpha1.ImageSet) error {
		existing := make(map[string]mirrorv1alpha1.Operator, len(is.Spec.Mirror.Operators))
		for _, op := range is.Spec.Mirror.Operators {
			existing[op.Catalog] = op
		}

		operators := make([]mirrorv1alpha1.Operator, 0, len(patch.Operators))
		for _, po := range patch.Operators {
			if po.Catalog == "" {
				continue
			}
			op := mirrorv1alpha1.Operator{
				Catalog:          po.Catalog,
				TargetCatalog:    po.TargetCatalog,
				TargetTag:        po.TargetTag,
				Full:             po.Full,
				SkipDependencies: po.SkipDependencies,
			}
			prev, hasPrev := existing[po.Catalog]
			if hasPrev {
				op.IncludeConfig = prev.IncludeConfig
				op.CatalogSource = prev.CatalogSource
			}
			if po.SignatureVerification.Set {
				if po.SignatureVerification.Value != nil {
					ref := po.SignatureVerification.Value.PublicKeySecretRef
					secretName := strings.TrimSpace(ref.Name)
					secretKey := strings.TrimSpace(ref.Key)
					if secretName == "" {
						return &requestValidationError{
							msg: fmt.Sprintf("catalog %q: signatureVerification.publicKeySecretRef.name must not be empty", po.Catalog),
						}
					}
					if secretKey == "" {
						return &requestValidationError{
							msg: fmt.Sprintf("catalog %q: signatureVerification.publicKeySecretRef.key must not be empty", po.Catalog),
						}
					}
					var optional *bool
					if hasPrev && prev.SignatureVerification != nil {
						optional = prev.SignatureVerification.PublicKeySecretRef.Optional
					}
					op.SignatureVerification = &mirrorv1alpha1.CosignVerification{
						PublicKeySecretRef: corev1.SecretKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{Name: secretName},
							Key:                  secretKey,
							Optional:             optional,
						},
					}
				}
			} else if hasPrev {
				op.SignatureVerification = prev.SignatureVerification
			}
			operators = append(operators, op)
		}
		is.Spec.Mirror.Operators = operators
		return nil
	})
	if err != nil {
		var valErr *requestValidationError
		switch {
		case errors.As(err, &valErr):
			http.Error(w, valErr.Error(), http.StatusBadRequest)
		case apierrors.IsInvalid(err):
			http.Error(w, fmt.Sprintf("invalid ImageSet spec: %v", err), http.StatusBadRequest)
		case apierrors.IsNotFound(err):
			http.Error(w, "ImageSet not found", http.StatusNotFound)
		case apierrors.IsForbidden(err):
			http.Error(w, "forbidden: insufficient permissions", http.StatusForbidden)
		default:
			http.Error(w, fmt.Sprintf("update ImageSet: %v", err), http.StatusInternalServerError)
		}
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// imageSetSettings is the JSON wire format for GET/PATCH
// spec.mirror.requireSignedImages. A small, dedicated endpoint since the
// field applies across every content type (releases, operators, additional
// images, Helm) rather than belonging to any one of the other edit
// endpoints.
type imageSetSettings struct {
	RequireSignedImages      bool     `json:"requireSignedImages"`
	Architectures            []string `json:"architectures,omitempty"`
	SkipMissingArchitectures bool     `json:"skipMissingArchitectures"`
}

// handleGetImageSetSettings returns spec.mirror.requireSignedImages.
func (s *Server) handleGetImageSetSettings(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	namespace, name := vars["namespace"], vars["name"]

	c := s.clientForRequest(r)
	is := &mirrorv1alpha1.ImageSet{}
	if err := c.Get(r.Context(), client.ObjectKey{Namespace: namespace, Name: name}, is); err != nil {
		if apierrors.IsNotFound(err) {
			http.Error(w, "ImageSet not found", http.StatusNotFound)
		} else {
			http.Error(w, fmt.Sprintf("get ImageSet: %v", err), http.StatusInternalServerError)
		}
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(imageSetSettings{
		RequireSignedImages:      is.Spec.Mirror.RequireSignedImages,
		Architectures:            is.Spec.Mirror.Architectures,
		SkipMissingArchitectures: is.Spec.Mirror.SkipMissingArchitectures,
	})
}

// handlePatchImageSetSettings updates spec.mirror.requireSignedImages.
func (s *Server) handlePatchImageSetSettings(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	namespace, name := vars["namespace"], vars["name"]

	defer func() { _ = r.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}
	var patch struct {
		RequireSignedImages      *bool     `json:"requireSignedImages"`
		Architectures            *[]string `json:"architectures"`
		SkipMissingArchitectures *bool     `json:"skipMissingArchitectures"`
	}
	if err := json.Unmarshal(body, &patch); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}

	c := s.clientForRequest(r)
	err = updateImageSetWithRetry(r.Context(), c, namespace, name, func(is *mirrorv1alpha1.ImageSet) error {
		if patch.RequireSignedImages != nil {
			is.Spec.Mirror.RequireSignedImages = *patch.RequireSignedImages
		}
		if patch.Architectures != nil {
			is.Spec.Mirror.Architectures = *patch.Architectures
		}
		if patch.SkipMissingArchitectures != nil {
			is.Spec.Mirror.SkipMissingArchitectures = *patch.SkipMissingArchitectures
		}
		return nil
	})
	if err != nil {
		if apierrors.IsNotFound(err) {
			http.Error(w, "ImageSet not found", http.StatusNotFound)
		} else if apierrors.IsForbidden(err) {
			http.Error(w, "forbidden: insufficient permissions", http.StatusForbidden)
		} else {
			http.Error(w, fmt.Sprintf("update ImageSet: %v", err), http.StatusInternalServerError)
		}
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// triggerOneShotAnnotation stamps annotationKey on the named ImageSet with a
// value distinct per request (a nanosecond timestamp, rather than a constant
// "true") so downstream dedup logic keyed on the annotation's value — e.g.
// the catalog-build controller's recollect dedup
// (catalogRecollectSigAnnotation in imageset_controller.go) — treats each
// trigger click as a genuinely new request rather than a repeat of one it
// already honored. See mirror.openshift.io/recollect's documented usage
// convention (…=$(date +%s)), which force-resync follows too.
func (s *Server) triggerOneShotAnnotation(w http.ResponseWriter, r *http.Request, annotationKey string) {
	vars := mux.Vars(r)
	namespace, name := vars["namespace"], vars["name"]

	c := s.clientForRequest(r)
	err := updateImageSetWithRetry(r.Context(), c, namespace, name, func(is *mirrorv1alpha1.ImageSet) error {
		if is.Annotations == nil {
			is.Annotations = make(map[string]string)
		}
		is.Annotations[annotationKey] = strconv.FormatInt(time.Now().UnixNano(), 10)
		return nil
	})
	if err != nil {
		if apierrors.IsNotFound(err) {
			http.Error(w, "ImageSet not found", http.StatusNotFound)
		} else if apierrors.IsForbidden(err) {
			http.Error(w, "forbidden: insufficient permissions", http.StatusForbidden)
		} else {
			http.Error(w, fmt.Sprintf("update ImageSet: %v", err), http.StatusInternalServerError)
		}
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// handleTriggerRecollect sets the recollect annotation on an ImageSet to force
// an upstream re-resolution on the next Manager reconcile cycle.
func (s *Server) handleTriggerRecollect(w http.ResponseWriter, r *http.Request) {
	s.triggerOneShotAnnotation(w, r, mirrorv1alpha1.RecollectAnnotation)
}

// handleTriggerForceResync sets the force-resync annotation on an ImageSet to
// make the manager reset every image it owns back to Pending on the next
// reconcile — including ones already Mirrored — so all of them are
// re-verified and re-transferred regardless of their current state. Unlike
// Recollect (which only forces re-resolution of the upstream content list),
// this is for recovering from target-registry data loss or suspected
// corruption of already-mirrored content.
func (s *Server) handleTriggerForceResync(w http.ResponseWriter, r *http.Request) {
	s.triggerOneShotAnnotation(w, r, mirrorv1alpha1.ForceResyncAnnotation)
}

// handleDeleteImageSet deletes an ImageSet using the caller's token.
func (s *Server) handleDeleteImageSet(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	namespace, name := vars["namespace"], vars["name"]

	c := s.clientForRequest(r)
	is := &mirrorv1alpha1.ImageSet{}
	if err := c.Get(r.Context(), client.ObjectKey{Namespace: namespace, Name: name}, is); err != nil {
		if apierrors.IsNotFound(err) {
			http.Error(w, "ImageSet not found", http.StatusNotFound)
		} else {
			http.Error(w, fmt.Sprintf("get ImageSet: %v", err), http.StatusInternalServerError)
		}
		return
	}

	if err := c.Delete(r.Context(), is); err != nil {
		if apierrors.IsForbidden(err) {
			http.Error(w, "forbidden: insufficient permissions", http.StatusForbidden)
		} else {
			http.Error(w, fmt.Sprintf("delete ImageSet: %v", err), http.StatusInternalServerError)
		}
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// handleGetReleases returns the current platform/release configuration from the ImageSet spec.
func (s *Server) handleGetReleases(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	namespace, name := vars["namespace"], vars["name"]

	c := s.clientForRequest(r)
	is := &mirrorv1alpha1.ImageSet{}
	if err := c.Get(r.Context(), client.ObjectKey{Namespace: namespace, Name: name}, is); err != nil {
		if apierrors.IsNotFound(err) {
			http.Error(w, "ImageSet not found", http.StatusNotFound)
		} else {
			http.Error(w, fmt.Sprintf("get ImageSet: %v", err), http.StatusInternalServerError)
		}
		return
	}

	p := is.Spec.Mirror.Platform
	resp := releaseSpec{
		Graph:             p.Graph,
		KubeVirtContainer: &p.KubeVirtContainer,
		Architectures:     p.Architectures,
		Channels:          []releaseChannelConstraint{},
	}
	for _, ch := range p.Channels {
		resp.Channels = append(resp.Channels, releaseChannelConstraint{
			Name:                      ch.Name,
			Type:                      string(ch.Type),
			MinVersion:                ch.MinVersion,
			MaxVersion:                ch.MaxVersion,
			ShortestPath:              ch.ShortestPath,
			Full:                      ch.Full,
			SkipSignatureVerification: &ch.SkipSignatureVerification,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// handlePatchReleases updates the platform/release configuration in the ImageSet spec.
func (s *Server) handlePatchReleases(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	namespace, name := vars["namespace"], vars["name"]

	defer func() { _ = r.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}
	var patch releaseSpec
	if err := json.Unmarshal(body, &patch); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}

	c := s.clientForRequest(r)
	err = updateImageSetWithRetry(r.Context(), c, namespace, name, func(is *mirrorv1alpha1.ImageSet) error {
		p := &is.Spec.Mirror.Platform
		type channelKey struct {
			name     string
			platform mirrorv1alpha1.PlatformType
		}
		normalizeType := func(pt mirrorv1alpha1.PlatformType) mirrorv1alpha1.PlatformType {
			if pt == "" {
				return mirrorv1alpha1.TypeOCP
			}
			return pt
		}
		oldChannels := make(map[channelKey]mirrorv1alpha1.ReleaseChannel, len(p.Channels))
		for _, ch := range p.Channels {
			oldChannels[channelKey{ch.Name, normalizeType(ch.Type)}] = ch
		}
		channels := make([]mirrorv1alpha1.ReleaseChannel, 0, len(patch.Channels))
		for _, ch := range patch.Channels {
			pt := normalizeType(mirrorv1alpha1.PlatformType(ch.Type))
			next := oldChannels[channelKey{ch.Name, pt}]
			next.Name, next.Type = ch.Name, pt
			next.MinVersion, next.MaxVersion = ch.MinVersion, ch.MaxVersion
			next.ShortestPath, next.Full = ch.ShortestPath, ch.Full
			if ch.SkipSignatureVerification != nil {
				next.SkipSignatureVerification = *ch.SkipSignatureVerification
			}
			channels = append(channels, next)
		}
		p.Graph = patch.Graph
		if patch.KubeVirtContainer != nil {
			p.KubeVirtContainer = *patch.KubeVirtContainer
		}
		if patch.Architectures != nil {
			p.Architectures = patch.Architectures
		}
		p.Channels = channels
		return nil
	})
	if err != nil {
		if apierrors.IsNotFound(err) {
			http.Error(w, "ImageSet not found", http.StatusNotFound)
		} else if apierrors.IsForbidden(err) {
			http.Error(w, "forbidden: insufficient permissions", http.StatusForbidden)
		} else {
			http.Error(w, fmt.Sprintf("update ImageSet: %v", err), http.StatusInternalServerError)
		}
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// helmSpec is the JSON wire format for GET/PATCH spec.mirror.helm.
// spec.mirror.helm.local (charts already present on disk in the manager pod)
// is intentionally not exposed here — see Collector.CollectHelm.
type helmSpec struct {
	Repositories []mirrorv1alpha1.Repository `json:"repositories"`
}

// handleGetHelm returns the current spec.mirror.helm.repositories configuration.
func (s *Server) handleGetHelm(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	namespace, name := vars["namespace"], vars["name"]

	c := s.clientForRequest(r)
	is := &mirrorv1alpha1.ImageSet{}
	if err := c.Get(r.Context(), client.ObjectKey{Namespace: namespace, Name: name}, is); err != nil {
		if apierrors.IsNotFound(err) {
			http.Error(w, "ImageSet not found", http.StatusNotFound)
		} else {
			http.Error(w, fmt.Sprintf("get ImageSet: %v", err), http.StatusInternalServerError)
		}
		return
	}

	resp := helmSpec{Repositories: is.Spec.Mirror.Helm.Repositories}
	if resp.Repositories == nil {
		resp.Repositories = []mirrorv1alpha1.Repository{}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

type helmValidationError struct {
	msg string
}

func (e *helmValidationError) Error() string { return e.msg }

// validateChangedHelmImagePaths validates only newly added or modified
// imagePaths entries so existing unchanged paths authored in YAML do not block
// unrelated edits (such as bumping a chart version).
func validateChangedHelmImagePaths(existing, next []mirrorv1alpha1.Repository) error {
	type chartKey struct {
		repo  string
		chart string
	}
	existingPaths := make(map[chartKey]map[string]struct{})
	for _, repo := range existing {
		for _, chart := range repo.Charts {
			key := chartKey{repo: repo.Name, chart: chart.Name}
			if existingPaths[key] == nil {
				existingPaths[key] = make(map[string]struct{}, len(chart.ImagePaths))
			}
			for _, p := range chart.ImagePaths {
				existingPaths[key][p] = struct{}{}
			}
		}
	}

	for _, repo := range next {
		for _, chart := range repo.Charts {
			prev := existingPaths[chartKey{repo: repo.Name, chart: chart.Name}]
			for _, path := range chart.ImagePaths {
				if _, unchanged := prev[path]; unchanged {
					continue
				}
				if !strings.HasPrefix(path, "{") || !strings.HasSuffix(path, "}") {
					return &helmValidationError{msg: fmt.Sprintf("chart %s: enclose JSONPath in braces: %q", chart.Name, path)}
				}
				if err := jsonpath.New("imagePath").Parse(path); err != nil {
					return &helmValidationError{msg: fmt.Sprintf("chart %s: invalid JSONPath %q: %v", chart.Name, path, err)}
				}
			}
		}
	}
	return nil
}

// handlePatchHelm replaces spec.mirror.helm.repositories.
func (s *Server) handlePatchHelm(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	namespace, name := vars["namespace"], vars["name"]

	defer func() { _ = r.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}
	var patch helmSpec
	if err := json.Unmarshal(body, &patch); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}

	c := s.clientForRequest(r)
	err = updateImageSetWithRetry(r.Context(), c, namespace, name, func(is *mirrorv1alpha1.ImageSet) error {
		if err := validateChangedHelmImagePaths(is.Spec.Mirror.Helm.Repositories, patch.Repositories); err != nil {
			return err
		}
		is.Spec.Mirror.Helm.Repositories = patch.Repositories
		return nil
	})
	if err != nil {
		var valErr *helmValidationError
		if errors.As(err, &valErr) {
			http.Error(w, valErr.Error(), http.StatusBadRequest)
		} else if apierrors.IsNotFound(err) {
			http.Error(w, "ImageSet not found", http.StatusNotFound)
		} else if apierrors.IsForbidden(err) {
			http.Error(w, "forbidden: insufficient permissions", http.StatusForbidden)
		} else {
			http.Error(w, fmt.Sprintf("update ImageSet: %v", err), http.StatusInternalServerError)
		}
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// blockedImagesSpec is the JSON wire format for GET/PATCH
// spec.mirror.blockedImages.
type blockedImagesSpec struct {
	RegexPatterns *[]string `json:"regexPatterns,omitempty"`
	BlockedImages []string  `json:"blockedImages"`
}

// handleGetBlockedImages returns the current spec.mirror.blockedImages list.
func (s *Server) handleGetBlockedImages(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	namespace, name := vars["namespace"], vars["name"]

	c := s.clientForRequest(r)
	is := &mirrorv1alpha1.ImageSet{}
	if err := c.Get(r.Context(), client.ObjectKey{Namespace: namespace, Name: name}, is); err != nil {
		if apierrors.IsNotFound(err) {
			http.Error(w, "ImageSet not found", http.StatusNotFound)
		} else {
			http.Error(w, fmt.Sprintf("get ImageSet: %v", err), http.StatusInternalServerError)
		}
		return
	}

	resp := blockedImagesSpec{BlockedImages: []string{}}
	for _, b := range is.Spec.Mirror.BlockedImages {
		if b.MatchMode == "Regex" {
			if resp.RegexPatterns == nil {
				resp.RegexPatterns = &[]string{}
			}
			*resp.RegexPatterns = append(*resp.RegexPatterns, b.Name)
		} else {
			resp.BlockedImages = append(resp.BlockedImages, b.Name)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// handlePatchBlockedImages replaces spec.mirror.blockedImages.
func (s *Server) handlePatchBlockedImages(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	namespace, name := vars["namespace"], vars["name"]

	defer func() { _ = r.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}
	var patch blockedImagesSpec
	if err := json.Unmarshal(body, &patch); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}

	blocked := make([]mirrorv1alpha1.BlockedImage, 0, len(patch.BlockedImages))
	for _, imgName := range patch.BlockedImages {
		if imgName == "" {
			continue
		}
		blocked = append(blocked, mirrorv1alpha1.BlockedImage{Name: imgName})
	}

	if patch.RegexPatterns != nil {
		for _, pattern := range *patch.RegexPatterns {
			blocked = append(blocked, mirrorv1alpha1.BlockedImage{Name: pattern, MatchMode: "Regex"})
		}
		if _, err := mirror.CompileBlockedImages(blocked); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	c := s.clientForRequest(r)
	err = updateImageSetWithRetry(r.Context(), c, namespace, name, func(is *mirrorv1alpha1.ImageSet) error {
		rules := append([]mirrorv1alpha1.BlockedImage(nil), blocked...)
		// Older console clients only edit literal names.
		if patch.RegexPatterns == nil {
			for _, existing := range is.Spec.Mirror.BlockedImages {
				if existing.MatchMode == "Regex" {
					rules = append(rules, existing)
				}
			}
		}
		is.Spec.Mirror.BlockedImages = rules
		return nil
	})
	if err != nil {
		if apierrors.IsNotFound(err) {
			http.Error(w, "ImageSet not found", http.StatusNotFound)
		} else if apierrors.IsForbidden(err) {
			http.Error(w, "forbidden: insufficient permissions", http.StatusForbidden)
		} else {
			http.Error(w, fmt.Sprintf("update ImageSet: %v", err), http.StatusInternalServerError)
		}
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// additionalImageEntry is the JSON wire format for a single
// spec.mirror.additionalImages entry.
type additionalImageEntry struct {
	Name       string `json:"name"`
	TargetRepo string `json:"targetRepo,omitempty"`
	TargetTag  string `json:"targetTag,omitempty"`
}

// additionalImagesSpec is the JSON wire format for GET/PATCH
// spec.mirror.additionalImages.
type additionalImagesSpec struct {
	AdditionalImages []additionalImageEntry `json:"additionalImages"`
}

// handleGetAdditionalImages returns the current spec.mirror.additionalImages list.
func (s *Server) handleGetAdditionalImages(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	namespace, name := vars["namespace"], vars["name"]

	c := s.clientForRequest(r)
	is := &mirrorv1alpha1.ImageSet{}
	if err := c.Get(r.Context(), client.ObjectKey{Namespace: namespace, Name: name}, is); err != nil {
		if apierrors.IsNotFound(err) {
			http.Error(w, "ImageSet not found", http.StatusNotFound)
		} else {
			http.Error(w, fmt.Sprintf("get ImageSet: %v", err), http.StatusInternalServerError)
		}
		return
	}

	resp := additionalImagesSpec{AdditionalImages: []additionalImageEntry{}}
	for _, img := range is.Spec.Mirror.AdditionalImages {
		resp.AdditionalImages = append(resp.AdditionalImages, additionalImageEntry{
			Name:       img.Name,
			TargetRepo: img.TargetRepo,
			TargetTag:  img.TargetTag,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// handlePatchAdditionalImages replaces spec.mirror.additionalImages.
func (s *Server) handlePatchAdditionalImages(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	namespace, name := vars["namespace"], vars["name"]

	defer func() { _ = r.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}
	var patch additionalImagesSpec
	if err := json.Unmarshal(body, &patch); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}

	additional := make([]mirrorv1alpha1.AdditionalImage, 0, len(patch.AdditionalImages))
	for _, img := range patch.AdditionalImages {
		if img.Name == "" {
			continue
		}
		additional = append(additional, mirrorv1alpha1.AdditionalImage{
			Name:       img.Name,
			TargetRepo: img.TargetRepo,
			TargetTag:  img.TargetTag,
		})
	}

	c := s.clientForRequest(r)
	err = updateImageSetWithRetry(r.Context(), c, namespace, name, func(is *mirrorv1alpha1.ImageSet) error {
		is.Spec.Mirror.AdditionalImages = additional
		return nil
	})
	if err != nil {
		if apierrors.IsNotFound(err) {
			http.Error(w, "ImageSet not found", http.StatusNotFound)
		} else if apierrors.IsForbidden(err) {
			http.Error(w, "forbidden: insufficient permissions", http.StatusForbidden)
		} else {
			http.Error(w, fmt.Sprintf("update ImageSet: %v", err), http.StatusInternalServerError)
		}
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// getOCPChannels returns the list of available OCP release channels. Sources
// are tried in order:
//  1. In-memory cache (TTL: 1 hour)
//  2. GitHub openshift/cincinnati-graph-data repository (live, requires internet)
//  3. ConfigMap "oc-mirror-ocp-versions" in the operator namespace (air-gap override)
//  4. Built-in hardcoded defaults (4.14–4.19, stable/fast/eus/candidate)
func (s *Server) getOCPChannels(ctx context.Context) []ocpChannelEntry {
	s.channelCache.mu.Lock()
	defer s.channelCache.mu.Unlock()

	if s.channelCache.entries != nil && time.Since(s.channelCache.fetchedAt) < channelCacheTTL {
		return s.channelCache.entries
	}

	if entries, err := s.fetchChannelsFromGitHub(ctx); err == nil {
		s.channelCache.entries = entries
		s.channelCache.fetchedAt = time.Now()
		return entries
	}

	if entries, err := s.fetchChannelsFromConfigMap(ctx); err == nil {
		s.channelCache.entries = entries
		s.channelCache.fetchedAt = time.Now()
		return entries
	}

	return defaultOCPChannels
}

// fetchChannelsFromGitHub queries the GitHub Contents API for the
// openshift/cincinnati-graph-data channels directory and parses channel names
// from YAML filenames (e.g. "stable-4.18.yaml" → name="stable-4.18", version="4.18").
func (s *Server) fetchChannelsFromGitHub(ctx context.Context) ([]ocpChannelEntry, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, githubGraphDataChannelsURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github.v3+json")
	req.Header.Set("User-Agent", "oc-mirror-operator/resourceapi")

	httpClient := &http.Client{Timeout: 10 * time.Second}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("github API request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("github API returned %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}

	var contents []githubContentEntry
	if err := json.Unmarshal(body, &contents); err != nil {
		return nil, err
	}

	entries := make([]ocpChannelEntry, 0, len(contents))
	for _, f := range contents {
		if f.Type != "file" || !strings.HasSuffix(f.Name, ".yaml") {
			continue
		}
		// Channel files follow the pattern "<type>-<major>.<minor>.yaml"
		// e.g. "stable-4.18.yaml", "eus-4.16.yaml", "okd-4.14.yaml"
		baseName := strings.TrimSuffix(f.Name, ".yaml")
		lastDash := strings.LastIndex(baseName, "-")
		if lastDash < 0 {
			continue
		}
		chType := baseName[:lastDash]
		ver := baseName[lastDash+1:]
		if !strings.Contains(ver, ".") {
			continue
		}
		platformType := "ocp"
		if chType == platformTypeOKD {
			platformType = platformTypeOKD
		}
		entries = append(entries, ocpChannelEntry{
			Name:    baseName,
			Type:    platformType,
			Version: ver,
		})
	}

	if len(entries) == 0 {
		return nil, fmt.Errorf("no channel entries parsed from GitHub response")
	}
	return entries, nil
}

// fetchChannelsFromConfigMap reads the optional "oc-mirror-ocp-versions"
// ConfigMap from the operator namespace. Expected structure:
//
//	data:
//	  versions: "4.16,4.17,4.18,4.19"          # comma-separated OCP minor versions
//	  channelTypes: "stable,fast,eus,candidate"  # defaults to all four types
//
// This ConfigMap acts as an air-gap override: when the operator cannot reach
// api.github.com, administrators configure the allowed version range manually.
func (s *Server) fetchChannelsFromConfigMap(ctx context.Context) ([]ocpChannelEntry, error) {
	if s.namespace == "" {
		return nil, fmt.Errorf("no namespace configured for ConfigMap lookup")
	}

	cm := &corev1.ConfigMap{}
	if err := s.client.Get(ctx, client.ObjectKey{
		Namespace: s.namespace,
		Name:      "oc-mirror-ocp-versions",
	}, cm); err != nil {
		return nil, err
	}

	versionsStr := strings.TrimSpace(cm.Data["versions"])
	if versionsStr == "" {
		return nil, fmt.Errorf("ConfigMap oc-mirror-ocp-versions has no 'versions' key")
	}
	channelTypesStr := strings.TrimSpace(cm.Data["channelTypes"])
	if channelTypesStr == "" {
		channelTypesStr = "stable,fast,eus,candidate"
	}

	var entries []ocpChannelEntry
	channelTypes := strings.Split(channelTypesStr, ",")
	for _, ver := range strings.Split(versionsStr, ",") {
		ver = strings.TrimSpace(ver)
		if ver == "" || !strings.Contains(ver, ".") {
			continue
		}
		minor, _ := strconv.Atoi(strings.Split(ver, ".")[1])
		for _, t := range channelTypes {
			t = strings.TrimSpace(t)
			if t == "" {
				continue
			}
			if t == "eus" && minor%2 != 0 {
				continue
			}
			platformType := "ocp"
			if t == platformTypeOKD {
				platformType = platformTypeOKD
			}
			entries = append(entries, ocpChannelEntry{
				Name:    t + "-" + ver,
				Type:    platformType,
				Version: ver,
			})
		}
	}

	if len(entries) == 0 {
		return nil, fmt.Errorf("no channel entries derived from ConfigMap")
	}
	return entries, nil
}

// handleGetOCPChannels returns the list of available OCP release channels for
// the release browser UI. Results are fetched from the openshift/cincinnati-graph-data
// GitHub repository (cached 1h), with a ConfigMap override for air-gapped clusters
// and a built-in fallback list as last resort.
func (s *Server) handleGetOCPChannels(w http.ResponseWriter, r *http.Request) {
	entries := s.getOCPChannels(r.Context())
	writeJSON(w, entries)
}
