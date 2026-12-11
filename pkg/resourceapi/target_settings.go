package resourceapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/gorilla/mux"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
)

const (
	defaultTargetConcurrency        = 20
	defaultTargetBatchSize          = 10
	defaultTargetPollInterval       = "24h"
	defaultTargetCheckExistInterval = "6h"
	defaultTargetMaxRetries         = 10
	defaultWorkerStorageSize        = "10Gi"
	defaultWorkerStorageMode        = "emptyDir"
	defaultCABundleKey              = "ca-bundle.crt"
	noProxyClusterDefaults          = "localhost,127.0.0.1,.svc,.svc.cluster.local"
	gatewayAPIUnsupportedReason     = "GatewayAPI HTTPRoute creation is not implemented"

	cleanupPolicyRetain              = "Retain"
	jsonNullLiteral                  = "null"
	redactedProxyPasswordPlaceholder = "xxxxx"
)

func isJSONNull(v json.RawMessage) bool {
	return string(v) == jsonNullLiteral
}

// exposeConfigWire is the JSON wire representation of spec.expose.
type exposeConfigWire struct {
	Type             string                           `json:"type,omitempty"`
	Host             string                           `json:"host,omitempty"`
	IngressClassName string                           `json:"ingressClassName,omitempty"`
	GatewayRef       *mirrorv1alpha1.GatewayReference `json:"gatewayRef,omitempty"`
}

// proxyConfigWire is the JSON wire representation of spec.proxy.
// Credentials in httpProxy and httpsProxy are redacted on GET.
type proxyConfigWire struct {
	HTTPProxy                string `json:"httpProxy,omitempty"`
	HTTPSProxy               string `json:"httpsProxy,omitempty"`
	NoProxy                  string `json:"noProxy,omitempty"`
	HTTPProxyHasCredentials  bool   `json:"httpProxyHasCredentials,omitempty"`
	HTTPSProxyHasCredentials bool   `json:"httpsProxyHasCredentials,omitempty"`
}

// caBundleWire is the JSON wire representation of spec.caBundle.
// Only the ConfigMap name and key are exposed; ConfigMap contents are never read.
type caBundleWire struct {
	ConfigMapName string `json:"configMapName"`
	Key           string `json:"key,omitempty"`
}

// resourceQuantitiesWire represents CPU and memory quantities.
type resourceQuantitiesWire struct {
	CPU    string `json:"cpu,omitempty"`
	Memory string `json:"memory,omitempty"`
}

// resourceRequirementsWire represents CPU/memory requests and limits for a pod.
// YAML-only subfields (other resource keys such as ephemeral-storage or
// resource claims) are preserved on PATCH and signaled via hasExtraFields on GET.
type resourceRequirementsWire struct {
	Requests       *resourceQuantitiesWire `json:"requests,omitempty"`
	Limits         *resourceQuantitiesWire `json:"limits,omitempty"`
	HasExtraFields bool                    `json:"hasExtraFields,omitempty"`
}

// tolerationWire is the JSON wire representation of corev1.Toleration.
type tolerationWire struct {
	Key               string `json:"key,omitempty"`
	Operator          string `json:"operator,omitempty"`
	Value             string `json:"value,omitempty"`
	Effect            string `json:"effect,omitempty"`
	TolerationSeconds *int64 `json:"tolerationSeconds,omitempty"`
}

// podConfigWire is the JSON wire representation of spec.manager and spec.worker.
type podConfigWire struct {
	Resources    *resourceRequirementsWire `json:"resources,omitempty"`
	NodeSelector map[string]string         `json:"nodeSelector,omitempty"`
	Tolerations  []tolerationWire          `json:"tolerations,omitempty"`
}

// workerStorageWire is the JSON wire representation of spec.workerStorage.
// StorageClassName distinguishes nil (omitted -> emptyDir) from pointer to ""
// (explicit empty string -> ephemeral PVC with the cluster's default StorageClass).
type workerStorageWire struct {
	StorageClassName *string `json:"storageClassName,omitempty"`
	Size             string  `json:"size,omitempty"`
}

// mirrorTargetDefaultsWire reports effective controller defaults and cluster
// exposure capabilities separately from persisted MirrorTarget spec values.
type mirrorTargetDefaultsWire struct {
	DefaultConcurrency        int    `json:"defaultConcurrency"`
	DefaultBatchSize          int    `json:"defaultBatchSize"`
	DefaultPollInterval       string `json:"defaultPollInterval"`
	DefaultCheckExistInterval string `json:"defaultCheckExistInterval"`
	DefaultMaxRetries         int    `json:"defaultMaxRetries"`
	DefaultWorkerStorageSize  string `json:"defaultWorkerStorageSize"`
	DefaultWorkerStorageMode  string `json:"defaultWorkerStorageMode"`
	DefaultCABundleKey        string `json:"defaultCABundleKey"`
	EffectiveExposeType       string `json:"effectiveExposeType"`
	RouteAvailable            bool   `json:"routeAvailable"`
	IngressAvailable          bool   `json:"ingressAvailable"`
	GatewayAPISupported       bool   `json:"gatewayAPISupported"`
	GatewayAPIReason          string `json:"gatewayAPIReason"`
	NoProxyClusterDefaults    string `json:"noProxyClusterDefaults"`
}

