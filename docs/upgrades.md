# Upgrading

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

> Installed in a global OperatorGroup such as `openshift-operators`? Follow the
> [migration](#migrating-an-existing-global-allnamespaces-olm-installation) first; OLM
> cannot upgrade that installation.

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

Before upgrading from v0.1.14 or earlier, delete the old RoleBinding and ClusterRole once,
see [Manifest-based upgrades](#manifest-based-upgrades-make-deploy--oc-mirror-operatoryaml).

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

Rolling back to v0.1.15 or earlier needs one more step, see
[image state format v3](#v020--image-state-format-v3).

## Version notes

Only versions with user-visible changes are listed; see [CHANGELOG.md](../CHANGELOG.md)
for everything else.

### v0.2.0 — new `stable` channel, no upgrade from v0.1.x

The public catalogs (operatorhub.io and the OpenShift community catalog) offer v0.2.0 and
later in the `stable` channel. v0.1.x stays in `alpha`, and OLM does not upgrade from one
to the other: v0.2.0 only supports the `OwnNamespace` install mode, which an operator
installed for all namespaces cannot be upgraded to. v0.1.15 was not published there.
On operatorhub.io the v0.1.x versions are removed with the v0.2.0 release; installed
copies keep running, but cannot be installed from there any more.

To move, uninstall v0.1.x and install v0.2.0 in its own namespace, as described in
[Migrating an existing global installation](#migrating-an-existing-global-allnamespaces-olm-installation);
use `channel: stable`. Images in the target registry are kept and not copied again.

### v0.2.0 — image state format v3

The image-state ConfigMaps (`…-imagestate`) use a more compact format. Existing ones
are read as they are and rewritten the next time their state changes; nothing is
mirrored again.

v0.1.15 and earlier cannot read the new format. To roll back, scale the controller and
the manager Deployments to 0 and delete the `…-imagestate` ConfigMaps before installing
the older version. It resolves every ImageSet afresh and checks every image again;
images already in the registry are not transferred a second time. Let pending cleanup
Jobs finish first.

### v0.1.15 — OwnNamespace-only OLM install mode and scoped RBAC

The OLM bundle now supports **`OwnNamespace` install mode only** (`SingleNamespace`,
`MultiNamespace`, and `AllNamespaces` are disabled). The controller has always
restricted its namespace-scoped informers to its own namespace (`OPERATOR_NAMESPACE`),
so advertising `AllNamespaces` caused OLM under a global `OperatorGroup` (such as
`openshift-operators`) to promote the CSV's namespaced permissions — including
`Secrets` — into cluster-wide grants broader than reconciliation requires.

RBAC is now split into explicit least-privilege roles:

- `Role/oc-mirror-manager-role` (namespace-scoped): ordinary mirror credentials
  (`Secrets`), CRDs (`MirrorTarget`, `ImageSet`, `MirrorExport`), and workload objects.
- `Role/oc-mirror-monitoring-role` (namespace-scoped) and
  `ClusterRole/oc-mirror-monitoring-dashboard-role`: optional monitoring integration
  (`ServiceMonitor`/`PrometheusRule` in the operator namespace, plus `create` and
  `resourceNames: [oc-mirror-dashboard]` `get`/`update`/`patch` for the OpenShift
  console dashboard ConfigMap — no cluster-wide `list`/`watch` on ConfigMaps).
- `ClusterRole/oc-mirror-manager-cluster-role`: cluster-scoped OpenShift console
  plugin integration (`ConsolePlugin`, `ClusterOperator`) and `Namespace` trigger.
- `ClusterRole/oc-mirror-metrics-auth-role`: `TokenReview`/`SubjectAccessReview` for
  the authenticated controller metrics endpoint.

#### Migrating an existing global (`AllNamespaces`) OLM installation

OLM refuses to upgrade a `Subscription` in a global `OperatorGroup` (such as
`openshift-operators`) to a bundle that only supports `OwnNamespace`. Migrate to a
dedicated namespace with an `OwnNamespace` `OperatorGroup`; mirrored images in your
target registry stay intact and are not re-copied.

1. **Back up existing CRs and credential Secrets** from the old namespace (adjust
   `OLD_NS` if you installed outside `openshift-operators`):
   ```bash
   export OLD_NS=openshift-operators
   export NEW_NS=oc-mirror-operator

   kubectl -n "$OLD_NS" get mirrortargets,imagesets,mirrorexports -o yaml > oc-mirror-crs-backup.yaml
   ```
   Note the Secret names referenced by `spec.authSecret` (and any `spec.caBundle`
   ConfigMaps or `spec.proxy` Secrets) on your `MirrorTarget` and `MirrorExport` CRs.

2. **Uninstall the global OLM Subscription and CSV, and stop the old managers** (OLM
   keeps CRDs intact, so existing CRs and registry contents are preserved):
   ```bash
   kubectl -n "$OLD_NS" delete subscription oc-mirror --ignore-not-found
   kubectl -n "$OLD_NS" delete csv -l operators.coreos.com/oc-mirror."$OLD_NS" --ignore-not-found
   kubectl -n "$OLD_NS" wait --for=delete pod \
     -l app.kubernetes.io/name=oc-mirror,control-plane=controller-manager --timeout=120s
   ```
   The `<target>-manager` Deployments are owned by their `MirrorTarget` CRs, so they
   survive CSV deletion. Once the old controller pod is gone (so it will not scale them
   back up), scale the old manager Deployments to zero and remove any remaining worker
   pods so the old and new managers never write to the same target registry at once:
   ```bash
   kubectl -n "$OLD_NS" scale deployment -l app=oc-mirror-manager --replicas=0
   kubectl -n "$OLD_NS" wait --for=delete pod -l app=oc-mirror-manager --timeout=120s
   kubectl -n "$OLD_NS" delete pod -l app=oc-mirror-worker --ignore-not-found
   ```

3. **Install the operator in a dedicated `OwnNamespace` namespace** (see also
   [Setup](setup.md#option-a-olm-recommended-for-openshift)):
   ```bash
   kubectl create namespace "$NEW_NS"
   cat <<EOT | kubectl apply -f -
   apiVersion: operators.coreos.com/v1
   kind: OperatorGroup
   metadata:
     name: oc-mirror-operator
     namespace: ${NEW_NS}
   spec:
     targetNamespaces:
     - ${NEW_NS}
   ---
   apiVersion: operators.coreos.com/v1alpha1
   kind: Subscription
   metadata:
     name: oc-mirror
     namespace: ${NEW_NS}
   spec:
     name: oc-mirror
     channel: stable-v0
     source: brtrm-dev-catalog
     sourceNamespace: openshift-marketplace
   EOT
   ```
   Wait for the CSV to reach `Succeeded`:
   ```bash
   kubectl -n "$NEW_NS" get csv -w
   ```

4. **Recreate credentials and CRs in `$NEW_NS`**:
   - Copy each referenced registry credential `Secret` (and any CA `ConfigMap`) into
     `$NEW_NS`.
   - Strip cluster metadata (`uid`, `resourceVersion`, `creationTimestamp`, `status`,
     `finalizers`) and set `metadata.namespace: oc-mirror-operator` on your backed-up
     `ImageSet`, `MirrorTarget`, and `MirrorExport` manifests, then apply them to
     `$NEW_NS`.
   - The manager resolves the specs against the existing target registry and skips
     images that are already present.

5. **Clean up the old CRs in `$OLD_NS`** once `$NEW_NS` reports `Ready`:
   Each old `MirrorTarget` still carries the `mirror.openshift.io/cleanup` finalizer
   from the uninstalled controller, so deleting it without clearing the finalizer first
   would leave it stuck in `Terminating`. Verify that `$NEW_NS` is healthy, then clear
   the stale finalizer and delete the old CRs (this does not delete images from the
   target registry, and Kubernetes garbage-collects the owned manager Deployments and
   state ConfigMaps in `$OLD_NS`):
   ```bash
   for mt in $(kubectl -n "$OLD_NS" get mirrortargets -o jsonpath='{.items[*].metadata.name}'); do
     kubectl -n "$OLD_NS" patch mirrortarget "$mt" --type=merge -p '{"metadata":{"finalizers":null}}'
   done
   kubectl -n "$OLD_NS" delete mirrortargets,imagesets,mirrorexports --all
   ```

#### Manifest-based upgrades (`make deploy` / `oc-mirror-operator.yaml`)

`oc-mirror-manager-role` changed from a `ClusterRole` to a namespace-scoped `Role`.
Because Kubernetes `RoleBinding.roleRef` is immutable, delete the old binding and
ClusterRole once before applying the new manifest:

```bash
export NS=oc-mirror-system
kubectl -n "$NS" delete rolebinding oc-mirror-manager-rolebinding --ignore-not-found
kubectl delete clusterrole oc-mirror-manager-role --ignore-not-found
```

#### Verifying install scope and least-privilege Secret isolation

After installing or migrating, confirm OLM status, install-namespace mirroring, and
that the controller ServiceAccount has **no** Secret (or arbitrary ConfigMap) access in
unrelated namespaces:

```bash
export NS=oc-mirror-operator
export SA="system:serviceaccount:${NS}:oc-mirror-controller-manager"

# 1. Confirm CSV succeeded and OperatorGroup targets only $NS
kubectl -n "$NS" get csv,operatorgroup

# 2. Confirm mirroring works in the install namespace
kubectl -n "$NS" get mirrortargets,imagesets
kubectl auth can-i get secrets -n "$NS" --as="$SA"            # expected: yes

# 3. Confirm absence of Secret and arbitrary ConfigMap access in unrelated namespaces
kubectl auth can-i get secrets -n default --as="$SA"          # expected: no
kubectl auth can-i list secrets -n kube-system --as="$SA"     # expected: no
kubectl auth can-i get configmaps -n default --as="$SA"       # expected: no
```

### v0.1.15 — legacy worker RBAC

Workers and catalog builders no longer use an installation-wide identity: the
controller creates a coordinator and a worker ServiceAccount per MirrorTarget
(`<target>-coordinator`, `<target>-worker`), and new worker and catalog-builder
pods do not mount a Kubernetes API token. Running jobs finish with their
original pod spec.

`kubectl apply -k` does not prune the objects older installations created, so
remove them once after upgrading. Set `NS` to the operator namespace; the names
below assume the default `oc-mirror-` prefix.

- Installation-level worker RBAC (up to this release):
  `rolebinding/oc-mirror-worker-pod-rolebinding`, `role/oc-mirror-worker-pod-role`
  and `serviceaccount/oc-mirror-worker`.
- Fixed-name identities from before v0.0.6: `oc-mirror-coordinator` and
  `oc-mirror-worker` (ServiceAccount, Role and RoleBinding each).

A MirrorTarget named `oc-mirror` owns objects with exactly the
`oc-mirror-coordinator`/`oc-mirror-worker` names, so delete those only when
they have no owner. Role bindings go first, ServiceAccounts last:

```bash
kubectl -n "$NS" delete rolebinding oc-mirror-worker-pod-rolebinding --ignore-not-found
kubectl -n "$NS" delete role oc-mirror-worker-pod-role --ignore-not-found
for kind in rolebinding role serviceaccount; do
  for name in oc-mirror-coordinator oc-mirror-worker; do
    owners=$(kubectl -n "$NS" get "$kind" "$name" \
      -o jsonpath='{.metadata.ownerReferences[*].kind}' 2>/dev/null) || continue
    if [ -z "$owners" ]; then
      kubectl -n "$NS" delete "$kind" "$name"
    else
      echo "keeping $kind/$name (owned by $owners)"
    fi
  done
done
```

If another workload uses one of these ServiceAccounts, keep it.

OLM installations need none of this for the installation-level worker RBAC:
OLM removes it together with the previous CSV.

### v0.1.15 — verified controller metrics TLS

The controller ServiceMonitor now verifies the metrics certificate instead of
skipping verification. On OpenShift the service CA provisions the certificate
and CA. On other clusters the controller serves a self-signed certificate until
you provision them, and Prometheus reports an unknown authority for the target;
see [Controller metrics certificates](reference/metrics.md#controller-metrics-certificates).

### v0.1.15 — release signatures require cosign v3

Release images are now signed with cosign v3. Signatures, SBOM and OpenVEX
attestations are stored in the Sigstore bundle format as OCI referrers. There
are no longer `sha256-<digest>.sig` and `.att` tags. To verify a release, use
cosign v3 or later; cosign v2 reports `no signatures found`. Both
`requireSignedImages` and catalog `signatureVerification` recognise cosign v3
Sigstore bundle referrers in addition to legacy `.sig` tags.

### v0.1.15 — `skipDependencies` takes effect

`operators[].skipDependencies: true` was ignored and now leaves dependency
packages out. After the upgrade, such catalogs are resolved once more and lose
the dependencies that are not listed themselves. With
`mirror.openshift.io/cleanup-policy: Delete` their images are **deleted** from the
target registry. To keep them, list the packages or remove the field before upgrading.

### v0.1.15 — stricter `requireSignedImages`

Images referenced by tag are now checked as well, so unsigned ones become `Failed`
and `MirrorComplete` stays `False`. Release payload tags and Helm chart archives
remain exempt.

### v0.1.15 — registry without a scheme

`spec.registry` of a MirrorTarget and `spec.destination.registry` of a
MirrorExport must be set and must not contain a scheme such as `https://`. An
additional image must have a name. Correct such resources before upgrading.

### v0.1.15 — cosign `.att` and `.sbom` tags

Tag-based attestations and SBOMs are no longer mirrored; `.sig` tags and OCI
referrers still are. Tags already in the registry stay. Delete them there if
you do not need them.

### v0.1.15 — changing the registry

Changing `MirrorTarget.spec.registry` now queues every image again at the new
registry. If a target's registry was already changed under an older version, its
images are copied to the current registry after the upgrade. Images in the old
registry are not deleted.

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

ServiceAccounts/Roles/RoleBindings are named `<target>-coordinator` and `<target>-worker`
instead of the fixed `oc-mirror-coordinator`/`oc-mirror-worker`. The old fixed-name
objects are orphaned and must be deleted once; see [Legacy worker RBAC](#v0115--legacy-worker-rbac)
for the commands and the ownership check.

`KUBERNETES_SERVICE_HOST` is rewritten to the FQDN when `spec.proxy` is set, so pods
behind a proxy reach the API server without extra `noProxy` entries.

### v0.0.2 / v0.0.3 — worker PVCs

`spec.workerStorage` was introduced; v0.0.3 added the `persistentvolumeclaims` RBAC the
feature needs. Skipping straight from v0.0.1 to a newer version is fine — OLM applies
the full graph.
