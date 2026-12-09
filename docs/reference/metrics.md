# Metrics and alerts

## Endpoints

| Component | Endpoint | Scraped by |
|---|---|---|
| Controller | metrics port of the controller Deployment (`:8443`, HTTPS, via `--metrics-bind-address`) | `ServiceMonitor` `oc-mirror-controller` |
| Manager | `:9090/metrics` (plain HTTP; also `/healthz` for liveness and `/readyz` for readiness) | `ServiceMonitor` `oc-mirror-manager` (selects `app=oc-mirror-manager`) |

The `MonitoringReconciler` creates both ServiceMonitors, the PrometheusRule below and
the dashboard ConfigMap `oc-mirror-dashboard` in `openshift-config-managed` (visible
under **Observe → Dashboards** in the OpenShift console). ServiceMonitor/PrometheusRule
are only created when the prometheus-operator CRDs exist; the dashboard ConfigMap only
on OpenShift (when the `console.openshift.io` ConsolePlugin API exists). On OpenShift, enable
user-workload monitoring so the ServiceMonitors are picked up.

## Controller metrics certificates

On OpenShift, the service CA operator issues the serving certificate into Secret
`oc-mirror-metrics-tls` and injects its CA into ConfigMap `oc-mirror-metrics-ca`.
Prometheus verifies the name `oc-mirror-controller-manager-metrics-service.<namespace>.svc`.
The controller reads the mounted certificate on each TLS handshake, including after rotation.
Until the certificate is provisioned, it serves a self-signed certificate and logs
`Metrics certificate not provisioned`; Prometheus then reports an unknown authority
for the target.

On other Kubernetes clusters, provision a server certificate with that DNS SAN in
the operator namespace. Given the signed certificate chain, its private key and
the issuing CA in PEM format, install them as follows. Set `NS` to the installation namespace.

```sh
kubectl -n "$NS" create secret tls oc-mirror-metrics-tls --cert=tls.crt --key=tls.key --dry-run=client -o yaml | kubectl apply -f -
kubectl -n "$NS" create configmap oc-mirror-metrics-ca --from-file=service-ca.crt=ca.crt --dry-run=client -o yaml | kubectl apply -f -
```

Check the controller target under **Status → Targets** in Prometheus. An
`x509: certificate signed by unknown authority` error indicates a CA mismatch.
For a hostname error, compare the DNS SAN with the ServiceMonitor's
`tlsConfig.serverName`. For a handshake failure, check that the serving Secret
contains a matching certificate and key. Mirroring can run while certificates
are being provisioned.

## Metrics

### Controller (`oc_mirror_…`)

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `oc_mirror_mirrortarget_images_total` | gauge | `namespace`, `target` | Distinct images across the target's ImageSets |
| `oc_mirror_mirrortarget_images_mirrored` | gauge | `namespace`, `target` | Successfully mirrored |
| `oc_mirror_mirrortarget_images_pending` | gauge | `namespace`, `target` | Pending or in flight |
| `oc_mirror_mirrortarget_images_failed` | gauge | `namespace`, `target` | Permanently failed |
| `oc_mirror_reconcile_errors_total` | counter | `namespace`, `name`, `controller` | Reconcile errors per resource and controller (`mirrortarget`, `imageset`, `mirrorexport`) |
| `oc_mirror_imageset_last_poll_seconds` | gauge | `namespace`, `imageset` | Unix time of the last successful upstream poll |

### Manager (`oc_mirror_manager_…`)

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `oc_mirror_manager_batches_total` | counter | `target`, `result` (`success`/`failed`) | Worker batches dispatched |
| `oc_mirror_manager_images_mirrored_total` | counter | `target`, `imageset` | Images reported mirrored by workers |
| `oc_mirror_manager_images_failed_total` | counter | `target`, `imageset` | Images reported failed by workers |
| `oc_mirror_manager_batch_duration_seconds` | histogram | `target` | Worker batch duration |
| `oc_mirror_manager_status_callback_duration_seconds` | histogram | `target` | Time to acknowledge a worker's `/status` report |
| `oc_mirror_manager_active_workers` | gauge | `target` | Worker pods currently in progress |
| `oc_mirror_manager_worker_retries_total` | counter | `target` | Retry attempts (failure reports and signature failures) |
| `oc_mirror_manager_drift_check_errors_total` | counter | `target` | Drift checks that could not reach the target registry. The image keeps its state ("assuming present"), so a steadily rising value means drift is not being detected — check connectivity, credentials and `insecure` |

## Alerts (`PrometheusRule oc-mirror`)

| Alert | Expression | Meaning |
|---|---|---|
| `OCMirrorHighFailedImages` | `oc_mirror_mirrortarget_images_failed > 10` | More than ten permanently failed images on a target |
| `OCMirrorAllImagesFailed` | failed / total `> 0.5` | Most of a target's images are failing — credentials or connectivity |
| `OCMirrorReconcileErrors` | `rate(oc_mirror_reconcile_errors_total[5m]) > 0` | Controller reconciles are erroring |
| `OCMirrorNoProgress` | pending `> 0` and no mirrored images in 30 min | Mirroring is stuck |
| `OCMirrorManagerDown` | `absent(oc_mirror_manager_active_workers)` | No manager metrics at all — manager pods down or not scraped |

## Useful queries

```promql
# progress per target
oc_mirror_mirrortarget_images_mirrored / oc_mirror_mirrortarget_images_total

# hours since the last successful poll
(time() - oc_mirror_imageset_last_poll_seconds) / 3600

# images per minute
rate(oc_mirror_manager_images_mirrored_total[10m]) * 60

# drift checks failing (target registry unreachable for the manager)
increase(oc_mirror_manager_drift_check_errors_total[6h]) > 0
```