// targetCleanupJob summarizes a cleanup batch/v1 Job for a MirrorTarget.
type targetCleanupJob struct {
	Name           string `json:"name"`
	Entry          string `json:"entry"`
	State          string `json:"state"`
	Active         int32  `json:"active"`
	Succeeded      int32  `json:"succeeded"`
	Failed         int32  `json:"failed"`
	StartTime      string `json:"startTime,omitempty"`
	CompletionTime string `json:"completionTime,omitempty"`
	ConsoleURL     string `json:"consoleUrl"`
}

// targetCleanupResponse is returned by GET /api/v1/targets/{namespace}/{name}/cleanup.
type targetCleanupResponse struct {
	Policy           string             `json:"policy"`
	RawAnnotation    string             `json:"rawAnnotation,omitempty"`
	PendingCleanup   []string           `json:"pendingCleanup"`
	KnownImageSets   []string           `json:"knownImageSets"`
	CleanupCondition *ConditionSummary  `json:"cleanupCondition,omitempty"`
	Jobs             []targetCleanupJob `json:"jobs"`
	JobsAuthorized   bool               `json:"jobsAuthorized"`
}

// targetCleanupPatchBody is the request body for PATCH /api/v1/targets/{namespace}/{name}/cleanup.
type targetCleanupPatchBody struct {
	Policy string `json:"policy"`
}

// redactProxyURL masks any userinfo password in a proxy URL while keeping
// scheme, username, host, and port readable for previews.
func redactProxyURL(raw string) (redacted string, hasCredentials bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	u, err := url.Parse(trimmed)
	if err == nil && u.User != nil {
		return u.Redacted(), true
	}
	// Fallback for scheme-less strings containing user:pass@host.
	if at := strings.Index(trimmed, "@"); at > 0 {
		prefix := trimmed[:at]
		if colon := strings.Index(prefix, ":"); colon >= 0 {
			return prefix[:colon] + ":xxxxx" + trimmed[at:], true
		}
		return "xxxxx" + trimmed[at:], true
	}
	return trimmed, false
}

// validateProxyURL ensures a non-empty proxy URL is well-formed.
func validateProxyURL(field, raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("invalid %s: must be a valid URL with scheme and host (e.g. http://proxy.example.com:8080)", field)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
	default:
		return fmt.Errorf("invalid %s: unsupported scheme %q", field, u.Scheme)
	}
	return nil
}

// probeAPIAvailable checks whether a GroupVersionKind is installed on the cluster.
// A NoMatch error means the API is absent; NotFound, Forbidden, or nil means it exists.
func probeAPIAvailable(ctx context.Context, c client.Client, gvk schema.GroupVersionKind, namespace string) bool {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	u.SetName("__probe__")
	if namespace == "" {
		namespace = "default"
	}
	u.SetNamespace(namespace)
	err := c.Get(ctx, client.ObjectKeyFromObject(u), u)
	if err == nil {
		return true
	}
	if meta.IsNoMatchError(err) {
		return false
	}
	return apierrors.IsNotFound(err) || apierrors.IsForbidden(err)
}

