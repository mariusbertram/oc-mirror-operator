# Upgrading

## Legacy worker RBAC

The controller creates identities per target. Set `NS` to the operator namespace. After upgrading, inspect leftover
installation-managed worker RBAC in the operator namespace. Kustomize apply
does not prune these resources. With the default name prefix, remove the
legacy binding first, then its role:

```bash
kubectl -n "$NS" delete rolebinding oc-mirror-worker-pod-rolebinding --ignore-not-found
kubectl -n "$NS" delete role oc-mirror-worker-pod-role --ignore-not-found
kubectl -n "$NS" get sa oc-mirror-worker -o yaml
```

A MirrorTarget named `oc-mirror` uses that same ServiceAccount name. Preserve
accounts owned by a MirrorTarget or used by another workload. If the account
is the unused legacy installation identity, remove it with
`kubectl -n "$NS" delete sa oc-mirror-worker`. Newly created workers and
catalog-builder jobs disable API token mounts. Running jobs finish with
their original pod spec.


**Contents**

- [Upgrading with OLM](#upgrading-with-olm)
- [Upgrading a manifest-based installation](#upgrading-a-manifest-based-installation)
- [What to check afterwards](#what-to-check-afterwards)
- [Rolling back](#rolling-back)
- [Version notes](#version-notes)

---

## Upgrading with OLM

Releases are published as OLM bundles in the `brtrm-dev-catalog` catalog; the CSVs form
a linear upgrade graph, so OLM steps through intermediate versions automatically.

1. **Before**: note the current version and make sure nothing is mid-flight that you
   would mind repeating.
   ```bash
   kubectl get csv -n oc-mirror-operator
   kubectl get mirrortargets,imagesets -n oc-mirror-operator
   kubectl get mirrortargets,imagesets,mirrorexports -n oc-mirror-operator -o yaml > backup.yaml
   ```
   In-flight worker batches are simply re-dispatched by the new manager; state is in
   ConfigMaps and survives.
2. **Refresh the catalog** if it is pinned to a tag, otherwise OLM sees the new bundle
   on its own:
   ```bash
   kubectl patch catalogsource brtrm-dev-catalog -n openshift-marketplace --type merge \
     -p '{"spec":{"image":"quay.io/mariusbertram/brtrm-dev-catalog:latest"}}'
   ```
3. **Approve** the InstallPlan if the Subscription uses `installPlanApproval: Manual`:
   ```bash
   kubectl get installplans -n oc-mirror-operator
   kubectl patch installplan <name> -n oc-mirror-operator --type merge -p '{"spec":{"approved":true}}'
   ```
4. Watch `kubectl get csv -n oc-mirror-operator -w` until the new CSV is `Succeeded`.

The new controller rolls out the manager Deployments (new `MANAGER_IMAGE`) on its first
reconcile; the manager reloads state from the ConfigMaps. Catalog-build Jobs are re-run
when the operator image changed, because the image is part of the build signature.

## Upgrading a manifest-based installation

```bash
git fetch && git checkout <new tag>
make install                                                     # CRDs
make deploy IMG=ghcr.io/mariusbertram/oc-mirror-operator-controller:<new tag>
```

`make deploy` sets `MANAGER_IMAGE`, `WORKER_IMAGE` and `PLUGIN_IMAGE` to the matching
tags.

## What to check afterwards

```bash
kubectl get pods -n oc-mirror-operator                 # controller, managers, plugin, resource-api
kubectl get mirrortargets,imagesets -n oc-mirror-operator
kubectl logs deployment/<target>-manager -n oc-mirror-operator | head -50
```

A one-time full re-resolution after an upgrade is normal when the operator's catalog
cache version changed (the log shows `stale cache annotations`); images already
mirrored are not copied again.

## Rolling back

OLM has no automatic rollback. Manually:

1. Scale the controller to 0.
2. Point the CatalogSource at the previous catalog image, delete the current CSV, let
   OLM install the previous one (approve the InstallPlan if needed).
3. Scale back up.

CRD schema additions stay in the cluster; older operators ignore unknown fields.
Downgrading across the v0.0.x → v0.1.0 boundary is not supported (state ConfigMap
layout changed).

## Version notes

Only versions with user-visible changes are listed; see [CHANGELOG.md](../CHANGELOG.md)
for everything else.

### v0.1.14 — one ImageSet, several MirrorTargets

An ImageSet may now be listed by several MirrorTargets, e.g. to mirror the same content
into two registries. Previously the targets shared one state ConfigMap and one status,
so the second target took over the first one's destinations and status.

- State moves from `<imageset>-images` to one ConfigMap per (MirrorTarget, ImageSet)
  pair. The manager adopts the old map on its first start and deletes it; nothing is
  mirrored again.
- `ImageSet.status` gains `targets[]`, one entry per MirrorTarget. The top-level
  counts and conditions are now a summary of all entries (counts summed, `Ready` True
  only when True for every target). Tools reading the top-level fields keep working.
- Catalog build Jobs are named per MirrorTarget, so every operator catalog is rebuilt
  once after the upgrade. The `mirror.openshift.io/catalog-build-*` and
  `recollect-honored` annotations are removed from ImageSets.
- `recollect` and `force-resync` stay on the ImageSet until every listing MirrorTarget
  has handled them.

### v0.1.13 — architecture selection

New optional fields `spec.mirror.architectures` and `spec.mirror.skipMissingArchitectures`
on ImageSets; without them nothing changes. Existing images are recorded as mirrored with
all architectures. Two things to know before setting `architectures` on an existing
ImageSet:

- If the MirrorTarget has `mirror.openshift.io/cleanup-policy: Delete`, the
  per-architecture images that are no longer selected are **deleted** from the target
  registry (shared ones and ones a tag points at are kept). Without the annotation
  nothing is deleted.
- The target registry must accept sparse manifest lists (Quay: `FEATURE_SPARSE_INDEX`),
  otherwise those copies fail with an error naming the copied platforms.

Image copies are now recursive: re-mirroring an image whose manifest list already exists
at the target checks and completes its children instead of skipping it. After a rollback,
older managers drop the new image state fields; upgrading again then treats every image
as mirrored with all architectures, which only matters together with
`cleanup-policy: Delete` (unselected architectures are pruned again where present).

### v0.1.0 — modular images

The single `oc-mirror-operator` image with subcommands was split into
`oc-mirror-operator-controller`, `-manager`, `-worker` (+ `-plugin`). OLM handles this
transparently. Manifest-based installs must deploy the new controller Deployment
(`make deploy`), which carries the `MANAGER_IMAGE`/`WORKER_IMAGE`/`PLUGIN_IMAGE`
variables. The old `cmd/main.go` all-in-one binary is deprecated. State ConfigMaps are
migrated automatically from the consolidated `<target>-images` map to one map per
ImageSet plus the shared index on the manager's first start.

### v0.0.11 — TLS fallback order, OCI-layout catalog builder

With `insecure: true` the registry client now tries plain HTTP first and falls back to
HTTPS without verification (previously the other way round, which cost ~60 s per
request against HTTP-only registries). Catalog builds download the source catalog once
into an OCI layout. No configuration changes.

### v0.0.7 — heads-only operator filtering

Packages listed without channels or version ranges now mirror only the newest bundle of
each channel (oc-mirror v2 behaviour) instead of every version. A one-time
re-resolution runs after the upgrade. To keep older bundles use `previousVersions` or
list channels explicitly.

### v0.0.6 — per-MirrorTarget RBAC, proxy fix

The controller creates per-target coordinator and worker service accounts. When
removing fixed-name identities from older installations, inspect ownership first.
See [legacy worker RBAC](#legacy-worker-rbac).

`KUBERNETES_SERVICE_HOST` is rewritten to the FQDN when `spec.proxy` is set, so pods
behind a proxy reach the API server without extra `noProxy` entries.

### v0.0.2 / v0.0.3 — worker PVCs

`spec.workerStorage` was introduced; v0.0.3 added the `persistentvolumeclaims` RBAC the
feature needs. Skipping straight from v0.0.1 to a newer version is fine — OLM applies
the full graph.
