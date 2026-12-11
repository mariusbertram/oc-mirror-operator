# Operations

Day-2 tasks: reading status, forcing re-resolution or re-transfer, dealing with failed
images, changing specs, cleaning up, and monitoring.

**Contents**

- [Reading status](#reading-status)
- [Failed images](#failed-images)
- [Recollect](#recollect)
- [Force resync](#force-resync)
- [Changing an ImageSet](#changing-an-imageset)
- [Cleanup](#cleanup)
- [Restarting components](#restarting-components)
- [Monitoring](#monitoring)
- [Known issues](#known-issues)

---

## Reading status

The `Ready` condition message on an `ImageSet` carries the verbatim error
text of the first permanently failed image (`; first failure: …`), so the
symptom keywords from the [troubleshooting](troubleshooting.md) tables
(`unauthorized`, `i/o timeout`, `signature verification`, …) are visible
directly in `kubectl get imageset` — no log digging needed for triage.

### At a glance

```bash
kubectl get mirrortarget,imageset -n oc-mirror-operator
# NAME                 TOTAL   MIRRORED   PENDING   FAILED   AGE
# internal-registry    4521    4519       0         2        2d
# ocp-4-16-releases    192     192        0         0        2d
# ocp-4-16-operators   4329    4327       0         2        2d
```

`TOTAL` counts distinct destinations; `PENDING` includes images currently being copied;
`FAILED` counts permanently failed images only. The `MirrorTarget` numbers are
deduplicated across its `ImageSet`s.

### Conditions

```bash
kubectl get imageset ocp-4-16-operators -n oc-mirror-operator -o jsonpath='{.status.conditions}' | jq
```

| Resource | Condition | Reason | Meaning |
|---|---|---|---|
| ImageSet | `Ready=True` | `Collected` | Resolved; mirroring in progress or complete (message has the counts). |
| ImageSet | `Ready=True` | `CollectedWithWarnings` | As `Collected`, with a warning in the message: an upgrade path problem (see `UpgradePathReady`), a catalog or release channel that could not be resolved, or a package missing from its catalog. |
| ImageSet | `Ready=False` | `Empty` | Nothing resolved yet. The message names the catalog or channel that could not be used, if any; otherwise wait or check the manager log. |
| ImageSet | `Ready=False` | `Unbound` | No `MirrorTarget` references this ImageSet. Multiple targets in the same namespace can reference it. |
| ImageSet | `Ready=False` | `StateSaveFailed` | The manager could not save a target's image state; the counts show the last saved state and the write is retried every tick. If the message says the state exceeds the ConfigMap size limit, split the ImageSet into smaller ones or narrow it (see [Where state lives](concepts.md#where-state-lives)); otherwise check the API server and the manager's RBAC. |
| ImageSet | `Ready=False` | `InvalidBlockedImages` | A `blockedImages` regular expression does not compile. The last saved plan and counts stay; fix the expression to resume. |
| ImageSet | `MirrorComplete=True` | `MirroringComplete` / `EmptyPlan` | Everything requested is mirrored and published, or there is nothing to copy. See [Waiting for an ImageSet to finish](#waiting-for-an-imageset-to-finish). |
| ImageSet | `MirrorComplete=False` | `AwaitingResolution`, `CopiesPending`, `ImagesFailed`, `ArtifactsPending`, `RecollectPending`, `ResyncPending`, `NoUpgradePath` | What is still missing; otherwise the reason of the target's `Ready=False`. |
| ImageSet | `UpgradePathReady` | `UpgradePathResolved` / `NoUpgradePath` | Whether the upgrade between the selected major versions is possible. Only with [OCP channels of several majors](configuration/imagesets.md#cross-major-upgrades-4x-to-5x). |
| ImageSet (per target) | `GraphReady` | `GraphPublished` / `GraphPending` | Whether the OSUS graph image is in the target registry. Only with `platform.graph`. |
| ImageSet | `CatalogReady=True` | `CatalogBuildSucceeded` | Filtered catalog image(s) built and pushed. |
| ImageSet | `CatalogReady=False` | `WaitingForOperatorMirror` | Build deferred until no image of the ImageSet is pending (the message says how many are). Expected while mirroring. |
| ImageSet | `CatalogReady=False` | `CatalogBuildRunning` | A catalog-build Job is running. |
| ImageSet | `CatalogReady=False` | `CatalogBuildFailed` | The Job failed — see [Troubleshooting](troubleshooting.md#catalogready-stays-false). |
| MirrorTarget | `Ready=True` | `DeploymentReady` | Manager Deployment exists and exposure is configured. |
| MirrorTarget | `Ready=False` | `ReconcileError` / `ExposureError` | Creating RBAC, the Deployment or the Route/Ingress failed; message has the error. |
| MirrorTarget | `Cleanup=False` | `CleanupInProgress` | Cleanup Jobs running for the ImageSets in `status.pendingCleanup`. |
| MirrorTarget | `Cleanup=True` | `CleanupComplete` | All cleanups finished. |
| MirrorTarget | `Cleanup=False` | `CleanupError` | Creating a cleanup Job failed. |

In the console, **Create Mirror Target** and **Create ImageSet** create
namespace-scoped resources with the logged-in user's RBAC, show a live YAML
preview before saving, and link to the native Kubernetes YAML editor for GitOps
or advanced fields. From a Mirror Target's **ImageSets** tab, **Attach ImageSet**
appends an existing same-namespace ImageSet without replacing unrelated bindings
(and flags shared ImageSets already attached to other targets), while
**Detach from target** removes only that entry from
`MirrorTarget.spec.imageSets`. It does not delete the ImageSet resource or
change other targets. The target's cleanup policy still applies to images that
it no longer needs. Use the resource's own Kubernetes actions for deletion.

`observedGeneration` on every condition tells you whether it reflects the current spec.
`ImageSet.status.observedGeneration` is only advanced when the manager resolved the
spec without any upstream error, and `lastSuccessfulPollTime` is the poll clock.

### Waiting for an ImageSet to finish

Use `MirrorComplete` in `status.targets[].conditions` for one target or
`status.conditions` for every bound target together. A clean empty plan
completes with `EmptyPlan`. An unbound ImageSet, an unresolved generation,
queued or retrying images, permanent failures, outstanding one-shot requests,
unfinished catalog builds or graph publication, and a missing upgrade path between
selected major versions keep completion false.
`Ready` continues to describe collection. To check a freshly read generation:

```sh
kubectl get imageset "$IMAGESET" -n "$NS" -o json | jq -e '
  .metadata.generation as $g | any(.status.conditions[]?;
    .type == "MirrorComplete" and .status == "True" and .observedGeneration == $g)'
```

In the console, **ImageSet → Overview** shows the selected target’s conditions,
their generations and reasons, the last upstream success, outstanding triggers
and the aggregate conditions. Both Recollect and Force Resync apply to all
listed targets. Follow the pending/failed images link to investigate copies.

### Other useful views

```bash
# manager log (resolve decisions, dispatch, drift checks)
kubectl logs deployment/internal-registry-manager -n oc-mirror-operator -f

# worker pods and their logs
kubectl get pods -n oc-mirror-operator -l app=oc-mirror-worker
kubectl logs -n oc-mirror-operator -l app=oc-mirror-worker --tail=100

# catalog-build / cleanup jobs
kubectl get jobs -n oc-mirror-operator

# per-image state (dump the gzip JSON of a target's state ConfigMap for an ImageSet)
cm=$(kubectl get cm -n oc-mirror-operator -o name \
  | grep -E '/internal-registry-ocp-4-16-operators-[0-9a-f]{8}-imagestate$')
kubectl get "$cm" -n oc-mirror-operator -o jsonpath='{.binaryData.images\.json\.gz}' \
  | base64 -d | gunzip | jq 'to_entries[] | select(.value.state != "Mirrored")'
```

## Failed images

A copy that fails is retried with an exponential backoff (1 minute, doubling, capped at
1 hour), up to `spec.maxRetries` times (default 10); the failed-images view of the
console plugin and the `image-failures` REST endpoint show when the next attempt is due.
After that the image is
**permanently failed**: it is listed in `status.failedImageDetails` (first 20 by
destination; `failedImages` has the true count) and only retried by the drift check when
it is still missing from the target, by a [recollect](#recollect) or
[force-resync](#force-resync), or after a spec change touching its entry.

```bash
kubectl get imageset ocp-4-16-operators -n oc-mirror-operator -o json | jq '.status.failedImageDetails'
```

```json
{
  "source":      "registry.redhat.io/openshift4/ose-kube-rbac-proxy@sha256:fde63…",
  "destination": "registry.example.com/mirror/openshift4/ose-kube-rbac-proxy:sha256-fde63…",
  "error":       "failed to copy image: MANIFEST_UNKNOWN: manifest unknown",
  "origin":      "registry.redhat.io/redhat/redhat-operator-index:v4.16 [web-terminal] — web-terminal.v1.11.0"
}
```

`origin` names the spec entry (and, for operators, the bundle) that pulled the image in.

| Error | Usual cause | Fix |
|---|---|---|
| `MANIFEST_UNKNOWN`, `NAME_UNKNOWN` | Image no longer exists upstream (removed bundle, retired image) | Nothing to fix on your side; block the image or narrow the package. Report to the vendor using `origin`. |
| `MANIFEST_UNKNOWN`, `NAME_UNKNOWN` for a digest while `skopeo inspect`/`podman pull` of the image works | The image's manifest list references a per-architecture image that was never pushed (e.g. an s390x entry); a pull of one platform does not notice | Set [`skipMissingArchitectures: true`](configuration/imagesets.md#limiting-architectures) (or select `architectures`), and report the broken list to the vendor. |
| `MANIFEST_BLOB_UNKNOWN` / `manifest invalid` with "the destination registry must accept sparse manifest lists" | `architectures`/`skipMissingArchitectures` left out children and the target registry validates manifest lists | Quay: `FEATURE_SPARSE_INDEX: true`; distribution: `validation.manifests.indexes.platforms`. |
| `unauthorized`, `UNAUTHORIZED` on pull | Missing credentials for that source registry | Add the registry to the [auth secret](configuration/credentials.md), then recollect. |
| `unauthorized` on push, `failed to send blob post` | Push permission missing; Quay repository auto-creation not allowed | Grant write/create on the target organization. |
| `context deadline exceeded`, `i/o timeout` | Slow or throttled transfer; 20 min per-image timeout hit | Check bandwidth/proxy; reduce `batchSize`; consider `workerStorage`. |
| `signature check failed` | `requireSignedImages` and neither a cosign v3 bundle (OCI referrer) nor a `.sig` tag at the destination; SBOM and VEX attestations do not count | Sign the image, or disable the requirement. |
| `toomanyrequests` | Source registry rate limit | Lower `concurrency`; authenticate to the source registry. |

After fixing the cause, run a [recollect](#recollect).

### Inspecting the retry queue

Open **Pending & Failed Images** to see queued copies, scheduled retries and
permanent failures with separate per-state counts (clickable as quick filters).
The retry time uses your local time zone. The ImageSet link opens the affected
binding. Filter by target, ImageSet, state, image or error and share the
resulting URL. Each page contains at most fifty rows. A warning names partitions
that could not be loaded; their images are excluded from the counts.

## Recollect

```bash
kubectl annotate imageset ocp-4-16-operators -n oc-mirror-operator \
  mirror.openshift.io/recollect=$(date +%s) --overwrite
```

The manager re-resolves every entry of the `ImageSet` **ignoring the resolution cache**
(Cincinnati graph, catalog FBC, Helm charts are fetched again), gives failed images —
including permanently failed ones — a fresh retry cycle, rebuilds the OSUS graph image if
enabled, and asks for a rebuild of the filtered catalog once all images are mirrored.
Already mirrored images are left alone. Every MirrorTarget listing the ImageSet honours
the recollect on its own and records the value in its `status.targets[]` entry
(`recollectHandled`); the annotation is removed once all of them have. The value is
irrelevant, it just has to change to trigger again. A recollect requested while a
resolution is already running is not lost — only the value actually honoured is
recorded.

A permanently failed image keeps its `permanentlyFailed` marker while it is retried, so
it still counts as failed (not pending) in the status and does not hold back the catalog
build. When a manager honours a recollect it records a new `recollectHonored` value in
its target's status entry; the ImageSet controller turns each new value into exactly one
rebuild of that target's catalog once its mirroring has finished.

Use it after fixing credentials or network problems, after an upstream image reappeared,
and after spec edits that the cache does not detect (see
[Configuring ImageSets](configuration/imagesets.md#where-the-catalog-image-goes)).

The console plugin exposes this as **Recollect** on the ImageSet page.

## Force resync

```bash
kubectl annotate imageset ocp-4-16-operators -n oc-mirror-operator \
  mirror.openshift.io/force-resync=$(date +%s) --overwrite
```

Resets **every** image of the `ImageSet` to `Pending`, mirrored or not, so all of them
are copied again (images in flight in a worker at that moment are left to finish).
Registries deduplicate blobs, so the cost is mostly manifest traffic, but for large
`ImageSet`s this still takes a while. Use it after target-registry data loss, a restore
from an older backup, or suspected corruption. Available as **Force Resync** in the
console plugin.

## Changing an ImageSet

Any edit is picked up on the next manager tick (≤ 30 s):

1. Entries whose signature changed are re-resolved; unchanged entries are served from
   the cache.
2. New images are added as `Pending` and dispatched.
3. Images no longer produced by any entry lose their reference. If no other `ImageSet`
   of the target needs them they become orphans (see [Cleanup](#cleanup)).
4. `ImageSet.status.observedGeneration` advances once the new spec resolved cleanly.
5. If operator entries changed, the filtered catalog is rebuilt once nothing is
   pending.

Removing an `ImageSet` from `MirrorTarget.spec.imageSets` stops mirroring it; its state
ConfigMap is handed to the cleanup path.

## Cleanup

Cleanup is opt-in per `MirrorTarget`:

```bash
kubectl annotate mirrortarget internal-registry -n oc-mirror-operator \
  mirror.openshift.io/cleanup-policy=Delete
```

| Trigger | What is deleted |
|---|---|
| `ImageSet` removed from `spec.imageSets` | Every image that only this `ImageSet` referenced. Images shared with a remaining `ImageSet` stay. |
| Spec narrowed or image blocked | The images that dropped out of every `ImageSet` of the target (collected in `<target>-images-orphans`). |

Each cleanup runs as a Job named `cleanup-<target>-<imageset>-<hash>` (or `…-orphans-…`)
that deletes the manifests from the registry. Progress is visible in
`MirrorTarget.status.pendingCleanup` and the `Cleanup` condition; a failed Job is
recreated on the next reconcile until it succeeds.

Things to know before enabling it:

- **`kubectl delete imageset` triggers no cleanup.** Remove the name from the
  `MirrorTarget` first, wait for `pendingCleanup` to empty, then delete the object.
- **`kubectl delete mirrortarget` triggers no cleanup either**: everything mirrored
  stays in the registry. To empty it, remove every name from `spec.imageSets` and
  wait for `pendingCleanup` to empty before deleting the `MirrorTarget`.
- Cosign tags next to an image (`sha256-<digest>.sig`, and `.att` and `.sbom` from
  older versions) are not deleted with it.
- Tag references are removed as **tags** (OCI tag delete, or re-pointing the tag before
  deleting), so component images of a remaining release version that share a digest in
  `openshift/release` are not affected. Digest references delete the manifest.
- Before a cleanup Job is created, its snapshot is filtered against the live state of
  every ImageSet of the target: an image that was orphaned earlier but is needed again
  (package re-added, version range widened) is never deleted.
- Registry garbage collection is the registry's job. Quay and Distribution keep blobs
  until their own GC runs.
- Enabling the policy later only affects orphans produced from then on; without the
  policy the orphans ConfigMap is cleared instead of accumulating.

To remove content **without** deleting it from the registry, simply do not set the
annotation.

## Restarting components

- **Manager:** `kubectl rollout restart deployment/<target>-manager -n oc-mirror-operator`. State is
  reloaded from the ConfigMaps; running workers are re-adopted from their pod
  annotations. A restart also triggers an immediate drift check. The Deployment reports
  ready once the manager's worker status API is listening.
- **Workers:** deleting a worker pod returns its images to `Pending`; they are
  dispatched again on the next tick.
- **Controller:** safe to restart at any time; it holds no state.

## Monitoring

The controller and every manager expose Prometheus metrics; on clusters with the
prometheus-operator CRDs the operator creates `ServiceMonitor`s, a `PrometheusRule` and
(on OpenShift) a console dashboard automatically. Metric names, alert definitions and
setup notes are in the [metrics reference](reference/metrics.md). The most useful signals:

| Metric | Use |
|---|---|
| `oc_mirror_mirrortarget_images_pending` / `_failed` | Progress and health per target |
| `oc_mirror_manager_images_mirrored_total` | Throughput; flat while pending > 0 means stuck |
| `oc_mirror_imageset_last_poll_seconds` | Detect ImageSets whose polling stopped |
| `oc_mirror_reconcile_errors_total` | Controller-side errors |

Built-in alerts: `OCMirrorHighFailedImages`, `OCMirrorAllImagesFailed`,
`OCMirrorReconcileErrors`, `OCMirrorNoProgress`, `OCMirrorManagerDown`.

## Known issues

Behaviour that differs from what this documentation describes is tracked in the
[issue tracker](https://github.com/mariusbertram/oc-mirror-operator/issues?q=is%3Aissue+is%3Aopen+label%3Abug).
Planned improvements carry the `enhancement` label.