func populateMirrorTargetExtendedSpec(ctx context.Context, c client.Client, mt *mirrorv1alpha1.MirrorTarget, resp *mirrorTargetSpecWire) {
	if mt.Spec.Expose != nil {
		resp.Expose = &exposeConfigWire{
			Type:             string(mt.Spec.Expose.Type),
			Host:             mt.Spec.Expose.Host,
			IngressClassName: mt.Spec.Expose.IngressClassName,
			GatewayRef:       mt.Spec.Expose.GatewayRef,
		}
	}
	if mt.Spec.Proxy != nil {
		httpRedacted, httpCreds := redactProxyURL(mt.Spec.Proxy.HTTPProxy)
		httpsRedacted, httpsCreds := redactProxyURL(mt.Spec.Proxy.HTTPSProxy)
		resp.Proxy = &proxyConfigWire{
			HTTPProxy:                httpRedacted,
			HTTPSProxy:               httpsRedacted,
			NoProxy:                  mt.Spec.Proxy.NoProxy,
			HTTPProxyHasCredentials:  httpCreds,
			HTTPSProxyHasCredentials: httpsCreds,
		}
	}
	if mt.Spec.CABundle != nil {
		resp.CABundle = &caBundleWire{
			ConfigMapName: mt.Spec.CABundle.ConfigMapName,
			Key:           mt.Spec.CABundle.Key,
		}
	}
	resp.Manager = podConfigToWire(mt.Spec.Manager)
	resp.Worker = podConfigToWire(mt.Spec.Worker)
	if mt.Spec.WorkerStorage != nil {
		ws := &workerStorageWire{}
		if mt.Spec.WorkerStorage.StorageClassName != nil {
			sc := *mt.Spec.WorkerStorage.StorageClassName
			ws.StorageClassName = &sc
		}
		if !mt.Spec.WorkerStorage.Size.IsZero() {
			ws.Size = mt.Spec.WorkerStorage.Size.String()
		}
		resp.WorkerStorage = ws
	}
	resp.MaxRetries = mt.Spec.MaxRetries

	routeAvailable := probeAPIAvailable(ctx, c, schema.GroupVersionKind{
		Group:   "route.openshift.io",
		Version: "v1",
		Kind:    "Route",
	}, mt.Namespace)
	ingressAvailable := probeAPIAvailable(ctx, c, schema.GroupVersionKind{
		Group:   "networking.k8s.io",
		Version: "v1",
		Kind:    "Ingress",
	}, mt.Namespace)

	effectiveExpose := string(mirrorv1alpha1.ExposeTypeService)
	if mt.Spec.Expose != nil && mt.Spec.Expose.Type != "" {
		effectiveExpose = string(mt.Spec.Expose.Type)
	} else if routeAvailable {
		effectiveExpose = string(mirrorv1alpha1.ExposeTypeRoute)
	}

	resp.Defaults = &mirrorTargetDefaultsWire{
		DefaultConcurrency:        defaultTargetConcurrency,
		DefaultBatchSize:          defaultTargetBatchSize,
		DefaultPollInterval:       defaultTargetPollInterval,
		DefaultCheckExistInterval: defaultTargetCheckExistInterval,
		DefaultMaxRetries:         defaultTargetMaxRetries,
		DefaultWorkerStorageSize:  defaultWorkerStorageSize,
		DefaultWorkerStorageMode:  defaultWorkerStorageMode,
		DefaultCABundleKey:        defaultCABundleKey,
		EffectiveExposeType:       effectiveExpose,
		RouteAvailable:            routeAvailable,
		IngressAvailable:          ingressAvailable,
		GatewayAPISupported:       false,
		GatewayAPIReason:          gatewayAPIUnsupportedReason,
		NoProxyClusterDefaults:    noProxyClusterDefaults,
	}
}

func podConfigToWire(pc mirrorv1alpha1.PodConfig) *podConfigWire {
	if pc.IsZero() {
		return nil
	}
	out := &podConfigWire{}

	reqWire, reqExtra := resourceListToWire(pc.Resources.Requests)
	limWire, limExtra := resourceListToWire(pc.Resources.Limits)
	hasExtra := reqExtra || limExtra || len(pc.Resources.Claims) > 0
	if reqWire != nil || limWire != nil || hasExtra {
		out.Resources = &resourceRequirementsWire{
			Requests:       reqWire,
			Limits:         limWire,
			HasExtraFields: hasExtra,
		}
	}

	if len(pc.NodeSelector) > 0 {
		ns := make(map[string]string, len(pc.NodeSelector))
		for k, v := range pc.NodeSelector {
			ns[k] = v
		}
		out.NodeSelector = ns
	}

	if len(pc.Tolerations) > 0 {
		out.Tolerations = make([]tolerationWire, 0, len(pc.Tolerations))
		for _, t := range pc.Tolerations {
			tw := tolerationWire{
				Key:      t.Key,
				Operator: string(t.Operator),
				Value:    t.Value,
				Effect:   string(t.Effect),
			}
			if t.TolerationSeconds != nil {
				secs := *t.TolerationSeconds
				tw.TolerationSeconds = &secs
			}
			out.Tolerations = append(out.Tolerations, tw)
		}
	}

	return out
}

func resourceListToWire(rl corev1.ResourceList) (*resourceQuantitiesWire, bool) {
	if len(rl) == 0 {
		return nil, false
	}
	var w resourceQuantitiesWire
	hasExtra := false
	for name, qty := range rl {
		switch name {
		case corev1.ResourceCPU:
			w.CPU = qty.String()
		case corev1.ResourceMemory:
			w.Memory = qty.String()
		default:
			hasExtra = true
		}
	}
	if w.CPU == "" && w.Memory == "" {
		return nil, hasExtra
	}
	return &w, hasExtra
}

