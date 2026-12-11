# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [v0.2.0] - 2026-12-11

### Breaking changes
- In the public catalogs (operatorhub.io, community-operators-prod) the operator moves
  from the `alpha` to the new `stable` channel. There is no upgrade from v0.1.x to it:
  reinstall the operator, see
  [Upgrading](docs/upgrades.md#v020--new-stable-channel-no-upgrade-from-v01x).
- The v0.2.0 release removes the v0.1.x versions from operatorhub.io. Installed copies
  keep running, but v0.1.x can no longer be installed from there.

### Changed
- The image-state ConfigMaps use a normalized format (v3) that is about a quarter
  smaller, so more images fit into one (#392). Older ones are still read. Rolling back
  needs an extra step, see
  [Upgrading](docs/upgrades.md#v020--image-state-format-v3).

### Fixed
- The manager saves its image state on shutdown, so mirroring results reported
  since the last flush survive a restart (#392).
- The error text kept per failed image is limited to 1 KiB, so long registry
  errors can no longer push the state over the ConfigMap size limit (#392).

## [v0.1.15] - 2026-12-11

### Added
- `MirrorComplete` condition, per MirrorTarget and for the ImageSet as a whole:
  True once the current generation is resolved, every image is mirrored, and the
  requested catalogs and graph image are published (#327). With
  `platform.graph`, each target entry also reports `GraphReady`. `Ready` keeps
  its meaning.
- `update-service.yaml`: an OpenShift Update Service `UpdateService` manifest,
  generated per MirrorTarget and in MirrorExports with `platform.graph` (#322).
  It is never applied automatically; when the release repository is missing or
  ambiguous it is left out and the reason is reported.
- Upgrades across major versions: when an ImageSet or MirrorExport lists OCP
  channels of several majors (e.g. `stable-4.22` and `stable-5.0`), the
  intermediate releases the upgrade needs are found per architecture and
  mirrored as well (#366). Without a supported path the selected releases are
  still mirrored, with `UpgradePathReady=False`/`NoUpgradePath`;
  `MirrorComplete` then stays False.
- `signatureVerification` and `requireSignedImages` recognise cosign v3
  signatures (Sigstore bundles attached as OCI referrers) in addition to `.sig`
  tags (#364).
- `blockedImages[].matchMode: Regex` excludes images by an RE2 expression on the
  full source reference, in ImageSets and MirrorExports (#323). An invalid
  expression reports `Ready=False`/`InvalidBlockedImages` and keeps the last
  saved plan. `Literal` stays the default.
- `operators[].catalogSource` sets the polling interval and the gRPC pod
  security mode of the generated OLM Classic `CatalogSource` (#330).
- Console, MirrorTarget: publish the RHACS scanner database from **Settings**
  (#355); **Detach from target** removes an ImageSet from one target without
  deleting it (#324).
- Console, ImageSet: health per target (#343), architecture selection and Helm
  image paths (#354), and the target-wide and catalog resources (#358). The
  ImageSet list also shows ImageSets that no target lists and the ones awaiting
  their first reconcile (#333). The release editor keeps the signature and
  KubeVirt settings (#325).
- **Pending & Failed Images** separates queued, retry-scheduled and permanently
  failed images, with filters, paging and shareable URLs (#361).
- `maxNestedPaths` on MirrorTargets (`spec.maxNestedPaths`) and MirrorExports
  (`spec.destination.maxNestedPaths`) limits the repository path depth, for
  registries that allow only a few levels (#370). Longer automatic paths are
  joined with `-`; colliding paths are reported before anything is copied.
- Console, **Mirror Exports**: create and edit MirrorExports, see their status
  and download the artifacts (#369).
- Console: create ImageSets and MirrorTargets, and attach an existing ImageSet
  to a target (#371).
- Console, MirrorTarget **Settings**: exposure, proxy, CA bundle, manager and
  worker resources and scheduling, worker storage, retries and the cleanup
  policy (#372).
- Console, ImageSet: `previousVersions` and `defaultChannel` per package, and
  the signature key per catalog (#368).
- REST API endpoints `GET /api/v1/imagesets`, `GET /api/v1/image-queue`,
  `GET /api/v1/targets/{mt}/update-service.yaml`,
  `GET /api/v1/imagesets/{namespace}/{name}/health` and
  `PATCH /api/v1/targets/{namespace}/{name}/imagesets/{imageSet}/detach`,
  `PATCH …/imagesets/{imageSet}/attach`, `POST /api/v1/targets`,
  `POST /api/v1/imagesets`, `GET` and `PATCH …/targets/{namespace}/{name}/cleanup`
  and `/api/v1/exports`, see the
  [REST API reference](docs/reference/rest-api.md).

### Changed
- **Breaking:** the OLM bundle supports the `OwnNamespace` install mode only
  (#363). OLM does not upgrade an installation in a global OperatorGroup such as
  `openshift-operators`; move it to its own namespace first, see
  [Upgrading](docs/upgrades.md#v0115--ownnamespace-only-olm-install-mode-and-scoped-rbac).
- `oc-mirror-manager-role` is a Role instead of a ClusterRole (#363).
  Manifest-based installations delete the old RoleBinding and ClusterRole once
  before upgrading, see
  [Upgrading](docs/upgrades.md#manifest-based-upgrades-make-deploy--oc-mirror-operatoryaml).
- The controller ServiceMonitor verifies the metrics certificate (#328).
  OpenShift provisions it; on other clusters the scrape fails until you do, see
  [Upgrading](docs/upgrades.md#v0115--verified-controller-metrics-tls).
- Release images are signed with cosign v3, as OCI referrers instead of `.sig`
  and `.att` tags; verifying them needs cosign v3 or later (#359), see
  [Upgrading](docs/upgrades.md#v0115--release-signatures-require-cosign-v3).
- Tag-based cosign attestations (`.att`) and SBOMs (`.sbom`) are no longer
  mirrored; signatures (`.sig`) and Sigstore bundles still are. Tags already
  in the registry stay.
- `requireSignedImages` checks every image right after its copy instead of at
  the next drift check, and also images referenced by tag, which used to be
  skipped (#382). Unsigned ones now fail, see
  [Upgrading](docs/upgrades.md#v0115--stricter-requiresignedimages).
- A failed graph image build is retried on its own with a backoff; it no longer
  makes the whole ImageSet resolve again on every tick (#360).
- Empty optional objects (`platform`, `helm`, `manager`, `worker`, `resources`)
  are left out when the operator or a Go client writes a resource (#334).
- Dependencies: regclient 0.12.0, Helm 4.3.3 (#318, #356), console plugin
  build dependencies (#314, #319, #357), refreshed Go base image (#320).

### Removed
- The unused installation-level worker ServiceAccount, Role and RoleBinding
  (#332). `kubectl apply -k` installations delete the leftovers once, see
  [Upgrading](docs/upgrades.md#v0115--legacy-worker-rbac).

### Security
- The controller no longer gets cluster-wide access to Secrets under a global
  OperatorGroup, and outside its namespace its ConfigMap access is limited to
  the console dashboard (plus `create`) (#363).
- Worker and catalog-builder pods no longer mount a Kubernetes API token (#332).
- Release workflows pin external actions to full commit SHAs, checked in CI
  (#321).

### Fixed
- The generated ITMS no longer contains an invalid `helm://` source when Helm
  charts are mirrored.
- `operators[].skipDependencies` had no effect; dependencies are now left out
  (#381), see
  [Upgrading](docs/upgrades.md#v0115--skipdependencies-takes-effect).
- Cleanup Jobs get the target's proxy and CA bundle; without them nothing was
  deleted and the Job was recreated over and over (#380).
- The ImageSet status says why a catalog could not be used (#383), and names
  release channels without a usable release and packages missing from their
  catalog (#387).
- The controller's warnings about short poll and check intervals appear as
  events (#384).
- An empty registry, or one with a scheme such as `https://`, is refused
  for MirrorTargets and MirrorExports, and an additional image needs a name.
- Routine update conflicts on a MirrorTarget are no longer logged and counted
  as reconcile errors.
- Changing `MirrorTarget.spec.registry` re-resolves the target's ImageSets and
  queues every image at the new destinations, also with polling disabled and
  unchanged upstream digests; the release/catalog/graph caches no longer carry
  the old destinations over, and each catalog is rebuilt in the new registry
  (#297). Images in the old registry are not deleted.
- An image whose source changes while its destination stays the same (e.g.
  an additional image re-pinned to another digest behind a fixed
  `targetRepo`/`targetTag`) is mirrored again instead of staying `Mirrored`
  with the old content (#298). Retry, verification and drift state start
  over, and a late result of the previous copy is ignored; workers now report
  the source each result is for.
- A failed image-state write no longer publishes progress that was not saved
  (#296): the MirrorTarget summary keeps its last saved counts, and the
  affected target reports `Ready=False`/`StateSaveFailed` while its counts,
  `observedGeneration` and handled recollect/force-resync stay at the last
  saved state. Everything is published once a write succeeds; a resolved
  generation waiting for its save is not resolved upstream again.
- Cleanup candidates are no longer lost when the pending-orphans ConfigMap
  cannot be written: they are written before the image state, which is not
  saved until they are, so they also survive a manager restart.
- An image state above the API server's 1 MiB ConfigMap limit is rejected
  before writing with a message giving its size and how to fix it; the docs
  give the limit in bytes (about 50 bytes, so roughly 20 000 images, per
  MirrorTarget and ImageSet) instead of an image count.

## [v0.1.14] - 2026-12-09

### Fixed
- An ImageSet listed by several MirrorTargets is mirrored into each target's
  registry independently (#310). Before, the targets shared one state ConfigMap and
  the ImageSet status, so the second MirrorTarget took over the first one's
  destinations and status.

### Changed
- Image state is kept per (MirrorTarget, ImageSet) pair; the old
  `<imageset>-images` ConfigMap is adopted and removed on the manager's first
  start.
- `ImageSet.status.targets[]` holds one entry per MirrorTarget; the top-level
  status summarises them.
- Catalog build Jobs are per MirrorTarget (each catalog is rebuilt once after
  the upgrade). `recollect`/`force-resync` are removed only after every
  MirrorTarget handled them.
- Kubernetes libraries (`k8s.io/api`, `apimachinery`, `client-go`,
  `apiextensions-apiserver`) 0.37.3 (#304).

## [v0.1.13] - 2026-11-26

### Added
- `ImageSet.spec.mirror.architectures` copies only the listed CPU
  architectures (`amd64`, `arm64`, `ppc64le`, `s390x`, `arm`, `386`,
  `riscv64`) of every multi-arch image (#299). Windows entries of a selected
  architecture are kept; entries without a platform (build attestations) are
  dropped.
- `ImageSet.spec.mirror.skipMissingArchitectures` leaves out manifest-list
  entries that do not exist at the source instead of failing the whole copy
  — e.g. Confluent's `cp-kafka-rest` in the Red Hat certified catalog lists
  an s390x image that answers 404 (#299).
- In both cases the manifest list is pushed byte for byte, so its digest and
  the IDMS/ITMS mappings stay valid. The destination then holds a sparse
  manifest list, which the target registry must accept (Quay:
  `FEATURE_SPARSE_INDEX`; distribution:
  `validation.manifests.indexes.platforms`). Each image records in the image
  state the architectures it was mirrored with.
- Changing `architectures` later reconciles images that are already
  mirrored, while they stay `Mirrored` and in the IDMS/ITMS (#299):
  architectures added to the selection are copied, and architectures removed
  from it are deleted at the destination when the MirrorTarget has
  `mirror.openshift.io/cleanup-policy: Delete`. Deleting is conservative:
  - Nothing is deleted unless one of the image's own architectures exists at
    the destination.
  - Nothing another image of the MirrorTarget in the same repository still
    selects is deleted; once it no longer does, a later reconcile removes it.
  - Per-architecture images any tag points at directly, or that another
    tagged manifest list references (including nested indexes and alias
    tags of the same list, whoever owns them), are kept.
  - The worker confirms the plan with the manager right before deleting; the
    manager re-reads the MirrorTarget and its ImageSets (UID and generation)
    and refuses if the cleanup policy was removed or an ImageSet changed.
    Without a confirmation nothing is deleted.
  - A failed reconcile backs off on its own; the image's state, error and
    retry count are untouched.
- Cosign attestations (`sha256-<digest>.att`) and attached SBOMs
  (`sha256-<digest>.sbom`) are mirrored best-effort alongside the `.sig`
  signature tag (#299).

### Changed
- Image copies are recursive (regclient `ImageWithForceRecursive`): a copy
  into a destination that already holds the manifest list (e.g. an earlier,
  sparser mirror) still copies the missing children instead of reporting
  success (#299).
- `github.com/sigstore/sigstore` 1.11.4 (#300) and a refreshed
  `distroless/static:nonroot` base image (#302).

### Fixed
- Cosign tags (`.sig`, `.att`, `.sbom`) are also mirrored for images
  referenced by tag (e.g. additional images); previously they were only
  copied when the source was given by digest (#299).

## [v0.1.12] - 2026-11-25

### Added
- `MirrorTarget.spec.acsScannerDB.versions` publishes several Scanner V4
  bundles, one per Central version (e.g. `["4.10.3", "4.11.0"]`), each under
  its own tag; combined with `version`, deduplicated, up to 10 (#295).
- After publishing, the scanner DB publisher deletes the superseded manifest
  by digest — only if it carries the scanner DB `artifactType` and no other
  tag points to it. Upstream refreshes the bundles about every three hours,
  and each refresh used to leave a 0.6–1.5 GB untagged layer behind (#295).
- The publisher logs its configuration, each sync phase, transfer progress
  every 30 s and the time of the next check (#295).
- Docs: a CronJob example that imports the bundle into Central with ORAS and
  `roxctl scanner upload-db`, plus sections on several versions, retention
  and registry GC (#295).

### Fixed
- The `acs-scanner-db` subcommand of the unified binary discarded all log
  output because it never set the logger (#295).

## [v0.1.11] - 2026-11-24

### Added
- `MirrorTarget.spec.acsScannerDB` publishes the RHACS offline vulnerability
  database as an OCI artifact (a ZIP layer) at
  `<registry>/rhacs/scanner-db:<version>`, for disconnected Central (#294).
  The publisher checks on startup and hourly, independently of ImageSet
  polling, uses conditional HTTP requests and skips unchanged bundles.
- Release images — controller, manager, worker, console plugins and bundle,
  manifest lists and platform manifests — are signed keyless with Sigstore
  cosign; the GitHub release shows a `cosign verify` example (#292).

### Fixed
- OLM bundle generation on macOS, and the documented minimum poll interval
  (#294).

## [v0.1.10] - 2026-11-19

### Fixed
- Release pipeline: the catalog PR steps for the private and Red Hat
  catalogs, the operatorhub.io package logo that broke its version
  detection (#280), and an automatically generated FBC
  `release-config.yaml` for the Red Hat catalog PRs, mapping OpenShift
  4.18–4.22 (channel `alpha`) and 5.0 (`Candidate`) (#282).

### Changed
- Go 1.27.4 and UI npm security updates (#291); Go module, Docker and
  `distroless/static` bumps (#283, #284, #288, #289); `serialize-javascript`
  7.1.4 in the UI (#281).

## [v0.1.9] - 2026-10-30

### Fixed
- Mirroring images from registries whose referrers fallback tag
  (`sha256-<hex>`) resolves to a non-index manifest (e.g.
  `registry.gitlab.com`) no longer fails the whole copy with
  "manifest is not an OCI index" (#278). The image itself is copied
  without `ImageWithReferrers`; referrers (e.g. cosign signatures) are
  now listed and copied best-effort afterwards, so a broken referrers
  listing on the source never fails the mirror.

## [v0.1.8] - 2026-10-20

### Added
- OpenShift 5.0 console plugin support: a sixth per-console profile
  (`ui/console-compatibility.json`: SDK 4.23, React 18.3, react-router 7.18,
  PatternFly 6.6.0) with matching plugin image (`-ocp5.0`),
  `RELATED_IMAGE_PLUGIN_5_0` wiring, CSV relatedImage, bundle OpenShift version
  label (`v4.18-v5.0`) and release/CI plugin matrix entries.

### Changed
- UI dependencies (npm group bump, partially adopted from #268): PatternFly
  6.6.1, ESLint 10, `@swc/core` 1.16, css-loader 7.1.5, globals 17, webpack
  5.111/CLI 7.2.3/webpack-dev-server 6, react-router-dom 7.18.4, React 18.3
  baseline. TypeScript stays on 5.9 (typescript-eslint peer limit) and React
  on 18 (console SDK requirement) — the PR's React 19/TS 7 bump is not
  installable against the console compatibility matrix.
- `install-console-profile` now pins `webpack-dev-server` per console profile
  so older profiles (webpack 5.75) coexist with the webpack-dev-server 6
  baseline; the 4.22 profile moves to webpack-cli 7.2.3.
- The standalone dev harness (`ui/src/dev`) migrated to react-router 7 APIs
  (`Routes`/`Navigate`) and the React 18 `createRoot` renderer.
- The plugin smoke harness sends the console's
  `ConsoleIntegrationTestEnvironment` user agent so OpenShift 5.0 does not
  interrupt the run with its guided-tour modal, and dumps browser
  diagnostics (page errors, failed responses, URL, body text, screenshot)
  when the user-preferences page fails to render.
- OpenShift 5.0 plugin assets are built with rspack (`ui/rspack.plugin.js`);
  the 5.0 console is itself an rspack bundle, and a webpack-built remote
  crashes its module-federation runtime ("Shared module is not available
  for eager consumption"). `build:plugin` now dispatches per console
  profile (`bundler: rspack` for 5.0, webpack for 4.18-4.22).
- The 5.0 profile pins PatternFly 6.6.0 (react-core/icons/table) to match
  the console's own shared-module versions exactly: a plugin registering a
  higher version (6.6.1) wins the module-federation share scope and the
  console's eager consumers crash at runtime ("Shared module is not
  available for eager consumption").

## [v0.1.7] - 2026-10-10

### Added

- Mirror Helm chart archives into the target registry via workers.
- REST API endpoint `/targets/{mt}/progress` aggregating per-ImageSet counts
  (total/mirrored/pending/failed), overall percent, an ETA estimate derived
  from throughput since the oldest state ConfigMap, and the most recent error
  message.
- The ImageSet `Ready` condition message now embeds the verbatim error of the
  first permanently failed image (`; first failure: ...`), so the
  troubleshooting symptom keywords are visible directly in
  `kubectl get imageset`.
- Publish a static install manifest per release and document a 3-command
  vanilla-Kubernetes install.
- `hack/merge-auth.sh` helper for combined registry credential secrets.
- Canonical setup guide (`docs/setup.md`) consolidating operator install
  (OLM, static release manifest, from source) and registry credentials; all
  quickstarts link to it instead of repeating the steps. Example namespace
  unified to `oc-mirror-operator` across the docs.
- Bootstrap-the-bootstrapper recipe for disconnected installs and an explicit
  statement of the vanilla-Kubernetes interaction story (kubectl + REST API
  port-forward; the console plugin remains OpenShift-only).
- Dependabot configuration for gomod, npm, github-actions and docker groups.
- Weekly canary CI workflow (latest Kind node image, newest console).

### Changed

- Lower `pollInterval`/`checkExistInterval` minimums from 1h to 10m (CRD
  validation and runtime clamps); values below the recommended 1h emit
  `ShortPollInterval`/`ShortCheckExistInterval` warning events on the
  MirrorTarget.

### CI

- Parallelized PR CI: 4-leg build matrix with per-component scan/export and a
  collect job, e2e split into a 2-suite matrix on separate Kind clusters,
  plugin build/scan/smoke-test consolidated into one `plugin-ci` job; npm,
  Docker layer and Go build caching added.
- Release workflow: lint, bundle validation, semver gate and manual dispatch;
  draft PRs to Red Hat community-operators-prod and operatorhub.io
  community-operators on stable releases; GitHub App credentials for the
  catalog PR job.
- Concurrency cancel, path filters and job timeouts in PR CI; multi-arch
  build timeout raised to 60 minutes (cold-cache QEMU arm64 builds take
  ~31 min); silent `go mod tidy` replaced with drift checks and the PR console
  matrix reduced.

### Fixed

- Release pipeline: the bundle-validation step in the release `test` job
  resolved Makefile-default image refs (`…:v0.0.2`) and failed with
  `MANIFEST_UNKNOWN` in every run since #231 — the step now pins the last
  released images and skips digest pinning (the published bundle is built
  with digest-pinned refs in the `build-bundle` job) (#249).

## [v0.1.6] - 2026-10-05

### Added
- CSV now carries a `metadata.annotations.description`, satisfying the
  community-operators `check_required_fields` static check.

### Changed
- CI validates bundles with the `operatorhubv2`, `capabilities` and
  `categories` validators (single set-based selector) instead of the
  deprecated `operatorhub` validator, per the Red Hat operator-pipelines
  recommendation.

## [v0.1.5] - 2026-10-03

### Changed
- Cover Light and Dark through the real Console theme preference for all five
  plugin profiles. Use plugin-scoped PF5/PF6 semantic color mappings, correct
  native-select theme overrides and measured contrast regressions, and capture
  theme-specific browser screenshots and contrast evidence.
- Rename the pending-and-failed image page to **Pending & Failed Images**, preserving
  existing `/failed` and `/failures` URLs and state-specific **Failed** labels.
- Build five Console plugin images for OpenShift **4.18–4.22**, each with pinned
  matching SDK, React, Router, and PatternFly dependencies. Select the image from
  the Console ClusterOperator version and remove incompatible plugin deployments.
- Exercise all plugin routes, detail tabs, dialogs, and write actions against each
  matching real Console in CI; include underscore-prefixed webpack chunks in the
  embedded plugin assets.
- Make action labels and feedback consistent, distinguish Recollect from Force
  Resync, clarify target-image references and partial failures, and add a standalone
  mock UI workflow without a cluster or backend.
- Build and scan controller, manager, and worker release images in parallel.
  Aggregate their manifest-list digests only after successful scans and
  attestations, before publishing the bundle and GitHub release.
- Scan all five Console plugin variants in CI with Syft SBOMs and Grype.
  Release scans separately cover the `linux/amd64` and `linux/arm64` child
  digests for components, plugin variants, and the bundle; attach keyless
  cosign SBOM and supplied OpenVEX attestations to the exact scanned digests.
  Apply the existing reviewed VEX statements to plugin scans and retain
  SBOMs, JSON/SARIF findings, and scanned-image metadata for 30 days.
  Embedded webpack dependencies may not be identifiable in final-image
  scans, so clean results do not establish complete frontend CVE coverage.

## [v0.1.4] - 2026-10-03

### Changed
- **Workers stream large image layers instead of buffering them to disk**:
  layers above 100 MiB used to be written to `/tmp/blob-buffer` before a
  monolithic `PUT`, because streaming them as one long `PUT` failed against
  Quay — once that request was cut off, Quay cancelled the upload session
  and regclient's chunked fallback on it ended in `BLOB_UPLOAD_UNKNOWN`.
  They are now streamed source → target as a chunked upload of 16 MiB
  `PATCH` requests (bounded memory, no disk I/O, failed chunks are resent and
  resumed at the offset the registry reports). Layers ≤ 100 MiB keep using a
  streamed monolithic `PUT`. The worker's second copy attempt falls back to
  the previous disk-buffered strategy (`MirrorClient.CopyImageBuffered`), so
  `spec.workerStorage` remains meaningful as fallback scratch space.
- Prepare the toolchain for OperatorHub.io and the OpenShift community catalog:
  Go 1.27.1 (including digest-pinned builder and devcontainer images), Operator
  SDK 1.42.3, opm 1.74.0, controller-gen 0.22.0, and kustomize 5.8.2.
- Download the pinned Operator SDK and opm with checksum verification instead
  of silently using an older system installation.
- Update Go dependencies to compatible current versions, including Kubernetes
  0.37.1, controller-runtime 0.25.2, operator-registry 1.74.0, Helm 4.3.0,
  regclient 0.11.6, and sigstore 1.11.0. Keep kube-openapi at the revision
  required by Kubernetes 0.37.1; its newer development revision uses incompatible
  structured-merge-diff types. Keep cel-go at 0.31.0 because the next version
  changes its module path.
- Use golangci-lint 2.14.0 locally and in CI for Go 1.27 support, preserving
  inline Kubernetes resource and test-fixture literals with the new goconst
  analyzer. Replace controller-runtime's deprecated API scheme builder with
  Kubernetes runtime registration.
- Regenerate CRDs, the bundle, and scorecard configuration with the updated
  tooling, including the previously missing MirrorExport bundle CRD and its
  display metadata.
- Leave all console UI and browser smoke-test dependency versions unchanged;
  the UI dependency set is coupled to the OpenShift console runtime.
- Migrate the Helm resolver to the Helm 4 SDK while retaining support for
  v2 chart archives and the existing HTTP/OCI download paths. Neither
  containerd v1 nor the unmaintained `golang.org/x/crypto/openpgp` packages
  remain in the operator binaries' dependency graph. containerd v1 still
  appears in the module graph through operator-registry's own tests, not
  through production code. Retain the historical VEX product statements
  and document this distinction.

---

## [v0.1.3] - 2026-09-29

### Changed
- **CI: OLM upgrade e2e test replaced by bundle validation**: the
  `olm-upgrade` e2e phase installed the previous release's bundle from GHCR
  and upgraded it via `operator-sdk run bundle-upgrade`. It broke whenever a
  release tag was pushed while its `release.yml` run hadn't published the
  bundle yet (`manifest unknown`), tested a semver downgrade (the CI bundle
  was always `0.0.99`), and created its MirrorTarget only after the upgrade,
  so it never checked that existing resources survive one. Removed the test,
  the phase and the local `kind-registry` it needed; the
  `build-bundle-check` job now runs `make bundle` (default
  `operator-sdk bundle validate`) plus
  `operator-sdk bundle validate --select-optional suite=operatorframework`
  before building the bundle image.

### Fixed
- **Helm charts stored in OCI registries (#187)**: repositories whose
  `index.yaml` points at `oci://` archives (e.g. Bitnami) failed with
  `unsupported protocol scheme "oci"`, because charts were only fetched
  over HTTP. The Helm resolver now pulls `oci://` charts through the
  manager's registry client (same credentials and insecure-host handling as
  images). It picks the chart layer by media type (current and Helm
  3.0–3.7). `oci://` repository URLs are supported too, with an explicit
  chart version.
- **ImageSet stayed `Ready=False/Unbound` after being bound; resolves were
  not recorded (#189)**: the manager records a resolve (ObservedGeneration,
  LastSuccessfulPollTime, the Ready condition) only when the ImageSet status
  is dirty, and a resolve did not mark it dirty. Unless a worker callback
  happened in the same tick, the resolve was not recorded, `shouldResolve()`
  stayed true so the ImageSet was re-resolved on every tick, and `Ready` kept
  the controller's "no MirrorTarget references ImageSet …" from before the
  binding. A resolve now marks the status dirty. The ImageSet controller also
  replaces a stale `Unbound` with `Ready=False/Resolving` as soon as a
  MirrorTarget references the ImageSet, until the manager's first resolve
  sets its own condition.
- **Monitoring reconciler errored forever on plain Kubernetes (#188)**: it
  created the dashboard ConfigMap in `openshift-config-managed` on every
  reconcile, which fails where that namespace does not exist — about one
  `Reconciler error` per minute, and `oc_mirror_reconcile_errors_total`
  (with the `OCMirrorReconcileErrors` alert) was never zero. The dashboard is
  now only created when the OpenShift console API (`console.openshift.io`
  ConsolePlugin) exists, the same check the console-plugin reconciler uses.
- **`insecure: true` targets: drift check spoke HTTPS; real copy errors were
  hidden (#186, #190)**: the manager built its drift-check and signature
  clients without the target's insecure host, so against an HTTP-only
  registry every check failed with "server gave HTTP response to HTTPS
  client" and was treated as "assuming present" — images deleted from the
  target were never re-mirrored. The manager now passes the target host as
  insecure when `spec.insecure` is set (the client cache is keyed by the
  insecure-host set, so an insecure and a secure client are never mixed
  up). Separately, every `MirrorClient` call with an insecure-host fallback
  returned only the fallback's error when both legs failed, so any failure
  against an HTTP-only registry — e.g. a copy rejected for an unrelated
  reason — surfaced as the same HTTPS transport error; both errors are now
  kept (HTTP first), and no fallback runs once the context is done. Drift
  checks that cannot reach the registry are counted in the new
  `oc_mirror_manager_drift_check_errors_total` metric.
- **Drift sweep: checks failed with "context deadline exceeded" against a
  busy target registry**: the sweep ran 20 checks in parallel, but regclient
  allows only 3 concurrent requests per registry, so the rest queued inside
  regclient, together with regclient's per-host backoff after 429/5xx
  responses, while their 2-minute per-check deadline was already running.
  Those checks were logged as `CheckExist error … context deadline exceeded
  – assuming present` and the images went unchecked until the next sweep.
  The sweep now runs 3 checks in parallel (the same effective throughput),
  and checks that still time out are retried once at the end of the sweep
  before falling back to "assuming present".
- **e2e: controller-runtime logger never set**: catalog FBC e2e tests call
  `FilterFBC`, which logs via `pkg/oclog`; the suite never called
  `logf.SetLogger`, so controller-runtime printed a
  "log.SetLogger(...) was never called" stack trace and dropped the lines.
  `BeforeSuite` now sets a zap logger writing to `GinkgoWriter`.

---

## [v0.1.2] - 2026-09-29

### Added
- **Multi-architecture release payload** (`platform.architectures: [multi]`):
  the manifest-list payload Cincinnati returns for `arch=multi` is now
  mirrored. Release metadata is read from the `linux/amd64` member (or the
  first one), and every component manifest list is mirrored with all its
  platforms. Before, resolution failed with "no manifest found for
  linux/multi" (#177).
- **Select individual operator bundles by name** (`packages[].bundles`,
  oc-mirror v2 parity): a package can pin an exact set of bundles that do not
  form a contiguous version range. The filtered catalog keeps exactly those
  bundles (plus their dependencies) and repairs the upgrade graph so every
  channel keeps a single head.
- **Pin bundles from the console plugin**: the catalog browser has a
  "Pin specific bundles" toggle per package that writes `packages[].bundles`.

### Fixed
- **FBC files over 64 MiB were silently truncated (#181)**: catalog
  extraction read every `configs/` file through a 64 MiB `LimitReader`, so
  larger files (up to ~190 MiB in `redhat-operator-index` v4.16) were cut off.
  The whole catalog then failed with a bare "unexpected EOF", or a package was
  dropped silently. The cap is now 512 MiB per file, and a file over it fails
  the catalog with an explicit error.

### Security
- **VEX re-pinned to containerd v1.7.36**: after the Dependabot bump the
  `not_affected` statements for GO-2026-5064, GO-2026-5338 and GO-2026-5622
  no longer matched, and the release scan failed. v1.7.36 has no fix for the
  v1 module; the vulnerable CRI checkpoint/restore code is still never
  reached.

---

## [v0.1.0] - 2026-09-24

### Added
- **Every configured release architecture is mirrored (#136)**:
  `platform.architectures` used to resolve only its first element. Each
  architecture now gets its own Cincinnati graph, verification and
  `<version>-<arch>` tags.
- **Configurable retry budget with backoff (#144)**: failed images are
  retried after an exponential backoff (1 min doubling up to 1 h, ±10 %
  jitter) instead of on every tick. The budget is set with
  `MirrorTarget.spec.maxRetries`.
- **Manager readiness probe (#145)**: `/readyz` reports ready only once the
  status API listens, so workers no longer report to a manager that cannot
  accept them yet.
- **Worker pods spread across nodes**: a preferred pod anti-affinity
  distributes concurrent workers over nodes; with too few nodes they still
  share.

### Changed
- **Worker and cleanup logic moved into `pkg/mirror/worker` and
  `pkg/mirror/cleanup` (#173)**: both binaries are thin wrappers around them.
- **Documentation restructured around one reading path (#168).**

### Fixed
- **Images the drift sweep finds missing are re-mirrored (#129)**, and a
  drift result is never applied to an entry that changed in the meantime
  (#149).
- **Recollect** now reliably retries failed images and rebuilds catalogs
  (#135), and spec metadata of existing entries is refreshed on resolve
  (#130).
- **Cleanup safety**: stale orphans can no longer delete images that are
  needed again (#133), and cleaning up a tag reference deletes only that tag
  (#132).
- **ImageSets removed from a MirrorTarget** are no longer worked on
  (#131). The state of an ImageSet named like its MirrorTarget is kept
  (#139). Spec metadata is kept per owner for shared destinations (#160).
- **Rollouts never run two managers at once (#137).** A MirrorExport whose
  spec changed before a render succeeded is rebuilt (#138). The resolution and
  build signatures cover all relevant fields (#134).
- **Worker status reports are queued (#170)** so they never wait on the
  reconcile lock. The controller no longer decodes every state ConfigMap for
  the MirrorTarget totals (#171).
- **MirrorTarget spec edits from the console are merge patches (#151)**, and
  workers no longer get an empty pull secret. The source catalog is stored
  explicitly on image entries (#146).

### Security
- **Unauthenticated write path of the Resource API closed (#141)**: the
  manager ran its own copy of the Resource API with the coordinator service
  account, reachable on port 8081 from every source. Without a token it fell
  back to that service account, so anyone reaching the manager pod could
  change what gets mirrored. The embedded API was removed from the manager.

---

## [v0.0.47] - 2026-09-24

### Fixed
- **Manager could hang on a stalled registry connection**: registry,
  Cincinnati and cosign calls had no deadline. A hung drift check blocked
  every later sweep, and a hung resolve blocked the whole reconcile loop.
  Each drift check is now bounded to 2 minutes and each resolve to one hour
  (retried on the next tick on timeout).

---

## [v0.0.46] - 2026-09-24

### Fixed
- **Operator catalogs could still offer bundles that were not mirrored yet**:
  - *Digest/state race*: the manager writes a newly resolved catalog digest
    onto the ImageSet as soon as it resolves it, but that digest's `Pending`
    entries only reach the imagestate ConfigMap at the end of the tick. A
    catalog build started in between (poll expiry, recollect, a job
    re-creation) saw the old, fully `Mirrored` state and pinned the *new*
    digest. The manager now records the resolved catalog digests on the
    ImageSet's imagestate ConfigMap itself
    (`mirror.openshift.io/resolved-catalog-digests`), written in the same
    update as the entries, and the controller pins builds to that — so it
    can never pair a digest with image entries from a different resolution.
  - *Recollect bypassed the gate*: the `recollect` annotation opened the
    catalog-build gate without any mirroring check. It now only requests a
    rebuild, which waits like any other.
  - *Gate scope*: a catalog build (or deleting an existing job to rebuild) now
    requires that **no image of the ImageSet** is pending — release,
    operator, additional and Helm images alike — not just operator-origin
    ones. This applies to every job creation, including a second catalog's
    job while another one is already running.
  - *Missing rebuild triggers*: the build signature was never recorded on a
    first build, so a later package change did not trigger a rebuild, and a
    changed upstream catalog digest only did on poll expiry. The controller
    now records the signature and resolved-digest fingerprint
    (`mirror.openshift.io/catalog-build-digests`) of every build and rebuilds
    — once nothing is pending — when either changes. Catalogs built by an
    earlier version are rebuilt once.
  - The controller now also watches the per-ImageSet imagestate ConfigMaps
    (it only mapped the legacy per-MirrorTarget name), so the build starts as
    soon as the last image is mirrored.

### Security
- **VEX re-pinned after dependency bumps**: the `not_affected` statements for
  containerd GO-2026-5064 / GO-2026-5338 / GO-2026-5622 and x/crypto
  GO-2026-5932 named the exact module versions they were triaged against
  (`containerd@v1.7.33`, `x/crypto@v0.53.0`), so the containerd bump to
  v1.7.35 made them stop matching and the release image scan failed on the
  two Critical findings. Re-triaged against `containerd@v1.7.35` and
  `x/crypto@v0.55.0`: still only containerd's client packages (`remotes`,
  `content`, `images`, …, pulled in by Helm's OCI registry client) are
  linked into any binary — no CRI plugin or checkpoint/restore code — and
  the v1 module line still has no fixed version. Dropping containerd
  entirely requires Helm ≥ 3.21, which in turn requires Go 1.26 and
  k8s.io 0.36+; that upgrade is tracked separately.

---

## [v0.0.45] - 2026-09-09

### Added
- **Operator bundle images are mirrored ahead of their related images**: the
  manager now tags each operator-origin imagestate entry with
  `isBundleImage` (true for a bundle's own container image, false for the
  operand/related images it references) and dispatches pending bundle
  images to worker batches before anything else. OLM installs/upgrades to
  the bundle image directly, so this both gets operators usable sooner and
  reaches the `CatalogReady` mirroring gate (which waits on every
  operator-origin image) faster overall.

### Fixed
- **Catalog build gate could still open on a stale imagestate scan**: the
  `CatalogReady` gate required every operator-origin imagestate entry to be
  `Mirrored`/`PermanentlyFailed`, cross-checked against the current spec via
  per-entry signatures — but that cross-check was itself skipped once any
  legacy (pre-signature) entry was present, and only ever covered
  signature-bearing entries otherwise. `operatorImagesMirrored` now also
  requires `ImageSet.Status.ObservedGeneration == ImageSet.Generation`
  before considering the scan authoritative: the manager only advances
  `ObservedGeneration` once it has cleanly (re-)resolved the *whole* current
  spec generation, so this closes the gap unconditionally instead of relying
  on signature bookkeeping that could be bypassed.

### Security
- **Go toolchain bumped 1.25.7 → 1.25.13**, resolving 26 reachable
  standard-library vulnerabilities flagged by `govulncheck` (call-graph
  confirmed as actually reachable from this codebase, not just present in
  `go.sum`). All five `Dockerfile*` base images were re-pinned to
  `golang:1.25.13` by digest (verified against the `Docker-Content-Digest`
  registry API response and a local `sha256sum` of the downloaded manifest
  before pinning). The remaining `govulncheck` findings
  (`golang.org/x/crypto/openpgp` — GO-2026-5932; `containerd` —
  GO-2026-5622, GO-2026-5338, GO-2026-5064) are third-party modules with no
  upstream fix available and are unaffected by this change; they are
  already triaged as `not_affected` in `vex/oc-mirror-operator.openvex.json`.

---

## [v0.0.44] - 2026-08-16

### Added
- **Working ESLint setup for the console plugin UI**: `ui/package.json` had a
  `lint` script and `eslint`/`typescript-eslint` as devDependencies, but no
  `eslint.config.js` (ESLint v9 requires flat config), so `npm run lint`
  failed immediately, and no CI job ever ran it. Added `ui/eslint.config.js`
  (typescript-eslint recommended rules + the two classic
  `eslint-plugin-react-hooks` correctness rules — not its v7 "recommended"
  preset, which bundles React Compiler-oriented rules that don't apply to
  this React 17 codebase and would just be noise) and a `ui-lint` job in
  `.github/workflows/lint.yml` that runs `npm run lint` and a `tsc --noEmit`
  type-check on every push/PR. Also removed a handful of pre-existing dead
  code the new lint config surfaced (an unused `post()` helper in
  `api/client.ts`, unused imports/a dead function in `CatalogBrowser.tsx`)
  and replaced `React.FC<any>` with `React.FC<Record<string, unknown>>` in
  the plugin's thin page-wrapper components.
- **MirrorTarget settings editable from the console plugin**: `registry`,
  `insecure`, `authSecret`, `concurrency`, `batchSize`, `pollInterval`, and
  `checkExistInterval` had no write path at all — the resource API only
  exposed read-only MirrorTarget endpoints. Added `GET`/`PATCH
  /api/v1/targets/{namespace}/{name}/spec` and a "Settings" tab on the
  MirrorTarget detail page. More infrastructure-oriented fields (`expose`,
  `proxy`, `caBundle`, `workerStorage`, pod resources/tolerations) remain
  `kubectl`/YAML-only.
- **Operator catalog list editable from the console plugin**: previously only
  package filters for an already-resolved catalog could be edited (via
  `.../catalogs/{slug}/packages`) — adding, removing, or reconfiguring
  (`targetCatalog`/`targetTag`/`full`/`skipDependencies`) a catalog itself
  required `kubectl`. Added `GET`/`PATCH
  /api/v1/imagesets/{namespace}/{name}/operators` and an "Operators" tab on
  the ImageSet detail page. Saving preserves existing package filters and
  cosign signature verification config for catalogs that are kept (matched by
  catalog reference), since those aren't part of this wire format.
- **`requireSignedImages` toggle in the console plugin**: added `GET`/`PATCH
  /api/v1/imagesets/{namespace}/{name}/settings` and a switch in the
  ImageSet Overview tab.
- **Additional Images editable from the console plugin**: `spec.mirror.additionalImages`
  had no `GET`/`PATCH` API endpoint or UI, unlike Helm repositories and blocked
  images, which already had both. Added `GET`/`PATCH
  /api/v1/imagesets/{namespace}/{name}/additional-images` and a new
  "Additional Images" tab on the ImageSet detail page for adding, editing, and
  removing entries (name, optional target repo, optional target tag).
- **Force Resync trigger**: a new `mirror.openshift.io/force-resync`
  one-shot ImageSet annotation (and matching `PATCH
  .../force-resync` API endpoint / "Force Resync" button in the console
  plugin) resets every image owned by the ImageSet back to `Pending`,
  independent of its current state — including images already `Mirrored` —
  so all of them are re-verified and re-transferred to the target registry.
  Unlike the existing `recollect` trigger, which only forces re-resolution of
  the upstream content list and leaves already-mirrored images untouched,
  this is for recovering from target-registry data loss or suspected
  corruption of previously-mirrored content.

### Fixed
- **IDMS/ITMS entries kept a tag on the source repository for images
  resolved to both a tag and a digest** (e.g. `repo:v1.2@sha256:...`, as
  produced by Helm-templated and some catalog bundle image references):
  `GenerateIDMS`/`GenerateITMS` derive each entry's `source` field via
  `repoOnly`, which only stripped a digest when a reference carried both a
  tag and a digest, silently leaving the tag on the reported repository. The
  `source` field of an `ImageDigestMirrorSet`/`ImageTagMirrorSet` entry must
  be a bare repository — one with a lingering tag is rejected as invalid by
  the cluster. `splitImageRef` now always strips both, in either order.

---

## [v0.0.40] - 2026-08-08

### Fixed
- **Tag-referenced `additionalImages` never picked up upstream changes**:
  once mirrored, an additional image's imagestate entry stayed `Mirrored`
  forever — `CollectAdditional` re-enumerates the spec on every resolve, but
  its destination is a fixed, user-chosen path (unlike release/operator
  images, which are content-addressed and get a new destination whenever
  their source digest changes), so a mutable tag moving upstream was
  invisible to the manager and never re-mirrored. The manager's existing
  periodic CheckExist sweep now also resolves the current upstream digest for
  such entries and compares it against the digest recorded when the image was
  last mirrored (`ImageEntry.SourceDigest`, populated for free from the
  digest the worker already resolves to verify its copy); a mismatch resets
  the entry to `Pending` for a fresh mirror. Digest-pinned additional images
  (`@sha256:...`) are unaffected, since they can't drift.

---

## [v0.0.39] - 2026-07-28

### Fixed
- **Console plugin crashed on the ImageSets and Mirror Targets pages on
  OpenShift 4.19–4.21 ("Minified React error #130" in `@patternfly/react-table`
  components)**: lowering `@console/pluginAPI` to `>=4.19.0-0` let the plugin
  load on these console versions, but the plugin was still built against
  `@openshift-console/dynamic-plugin-sdk(-webpack)@4.22-latest`, React 18, and
  react-router 7 — none of which match what those console versions actually
  federate at runtime, so any page using the shared/dynamic PatternFly `Table`
  components (`ImageSetList`, `MirrorTargetList`) rendered `undefined`
  elements and crashed. The plugin now builds against
  `@openshift-console/dynamic-plugin-sdk(-webpack)@4.19-latest`, React 17,
  `react-router-dom` v5 (via `react-router-dom-v5-compat` for the v6-style
  `Link`/`useParams`/`Routes` API the pages already used), and
  `@patternfly/react-core`/`react-icons`/`react-table` pinned to `6.2.2` —
  matching exactly what `frontend/package.json` on the `openshift/console`
  `release-4.19` branch pins, verified directly against that source rather
  than assumed. (A looser `^6.4.3` range had let npm resolve PatternFly
  6.6.0, which calls `React.useId` — a React 18-only hook not present in
  6.2.2 — and would have broken the standalone dev harness; console 4.19's
  own pinned combination of React 17 + PatternFly 6.2.2 has no such call.)
  `validateSharedModules` is re-enabled in `webpack.plugin.js` so future
  dependency drift is caught at build time instead of shipping a runtime
  crash.

---

## [v0.0.38] - 2026-07-23

### Fixed
- **Catalog build launched immediately when adding an operator to an
  ImageSet**: the mirroring-complete gate only inspected the imagestate
  ConfigMap, which still reflected the previously resolved spec (typically
  all `Mirrored`). Adding a new operator therefore triggered the filtered
  catalog rebuild instantly — before the manager had even enumerated the new
  operator's bundle/operand images — so clusters consuming the catalog could
  be offered an update whose bundle image did not yet exist in the target
  registry. The gate now additionally requires that every operator entry of
  the *current* spec has been resolved into the imagestate (matched via its
  per-entry signature) before mirroring counts as complete; the build then
  waits until those images are actually `Mirrored`/`PermanentlyFailed`.
  Legacy state entries written before per-entry signatures existed are
  exempt until the next resolve adopts signatures.
- **Console plugin degraded: "Failed to resolve dependencies of plugin
  oc-mirror-operator"**: the plugin manifest required
  `@console/pluginAPI >= 4.22.0-0`, so the console-operator refused to load
  the plugin on any cluster older than OpenShift 4.22. The requirement is
  now `>= 4.19.0-0` (4.19 is the oldest console shipping the PatternFly 6
  runtime the UI is built against).

---

## [v0.0.37] - 2026-07-23

### Changed
- **Catalog image build is faster and idempotent**:
  - Only the `linux/amd64` platform of a multi-arch source catalog is
    downloaded (previously all platforms were pulled and then discarded).
  - The build is now deterministic: the image config no longer embeds a
    wall-clock timestamp, so identical inputs (source digest + filter config)
    produce a byte-identical manifest. When the target reference already
    points at exactly that manifest, the build exits early without uploading
    anything.
  - Individual blobs (kept source layers, FBC overlay layer, image config)
    already present in the target repository are skipped via HEAD probes.
  - Kept source layers upload in parallel (bounded at 3 concurrent uploads).
  - The FBC overlay layer is streamed directly into gzip while hashing,
    instead of buffering the uncompressed tar in memory.
  - The graph-data image build likewise downloads only `linux/amd64` of its
    base image.

### Fixed
- **Filtered catalog unservable: "multiple channel heads found in graph"**:
  Heads-only filtering selected the head bundle of every channel, but channel
  trimming then kept any globally selected bundle in every channel it appeared
  in. For catalogs whose aggregate channel (e.g. `stable`) also lists the heads
  of per-minor stream channels (`stable-3.0`, `stable-3.1`, …) as historical
  entries — such as `servicemeshoperator3` — the aggregate channel ended up
  with one head per stream and `opm serve` refused to rebuild its cache,
  making the entire catalog (and every operator in it) uninstallable. Channel
  entries are now selected strictly per channel, and the `replaces` chain of
  the surviving entries is repaired across dropped entries (nearest kept
  ancestor becomes the new `replaces`, dropped intermediates are recorded in
  `skips`), matching oc-mirror v2's channel filtering semantics. Filtering can
  no longer introduce additional channel heads.

---

## [v0.0.34] - 2026-07-08

### Added
- **Release Signature Verification**: Release payload GPG signatures downloaded
  from `mirror.openshift.com` are now cryptographically verified against the
  Red Hat release signing keys (fetched verbatim from
  `github.com/openshift/cluster-update-keys`, the same keys the
  cluster-version-operator trusts) before mirroring. A release node whose
  signature cannot be downloaded, fails verification, or has expired is
  skipped rather than silently mirrored. New per-channel
  `skipSignatureVerification` field opts out for test environments and
  `type: okd`/CI-nightly channels (whose signatures live in a different store
  this operator doesn't query). Editable from the console plugin's Release
  Browser.
- **Operator Catalog Signature Verification**: New optional
  `operators[].signatureVerification.publicKeySecretRef` verifies a catalog
  image's cosign/sigstore signature (against a caller-supplied PEM public key,
  read from a Secret in the ImageSet's namespace) before every resolution.
  Unlike release payloads, there is no single trusted signer for third-party
  catalogs, so this is opt-in rather than on-by-default. A catalog that fails
  verification is skipped for that pass — its previously mirrored state is
  carried over — and retried on the next poll.
- **GatewayAPI Exposure**: `spec.expose.type: GatewayAPI` now creates a
  `gateway.networking.k8s.io/v1` HTTPRoute attached to the Gateway referenced by
  `spec.expose.gatewayRef`, following the same create/update/cleanup pattern as
  the existing Route and Ingress exposure types. Requires the Gateway API CRDs
  to be installed and `gatewayRef.name` to be set; the controller reports a
  clear error condition when either is missing.
- **Helm Chart Mirroring**: `spec.mirror.helm.repositories` is now evaluated —
  previously the API types existed but the collector ignored them entirely.
  Charts are downloaded from their repository's `index.yaml`, fully rendered
  using the real `helm.sh/helm/v3` SDK (the same rendering pipeline `helm
  template` uses — not a static `values.yaml` scan, which would miss any
  chart that templates image references dynamically), and every rendered
  manifest is scanned via JSONPath for image references (built-in
  container/init-container paths plus per-chart `imagePaths`).
  `spec.mirror.helm.local` (charts already on disk) remains unimplemented —
  the manager pod has no general host filesystem access. Editable via a new
  REST endpoint (`GET`/`PATCH .../helm`) and a new "Helm" tab on the console
  plugin's ImageSet detail page.
- **Cincinnati Graph Data (OSUS)**: `spec.mirror.platform.graph: true` now
  actually builds and pushes a graph-data image — previously the field was
  UI-editable but had no backend effect. The manager downloads the current
  graph-data archive from `api.openshift.com`, builds a
  `registry.access.redhat.com/ubi9/ubi`-based OCI image with the data
  embedded (matching oc-mirror v2's format exactly), and pushes it to
  `<registry>/openshift/graph-image:latest` for consumption by the OpenShift
  Update Service (OSUS) in disconnected clusters. Rebuilds are throttled to
  the MirrorTarget's `pollInterval`, the same cadence as release/operator
  polling.
- **Blocked Images**: `spec.mirror.blockedImages` is now evaluated. Images whose
  registry-agnostic repository path matches a blocked name are removed from the
  resolved image set, regardless of whether they originated from a release, an
  operator catalog, or `additionalImages`. Already-mirrored images that become
  blocked are cleaned up from the target registry the same way a removed/narrowed
  ImageSet entry is, when `mirror.openshift.io/cleanup-policy=Delete` is set.
  Editable via a new REST endpoint (`GET`/`PATCH .../blocked-images`) and a new
  "Blocked Images" tab on the console plugin's ImageSet detail page.

### Changed
- **Operator catalog tag-to-digest drift**: `resolveOperatorSection` probed
  the catalog's digest via `GetCatalogDigest` for caching purposes, then
  separately re-pulled the catalog by its original tag reference in
  `ResolveCatalogFull`/`LoadFBC` — if the upstream tag moved between the two
  calls, the packages/images actually collected could silently correspond to
  different catalog content than the digest recorded in the cache
  annotation. `CatalogResolver.PinDigest` now rewrites the catalog reference
  to the exact digest probed before every subsequent pull in the same
  resolution pass, closing that window.
- **`AdditionalImage.TargetTag` was silently ignored**: `spec.mirror.additionalImages[].targetTag`
  was defined in the API and documented as working, but the collector never applied it —
  the destination always kept the source image's own tag (or whatever tag was baked into
  `targetRepo`). `TargetTag`, when set, now always overrides the destination tag,
  regardless of whether `targetRepo` is also set.
- **CheckExist HTTP 400 on HAProxy/nginx routes**: When the manager pod performs
  drift-check verification against a target registry exposed via an OpenShift Route
  (HAProxy) or Quay's nginx proxy, the `Authorization` Bearer token scope can grow
  beyond the proxy's header-size limit (~8 KB) after authenticating to many
  repositories in a single CheckExist cycle. HAProxy responds with `<BADREQ>` /
  HTTP 400, which previously caused all subsequent checks in the same window to be
  silently skipped. The manager now detects HTTP 400 responses and immediately
  force-refreshes the client cache so subsequent checks use a fresh, narrow-scope
  Bearer token.
- **Catalog rebuild triggered before bundle images are present**: After a catalog's
  upstream digest changed (new operator version), the controller triggered a catalog
  rebuild immediately via `alreadyBuilt=true` shortcut — even though the new bundle
  images were still in `Pending` state. Clusters that consumed the rebuilt catalog
  saw new operator versions available for install while the required images had not
  yet been mirrored to the target registry. The controller now re-gates the rebuild
  on `operatorMirroringComplete` (all operator images `Mirrored` or
  `PermanentlyFailed`) whenever a rebuild is triggered by a signature change or poll
  expiry.

---

## [v0.0.20] - 2026-05-09

### Added
- **OpenShift Console Plugin**: A new `ConsolePlugin` controller deploys a dedicated plugin pod (`oc-mirror-plugin`) into the operator namespace and registers it with the OpenShift Console. The plugin provides an integrated multi-page UI directly in the OCP web console — no external URL needed.
  - Pages: MirrorTarget overview, ImageSet detail (with image status), CatalogBrowser, Failed Images
  - Auto-deployed on OpenShift clusters; gracefully skipped on non-OCP Kubernetes
  - Plugin resources (Deployment, Service, ConsolePlugin CR, RBAC) are cleaned up via finalizer when the operator is uninstalled
- **CatalogBrowser — Per-Channel Import/Remove**: Clicking `+ Add` on a single channel now imports only that channel instead of the entire package. Clicking `×` on a channel in the filtered pane removes just that channel. The whole-package import button still exists to add all channels at once. The filtered pane shows each selected channel individually with its own remove button.
- **CatalogBrowser — All Channel Versions in Dropdowns**: The `minVersion`/`maxVersion` dropdowns now show all available operator versions in a channel, not just the channel-head. A `versions` field is added to `ChannelSummary` in the cached ConfigMap (sorted, deduplicated). Cache version bumped `v4 → v5` to force rebuild of existing caches.
- **CatalogBrowser — Version Constraints per Channel**: Version constraint (`minVersion`/`maxVersion`) can now be set per individual channel in addition to per package.
- **MonitoringReconciler**: Manages optional `ServiceMonitor`, `PrometheusRule`, and Grafana dashboard `ConfigMap` resources. Automatically creates/updates these when Prometheus Operator CRDs are present in the cluster.
- **Prometheus Metrics**: Operator controller, manager pods, and worker pods now expose Prometheus metrics (reconcile durations, mirroring progress, error counters).
- **Single-namespace mode**: Operator can be deployed in a single namespace without cluster-wide permissions. `ConsolePlugin` controller uses a watcher pattern to reconcile cluster-scoped `ConsolePlugin` CR without a `ClusterRole`.
- **React/TypeScript Console Plugin UI** (replaces embedded Go-served HTML dashboard):
  - Built with PatternFly v6, React 18, react-router v7
  - Separate `Dockerfile.plugin` and webpack build (`webpack.plugin.js`)
  - Published as `oc-mirror-plugin` container image
  - Dark theme support with PF v6 CSS variables; transparent backgrounds

### Changed
- **UIConfiguration CRD removed**: Replaced by the always-on `ConsolePlugin` controller. The CRD is no longer needed — the plugin is automatically enabled on OpenShift clusters.
- **DashboardReconciler merged into ConsolePlugin controller**: Unified reconciliation path for all plugin-related resources.
- **Operator catalog cache version**: Bumped from `v4` to `v5` to force re-population of the operator cache ConfigMaps with the new `versions` field.

### Fixed
- **Dark theme**: Removed hardcoded white background in `plugin-styles.css` and `ImageSetDetail` Tabs — plugin now correctly inherits the OCP console dark theme.
- **ConsolePlugin ownership**: Removed illegal namespace-scoped owner reference from the cluster-scoped `ConsolePlugin` CR; cleanup is now handled by a finalizer on the controller pod instead.
- **ConsolePlugin resource cleanup on deletion**: Added `pluginCleanupFinalizer` to ensure Deployment, Service, and ConsolePlugin CR are deleted when the operator is uninstalled.
- **react-router `Link` imports**: Downgraded SDK to 4.21.0 and fixed `Link`/`useParams` imports broken by react-router v7 module layout.
- **Docker build platform**: Added `--platform=$BUILDPLATFORM` to the Node.js build stage in `Dockerfile.plugin` to support cross-compilation from ARM hosts.
- **UI `node_modules` in Docker context**: Excluded `ui/node_modules` from Docker build context via `.dockerignore`.
- **ToolbarItem `align` prop**: Updated deprecated `alignEnd` → `alignRight` for PatternFly v6 compatibility.
- **Stale UIConfiguration CRD**: Removed leftover `UIConfiguration` CRD, ClusterServiceVersion entry, and bundle manifests from OLM bundle.
- **oauth-proxy removal**: Removed leftover oauth-proxy Deployment/Service/Secret from bundle kustomize config.
- **E2E tests**: Replaced hardcoded namespace strings with `operatorNamespace` variable; fixed `IMG_DASHBOARD → IMG_PLUGIN` env var references.

---

## [v0.0.15] - 2026-05-02

### Fixed
- **OLM upgrade e2e test**: The "build old bundle" step was reconstructing the bundle from the git tag using `git archive` + `docker build`. Because `config/manager/kustomization.yaml` is committed with dev-registry overrides (`quay.lab.brtrm.dev`), the rebuilt bundle referenced inaccessible images and caused `ImagePullBackOff`. The step now pulls the released bundle image directly from `ghcr.io` instead.
- **Bundle image tag format**: The old bundle pull used the `v`-prefixed git tag (e.g. `v0.0.14`) but ghcr.io bundle images are tagged without the `v` prefix (e.g. `0.0.14`), causing a 404. Fixed to use the version without prefix.
- **Incomplete `spec.relatedImages` in released bundle**: `operator-sdk generate bundle` with `USE_IMAGE_DIGESTS=false` only added the controller container to `spec.relatedImages`, silently dropping manager and worker. This caused `oc-mirror` to mirror only 2 images (bundle + controller) instead of all 3. The release workflow now uses `USE_IMAGE_DIGESTS=true` with real versioned image refs so operator-sdk pulls all three images, resolves them to digest refs, and writes all three into `spec.relatedImages` — matching local `make bundle` behaviour exactly.
- **IDE warnings**: Addressed deprecated API usages, resource leaks, and missing error handling surfaced by static analysis.

### Changed
- **Release workflow streamlined**: Merged the two-step "Regenerate bundle" + "Inject image digest" approach into a single `VERSION="${VERSION}" make manifests bundle` invocation. No placeholder images, no sed substitutions, no manual yq overrides needed.

---

## [v0.0.13] - 2026-05-02

This release split the operator into separate controller, manager and worker
images. The split was drafted as "0.1.0" (dated 2026-05-01) but shipped as
v0.0.13; its entries are merged into this section.

### BREAKING CHANGES
- **Container image split**: Operator now requires 3 separate container images instead of a single monolithic image:
  - `oc-mirror-controller` – Kubernetes operator controller
  - `oc-mirror-manager` – Per-MirrorTarget manager pod
  - `oc-mirror-worker` – Worker pods for image mirroring + cleanup subcommand
  - Old `oc-mirror-operator:v0.0.x` image is **deprecated**
- **Installation changes**: Helm charts, OLM bundles, and manual deployments must now reference 3 images instead of 1
- **Deployment procedure**: See [migration guide](docs/migration-v0.0-to-v0.1.md) for upgrade instructions

### Added
- **Modular component architecture**: Separated operator controller, manager orchestration, and worker execution into distinct binaries and container images for improved maintainability and independent scaling
- **Controller-only deployment**: `oc-mirror-controller` can now be deployed independently without embedding manager/worker code
- **Dedicated manager image**: `oc-mirror-manager` focuses solely on worker orchestration and ImageState management
- **Standalone worker pods**: `oc-mirror-worker` binary handles both ephemeral worker pods and cleanup job subcommand
- **Reduced image sizes**: Each modular image is smaller than the monolithic predecessor, enabling faster deployments
- **Separate RBAC roles**: Each component gets its own ServiceAccount and Role for least-privilege access
- **Improved testability**: Modular architecture makes unit testing and local development simpler
- **Helm chart enhancements**: Per-component image configuration and resource limits
- **Developer Guide**: New comprehensive documentation for building and deploying the operator in various environments (OpenShift, MicroShift, KinD, standard Kubernetes).
- **Image Status Redesign**: Completely redesigned the image mirroring status tab in the Web UI, providing a more condensed and intuitive view with status badges and registry tooltips.

### Changed
- **Documentation**: Updated README, user guide, and contributing guide for new 3-component architecture
- **Code organization**: Extracted manager and worker responsibilities into separate main.go entry points while preserving shared libraries in `pkg/mirror/`
- **CI/CD**: Build pipeline now produces 3 optimized images per release
- **Maintainability**: ~30 lines of duplicate code between manager/worker subcommands removed

### Fixed
- Registry connection pooling now isolated per component
- Token scope errors in Quay compatibility fixed (per-component credential isolation)
- **CSV RelatedImages**: Implemented dynamic detection and replacement logic in Kustomize to ensure modular images (manager, worker) are correctly included in the `relatedImages` section of the ClusterServiceVersion with their respective SHA digests.
- **Worker Storage Default**: Refactored worker storage to use node-local `emptyDir` by default for blob buffering. PVC-backed generic ephemeral volumes are now only provisioned if a `storageClassName` is explicitly specified.
- **UI Scroll Restoration**: Fixed a bug where the UI would jump to the top during the 30-second auto-refresh cycle. Scroll position is now preserved across refreshes.
- **UI Font Assets (404s)**: Fixed Red Hat font loading by correcting relative paths and adding a server-side redirect from `/ui` to `/ui/` for consistent path resolution.
- **CRD Spec Clean-up**: Removed `+kubebuilder:default` tag for storage size in the CRD to prevent the Kubernetes API from automatically injecting default values into the spec, while maintaining the 10 GiB fallback in the operator logic.

### Deprecated
- Single-binary deployment (`v0.0.x` and earlier) – **migrate to v0.1.0+** for modular deployment
- Old `oc-mirror-operator` Helm chart tag – use per-component tags in v0.1.0+
- Legacy deployment procedures using single `oc-mirror:vX` image

### Security
- Separated RBAC permissions reduce blast radius if one component is compromised
- Each pod type (controller, manager, worker) has minimal required permissions

### Documentation
- New: [Migration Guide](docs/migration-v0.0-to-v0.1.md) — upgrade from v0.0.x to v0.1.0
- Updated: README Architecture section with component overview
- Updated: User Guide installation and concepts sections
- Updated: Contributing guide build instructions for 3 images

---

## [v0.0.11] - 2026-04-26

### Added
- **Heads-only operator filtering (oc-mirror v2 compatible)**: When a package is
  listed without explicit channels or version ranges, only the channel head (latest
  version) of every channel is included — matching `oc-mirror v2` behaviour.
  Previously all versions of all channels were mirrored. To include more than just
  the head, use the new `previousVersions` field.
- **Head+N mode** (`spec.mirror.operators[].packages[].previousVersions`): New
  integer field (default `0`) that includes N older versions behind the channel
  head in heads-only mode. Example: `previousVersions: 2` mirrors the head plus
  the two preceding versions per channel.
- **Catalog packages endpoint**: New Resource Server endpoint
  `GET /resources/{imageset}/catalogs/{catalog}/packages.json` returns all
  packages, channels, and versions from the filtered catalog image. Requires
  `CatalogReady` condition (returns HTTP 409 if not built yet).
- **Upstream catalog packages endpoint**: New Resource Server endpoint
  `GET /resources/{imageset}/catalogs/{catalog}/upstream-packages.json` returns
  the full, unfiltered package list from the upstream source catalog. Useful for
  discovering available operators before configuring the ImageSet filter. No
  `CatalogReady` gate required.
- **TLS fallback for insecure registries**: When `insecure: true` is set on the
  MirrorTarget, the client tries plain HTTP first and falls back to HTTPS
  without certificate verification. This avoids a ~60 s TLS handshake timeout
  per request against HTTP-only registries.
- **Catalog build timing logs**: Each step of `BuildFilteredCatalogImage` now
  prints wall-clock time, elapsed seconds, and per-step duration
  (`[HH:MM:SS +Xs ΔXs]`) so CI logs reveal exactly where time is spent.

### Fixed
- **ImageSet polling stuck**: Fixed a bug where the poll clock got stuck after
  resolution errors and a race where ConfigMap deletions went undetected, leaving
  image state stuck on `Pending`.
- **Resource leak**: Closed an HTTP body that was leaked on successful mirror
  HEAD checks; ensured empty state ConfigMap is always created on first
  reconciliation.
- **ConfigMap state persistence**: Fallback linear search for hash-miss in
  `setImageStateLocked`; dirty flag re-set on save failure; worker
  `reportStatus` retries 3× with 2 s backoff.
- **Cache invalidation**: Operator resolution results are now tagged with a
  versioned cache token (`operatorCacheVersion`). Stale entries are invalidated
  on upgrade, preventing incorrect filtering results.
- **Cross-scheme blob transfers**: Replaced `BlobCopy` with explicit
  `BlobGet`+`BlobPut` to avoid indefinite hangs when transferring between OCI
  directory layout and remote registries (regclient server-side mount issue).
- **Per-operation push timeouts**: FBC layer push (5 min), config push (2 min),
  and manifest push (2 min) now have individual context deadlines instead of
  relying on the 20-minute parent context.
- **TLS fallback order**: Insecure registries now try HTTP first, falling back
  to HTTPS-skip-verify. The previous HTTPS-first order wasted ~60 s per
  BlobPut/ManifestPut when the target registry was HTTP-only (e.g. in-cluster
  `registry:5000`), causing 17+ minute stalls for catalog builds.
- **OLM upgrade test**: Corrected coordinator Role name from hardcoded
  `oc-mirror-coordinator` to `<mirrortarget-name>-coordinator`; added operator
  readiness checks after install and upgrade; improved diagnostic dumps.

### Changed
- **Catalog builder refactored to OCI layout**: Source catalogs are now
  downloaded once to a local OCI directory layout via `regclient.ImageCopy`.
  Layer classification and FBC extraction happen via fast local disk I/O,
  eliminating redundant blob downloads.
- **Unit test coverage ≥75%**: All 11 packages now meet the 75% minimum
  coverage threshold (controller 76.6%, catalog 76.0%, client 76.4%,
  imagestate 89.0%, state 86.4%, resources 88.1%, builder 97.1%, release 100%).
- **E2E test stability**: Improved test reliability with better diagnostic
  dumps, cleanup helpers, timeout handling, and label-based test filtering.
- **CI**: Merged the `e2e` and `e2e-olm-upgrade` workflow jobs into a single
  `e2e` job with two phases sharing one KinD cluster.
- **CI**: Removed all Gemini-based CI workflows (triage, code-review, dispatch).
- **CI diagnostics**: Failure dumps now cover both `oc-mirror-system` and
  `oc-mirror-operator` namespaces (pods, CSVs, deployments, roles, logs).

### Documentation
- Updated CHANGELOG, README, user guide, OLM upgrade guide, and API reference
  for all changes in this release.

---

## [v0.0.6] - 2026-04-23

### Fixed
- **Multi-MirrorTarget support**: RBAC resources (ServiceAccount, Role,
  RoleBinding) now use per-MirrorTarget names (`{name}-coordinator`,
  `{name}-worker`) instead of fixed names. This prevents ownership conflicts
  when multiple MirrorTarget CRs are deployed in the same namespace.
  **Migration**: old fixed-name resources (`oc-mirror-coordinator`,
  `oc-mirror-worker`) are orphaned after upgrade and must be deleted manually.
- **Proxy + Kubernetes API connectivity**: When a proxy is configured,
  `KUBERNETES_SERVICE_HOST` is now overridden to
  `kubernetes.default.svc.cluster.local` in all pod specs (manager, worker,
  catalog-builder). This ensures `client-go` uses the FQDN — which is already
  covered by the auto-injected NO_PROXY rules — instead of the bare ClusterIP
  that bypasses NO_PROXY matching.
- **`image:tag@sha256:digest` references**: Image references that combine a tag
  and a digest (e.g. `registry.example.com/image:v1.2.3@sha256:abc...`) are
  now parsed and handled correctly.
- **Gofmt**: Fixed extraneous blank line in `pkg/mirror/collector_test.go`.

### CI
- OLM upgrade e2e test: now builds a fake v0.0.2 bundle from the git tag and
  pushes both bundles to the local registry before testing the upgrade path.
- Removed stable-4.21 ImageSetConfiguration pipeline test fixture.

---

## [v0.0.5] - 2026-04-23

### Fixed
- **Release workflow**: Bundle manifests are now regenerated (`make bundle`)
  before the bundle image is built. Previously the pre-existing bundle directory
  was used, which could contain stale manifests from prior local development.

---

## [v0.0.4] - 2026-04-23

### Fixed
- **Operator icon**: Restored the operator logo in the base ClusterServiceVersion
  (`config/manifests/bases/oc-mirror-operator.clusterserviceversion.yaml`). The
  icon had been lost during a prior bundle-regeneration step.

### Testing
- Added an OLM upgrade end-to-end test that validates the full upgrade path from
  v0.0.1 to the current version via OLM subscription.

---

## [v0.0.3] - 2026-04-23

### Fixed
- **Bundle CSV**: Regenerated the OLM bundle CSV to include PVC permissions and
  the new feature RBAC rules added in v0.0.2. The v0.0.2 bundle had been built
  from stale manifests.

---

## [v0.0.2] - 2026-04-23

### Added
- **Operator channel/version filtering** (`spec.mirror.operators[].packages`):
  The catalog builder now filters the File-Based Catalog (FBC) to include only
  the packages, channels, and version ranges specified in the ImageSet. Previously
  the full upstream catalog was embedded in the built catalog image.
- **HTTP proxy support** (`spec.proxy`): Worker, manager, and catalog-builder
  pods inherit HTTP/HTTPS proxy settings from the MirrorTarget spec. Cluster-
  internal FQDN suffixes (`localhost`, `127.0.0.1`, `.svc`, `.svc.cluster.local`)
  are automatically added to `NO_PROXY` so in-cluster traffic always bypasses
  the proxy.
- **Custom CA bundle** (`spec.caBundle`): A ConfigMap containing a PEM CA bundle
  can be referenced and will be mounted into all pods with `SSL_CERT_FILE`
  pointing to it. Required for environments with corporate or private CAs.
- **Ephemeral worker PVC** (`spec.workerStorage`): Worker pods can use a
  dynamically-provisioned ephemeral PVC instead of the default 10 GiB `emptyDir`
  for the blob buffer volume. Required for mirroring very large images such as
  AI/ML model images.
- Apache 2.0 LICENSE added to the repository.

### Fixed
- **Catalog gate**: No longer blocks when a catalog build Job already exists;
  now waits for the running job to complete.
- **ResolveCatalog**: Always includes the catalog image itself in the resolved
  image set. Skips bundle extraction for empty package lists.
- **Release pipeline tagging**: Destination tags now use the per-node version
  from the release payload instead of a shared tag, avoiding tag collisions in
  multi-arch builds.
- **CI permissions**: All GitHub Actions workflow jobs use explicit least-
  privilege `permissions:` blocks (deny-all default).
- **Dependencies**: Updated indirect dependencies to resolve known CVEs.
- **E2E test reliability**: Fixed race conditions around manager pod deletion
  and the `recollect` annotation timing.

---

## [v0.0.1] - 2026-04-23

### Added
- **ImageSet CRD**: Declarative image mirror specification supporting OpenShift
  release channels, OLM operator catalogs, additional images, and Helm charts.
- **MirrorTarget CRD**: Target registry configuration binding one or more
  ImageSets. Provides aggregated status counters (total, mirrored, pending,
  failed) across all bound ImageSets.
- **Manager pod**: Per-MirrorTarget stateful manager that orchestrates worker
  pods, resolves upstream digests, tracks per-image state in a ConfigMap, and
  handles retries with exponential backoff.
- **Worker pods**: Parallel image mirroring with configurable concurrency
  (default 20) and batch size (default 10 images per pod).
- **OLM catalog builder**: Kubernetes Job that produces a filtered File-Based
  Catalog (FBC) image from upstream operator catalog sources.
- **Resource server**: HTTP endpoint per MirrorTarget exposing IDMS, ITMS,
  CatalogSource, ClusterCatalog, and release signature manifests for
  disconnected cluster post-mirror configuration.
- **Exposure types**: Route (auto-created on OpenShift), Ingress, GatewayAPI,
  or plain ClusterIP Service for the resource server.
- **Retry and permanent-failure logic**: Per-image retry counter; images that
  exhaust retries are marked `PermanentlyFailed`. The `recollect` annotation
  resets all images for a fresh re-resolution.
- **Cleanup policy**: `mirror.openshift.io/cleanup-policy: Delete` annotation
  triggers image deletion from the target registry when an ImageSet is removed
  from `spec.imageSets`.
- **Pull secret support**: Both `username`/`password` and `.dockerconfigjson`
  Secret formats are supported for the target registry.
- **Security hardening**: Read-only root filesystem, no privilege escalation,
  dropped capabilities, non-root UID/GID, NetworkPolicy restricting pod-to-pod
  traffic, and RBAC with least-privilege service accounts.
- **OLM bundle**: Full OLM bundle (CSV, CRDs, RBAC) for installation via the
  Operator Lifecycle Manager.
- **E2E test suite**: Ginkgo/Gomega end-to-end tests for a KinD cluster
  covering the full mirroring lifecycle.

[Unreleased]: https://github.com/mariusbertram/oc-mirror-operator/compare/v0.2.0...HEAD
[v0.2.0]: https://github.com/mariusbertram/oc-mirror-operator/compare/v0.1.15...v0.2.0
[v0.1.15]: https://github.com/mariusbertram/oc-mirror-operator/compare/v0.1.14...v0.1.15
[v0.1.14]: https://github.com/mariusbertram/oc-mirror-operator/compare/v0.1.13...v0.1.14
[v0.1.13]: https://github.com/mariusbertram/oc-mirror-operator/compare/v0.1.12...v0.1.13
[v0.1.12]: https://github.com/mariusbertram/oc-mirror-operator/compare/v0.1.11...v0.1.12
[v0.1.11]: https://github.com/mariusbertram/oc-mirror-operator/compare/v0.1.10...v0.1.11
[v0.1.10]: https://github.com/mariusbertram/oc-mirror-operator/compare/v0.1.9...v0.1.10
[v0.1.9]: https://github.com/mariusbertram/oc-mirror-operator/compare/v0.1.8...v0.1.9
[v0.1.8]: https://github.com/mariusbertram/oc-mirror-operator/compare/v0.1.7...v0.1.8
[v0.1.7]: https://github.com/mariusbertram/oc-mirror-operator/compare/v0.1.6...v0.1.7
[v0.1.6]: https://github.com/mariusbertram/oc-mirror-operator/compare/v0.1.5...v0.1.6
[v0.1.5]: https://github.com/mariusbertram/oc-mirror-operator/compare/v0.1.4...v0.1.5
[v0.1.4]: https://github.com/mariusbertram/oc-mirror-operator/compare/v0.1.3...v0.1.4
[v0.1.3]: https://github.com/mariusbertram/oc-mirror-operator/compare/v0.1.2...v0.1.3
[v0.1.2]: https://github.com/mariusbertram/oc-mirror-operator/compare/v0.1.0...v0.1.2
[v0.1.0]: https://github.com/mariusbertram/oc-mirror-operator/compare/v0.0.47...v0.1.0
[v0.0.47]: https://github.com/mariusbertram/oc-mirror-operator/compare/v0.0.46...v0.0.47
[v0.0.46]: https://github.com/mariusbertram/oc-mirror-operator/compare/v0.0.45...v0.0.46
[v0.0.45]: https://github.com/mariusbertram/oc-mirror-operator/compare/v0.0.44...v0.0.45
[v0.0.44]: https://github.com/mariusbertram/oc-mirror-operator/compare/v0.0.40...v0.0.44
[v0.0.40]: https://github.com/mariusbertram/oc-mirror-operator/compare/v0.0.39...v0.0.40
[v0.0.39]: https://github.com/mariusbertram/oc-mirror-operator/compare/v0.0.38...v0.0.39
[v0.0.15]: https://github.com/mariusbertram/oc-mirror-operator/compare/v0.0.13...v0.0.15
[v0.0.13]: https://github.com/mariusbertram/oc-mirror-operator/compare/v0.1.0...v0.0.13
[v0.0.11]: https://github.com/mariusbertram/oc-mirror-operator/compare/v0.0.10...v0.0.11
[v0.0.6]: https://github.com/mariusbertram/oc-mirror-operator/compare/v0.0.5...v0.0.6
[v0.0.5]: https://github.com/mariusbertram/oc-mirror-operator/compare/v0.0.4...v0.0.5
[v0.0.4]: https://github.com/mariusbertram/oc-mirror-operator/compare/v0.0.3...v0.0.4
[v0.0.3]: https://github.com/mariusbertram/oc-mirror-operator/compare/v0.0.2...v0.0.3
[v0.0.2]: https://github.com/mariusbertram/oc-mirror-operator/compare/v0.0.1...v0.0.2
[v0.0.1]: https://github.com/mariusbertram/oc-mirror-operator/releases/tag/v0.0.1
