# REST API reference

Two HTTP servers expose the same code (`pkg/resourceapi`):

| Server | Where | Port | Auth | Serves |
|---|---|---|---|---|
| **Resource API** | Deployment `oc-mirror-resource-api`, one per namespace; reached through the `<target>-resources` Service and `spec.expose` | 8081 | Read endpoints anonymous (served with the Resource API's read-only service account); write endpoints **require** the caller's bearer token (`Authorization: Bearer …` or `X-Forwarded-Access-Token`), act with that user's RBAC, and answer `401` without one | JSON + YAML endpoints below |
| **Console plugin backend** | Deployment `oc-mirror-plugin` (OpenShift) | 9443 (HTTPS, service serving cert) | Console forwards the logged-in user's token | Same endpoints plus the plugin's static assets |

All paths are relative to the base URL, e.g.
`https://$(kubectl get route <target>-resources -o jsonpath='{.spec.host}')`.

## Read endpoints

| Method | Path | Returns |
|---|---|---|
| GET | `/api/v1/targets` | All MirrorTargets in the namespace with counters and ImageSets |
| GET | `/api/v1/targets/{mt}` | One MirrorTarget: counters, conditions, ImageSets with resource links, `resourceDiagnostics` (if any optional resource was omitted), catalogs with slugs |
| GET | `/api/v1/targets/{mt}/progress` | Counts and percentage per ImageSet and in total, an ETA and recent errors |
| GET | `/api/v1/image-queue` | Caller-scoped queue with `rows`, matching `total`, per-state `counts` (`queued`, `retry`, `permanent`, scoped by `target`, `imageSet` and `q`), and `unavailable` target/ImageSet partitions. Filter by `target`, `imageSet`, `state` (queued, retry or permanent) and `q`. Page with `offset` and `limit` (1–100, default 50). |
| GET | `/api/v1/targets/{mt}/image-failures` | Failed and pending images across the target's ImageSets, with error, retry count, owning ImageSet and, for images waiting on their backoff, `nextRetryAt` |
| GET | `/api/v1/targets/{mt}/update-service.yaml` | OpenShift `UpdateService` (`updateservice.operator.openshift.io/v1`) YAML when `platform.graph` is enabled, the graph image is built, and the release repository is unambiguous (`404` with a diagnostic message if omitted). Never auto-applied |
| GET | `/api/v1/targets/{mt}/imagesets/{is}/idms.yaml` | `ImageDigestMirrorSet` for the target (the `{is}` segment is kept for compatibility; the document covers the whole target) |
| GET | `/api/v1/targets/{mt}/imagesets/{is}/itms.yaml` | `ImageTagMirrorSet` for the target |
| GET | `/api/v1/targets/{mt}/imagesets/{is}/catalogs/{slug}/catalogsource.yaml` | OLM v0 `CatalogSource` for the filtered catalog |
| GET | `/api/v1/targets/{mt}/imagesets/{is}/catalogs/{slug}/clustercatalog.yaml` | OLM v1 `ClusterCatalog` |
| GET | `/api/v1/targets/{mt}/catalogs/{slug}/packages.json` | Packages, channels and bundle versions of the **filtered** catalog |
| GET | `/api/v1/targets/{mt}/catalogs/{slug}/upstream-packages.json` | Packages, channels and channel heads of the **upstream** catalog; per channel all `versions` and, where a bundle is not named `<package>.v<version>`, its name in `bundleNames` (for bundle pinning) |
| GET | `/api/v1/targets/{mt}/signatures.yaml` | ConfigMaps with the verified GPG signatures of all mirrored release payloads (OpenShift signature-store format) |
| GET | `/api/v1/targets/{namespace}/{name}/spec` | Editable MirrorTarget spec (`registry`, `insecure`, `authSecret`, `concurrency`, `batchSize`, `pollInterval`, `checkExistInterval`, `maxRetries`, `acsScannerDB`, `expose`, `proxy`, `caBundle`, `manager`, `worker`, `workerStorage`) plus read-only `defaults` (effective defaults and cluster exposure capabilities). Proxy credentials are redacted in responses; ConfigMap contents for `caBundle` are never read. |
| GET | `/api/v1/targets/{namespace}/{name}/cleanup` | Caller-scoped cleanup policy (`Retain` or `Delete`), `pendingCleanup`, read-only `knownImageSets`, `Cleanup` condition, and cleanup `batch/v1` Jobs (when caller is authorized to list Jobs). Requires caller bearer token (`401` without one, `403` on RBAC denial). |
| GET | `/api/v1/imagesets` | ImageSet inventory: one row per (ImageSet, MirrorTarget) pair; an ImageSet no target lists has a row without `targetName` |
| GET | `/api/v1/imagesets/{namespace}/{name}/operators` | Catalog entries (`catalog`, `targetCatalog`, `targetTag`, `full`, `skipDependencies`, `signatureVerification.publicKeySecretRef` name/key reference only — never Secret contents) |
| GET | `/api/v1/imagesets/{namespace}/{name}/catalogs/{slug}/packages` | Package filters of one catalog entry (`channels`, `minVersion`, `maxVersion`, `defaultChannel`, `previousVersions`, `bundles`) |
| GET | `/api/v1/imagesets/{namespace}/{name}/releases` | `platform` section |
| GET | `/api/v1/imagesets/{namespace}/{name}/helm` | Helm repositories and charts, including each chart’s additional Kubernetes JSONPath expressions |
| GET | `/api/v1/imagesets/{namespace}/{name}/additional-images` | `additionalImages` |
| GET | `/api/v1/imagesets/{namespace}/{name}/blocked-images` | `blockedImages` |
| GET | `/api/v1/imagesets/{namespace}/{name}/health` | ImageSet generation, aggregate and per-target conditions, last upstream success and pending triggers. Requires caller access to the ImageSet and list access to MirrorTargets in its namespace. |
| GET | `/api/v1/imagesets/{namespace}/{name}/settings` | Image-wide architecture selection, skip-missing behavior and signature policy |
| GET | `/api/v1/releases/channels` | Available OCP channels for the release editor (from GitHub, ConfigMap or built-in fallback) |
| GET | `/api/v1/exports` | Strictly caller-scoped (`401` without bearer token): all `MirrorExport` resources in the deployment namespace with generation, observed generation, staleness, render state, image count, and conditions |
| GET | `/api/v1/exports/{name}` | Strictly caller-scoped: full `MirrorExport` spec (Secret/CA references only — Secrets are never read), status, staleness, distinct `artifactStatus` (`ready`, `missing`, `forbidden`, `failed`), and downloadable artifact links |
| GET | `/api/v1/exports/{name}/artifacts/{key}` | Strictly caller-scoped: raw artifact (`manifest.json`, `buildspec.json`, `idms.yaml`, `itms.yaml`, `update-service.yaml`, `catalogsource-*.yaml`, `clustercatalog-*.yaml`) from the `<name>-artifacts` ConfigMap; pass `?download=1` for attachment download |
| GET | `/resources/{is}/…` | Legacy paths, redirected to `/api/v1/…` |

`{slug}` is the catalog slug: repository base name plus tag for tag references
(`redhat-operator-index-v4.16`), base name only for digest references. The target detail
endpoint lists every catalog with its slug.

## Write endpoints

Used by the console plugin; usable with any token that has `create`/`patch`/`delete` on the
resource. Bodies are JSON; create calls return `201 Created`, and patch/delete calls return `204 No Content`.

| Method | Path | Body |
|---|---|---|
| POST | `/api/v1/targets` | `{namespace, name, registry, imageSets?, insecure?, authSecret?, concurrency?, batchSize?, pollInterval?, checkExistInterval?}` — creates a namespace-scoped `MirrorTarget` using the caller's RBAC (`201 Created`) |
| POST | `/api/v1/imagesets` | `{namespace, name, additionalImages?, architectures?, requireSignedImages?}` — creates a namespace-scoped `ImageSet` using the caller's RBAC (`201 Created`) |
| PATCH | `/api/v1/targets/{namespace}/{name}/imagesets/{imageSet}/attach` | Optional `{expectedGeneration?}` — appends an existing same-namespace `ImageSet` to `spec.imageSets` without replacing unrelated bindings; returns `409 Conflict` if the target spec changed concurrently |
| PATCH | `/api/v1/targets/{namespace}/{name}/spec` | JSON merge patch (RFC 7396) for MirrorTarget spec fields: `{registry, insecure, authSecret, concurrency, batchSize, pollInterval, checkExistInterval, maxRetries, acsScannerDB, expose, proxy, caBundle, manager, worker, workerStorage}`. Absent fields stay unchanged, `null` resets a field to its default. `expose.type: GatewayAPI` is rejected (`400`) as HTTPRoute creation is not implemented. `workerStorage.storageClassName` preserves omitted (`null` → `emptyDir`) vs explicit `""` (ephemeral PVC with cluster default StorageClass). Non-CPU/memory resource keys and `claims` on `manager`/`worker` are preserved. |
| PATCH | `/api/v1/targets/{namespace}/{name}/cleanup` | `{policy: "Retain" \| "Delete"}` — updates only the `mirror.openshift.io/cleanup-policy` annotation using the caller's RBAC (`401`/`403`). Does not immediately launch a cleanup Job for detached ImageSets, but enabling `Delete` activates architecture pruning on the next manager reconcile (surplus architectures from previously narrowed architecture selections will be deleted). |
| PATCH | `/api/v1/targets/{namespace}/{name}/imagesets/{imageSet}/detach` | none — removes the ImageSet from `MirrorTarget.spec.imageSets`; the ImageSet itself stays. Needs `update` on the MirrorTarget; succeeds if it is already detached |
| PATCH | `/api/v1/imagesets/{namespace}/{name}/operators` | List of catalog entries including optional `signatureVerification: {publicKeySecretRef: {name, key}}` (`null` clears it; omitting it preserves existing config). Package filters and `catalogSource` options of kept entries are preserved; Secret contents are never read |
| PATCH | `/api/v1/imagesets/{namespace}/{name}/catalogs/{slug}/packages` | `{packages: [{name, minVersion, maxVersion, channels: [{name, minVersion, maxVersion}], defaultChannel, previousVersions, bundles: [name]}], exclude: […]}` — omitted optional fields preserve existing values; empty/zero/`null` resets them; rejects incompatible combinations (`bundles` with `channels`/`minVersion`/`maxVersion`/`previousVersions`, negative `previousVersions`, or `previousVersions > 0` outside heads-only mode) with `400` |
| PATCH | `/api/v1/imagesets/{namespace}/{name}/releases` | `{graph, kubeVirtContainer, architectures, channels: [{name, type, minVersion, maxVersion, shortestPath, full, skipSignatureVerification}]}` — `kubeVirtContainer`, `architectures` and `skipSignatureVerification` keep their value when absent |
| PATCH | `/api/v1/imagesets/{namespace}/{name}/helm` | Helm repositories and charts, including each chart’s additional Kubernetes JSONPath expressions; newly added or modified `imagePaths` must be brace-enclosed, valid JSONPath (unchanged existing paths from YAML are preserved) |
| PATCH | `/api/v1/imagesets/{namespace}/{name}/additional-images` | `additionalImages` list |
| PATCH | `/api/v1/imagesets/{namespace}/{name}/blocked-images` | `blockedImages` list |
| PATCH | `/api/v1/imagesets/{namespace}/{name}/settings` | Partial update of `architectures`, `skipMissingArchitectures` or `requireSignedImages`. An empty architecture list restores all. |
| PATCH | `/api/v1/imagesets/{namespace}/{name}/recollect` | none — sets the `recollect` annotation |
| PATCH | `/api/v1/imagesets/{namespace}/{name}/force-resync` | none — sets the `force-resync` annotation |
| DELETE | `/api/v1/imagesets/{namespace}/{name}` | none — deletes the ImageSet object (no registry cleanup) |
| POST | `/api/v1/exports` | `{name, namespace?, spec}` — creates a `MirrorExport` (`201 Created`) using the caller's RBAC; Secrets referenced in `spec.source.authSecret` are never read |
| PUT / PATCH | `/api/v1/exports/{name}` | `{resourceVersion?, expectedGeneration?, spec}` (or raw `MirrorExportSpec`) — updates `MirrorExport.spec` with conflict protection and returns updated detail |
| DELETE | `/api/v1/exports/{name}` | none — deletes the `MirrorExport` object (controller-owned artifacts ConfigMap and Job are garbage-collected; no registry images are deleted) |

Responses: `400` invalid body or admission/schema error, `401` no bearer token, `403` the token lacks permission, `404` object not
found, `409` resource already exists or changed concurrently, `500` other API errors.

## Examples

```bash
URL=https://$(kubectl get route internal-registry-resources -n oc-mirror-operator -o jsonpath='{.spec.host}')

curl -sk $URL/api/v1/targets | jq .
curl -sk $URL/api/v1/targets/internal-registry | jq '.catalogs'
curl -sk $URL/api/v1/targets/internal-registry/imagesets/ocp-4-16/idms.yaml | kubectl apply -f -
curl -sk $URL/api/v1/targets/internal-registry/signatures.yaml | kubectl apply -f -

# write with your own token
curl -sk -X PATCH $URL/api/v1/imagesets/mirror/ocp-4-16/recollect \
  -H "Authorization: Bearer $(oc whoami -t)"
```