func parseMirrorTargetExtendedSpecPatch(raw map[string]json.RawMessage, steps *[]func(*mirrorv1alpha1.MirrorTargetSpec)) error {
	if v, ok := raw["expose"]; ok {
		step, err := parseExposePatch(v, isJSONNull(v))
		if err != nil {
			return err
		}
		*steps = append(*steps, step)
	}

	if v, ok := raw["proxy"]; ok {
		step, err := parseProxyPatch(v, isJSONNull(v))
		if err != nil {
			return err
		}
		*steps = append(*steps, step)
	}

	if v, ok := raw["caBundle"]; ok {
		step, err := parseCABundlePatch(v, isJSONNull(v))
		if err != nil {
			return err
		}
		*steps = append(*steps, step)
	}

	if v, ok := raw["maxRetries"]; ok {
		if isJSONNull(v) {
			*steps = append(*steps, func(s *mirrorv1alpha1.MirrorTargetSpec) { s.MaxRetries = 0 })
		} else {
			var n int
			if err := json.Unmarshal(v, &n); err != nil {
				return fmt.Errorf("invalid maxRetries: must be an integer")
			}
			if n < 0 {
				return fmt.Errorf("invalid maxRetries: must be at least 1 (or 0/null for default)")
			}
			*steps = append(*steps, func(s *mirrorv1alpha1.MirrorTargetSpec) { s.MaxRetries = n })
		}
	}

	if v, ok := raw["workerStorage"]; ok {
		step, err := parseWorkerStoragePatch(v, isJSONNull(v))
		if err != nil {
			return err
		}
		*steps = append(*steps, step)
	}

	if v, ok := raw["manager"]; ok {
		step, err := parsePodConfigPatch("manager", v, isJSONNull(v))
		if err != nil {
			return err
		}
		*steps = append(*steps, func(s *mirrorv1alpha1.MirrorTargetSpec) { step(&s.Manager) })
	}

	if v, ok := raw["worker"]; ok {
		step, err := parsePodConfigPatch("worker", v, isJSONNull(v))
		if err != nil {
			return err
		}
		*steps = append(*steps, func(s *mirrorv1alpha1.MirrorTargetSpec) { step(&s.Worker) })
	}

	return nil
}

func parseExposePatch(v json.RawMessage, null bool) (func(*mirrorv1alpha1.MirrorTargetSpec), error) {
	if null {
		return func(s *mirrorv1alpha1.MirrorTargetSpec) { s.Expose = nil }, nil
	}
	var w exposeConfigWire
	if err := json.Unmarshal(v, &w); err != nil {
		return nil, fmt.Errorf("invalid expose: %w", err)
	}
	exposeType := mirrorv1alpha1.ExposeType(strings.TrimSpace(w.Type))
	host := strings.TrimSpace(w.Host)
	ingressClass := strings.TrimSpace(w.IngressClassName)

	switch exposeType {
	case "", mirrorv1alpha1.ExposeTypeRoute, mirrorv1alpha1.ExposeTypeIngress, mirrorv1alpha1.ExposeTypeService:
	case mirrorv1alpha1.ExposeTypeGatewayAPI:
		return nil, fmt.Errorf("expose.type GatewayAPI is not implemented; choose automatic, Route, Ingress, or Service")
	default:
		return nil, fmt.Errorf("invalid expose.type %q: must be empty (automatic), Route, Ingress, or Service", exposeType)
	}

	return func(s *mirrorv1alpha1.MirrorTargetSpec) {
		switch exposeType {
		case "":
			if host == "" && ingressClass == "" {
				s.Expose = nil
			} else {
				s.Expose = &mirrorv1alpha1.ExposeConfig{
					Host:             host,
					IngressClassName: ingressClass,
				}
			}
		case mirrorv1alpha1.ExposeTypeService:
			s.Expose = &mirrorv1alpha1.ExposeConfig{Type: mirrorv1alpha1.ExposeTypeService}
		case mirrorv1alpha1.ExposeTypeRoute:
			s.Expose = &mirrorv1alpha1.ExposeConfig{
				Type: mirrorv1alpha1.ExposeTypeRoute,
				Host: host,
			}
		case mirrorv1alpha1.ExposeTypeIngress:
			s.Expose = &mirrorv1alpha1.ExposeConfig{
				Type:             mirrorv1alpha1.ExposeTypeIngress,
				Host:             host,
				IngressClassName: ingressClass,
			}
		}
	}, nil
}

// restoreRedactedProxyPassword restores the previously stored password when a
// submitted proxy URL still carries the redaction placeholder ("xxxxx"), even
// if the caller changed the host, port, scheme, or path.
func restoreRedactedProxyPassword(submitted, existing string) string {
	if submitted == "" || existing == "" {
		return submitted
	}
	if existingRedacted, hasCreds := redactProxyURL(existing); hasCreds && submitted == existingRedacted {
		return existing
	}
	subURL, subErr := url.Parse(submitted)
	exURL, exErr := url.Parse(existing)
	if subErr != nil || exErr != nil || subURL.User == nil || exURL.User == nil {
		return submitted
	}
	subPass, subHasPass := subURL.User.Password()
	exPass, exHasPass := exURL.User.Password()
	if subHasPass && subPass == redactedProxyPasswordPlaceholder && exHasPass {
		subURL.User = url.UserPassword(subURL.User.Username(), exPass)
		return subURL.String()
	}
	return submitted
}

