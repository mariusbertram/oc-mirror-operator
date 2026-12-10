/*
Copyright 2026 Marius Bertram.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	_ "embed"
	"maps"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

//go:embed assets/oc-mirror-dashboard.json
var dashboardJSON []byte

const (
	monitoringReconcileInterval = 10 * time.Minute

	controllerServiceMonitorName = "oc-mirror-controller"
	managerServiceMonitorName    = "oc-mirror-manager"
	prometheusRuleName           = "oc-mirror-alerts"
	dashboardConfigMapName       = "oc-mirror-dashboard"

	// dashboardConfigMapNamespace is the namespace watched by the OpenShift
	// monitoring console plugin for custom dashboard ConfigMaps. ConfigMaps
	// with the label console.openshift.io/dashboard: "true" must reside here
	// to appear under Observe > Dashboards in the web console.
	dashboardConfigMapNamespace = "openshift-config-managed"
)

var serviceMonitorGVK = schema.GroupVersionKind{
	Group:   "monitoring.coreos.com",
	Version: "v1",
	Kind:    "ServiceMonitor",
}

var prometheusRuleGVK = schema.GroupVersionKind{
	Group:   "monitoring.coreos.com",
	Version: "v1",
	Kind:    "PrometheusRule",
}

// consolePluginGVK is the OpenShift console's plugin API. Its presence is the
// signal that an OpenShift console (and with it openshift-config-managed, where
// the dashboard ConfigMap lives) exists — the same check ConsolePluginReconciler
// uses to skip itself on plain Kubernetes.
var consolePluginGVK = schema.GroupVersionKind{
	Group:   "console.openshift.io",
	Version: "v1",
	Kind:    "ConsolePlugin",
}

// MonitoringReconciler is a singleton controller that automatically manages
// ServiceMonitor, PrometheusRule, and the Grafana dashboard ConfigMap whenever
// the prometheus-operator CRDs are available on the cluster. It requires no
// user-facing CRD.
type MonitoringReconciler struct {
	client.Client
	// APIReader bypasses the namespace-scoped informer cache when checking the
	// optional dashboard ConfigMap in openshift-config-managed so the operator
	// never needs cross-namespace ConfigMap list/watch permissions. Falls back
	// to Client when nil (unit tests).
	APIReader client.Reader
	Scheme    *runtime.Scheme
	Namespace string
}

// RBAC for optional monitoring integration is intentionally kept out of the
// generated manager-role and lives in explicit roles in config/rbac/monitoring_role.yaml:
//   - Role/monitoring-role: monitoring.coreos.com servicemonitors & prometheusrules in the operator namespace
//   - ClusterRole/monitoring-dashboard-role: create + resourceNames-scoped get/update/patch for oc-mirror-dashboard

func (r *MonitoringReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	l := log.FromContext(ctx)

	// The dashboard ConfigMap lives in openshift-config-managed and is only
	// shown by the OpenShift console. On plain Kubernetes that namespace does
	// not exist, and creating the ConfigMap failed on every reconcile, making
	// oc_mirror_reconcile_errors_total (and the OCMirrorReconcileErrors
	// alert) permanently non-zero (#188).
	if _, err := r.RESTMapper().RESTMapping(consolePluginGVK.GroupKind(), consolePluginGVK.Version); err != nil {
		l.Info("OpenShift console API unavailable, skipping the dashboard ConfigMap (non-OpenShift cluster)")
	} else if err := r.ensureDashboardConfigMap(ctx); err != nil {
		if apierrors.IsForbidden(err) {
			l.Info("lacks optional permission to manage dashboard ConfigMap in openshift-config-managed, skipping", "error", err)
		} else {
			return reconcile.Result{}, err
		}
	}

	// ServiceMonitor and PrometheusRule require prometheus-operator CRDs.
	if _, err := r.RESTMapper().RESTMapping(serviceMonitorGVK.GroupKind(), serviceMonitorGVK.Version); err != nil {
		l.Info("ServiceMonitor CRD unavailable, skipping monitoring resources (prometheus-operator not installed)")
		return reconcile.Result{RequeueAfter: monitoringReconcileInterval}, nil
	}

	if err := r.ensureControllerServiceMonitor(ctx); err != nil {
		if apierrors.IsForbidden(err) {
			l.Info("lacks optional monitoring permissions for ServiceMonitor/PrometheusRule, skipping", "error", err)
			return reconcile.Result{RequeueAfter: monitoringReconcileInterval}, nil
		}
		return reconcile.Result{}, err
	}
	if err := r.ensureManagerServiceMonitor(ctx); err != nil {
		if apierrors.IsForbidden(err) {
			l.Info("lacks optional monitoring permissions for ServiceMonitor/PrometheusRule, skipping", "error", err)
			return reconcile.Result{RequeueAfter: monitoringReconcileInterval}, nil
		}
		return reconcile.Result{}, err
	}
	if err := r.ensurePrometheusRule(ctx); err != nil {
		if apierrors.IsForbidden(err) {
			l.Info("lacks optional monitoring permissions for ServiceMonitor/PrometheusRule, skipping", "error", err)
			return reconcile.Result{RequeueAfter: monitoringReconcileInterval}, nil
		}
		return reconcile.Result{}, err
	}

	l.Info("successfully reconciled monitoring resources")
	return reconcile.Result{RequeueAfter: monitoringReconcileInterval}, nil
}

// ensureDashboardConfigMap creates or updates the Grafana dashboard ConfigMap
// in the openshift-config-managed namespace. The OpenShift monitoring console
// plugin discovers ConfigMaps with console.openshift.io/dashboard: "true" in
// that namespace and exposes them under Observe > Dashboards in the web console.
//
// Reads use APIReader (when set) instead of the cached client so the controller
// only needs resourceNames-scoped get/update/patch + create rather than
// cluster-wide ConfigMap list/watch permissions.
func (r *MonitoringReconciler) ensureDashboardConfigMap(ctx context.Context) error {
	desiredLabels := map[string]string{
		"app.kubernetes.io/name":         "oc-mirror",
		"app.kubernetes.io/managed-by":   "oc-mirror-operator",
		"console.openshift.io/dashboard": "true",
	}
	desiredData := map[string]string{
		"oc-mirror-dashboard.json": string(dashboardJSON),
	}

	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}

	key := client.ObjectKey{
		Name:      dashboardConfigMapName,
		Namespace: dashboardConfigMapNamespace,
	}
	cm := &corev1.ConfigMap{}
	err := reader.Get(ctx, key, cm)
	if apierrors.IsNotFound(err) {
		return r.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      dashboardConfigMapName,
				Namespace: dashboardConfigMapNamespace,
				Labels:    desiredLabels,
			},
			Data: desiredData,
		})
	}
	if err != nil {
		return err
	}

	if cm.Labels == nil {
		cm.Labels = map[string]string{}
	}
	labelsChanged := false
	for k, v := range desiredLabels {
		if cm.Labels[k] != v {
			cm.Labels[k] = v
			labelsChanged = true
		}
	}
	if !labelsChanged && maps.Equal(cm.Data, desiredData) {
		return nil
	}
	cm.Data = desiredData
	return r.Update(ctx, cm)
}

// ensureControllerServiceMonitor creates or updates the ServiceMonitor for the
// controller-manager metrics endpoint (HTTPS, port 8443).
func (r *MonitoringReconciler) ensureControllerServiceMonitor(ctx context.Context) error {
	sm := &unstructured.Unstructured{}
	sm.SetGroupVersionKind(serviceMonitorGVK)
	sm.SetName(controllerServiceMonitorName)
	sm.SetNamespace(r.Namespace)

	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, sm, func() error {
		labels := map[string]interface{}{
			"app.kubernetes.io/name":       "oc-mirror",
			"app.kubernetes.io/managed-by": "oc-mirror-operator",
		}
		if err := unstructured.SetNestedMap(sm.Object, labels, "metadata", "labels"); err != nil {
			return err
		}
		endpoints := []interface{}{
			map[string]interface{}{
				"path":            "/metrics",
				"port":            "https",
				"scheme":          "https",
				"bearerTokenFile": "/var/run/secrets/kubernetes.io/serviceaccount/token",
				"tlsConfig": map[string]interface{}{
					"serverName": "oc-mirror-controller-manager-metrics-service." + r.Namespace + ".svc",
					"ca": map[string]interface{}{
						"configMap": map[string]interface{}{
							"name": "oc-mirror-metrics-ca",
							"key":  "service-ca.crt",
						},
					},
				},
			},
		}
		if err := unstructured.SetNestedSlice(sm.Object, endpoints, "spec", "endpoints"); err != nil {
			return err
		}
		selector := map[string]interface{}{
			"matchLabels": map[string]interface{}{
				"control-plane":          "controller-manager",
				"app.kubernetes.io/name": "oc-mirror",
			},
		}
		return unstructured.SetNestedMap(sm.Object, selector, "spec", "selector")
	})
	return err
}

// ensureManagerServiceMonitor creates or updates the ServiceMonitor for the
// manager pod metrics endpoints (HTTP, port 9090). One Service per MirrorTarget
// is created by the MirrorTargetReconciler, all with the same labels.
func (r *MonitoringReconciler) ensureManagerServiceMonitor(ctx context.Context) error {
	sm := &unstructured.Unstructured{}
	sm.SetGroupVersionKind(serviceMonitorGVK)
	sm.SetName(managerServiceMonitorName)
	sm.SetNamespace(r.Namespace)

	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, sm, func() error {
		labels := map[string]interface{}{
			"app.kubernetes.io/name":       "oc-mirror",
			"app.kubernetes.io/managed-by": "oc-mirror-operator",
		}
		if err := unstructured.SetNestedMap(sm.Object, labels, "metadata", "labels"); err != nil {
			return err
		}
		endpoints := []interface{}{
			map[string]interface{}{
				"path":   "/metrics",
				"port":   "metrics",
				"scheme": "http",
			},
		}
		if err := unstructured.SetNestedSlice(sm.Object, endpoints, "spec", "endpoints"); err != nil {
			return err
		}
		selector := map[string]interface{}{
			"matchLabels": map[string]interface{}{
				"app.kubernetes.io/component": "manager",
				"app.kubernetes.io/name":      "oc-mirror",
			},
		}
		return unstructured.SetNestedMap(sm.Object, selector, "spec", "selector")
	})
	return err
}

// ensurePrometheusRule creates or updates the PrometheusRule with OC Mirror alerts.
func (r *MonitoringReconciler) ensurePrometheusRule(ctx context.Context) error {
	pr := &unstructured.Unstructured{}
	pr.SetGroupVersionKind(prometheusRuleGVK)
	pr.SetName(prometheusRuleName)
	pr.SetNamespace(r.Namespace)

	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, pr, func() error {
		labels := map[string]interface{}{
			"app.kubernetes.io/name":       "oc-mirror",
			"app.kubernetes.io/managed-by": "oc-mirror-operator",
		}
		if err := unstructured.SetNestedMap(pr.Object, labels, "metadata", "labels"); err != nil {
			return err
		}
		groups := []interface{}{
			map[string]interface{}{
				"name":     "oc-mirror.rules",
				"interval": "30s",
				"rules": []interface{}{
					map[string]interface{}{
						"alert": "OCMirrorHighFailedImages",
						"expr":  "oc_mirror_mirrortarget_images_failed > 10",
						"for":   "5m",
						"labels": map[string]interface{}{
							"severity": "warning",
						},
						"annotations": map[string]interface{}{
							"summary":     "High number of failed images for {{ $labels.target }}",
							"description": "MirrorTarget {{ $labels.namespace }}/{{ $labels.target }} has {{ $value }} permanently failed images for more than 5 minutes.",
						},
					},
					map[string]interface{}{
						"alert": "OCMirrorAllImagesFailed",
						"expr":  "oc_mirror_mirrortarget_images_failed / on(namespace, target) oc_mirror_mirrortarget_images_total > 0.5",
						"for":   "10m",
						"labels": map[string]interface{}{
							"severity": "critical",
						},
						"annotations": map[string]interface{}{
							"summary":     "More than 50% of images failed for {{ $labels.target }}",
							"description": "MirrorTarget {{ $labels.namespace }}/{{ $labels.target }} has more than 50% permanently failed images for more than 10 minutes.",
						},
					},
					map[string]interface{}{
						"alert": "OCMirrorReconcileErrors",
						"expr":  "rate(oc_mirror_reconcile_errors_total[5m]) > 0",
						"for":   "0m",
						"labels": map[string]interface{}{
							"severity": "warning",
						},
						"annotations": map[string]interface{}{
							"summary":     "Reconcile errors in controller for {{ $labels.name }}",
							"description": "The oc-mirror {{ $labels.controller }} controller is encountering reconcile errors for {{ $labels.namespace }}/{{ $labels.name }}.",
						},
					},
					map[string]interface{}{
						"alert": "OCMirrorNoProgress",
						"expr":  "oc_mirror_mirrortarget_images_pending > 0 and on(target) rate(oc_mirror_manager_images_mirrored_total[30m]) == 0",
						"for":   "30m",
						"labels": map[string]interface{}{
							"severity": "warning",
						},
						"annotations": map[string]interface{}{
							"summary":     "No mirroring progress for {{ $labels.target }}",
							"description": "MirrorTarget {{ $labels.target }} has pending images but no images have been mirrored in the last 30 minutes.",
						},
					},
					map[string]interface{}{
						"alert": "OCMirrorManagerDown",
						"expr":  "absent(oc_mirror_manager_active_workers)",
						"for":   "5m",
						"labels": map[string]interface{}{
							"severity": "critical",
						},
						"annotations": map[string]interface{}{
							"summary":     "OC Mirror manager metrics absent",
							"description": "No manager metrics are being reported. The manager pod may be down.",
						},
					},
				},
			},
		}
		return unstructured.SetNestedSlice(pr.Object, groups, "spec", "groups")
	})
	return err
}

// SetupWithManager registers the MonitoringReconciler. The operator Namespace
// is used as the initial trigger — identical to ConsolePluginReconciler.
// Subsequent reconciliations run on monitoringReconcileInterval so the
// controller does not need a cross-namespace ConfigMap watch.
func (r *MonitoringReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("monitoring").
		For(&corev1.Namespace{}, builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
			return obj.GetName() == r.Namespace
		}))).
		Complete(r)
}
