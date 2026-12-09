# Copilot Instructions for oc-mirror-operator

## Commands

```bash
make build                # Build binary (runs generate, manifests, fmt, vet first)
make test                 # Unit tests with envtest (excludes e2e)
make lint                 # golangci-lint (config: .golangci.yml)
make lint-fix             # Auto-fix lint issues
make generate manifests   # Regenerate deepcopy + CRD/RBAC manifests (required after api/ changes)
make run                  # Run controller locally against current kubeconfig
make install              # Install CRDs into cluster
make deploy               # Deploy operator to cluster
make hooks                # Install pre-commit hook (fmt, vet, lint, tests)
```

Console plugin UI (`ui/`):
```bash
npm --prefix ui run lint            # ESLint (flat config: ui/eslint.config.js)
npx --prefix ui tsc --noEmit -p ui/tsconfig.json  # Type-check
npm --prefix ui run build:plugin    # Production webpack build
```

Single test:
```bash
go test ./internal/controller/ -run TestConditions -v
go test ./pkg/mirror/release/ -run TestResolveReleaseNodes -v
```

Single Ginkgo-style test:
```bash
go test ./internal/controller/ -ginkgo.focus="should reconcile MirrorTarget" -v
```

E2E tests (KinD cluster):
```bash
make test-e2e             # Full e2e with cluster setup/teardown
make test-e2e-cluster     # Build image, load into Kind, run cluster-labeled e2e
make test-integration     # Integration tests without a cluster (labels: integration, release, catalog)
```

E2E environment variables: `SKIP_CLUSTER_SETUP=true`, `SKIP_OPERATOR_DEPLOY=true`, `CERT_MANAGER_INSTALL_SKIP=true`.
E2E Ginkgo labels: `cluster`, `integration`, `release`, `catalog`, `catalog-cluster`.

Console plugin smoke test (CI job `plugin-smoke-test` in `.github/workflows/ci.yml`): runs the real
`quay.io/openshift/origin-console` bridge container against a Kind cluster with the plugin binary
registered via `BRIDGE_PLUGINS`/`BRIDGE_PLUGIN_PROXY` (Kind has no console-operator to reconcile a
ConsolePlugin CR), then drives a headless browser (`hack/plugin-smoke/smoke-test.mjs`) to each plugin
page and fails on any browser error. This is the only check that exercises actual runtime rendering —
`npm run build:plugin` and the `e2e` job (which skips `ConsolePluginReconciler` on non-OpenShift
clusters) cannot catch a version mismatch between what the plugin bundles and what the console
federates at runtime.

Container tool defaults to **podman** (`CONTAINER_TOOL ?= podman`). Override with `CONTAINER_TOOL=docker` if needed.

## Architecture

The operator uses a three-tier runtime — all tiers share the same binary (`cmd/main.go`) with different subcommands:

| Tier | Code | Responsibility |
|------|------|----------------|
| **Operator Controller** | `internal/controller/` | Two reconcilers: `MirrorTargetReconciler` (manages Manager Deployment, RBAC, cleanup jobs) and `ImageSetReconciler` (manages catalog build Jobs, poll-based re-collection) |
| **Manager Pod** | `pkg/mirror/manager/` | One per MirrorTarget. Coordinates worker pods, owns imagestate ConfigMap, serves IDMS/ITMS via HTTP resource server |
| **Worker Pods** | `pkg/mirror/worker/` (wrapped by `cmd/worker` and the `cmd/main.go` worker subcommand) | Ephemeral. Mirror image batches and report status back to Manager |

Additional entrypoints: `cleanup` subcommand of `cmd/main.go` and `cmd/worker` (deletes orphaned images from registry; logic in `pkg/mirror/cleanup/`), `cmd/catalog-builder/main.go` (separate binary for OLM FBC filtering, runs in Jobs).

### CRDs (`api/v1alpha1/`)

- **MirrorTarget**: target registry, ImageSet references, concurrency/batch settings, exposure config
- **ImageSet**: content to mirror — releases (Cincinnati graph), operator catalogs (FBC), additional images

### Key Packages

| Package | Purpose |
|---------|---------|
| `pkg/mirror/client/` | OCI registry operations via regclient; streamed blob uploads (chunked above 100 MiB) with a disk-buffered fallback |
| `pkg/mirror/collector.go` | Gathers target images from releases, operators, and additional images |
| `pkg/mirror/release/` | Cincinnati graph resolution, version ranges, shortest-path computation |
| `pkg/mirror/catalog/` | OLM FBC parsing, package filtering, transitive dependency resolution |
| `pkg/mirror/imagestate/` | Gzip-compressed ConfigMap state per (MirrorTarget, ImageSet) pair (`imagestate.ConfigMapName(mt, is)`): source, dest, state, retryCount, origin |
| `pkg/mirror/resources/` | IDMS/ITMS generation |
| `pkg/mirror/worker/` | Worker batch loop, per-image copy/verify, status client; its timeouts (`worker.ImageBudget`) set the worker pod deadline |
| `pkg/mirror/cleanup/` | Registry cleanup of an image-state ConfigMap's mirrored images |