func parseProxyPatch(v json.RawMessage, null bool) (func(*mirrorv1alpha1.MirrorTargetSpec), error) {
	if null {
		return func(s *mirrorv1alpha1.MirrorTargetSpec) { s.Proxy = nil }, nil
	}
	var w proxyConfigWire
	if err := json.Unmarshal(v, &w); err != nil {
		return nil, fmt.Errorf("invalid proxy: %w", err)
	}
	httpProxy := strings.TrimSpace(w.HTTPProxy)
	httpsProxy := strings.TrimSpace(w.HTTPSProxy)
	noProxy := strings.TrimSpace(w.NoProxy)

	if err := validateProxyURL("proxy.httpProxy", httpProxy); err != nil {
		return nil, err
	}
	if err := validateProxyURL("proxy.httpsProxy", httpsProxy); err != nil {
		return nil, err
	}

	return func(s *mirrorv1alpha1.MirrorTargetSpec) {
		resolvedHTTP := httpProxy
		resolvedHTTPS := httpsProxy
		if s.Proxy != nil {
			resolvedHTTP = restoreRedactedProxyPassword(resolvedHTTP, s.Proxy.HTTPProxy)
			resolvedHTTPS = restoreRedactedProxyPassword(resolvedHTTPS, s.Proxy.HTTPSProxy)
		}
		if resolvedHTTP == "" && resolvedHTTPS == "" && noProxy == "" {
			s.Proxy = nil
			return
		}
		s.Proxy = &mirrorv1alpha1.ProxyConfig{
			HTTPProxy:  resolvedHTTP,
			HTTPSProxy: resolvedHTTPS,
			NoProxy:    noProxy,
		}
	}, nil
}

func parseCABundlePatch(v json.RawMessage, null bool) (func(*mirrorv1alpha1.MirrorTargetSpec), error) {
	if null {
		return func(s *mirrorv1alpha1.MirrorTargetSpec) { s.CABundle = nil }, nil
	}
	var w caBundleWire
	if err := json.Unmarshal(v, &w); err != nil {
		return nil, fmt.Errorf("invalid caBundle: %w", err)
	}
	cmName := strings.TrimSpace(w.ConfigMapName)
	key := strings.TrimSpace(w.Key)
	if cmName == "" {
		return nil, fmt.Errorf("caBundle.configMapName must be non-empty")
	}
	return func(s *mirrorv1alpha1.MirrorTargetSpec) {
		s.CABundle = &mirrorv1alpha1.CABundleRef{
			ConfigMapName: cmName,
			Key:           key,
		}
	}, nil
}

