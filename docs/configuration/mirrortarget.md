# Configuring MirrorTargets

A `MirrorTarget` describes **where** content goes and **how** the mirroring runs. Every
field is optional except `registry`; the defaults are tuned for a Quay target with
moderate load.

**Contents**

- [Target registry](#target-registry)
- [RHACS Scanner database](#rhacs-scanner-database)
- [ImageSets](#imagesets)
- [Throughput: concurrency and batch size](#throughput-concurrency-and-batch-size)
- [Intervals: polling and drift check](#intervals-polling-and-drift-check)
- [Cleanup policy](#cleanup-policy)
- [Pod resources and placement](#pod-resources-and-placement)
- [HTTP proxy](#http-proxy)
- [Custom CA bundle](#custom-ca-bundle)
- [Worker storage for large images](#worker-storage-for-large-images)
- [Exposing the Resource API](#exposing-the-resource-api)
- [Complete example](#complete-example)

---

## Target registry

```yaml
apiVersion: mirror.openshift.io/v1alpha1
kind: MirrorTarget
metadata:
  name: internal-registry
  namespace: oc-mirror-operator
spec:
  registry: registry.example.com/mirror   # host[:port][/path], no scheme
  maxNestedPaths: 2                       # optional: limit repository path depth (0 = unlimited)
  authSecret: registry-creds              # see credentials.md
  insecure: false
```

- `registry` is the prefix of every destination reference. A path component (`/mirror`)
  is recommended so the mirror lives in its own organization/project.
- Changing `registry` later re-resolves every ImageSet of the target on the manager's
  next tick, without a recollect and even with polling disabled: all images are queued
  at the new destinations, each operator catalog is rebuilt there once its images are
  mirrored. IDMS/ITMS drop the old registry right away and list each image again, now
  with the new registry, once its copy has landed.
  The images in the old registry are left alone — they are not deleted, even with
  `cleanup-policy: Delete` — so clusters still pulling from there keep working until
  you remove them yourself.
- `insecure: true` switches the registry client to *HTTP first, then HTTPS without
  certificate verification* — for the workers' copies and the manager's drift checks
  alike. When both attempts fail, the error shows both reasons, the HTTP one first.
  Use it for in-cluster `registry:5000`-style registries.
  For registries with a private CA prefer [`caBundle`](#custom-ca-bundle) and keep
  `insecure: false`.
- `maxNestedPaths` (optional, default `0` / unlimited) constrains the maximum number
  of repository path segments in the target registry — including any path prefix in
  `registry` — for registries with a shallow hierarchy (for example `2` for
  `<org>/<repo>`). When unset or `0`, all existing paths are kept as-is.
  - Automatically resolved repositories that exceed `maxNestedPaths` have their excess
    trailing segments joined with `-` consistently across copy destinations (releases,
    release components, operator bundles and dependencies, additional images, Helm
    images/charts, graph-data image, and RHACS Scanner DB), filtered catalog target
    references, `CatalogSource` / `ClusterCatalog` / `UpdateService` manifests, and
    `IDMS` / `ITMS` rules (e.g. `registry.example.com/mirror/openshift/release-images`
    becomes `registry.example.com/mirror/openshift-release-images` under
    `maxNestedPaths: 2`).
  - If `registry` itself has as many or more path segments than `maxNestedPaths`
    (leaving no segment for repositories), the target reports `Ready=False`
    (`InvalidMaxNestedPaths`).
  - Explicit overrides (`additionalImages[].targetRepo`, `operators[].targetCatalog`)
    whose combined depth exceeds `maxNestedPaths` are rejected before copying
    (`IncompatiblePathOverride`) rather than silently rewritten.
  - Collisions where two distinct repositories collapse to the same destination
    repository (for example `a/b/c` and `a/b-c`) or two distinct sources map to the
    same destination reference are detected before copying (`PathCollision`) rather
    than silently aliasing images.
  - Changing `maxNestedPaths` later automatically re-resolves every ImageSet on the
    target and rebuilds operator catalogs once the new destinations are mirrored.

## RHACS Scanner database

Enable the offline vulnerability bundle on a MirrorTarget and set the published
bundle version that matches your RHACS Central installation.

```yaml
spec:
  registry: registry.example.com/mirror
  acsScannerDB:
    version: "4.11.0"
```

### Find the Scanner V4 bundle version

On an internet-connected machine that can also reach Central, run the following
command with your authenticated `roxctl`. It queries Central for its version
and downloads the matching offline bundle.

```sh
roxctl -e "$ROX_CENTRAL_ADDRESS" scanner download-db
```

If Central is on a disconnected network, open the **?** menu in the upper-right
corner of the RHACS portal to find the installed Central version. On the
internet-connected machine, pass that version explicitly, replacing `4.11.0`
in the example. [Red Hat instructions for checking the Central version](https://access.redhat.com/solutions/7101364)

```sh
roxctl scanner download-db --skip-central --version 4.11.0
```

Set `acsScannerDB.version` to the version in the **downloaded ZIP filename**.
For example, `scanner-vulns-4.11.0.zip` means `"4.11.0"`. If only a
minor-version bundle is published, `roxctl` can fall back to
`scanner-vulns-4.11.zip`. In that case, use `"4.11"`. The operator requests
that exact bundle version. [Red Hat roxctl CLI reference](https://docs.redhat.com/en/documentation/red_hat_advanced_cluster_security_for_kubernetes/4.11/html-single/roxctl_cli/index)

### Several Central versions

If you run Centrals on different versions, or need the next bundle ahead of an
upgrade, list every version in `versions`. You can use it together with
`version`. Duplicates are ignored, and the list takes up to 10 entries.

```yaml
spec:
  acsScannerDB:
    versions: ["4.10.3", "4.11.0"]
```

Each version gets its own tag, for example `rhacs/scanner-db:4.10.3` and
`rhacs/scanner-db:4.11.0`. The publisher handles one bundle at a time, so its
ephemeral storage request stays at 1 GiB, while each check takes longer per
version. The legacy bundle is used only when neither `version` nor `versions`
is set.

### Mirror and import the bundle

The dedicated `<target>-acs-scanner-db` Deployment checks on startup and hourly,
independently of `pollInterval`. It downloads from `install.stackrox.io`, stages
one ZIP in pod ephemeral storage, and publishes it as a single OCI layer. It
skips registry writes when the manifest digest matches, including after a pod
restart. The container uses the target's registry credentials, proxy and CA
settings. When `spec.authSecret` is configured, Kubernetes also uses it to pull
the publisher's worker image. A version change restarts the publisher independently of the manager.

The publisher requests 50m CPU and 64 MiB of memory, with limits of 500m CPU
and 256 MiB. It requests 1 GiB of ephemeral storage for Scanner V4 and 2 GiB
for legacy Scanner. Allow space for one ZIP on the node and for each distinct
bundle retained in the registry. Observed ZIP sizes are about 600 MB for
Scanner V4 and 1.5 GB for legacy Scanner, and vary with the feed.

The registry must accept an OCI 1.1 image manifest with an `artifactType` and
an `application/vnd.oci.empty.v1+json` config. To check the latest sync or
diagnose a rejected upload, run `oc logs deployment/<target>-acs-scanner-db`
in the MirrorTarget namespace.

Pull the ZIP in the disconnected environment and import it into Central with
your authenticated `roxctl`:

```sh
oras pull registry.example.com/mirror/rhacs/scanner-db:4.11.0
roxctl scanner upload-db -e "$ROX_CENTRAL_ADDRESS" --scanner-db-file scanner-vulns-4.11.0.zip
```

In the console, open **Mirror Targets → your target → Settings → RHACS Scanner
database**. Choose Disabled to stop publication, Legacy for the `latest` tag,
or Scanner V4 to configure one or more Central versions. Review the destination
tags before saving. To inspect the last refresh, open the publisher deployment
and read its pod logs with your usual Kubernetes permissions.

For legacy StackRox Scanner, use `acsScannerDB: {}`. That publishes
`scanner-vuln-updates.zip` at `rhacs/scanner-db:latest`. Removing
`acsScannerDB` stops future checks. [Red Hat offline scanner documentation](https://docs.redhat.com/en/documentation/red_hat_advanced_cluster_security_for_kubernetes/4.11/html/configuring/enable-offline-mode)

Upstream refreshes the bundles several times a day, roughly every three hours.
Each change moves the tag to a new manifest. After publishing, the publisher
deletes the superseded manifest by digest, but only if all of the following
hold:

- it carries the scanner DB `artifactType`, so manifests from other tools are
  never touched
- no other tag in the repository points to it
- the registry credentials allow deletes

If any condition fails, the log says why the manifest was kept, and the new
bundle is published anyway. Deleting a manifest does not free its ZIP layer
immediately. Your registry's garbage collection reclaims unreferenced blobs:
Quay does this automatically, Harbor needs a garbage collection run, and a
plain distribution registry needs `registry garbage-collect`. A distribution
registry also rejects deletes unless `storage.delete.enabled` is set.

Tags of versions you remove from `versions`, or of the whole `acsScannerDB`
block, stay in place. Delete them by hand when no Central needs them anymore,
for example with `oras manifest delete
registry.example.com/mirror/rhacs/scanner-db:4.10.3`.

### Import into Central with a CronJob

The CronJob below imports the mirrored bundle into Central automatically. An
init container pulls the ZIP with ORAS into an `emptyDir`, then `roxctl`
uploads it. Deploy it in the namespace where Central runs, `stackrox` by
default.

Prerequisites in that namespace:

- **`mirror-registry-pull`**: a `kubernetes.io/dockerconfigjson` Secret that can
  read the mirror registry. You can copy the MirrorTarget's `authSecret`.
- **`mirror-registry-ca`**: a ConfigMap with key `ca-bundle.crt`, only needed
  for a registry with a private CA. Otherwise, drop the `--ca-file` argument and
  the `registry-ca` volume.
- **`scanner-db-import-token`**: a Secret with key `token` that holds a Central
  API token. Central authorizes the upload with **write access to
  `Administration`**. Create a dedicated permission set with only
  `Administration` read and write, and a role for this token.
- **Images**: `oras` and `roxctl` reachable from the cluster. In a disconnected
  environment, mirror them with an ImageSet:

  ```yaml
  spec:
    mirror:
      additionalImages:
        - name: ghcr.io/oras-project/oras:v1.3.6
        - name: quay.io/stackrox-io/roxctl:4.11.7  # or registry.redhat.io/advanced-cluster-security/rhacs-roxctl-rhel8
  ```

  Use a `roxctl` version that matches Central, and reference the images through
  your mirror's IDMS/ITMS or with the mirror registry path.

```yaml
apiVersion: batch/v1
kind: CronJob
metadata:
  name: scanner-db-import
  namespace: stackrox
spec:
  # The publisher checks hourly and upstream changes about every three hours.
  # Each run uploads the full bundle again, even when it is unchanged.
  schedule: "17 */3 * * *"
  concurrencyPolicy: Forbid
  successfulJobsHistoryLimit: 1
  failedJobsHistoryLimit: 3
  jobTemplate:
    spec:
      backoffLimit: 2
      activeDeadlineSeconds: 3600
      template:
        spec:
          restartPolicy: Never
          automountServiceAccountToken: false
          securityContext:
            runAsNonRoot: true
            seccompProfile:
              type: RuntimeDefault
          initContainers:
            - name: pull
              image: ghcr.io/oras-project/oras:v1.3.6
              args:
                - pull
                - registry.example.com/mirror/rhacs/scanner-db:4.11.0
                - --output=/work
                - --registry-config=/auth/.dockerconfigjson
                - --ca-file=/registry-ca/ca-bundle.crt
              env:
                - name: HOME
                  value: /tmp
              securityContext: &restricted
                allowPrivilegeEscalation: false
                readOnlyRootFilesystem: true
                capabilities:
                  drop: ["ALL"]
              resources:
                requests:
                  cpu: 50m
                  memory: 64Mi
                  ephemeral-storage: 1Gi   # 2Gi for the legacy bundle
                limits:
                  memory: 256Mi
              volumeMounts:
                - { name: work, mountPath: /work }
                - { name: tmp, mountPath: /tmp }
                - { name: registry-auth, mountPath: /auth, readOnly: true }
                - { name: registry-ca, mountPath: /registry-ca, readOnly: true }
          containers:
            - name: upload
              image: quay.io/stackrox-io/roxctl:4.11.7
              args:
                - scanner
                - upload-db
                - --endpoint=central.stackrox.svc:443
                - --ca=/central-ca/ca.pem
                - --token-file=/token/token
                - --scanner-db-file=/work/scanner-vulns-4.11.0.zip
                - --timeout=20m
              env:
                - name: HOME
                  value: /tmp
              securityContext: *restricted
              resources:
                requests:
                  cpu: 50m
                  memory: 128Mi
                limits:
                  memory: 512Mi
              volumeMounts:
                - { name: work, mountPath: /work, readOnly: true }
                - { name: tmp, mountPath: /tmp }
                - { name: central-ca, mountPath: /central-ca, readOnly: true }
                - { name: token, mountPath: /token, readOnly: true }
          volumes:
            - name: work
              emptyDir: {}
            - name: tmp
              emptyDir: {}
            - name: registry-auth
              secret:
                secretName: mirror-registry-pull
            - name: registry-ca
              configMap:
                name: mirror-registry-ca
            - name: central-ca
              secret:
                secretName: central-tls
                items:
                  - key: ca.pem      # project only the CA certificate, not the CA key
                    path: ca.pem
            - name: token
              secret:
                secretName: scanner-db-import-token
```

Adjust the following for your installation:

- **Bundle version**: the tag and the file name come from
  `acsScannerDB.version` or one entry of `versions`. For several Centrals,
  create one CronJob per Central. ORAS names the file after the layer's
  `org.opencontainers.image.title` annotation, for example
  `scanner-vulns-4.11.0.zip`. After a Central upgrade, update the MirrorTarget,
  the tag, the file name and the `roxctl` image together. For legacy Scanner,
  pull `rhacs/scanner-db:latest` and upload `/work/scanner-vuln-updates.zip`.
- **Central CA**: the internal `central.stackrox.svc` endpoint presents a
  certificate from the RHACS internal CA, which `central-tls` provides as
  `ca.pem`. If Central runs elsewhere, set `--endpoint` to its address. If its
  certificate comes from another CA, mount that CA instead.
- **Network**: if NetworkPolicies in the namespace restrict egress, allow
  traffic to the mirror registry and to Central on port 8443.

To verify an import, trigger a run and read the `roxctl` output:

```sh
oc -n stackrox create job --from=cronjob/scanner-db-import scanner-db-import-manual
oc -n stackrox logs -f job/scanner-db-import-manual -c upload
```

## ImageSets

```yaml
spec:
  imageSets:
    - ocp-4-16-releases
    - ocp-4-16-operators
```

Names of `ImageSet`s in the same namespace. Adding a name starts mirroring; removing one
stops it and, with the [cleanup policy](#cleanup-policy), deletes its exclusive images.
An `ImageSet` may be listed by several `MirrorTarget`s — for example to mirror the same
content into two registries. Each MirrorTarget mirrors, tracks, builds catalogs for and
cleans up its copy independently; the ImageSet's `status.targets[]` has one entry per
MirrorTarget.

## Throughput: concurrency and batch size

```yaml
spec:
  concurrency: 1     # worker pods running at the same time (1–100, default 1)
  batchSize: 50      # images per worker pod (1–100, default 50)
```

- **Quay:** keep `concurrency: 1`. Quay's storage backend can corrupt concurrent uploads
  of the same blob into different repositories. Sequential workers still get most of the
  speed benefit because blobs already pushed by an earlier image are *mounted*
  (zero-copy) rather than re-uploaded, and the manager orders images so that shared
  layers come first.
- **Other registries:** raise `concurrency` until the source registry's rate limit or
  your bandwidth becomes the bottleneck. 3–5 is a good start.
- `batchSize` trades pod start-up overhead against the size of the unit that is retried
  when a pod dies. Each worker pod gets an `activeDeadlineSeconds` of 45 minutes ×
  `batchSize`.

## Intervals: polling and drift check

```yaml
spec:
  pollInterval: 24h          # upstream re-resolution; min 10m; "0s" disables
  checkExistInterval: 6h     # target registry verification; min 10m
```

> **Short intervals for testing:** the minimum for both fields is **10m** —
> intended for fast feedback on Kind or test clusters. Anything below the
> recommended **1h** additionally emits a `ShortPollInterval` /
> `ShortCheckExistInterval` warning event on the MirrorTarget, because
> short intervals re-query upstream APIs (Cincinnati, catalogs) or sweep
> the target registry accordingly often. Use `kubectl describe mirrortarget`
> to see it. Production setups should stay at 1h or above.

| | Polling | Drift check |
|---|---|---|
| Looks at | Cincinnati graph, catalog image digests, Helm indexes | Every `Mirrored` image in the target registry |
| Finds | New releases, new bundle versions, republished catalog tags | Images deleted from the target, additional-image tags that moved upstream, missing cosign signatures (`requireSignedImages`) |
| Result | New images `Pending`, dropped images orphaned, catalog rebuild once mirrored | Missing images back to `Pending` and re-mirrored; permanently failed images retried if still absent |
| Runs | In the manager reconcile, per `ImageSet` | In the background, 20 checks in parallel, so dispatching continues |

`pollInterval: 0s` freezes the content at what is currently resolved; spec edits and the
`recollect` annotation still work.

## Retries

```yaml
spec:
  maxRetries: 10     # failed attempts per image before it is permanently failed (min 1)
```

A failed image is retried after a backoff of 1 minute, doubling with each failure up to
1 hour (±10 % jitter), so the default budget of 10 attempts spans several hours. While
an image waits for its next attempt it does not occupy a worker slot. Raise
`maxRetries` for flaky source registries; lower it to surface broken images sooner.

## Cleanup policy

```yaml
metadata:
  annotations:
    mirror.openshift.io/cleanup-policy: Delete
```

Opt-in. With the annotation, images that are no longer referenced by any `ImageSet` of
this target — because an `ImageSet` was removed from `spec.imageSets`, a package or
version range was narrowed, or an image was blocked — are deleted from the target
registry by a cleanup Job. Without it nothing is ever deleted. In the OpenShift Console
plugin, this policy can be switched between **Retain** and **Delete** under **Settings →
Cleanup Policy & Ongoing Cleanup** (enabling **Delete** requires confirmation; while it
does not immediately launch a cleanup Job for detached ImageSets, it enables architecture
pruning on the next reconcile so surplus architectures of already-mirrored images from
previously narrowed architecture selections will be deleted), alongside read-only status for
`status.pendingCleanup`, the `Cleanup` condition, and links to cleanup Jobs when
authorized. Details and caveats in [Operations → Cleanup](../operations.md#cleanup).

## Pod resources and placement

```yaml
spec:
  manager:
    resources:
      requests: { cpu: 500m, memory: 512Mi }
      limits:   { cpu: "2",  memory: 2Gi }
    nodeSelector:
      node-role.kubernetes.io/infra: ""
    tolerations:
      - key: node-role.kubernetes.io/infra
        operator: Exists
        effect: NoSchedule
  worker:
    resources:
      requests: { cpu: 200m, memory: 256Mi }
      limits:   { cpu: "1",  memory: 1Gi }
```

`worker` also applies to cleanup Jobs. Memory needs of workers are small regardless of
image size because large layers are buffered on disk, not in RAM. The manager holds the
whole image state in memory; budget roughly 1 GiB per 100 000 images.

Worker pods carry a *preferred* pod anti-affinity against each other
(`topologyKey: kubernetes.io/hostname`, all `app=oc-mirror-worker` pods in the
namespace), so with `concurrency` > 1 the scheduler spreads them across nodes and
their network and disk load is shared. It is only a preference: with fewer
schedulable nodes than concurrent workers, workers share nodes rather than stay
`Pending`. `nodeSelector` and `tolerations` narrow the candidate nodes as usual.

## HTTP proxy

```yaml
spec:
  proxy:
    httpProxy:  http://proxy.corp.example.com:3128
    httpsProxy: http://proxy.corp.example.com:3128
    noProxy: 10.128.0.0/14,.corp.internal        # optional extras
```

Applies to manager, worker, catalog-build and cleanup pods. The operator injects both
upper- and lower-case variables and **always prepends**
`localhost,127.0.0.1,.svc,.svc.cluster.local` to `NO_PROXY`, so worker→manager traffic
stays in-cluster. It also sets `KUBERNETES_SERVICE_HOST=kubernetes.default.svc.cluster.local`
so client-go's API access matches the `.svc.cluster.local` exclusion. Add `noProxy`
entries only for things beyond that — pod/service CIDRs if the proxy intercepts IP
traffic, internal registries that should bypass the proxy.

The controller pod itself does not read `spec.proxy`; configure it through the
Subscription (`spec.config.env`) or the Deployment if it needs a proxy to reach the
cluster.

## Custom CA bundle

```bash
kubectl create configmap corporate-ca --from-file=ca-bundle.crt=/path/to/chain.pem -n oc-mirror-operator
```

```yaml
spec:
  caBundle:
    configMapName: corporate-ca
    key: ca-bundle.crt          # default
```

Mounted at `/run/secrets/ca/` in all pods with `SSL_CERT_FILE` pointing at it. Use this
for registries (and proxies) with a private CA instead of `insecure: true`.

## Worker storage for large images

Workers stream every layer directly from the source to the target registry. Layers above
100 MiB are uploaded as a chunked upload (16 MiB `PATCH` requests), so no request stays
open for long and a failed chunk is resent from memory — nothing is written to disk.

Only if the streamed copy of an image fails does the worker's second attempt fall back to
buffering layers above 100 MiB in `/tmp/blob-buffer` and pushing them with a single
monolithic `PUT`. The default buffer is a 10 GiB `emptyDir`; it costs nothing unless that
fallback runs. For images with individual layers larger than that (AI/ML models, virtual
machine images) you can switch the fallback buffer to a generic ephemeral PVC:

```yaml
spec:
  workerStorage:
    size: 200Gi
    storageClassName: fast-ssd      # optional, cluster default otherwise
```

The PVC is created and deleted with each worker pod. It only needs to hold the
**largest single layer**, not a whole batch — buffered layers are removed right after
their upload. Omitting `storageClassName` keeps a node-local `emptyDir` of `size`
(default `10Gi`); setting `storageClassName: ""` creates an ephemeral PVC using the
cluster's default `StorageClass`.

## Exposing the Resource API

The Resource API (see [Consuming the mirror](../consuming-results.md)) runs as one
Deployment per namespace on port 8081. Each `MirrorTarget` gets a Service
`<name>-resources` pointing at it, and `spec.expose` decides how that Service is reached:

```yaml
spec:
  expose:
    type: Route            # Route | Ingress | GatewayAPI | Service
    host: mirror.apps.example.com      # optional
```

| `type` | Creates | Notes |
|---|---|---|
| `Route` | OpenShift Route `<name>-resources` with edge TLS | **Default on OpenShift** (auto-detected). `host` optional. |
| `Ingress` | `networking.k8s.io/v1` Ingress | Set `host`; `ingressClassName` optional. |
| `GatewayAPI` | *(not implemented)* | Reserved API value; `HTTPRoute` creation is not yet implemented and cannot be selected in the Console plugin. |
| `Service` | nothing beyond the Service | **Default on plain Kubernetes.** Reach it via port-forward or in-cluster at `http://oc-mirror-resource-api.<ns>.svc:8081`. |

Switching the type removes the objects of the previous type.

## Complete example

```yaml
apiVersion: mirror.openshift.io/v1alpha1
kind: MirrorTarget
metadata:
  name: internal-registry
  namespace: oc-mirror-operator
  annotations:
    mirror.openshift.io/cleanup-policy: Delete
spec:
  registry: registry.example.com/mirror
  authSecret: registry-creds
  imageSets:
    - ocp-4-16-releases
    - ocp-4-16-operators
  concurrency: 1
  batchSize: 50
  pollInterval: 12h
  checkExistInterval: 6h
  maxRetries: 10
  expose:
    type: Route
  proxy:
    httpsProxy: http://proxy.corp.example.com:3128
  caBundle:
    configMapName: corporate-ca
  workerStorage:
    size: 50Gi
  manager:
    resources:
      requests: { cpu: 500m, memory: 1Gi }
  worker:
    resources:
      requests: { cpu: 200m, memory: 256Mi }
```

`registry`, `insecure`, `authSecret`, `concurrency`, `batchSize`, `pollInterval` and
`checkExistInterval` can also be edited from the console plugin's **Settings** tab.