### Image State Machine

```
Pending → Mirrored (success)
        → Failed (retried up to 10x) → PermanentlyFailed
```

## Hard Invariants

- `MirrorTarget.spec.imageSets` owns the association — `ImageSet` does **not** reference a target
- An `ImageSet` may be listed by **several** `MirrorTarget`s (e.g. one per registry). Everything registry-specific is kept per (MirrorTarget, ImageSet) pair: the state ConfigMap (`imagestate.ConfigMapName(mt, is)`), the resolve cache (in that ConfigMap), catalog build Jobs (`builder.JobName(mt, is, catalog)`), cleanup, and the ImageSet status entry `status.targets[mirrorTarget=<mt>]`. Managers write only their own entry's counts/`Ready`/handled-trigger fields; the ImageSet controller writes its `CatalogReady`/`CatalogBuild*` fields and derives the top-level status from all entries (`summarizeTargets`). Never write per-target data to the ImageSet's top-level status or annotations
- Legacy `<imageset>-images` ConfigMaps are adopted on the manager's first tick by the MirrorTarget that is their controller ref (or, without one, the oldest listing MirrorTarget — `mirrorv1alpha1.ImageSetOwner`) and then deleted
- `MirrorTarget` and its `ImageSet` resources must be in the **same namespace**
- Controller tests use `envtest.Environment` (API server + etcd); run `make setup-envtest` when running them directly outside `make test`

## If You Change X, Also Update Y

| Changed | Must also run/update |
|---------|---------------------|
| `api/v1alpha1/*_types.go` | `make generate manifests` (deepcopy + CRD YAML) |
| RBAC markers (`// +kubebuilder:rbac:...`) | `make manifests` |
| CRD types or controller logic | `make test` (controller tests use envtest) |
| `bundle/` contents | **Don't.** Regenerate with `make bundle IMG=<image>` |
| CSV metadata | Edit `config/manifests/bases/oc-mirror-operator.clusterserviceversion.yaml`, then `make bundle` |

## Conventions

### Annotation-Driven Flows
- `mirror.openshift.io/recollect`: one-shot trigger on ImageSet — forces upstream re-resolution and a fresh retry cycle for failed images. Each manager records the value it handled in `status.targets[].recollectHandled` (plus a unique `recollectHonored`, which the ImageSet controller turns into exactly one catalog rebuild for that target); the ImageSet controller removes the annotation once every listing MirrorTarget has handled it. `mirror.openshift.io/force-resync` works the same way (`forceResyncHandled`). Managers never remove these annotations themselves
- `mirror.openshift.io/cleanup-policy=Delete`: enables image deletion from registry on ImageSet removal or spec narrowing
- Catalog/release digest annotations on ImageSet status serve as cache-invalidation keys

### Conditions and Status
- All condition updates go through `setCondition()` in `internal/controller/conditions.go`
- `LastTransitionTime` only changes when `Status` flips; `ObservedGeneration` is always set for spec-drift detection

### Reconciliation
- Finalizers for cleanup on deletion (`mirror.openshift.io/cleanup`)
- `controllerutil.CreateOrUpdate()` for idempotent resource management with owner references
- Non-blocking errors: log + requeue with backoff. Blocking errors: update status conditions + return error

### Testing
- Unit tests: table-driven with `t.Run`, co-located `_test.go` files
- E2E: Ginkgo/Gomega with `By()` step annotations
- When creating pods (manager/worker/catalog/cleanup), preserve the existing restricted `securityContext` pattern
- Coverage target: **90%+ per package** for hand-written Go code. Two categories are intentionally excluded from that target:
  - `cmd/*` — thin `main()`/subcommand wiring (flag parsing, manager construction, `os.Exit`); the logic it wires up is tested where it actually lives (`internal/controller`, `pkg/mirror/manager`, etc.)
  - `api/v1alpha1/zz_generated.deepcopy.go` — controller-gen output; regenerate via `make generate`, never hand-edit or hand-test
  - When a genuinely unreachable branch remains after reasonable effort (defensive error-wrapping around a call that can't fail with the inputs actually passed, e.g. `yaml.Marshal` on a plain `map[string]interface{}`), document it in the test file or commit message rather than forcing brittle fault-injection to hit it

## Unimplemented API Fields

These fields exist in `api/v1alpha1/` types but are **not wired up** — do not assume they work:
- `helm.local` (charts already on disk — no host filesystem access in the manager pod), `samples`
- `platform.release` (disk-to-mirror)