func parseWorkerStoragePatch(v json.RawMessage, null bool) (func(*mirrorv1alpha1.MirrorTargetSpec), error) {
	if null {
		return func(s *mirrorv1alpha1.MirrorTargetSpec) { s.WorkerStorage = nil }, nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(v, &raw); err != nil || raw == nil {
		return nil, fmt.Errorf("invalid workerStorage: must be an object or null")
	}

	var size resource.Quantity
	if sizeRaw, ok := raw["size"]; ok && !isJSONNull(sizeRaw) {
		var sizeStr string
		if err := json.Unmarshal(sizeRaw, &sizeStr); err != nil {
			return nil, fmt.Errorf("invalid workerStorage.size: must be a quantity string")
		}
		sizeStr = strings.TrimSpace(sizeStr)
		if sizeStr != "" {
			q, err := resource.ParseQuantity(sizeStr)
			if err != nil {
				return nil, fmt.Errorf("invalid workerStorage.size %q: %w", sizeStr, err)
			}
			if q.Sign() <= 0 {
				return nil, fmt.Errorf("invalid workerStorage.size %q: must be greater than zero", sizeStr)
			}
			size = q
		}
	}

	var sc *string
	if scRaw, ok := raw["storageClassName"]; ok && !isJSONNull(scRaw) {
		var scStr string
		if err := json.Unmarshal(scRaw, &scStr); err != nil {
			return nil, fmt.Errorf("invalid workerStorage.storageClassName: must be a string or null")
		}
		// Preserve explicit empty string "" distinctly from nil (omitted).
		sc = &scStr
	}

	return func(s *mirrorv1alpha1.MirrorTargetSpec) {
		if sc == nil && size.IsZero() {
			s.WorkerStorage = nil
			return
		}
		ws := &mirrorv1alpha1.WorkerStorageConfig{Size: size}
		if sc != nil {
			scCopy := *sc
			ws.StorageClassName = &scCopy
		}
		s.WorkerStorage = ws
	}, nil
}

func parsePodConfigPatch(prefix string, v json.RawMessage, null bool) (func(*mirrorv1alpha1.PodConfig), error) {
	if null {
		return func(pc *mirrorv1alpha1.PodConfig) {
			clearManagedResourceKeys(&pc.Resources.Requests)
			clearManagedResourceKeys(&pc.Resources.Limits)
			pc.NodeSelector = nil
			pc.Tolerations = nil
		}, nil
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(v, &raw); err != nil || raw == nil {
		return nil, fmt.Errorf("invalid %s: must be an object or null", prefix)
	}

	var steps []func(*mirrorv1alpha1.PodConfig)

	if resRaw, ok := raw["resources"]; ok {
		resStep, err := parseResourcesPatch(prefix+".resources", resRaw)
		if err != nil {
			return nil, err
		}
		steps = append(steps, func(pc *mirrorv1alpha1.PodConfig) { resStep(&pc.Resources) })
	}

	if nsRaw, ok := raw["nodeSelector"]; ok {
		if isJSONNull(nsRaw) {
			steps = append(steps, func(pc *mirrorv1alpha1.PodConfig) { pc.NodeSelector = nil })
		} else {
			var ns map[string]string
			if err := json.Unmarshal(nsRaw, &ns); err != nil {
				return nil, fmt.Errorf("invalid %s.nodeSelector: must be a map of string to string", prefix)
			}
			cleaned := make(map[string]string, len(ns))
			for k, val := range ns {
				k = strings.TrimSpace(k)
				if k == "" {
					return nil, fmt.Errorf("invalid %s.nodeSelector: label key must be non-empty", prefix)
				}
				cleaned[k] = strings.TrimSpace(val)
			}
			steps = append(steps, func(pc *mirrorv1alpha1.PodConfig) {
				if len(cleaned) == 0 {
					pc.NodeSelector = nil
				} else {
					pc.NodeSelector = cleaned
				}
			})
		}
	}

	if tolRaw, ok := raw["tolerations"]; ok {
		if isJSONNull(tolRaw) {
			steps = append(steps, func(pc *mirrorv1alpha1.PodConfig) { pc.Tolerations = nil })
		} else {
			var wireList []tolerationWire
			if err := json.Unmarshal(tolRaw, &wireList); err != nil {
				return nil, fmt.Errorf("invalid %s.tolerations: must be an array", prefix)
			}
			tols := make([]corev1.Toleration, 0, len(wireList))
			for i, tw := range wireList {
				tol, err := validateToleration(fmt.Sprintf("%s.tolerations[%d]", prefix, i), tw)
				if err != nil {
					return nil, err
				}
				tols = append(tols, tol)
			}
			steps = append(steps, func(pc *mirrorv1alpha1.PodConfig) {
				if len(tols) == 0 {
					pc.Tolerations = nil
				} else {
					pc.Tolerations = tols
				}
			})
		}
	}

	return func(pc *mirrorv1alpha1.PodConfig) {
		for _, step := range steps {
			step(pc)
		}
	}, nil
}

func parseResourcesPatch(prefix string, raw json.RawMessage) (func(*corev1.ResourceRequirements), error) {
	if isJSONNull(raw) {
		return func(rr *corev1.ResourceRequirements) {
			clearManagedResourceKeys(&rr.Requests)
			clearManagedResourceKeys(&rr.Limits)
		}, nil
	}

	var w resourceRequirementsWire
	if err := json.Unmarshal(raw, &w); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", prefix, err)
	}

	reqCPU, err := parseOptionalQuantity(prefix+".requests.cpu", w.Requests, true)
	if err != nil {
		return nil, err
	}
	reqMem, err := parseOptionalQuantity(prefix+".requests.memory", w.Requests, false)
	if err != nil {
		return nil, err
	}
	limCPU, err := parseOptionalQuantity(prefix+".limits.cpu", w.Limits, true)
	if err != nil {
		return nil, err
	}
	limMem, err := parseOptionalQuantity(prefix+".limits.memory", w.Limits, false)
	if err != nil {
		return nil, err
	}

	if reqCPU != nil && limCPU != nil && reqCPU.Cmp(*limCPU) > 0 {
		return nil, fmt.Errorf("invalid %s: cpu request (%s) exceeds limit (%s)", prefix, reqCPU.String(), limCPU.String())
	}
	if reqMem != nil && limMem != nil && reqMem.Cmp(*limMem) > 0 {
		return nil, fmt.Errorf("invalid %s: memory request (%s) exceeds limit (%s)", prefix, reqMem.String(), limMem.String())
	}

	return func(rr *corev1.ResourceRequirements) {
		applyManagedResourceKeys(&rr.Requests, reqCPU, reqMem)
		applyManagedResourceKeys(&rr.Limits, limCPU, limMem)
	}, nil
}

func parseOptionalQuantity(field string, q *resourceQuantitiesWire, isCPU bool) (*resource.Quantity, error) {
	if q == nil {
		return nil, nil
	}
	raw := strings.TrimSpace(q.Memory)
	if isCPU {
		raw = strings.TrimSpace(q.CPU)
	}
	if raw == "" {
		return nil, nil
	}
	parsed, err := resource.ParseQuantity(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid %s %q: %w", field, raw, err)
	}
	if parsed.Sign() < 0 {
		return nil, fmt.Errorf("invalid %s %q: must not be negative", field, raw)
	}
	return &parsed, nil
}

func clearManagedResourceKeys(rl *corev1.ResourceList) {
	if *rl == nil {
		return
	}
	delete(*rl, corev1.ResourceCPU)
	delete(*rl, corev1.ResourceMemory)
	if len(*rl) == 0 {
		*rl = nil
	}
}

func applyManagedResourceKeys(rl *corev1.ResourceList, cpu, mem *resource.Quantity) {
	if cpu == nil && mem == nil {
		clearManagedResourceKeys(rl)
		return
	}
	if *rl == nil {
		*rl = corev1.ResourceList{}
	}
	if cpu != nil {
		(*rl)[corev1.ResourceCPU] = *cpu
	} else {
		delete(*rl, corev1.ResourceCPU)
	}
	if mem != nil {
		(*rl)[corev1.ResourceMemory] = *mem
	} else {
		delete(*rl, corev1.ResourceMemory)
	}
	if len(*rl) == 0 {
		*rl = nil
	}
}

func validateToleration(prefix string, tw tolerationWire) (corev1.Toleration, error) {
	op := corev1.TolerationOperator(strings.TrimSpace(tw.Operator))
	switch op {
	case "", corev1.TolerationOpEqual, corev1.TolerationOpExists:
	default:
		return corev1.Toleration{}, fmt.Errorf("invalid %s.operator %q: must be Equal or Exists", prefix, op)
	}

	eff := corev1.TaintEffect(strings.TrimSpace(tw.Effect))
	switch eff {
	case "", corev1.TaintEffectNoSchedule, corev1.TaintEffectPreferNoSchedule, corev1.TaintEffectNoExecute:
	default:
		return corev1.Toleration{}, fmt.Errorf("invalid %s.effect %q: must be NoSchedule, PreferNoSchedule, NoExecute, or empty", prefix, eff)
	}

	val := strings.TrimSpace(tw.Value)
	if op == corev1.TolerationOpExists && val != "" {
		return corev1.Toleration{}, fmt.Errorf("invalid %s.value: must be empty when operator is Exists", prefix)
	}

	var secs *int64
	if tw.TolerationSeconds != nil {
		if *tw.TolerationSeconds < 0 {
			return corev1.Toleration{}, fmt.Errorf("invalid %s.tolerationSeconds: must be non-negative", prefix)
		}
		if eff != "" && eff != corev1.TaintEffectNoExecute {
			return corev1.Toleration{}, fmt.Errorf("invalid %s.tolerationSeconds: only valid when effect is NoExecute or empty", prefix)
		}
		v := *tw.TolerationSeconds
		secs = &v
	}

	return corev1.Toleration{
		Key:               strings.TrimSpace(tw.Key),
		Operator:          op,
		Value:             val,
		Effect:            eff,
		TolerationSeconds: secs,
	}, nil
}

// handleGetMirrorTargetCleanup returns the cleanup policy annotation, ongoing
// cleanup status (status.pendingCleanup, Cleanup condition, raw bookkeeping),
// and cleanup Jobs when the caller is authorized to list batch/v1 Jobs.
func (s *Server) handleGetMirrorTargetCleanup(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	namespace, name := vars["namespace"], vars["name"]
	if s.namespace != "" && s.namespace != namespace {
		http.NotFound(w, r)
		return
	}

	c := s.clientForToken(requestToken(r))
	if c == nil {
		http.Error(w, "caller credentials required", http.StatusUnauthorized)
		return
	}

	mt := &mirrorv1alpha1.MirrorTarget{}
	if err := c.Get(r.Context(), client.ObjectKey{Namespace: namespace, Name: name}, mt); err != nil {
		switch {
		case apierrors.IsNotFound(err):
			http.Error(w, "MirrorTarget not found", http.StatusNotFound)
		case apierrors.IsForbidden(err):
			http.Error(w, "forbidden: insufficient permissions", http.StatusForbidden)
		default:
			http.Error(w, fmt.Sprintf("get MirrorTarget: %v", err), http.StatusInternalServerError)
		}
		return
	}

	rawAnnotation := mt.Annotations[mirrorv1alpha1.CleanupPolicyAnnotation]
	policy := cleanupPolicyRetain
	if rawAnnotation == mirrorv1alpha1.CleanupPolicyDelete {
		policy = mirrorv1alpha1.CleanupPolicyDelete
	}

	pending := make([]string, len(mt.Status.PendingCleanup))
	copy(pending, mt.Status.PendingCleanup)
	known := make([]string, len(mt.Status.KnownImageSets))
	copy(known, mt.Status.KnownImageSets)

	var cleanupCond *ConditionSummary
	for _, cond := range mt.Status.Conditions {
		if cond.Type == "Cleanup" {
			cleanupCond = &ConditionSummary{
				Type:    cond.Type,
				Status:  string(cond.Status),
				Reason:  cond.Reason,
				Message: cond.Message,
			}
			break
		}
	}

	jobs := []targetCleanupJob{}
	jobsAuthorized := true
	jobList := &batchv1.JobList{}
	err := c.List(r.Context(), jobList,
		client.InNamespace(namespace),
		client.MatchingLabels{
			"app.kubernetes.io/managed-by": "oc-mirror-operator",
			"mirrortarget":                 name,
		},
	)
	if err != nil {
		jobsAuthorized = false
	} else {
		for _, job := range jobList.Items {
			entry := job.Labels["mirror.openshift.io/cleanup"]
			state := "pending"
			switch {
			case job.Status.Succeeded > 0:
				state = "succeeded"
			case job.Status.Failed > 0 && job.Status.Active == 0:
				state = "failed"
			case job.Status.Active > 0:
				state = "running"
			}
			item := targetCleanupJob{
				Name:       job.Name,
				Entry:      entry,
				State:      state,
				Active:     job.Status.Active,
				Succeeded:  job.Status.Succeeded,
				Failed:     job.Status.Failed,
				ConsoleURL: fmt.Sprintf("/k8s/ns/%s/batch~v1~Job/%s", url.PathEscape(namespace), url.PathEscape(job.Name)),
			}
			if job.Status.StartTime != nil {
				item.StartTime = job.Status.StartTime.UTC().Format("2006-01-02T15:04:05Z")
			}
			if job.Status.CompletionTime != nil {
				item.CompletionTime = job.Status.CompletionTime.UTC().Format("2006-01-02T15:04:05Z")
			}
			jobs = append(jobs, item)
		}
		sort.Slice(jobs, func(i, j int) bool { return jobs[i].Name < jobs[j].Name })
	}

	writeJSON(w, targetCleanupResponse{
		Policy:           policy,
		RawAnnotation:    rawAnnotation,
		PendingCleanup:   pending,
		KnownImageSets:   known,
		CleanupCondition: cleanupCond,
		Jobs:             jobs,
		JobsAuthorized:   jobsAuthorized,
	})
}

// handlePatchMirrorTargetCleanup updates only the mirror.openshift.io/cleanup-policy
// annotation on the MirrorTarget. It does not directly create cleanup Jobs,
// though enabling Delete activates architecture pruning on the next manager reconcile.
func (s *Server) handlePatchMirrorTargetCleanup(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	namespace, name := vars["namespace"], vars["name"]
	if s.namespace != "" && s.namespace != namespace {
		http.NotFound(w, r)
		return
	}

	c := s.clientForToken(requestToken(r))
	if c == nil {
		http.Error(w, "caller credentials required", http.StatusUnauthorized)
		return
	}

	defer func() { _ = r.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}
	var req targetCleanupPatchBody
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	switch req.Policy {
	case cleanupPolicyRetain, mirrorv1alpha1.CleanupPolicyDelete:
	default:
		http.Error(w, `invalid policy: must be "Retain" or "Delete"`, http.StatusBadRequest)
		return
	}

	err = updateMirrorTargetWithRetry(r.Context(), c, namespace, name, func(mt *mirrorv1alpha1.MirrorTarget) error {
		if req.Policy == mirrorv1alpha1.CleanupPolicyDelete {
			if mt.Annotations == nil {
				mt.Annotations = map[string]string{}
			}
			mt.Annotations[mirrorv1alpha1.CleanupPolicyAnnotation] = mirrorv1alpha1.CleanupPolicyDelete
		} else if mt.Annotations != nil {
			delete(mt.Annotations, mirrorv1alpha1.CleanupPolicyAnnotation)
		}
		return nil
	})
	if err != nil {
		switch {
		case apierrors.IsNotFound(err):
			http.Error(w, "MirrorTarget not found", http.StatusNotFound)
		case apierrors.IsForbidden(err):
			http.Error(w, "forbidden: insufficient permissions", http.StatusForbidden)
		case apierrors.IsInvalid(err):
			http.Error(w, fmt.Sprintf("invalid MirrorTarget: %v", err), http.StatusBadRequest)
		default:
			http.Error(w, fmt.Sprintf("update MirrorTarget: %v", err), http.StatusInternalServerError)
		}
		return
	}

	w.WriteHeader(http.StatusNoContent)
}
