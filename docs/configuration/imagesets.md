# Configuring ImageSets

An `ImageSet` describes **what** to mirror. It has four content sections — OpenShift
releases, operator catalogs, Helm charts, additional images — plus a block list and a
signature requirement. This page walks through each section with examples; every field
is listed in the [API reference](../reference/api.md#imageset).

**Contents**

- [Skeleton](#skeleton)
- [OpenShift and OKD releases](#openshift-and-okd-releases)
- [Operator catalogs](#operator-catalogs)
- [Additional images](#additional-images)
- [Helm charts](#helm-charts)
- [Blocked images](#blocked-images)
- [Requiring signed images](#requiring-signed-images)
- [How many ImageSets?](#how-many-imagesets)
- [Editing from the console plugin](#editing-from-the-console-plugin)

---

## Skeleton

```yaml
apiVersion: mirror.openshift.io/v1alpha1
kind: ImageSet
metadata:
  name: ocp-4-16
  namespace: oc-mirror-operator
spec:
  mirror:
    platform: { ... }          # OpenShift / OKD releases
    operators: [ ... ]         # OLM catalogs and packages
    helm: { ... }              # Helm chart images
    additionalImages: [ ... ]  # anything else
    blockedImages: [ ... ]     # exclusions applied to all of the above
    requireSignedImages: false
    architectures: [ ... ]     # copy only these architectures of multi-arch images
    skipMissingArchitectures: false
```

All sections are optional. An `ImageSet` only starts mirroring once a
[`MirrorTarget`](mirrortarget.md) lists it in `spec.imageSets`.

## OpenShift and OKD releases

Releases are resolved from the Cincinnati upgrade graph (`api.openshift.com`). For every
selected release the payload image plus all component images it references (~190) are
mirrored, tagged `<version>-<arch>[-<component>]` under `openshift/release-images` and
`openshift/release`.

### Selecting versions

```yaml
spec:
  mirror:
    platform:
      architectures: [amd64]
      channels:
        - name: stable-4.16
          minVersion: "4.16.20"
          maxVersion: "4.16.30"
```

| `minVersion` | `maxVersion` | `shortestPath` | `full` | Result |
|---|---|---|---|---|
| — | — | — | — | Only the newest release in the channel |
| set | — | — | — | Every release ≥ `minVersion` (tracks new releases) |
| — | set | — | — | Exactly `maxVersion` |
| set | set | `false` | — | Every release in `[min, max]` |
| set | set | `true` | — | Only the releases on the shortest upgrade path from `min` to `max` |
| — | — | — | `true` | Every release in the channel |

Use `shortestPath: true` to prepare an upgrade from a known starting version: it mirrors
the intermediate releases the cluster will actually step through and nothing else.

Several channels can be listed; each is resolved independently, with one exception for
explicit cross-major upgrades described below.

### Cross-major upgrades (4.x to 5.x)

When an `ImageSet` (or `MirrorExport`) lists OCP channels that span major versions — for
example a `4.22` channel alongside a `5.0` channel — the operator resolves the shortest
supported **unconditional** upgrade path per configured architecture from the lowest
selected release to the highest selected release:

```yaml
spec:
  mirror:
    platform:
      architectures: [amd64, arm64]
      channels:
        - name: stable-4.22
          minVersion: "4.22.0"
          maxVersion: "4.22.5"
        - name: stable-5.0
          minVersion: "5.0.0"
          maxVersion: "5.0.2"
```

- **Bridge discovery per architecture**: For each architecture independently, the resolver
  searches the target channel's Cincinnati graph first, then the merged target and source
  graphs (and any configured channels tied on the same start or target version). With
  three or more OCP channels, the graphs of all of them are merged as a last step. Any
  required intermediate patch releases missing from the individual channel selections (for
  example `4.22.7` on `amd64` or `4.22.8` on `arm64`) are added once along with their
  component images.
- **Unconditional GA edges only**: Conditional update edges are never followed, and
  pre-release versions (such as `5.0.0-rc.1`) are skipped when both the start and target
  releases are generally available.
- **Signature verification & cache invalidation**: Discovered bridge releases go through
  the same GPG signature verification pipeline as normal channel releases (skipping
  verification only when both participating channels set `skipSignatureVerification: true`).
  In live mirroring, the resolved bridge plan is cached separately and automatically
  invalidated on poll or recollect whenever upstream Cincinnati graphs change the required
  bridge path.
- **Visible `NoUpgradePath` warning**: If no qualifying unconditional path connects the
  selected major versions for an architecture, the individually selected releases are still
  mirrored, and a visible `NoUpgradePath` warning is reported rather than claiming the
  mirror is upgrade-ready:
  - **Live mirroring (`ImageSet`)**: Sets `UpgradePathReady=False` (`reason: NoUpgradePath`)
    and `Ready` reason `CollectedWithWarnings` with the warning message (also logged by the
    manager). `MirrorComplete` stays False until a path is found or the channel selection
    changes. If a channel cannot be fetched, the previous result is kept.
  - **Offline export (`MirrorExport`)**: Records the warning in `manifest.json` under
    `warnings`, logs it in the export Job, and sets `UpgradePathReady=False`
    (`reason: NoUpgradePath`) and `Ready` reason `RenderedWithWarnings` on the
    `MirrorExport`.

### Architectures

```yaml
platform:
  architectures: [amd64, arm64]        # amd64 | arm64 | s390x | ppc64le | multi
```

Every listed architecture is resolved separately: the Cincinnati graph is queried per
architecture, each release gets its own payload and component images tagged
`<version>-<arch name>` (`x86_64`, `aarch64`, `s390x`, `ppc64le`), and the version
selection above applies per architecture. KubeVirt container disks are extracted for all
listed architectures where the release provides them.

`multi` selects the **multi-architecture payload** (Cincinnati `arch=multi`), which
clusters with heterogeneous compute (for example amd64 control plane plus arm64
workers) install or migrate to. Its payload and component images are manifest lists and
are mirrored as such, with every architecture they contain; the payload is tagged
`<version>-multi`, and the KubeVirt container disks of all architectures are included.
`multi` can be listed next to single architectures.

### OKD

```yaml
channels:
  - name: stable-4
    type: okd
    skipSignatureVerification: true
```

Channels with `type: okd` are resolved from the OKD Cincinnati update graph
(`origin-release.ci.openshift.org`) instead of the OpenShift graph
(`api.openshift.com`), and mirror the OKD/SCOS release payloads
(`registry.ci.openshift.org/origin/release:...`) plus their component images
like OCP releases. Typical OKD channel names are `stable-4`, `4-scos-stable`
or `4.15.0-0.okd-scos` (see the channel list on
[origin-release.ci.openshift.org](https://origin-release.ci.openshift.org/));
unlike OCP they are not named after a minor version like `stable-4.16`.

Release payloads are verified against the embedded Red Hat release signing keys before
they are mirrored; the signatures are fetched from `mirror.openshift.com`. OKD, CI and
nightly payloads are not signed with those keys, so their verification always fails and
the release would be skipped. Set `skipSignatureVerification: true` for such channels.

### KubeVirt container disks

```yaml
platform:
  kubeVirtContainer: true
```

Extracts the RHCOS KubeVirt container-disk image from each release payload (from the
`coreos-bootimages` ConfigMap embedded in the payload) and mirrors it as
`openshift/release:<version>-<arch>-kube-virt-container`. Architectures without a
KubeVirt image are skipped silently.

### OSUS graph-data image

```yaml
platform:
  graph: true
```

Downloads the current Cincinnati graph-data archive from `api.openshift.com`, packages it
into a UBI9-based image the same way oc-mirror v2 does, and pushes it to
`<registry>/openshift/graph-image:latest` for the OpenShift Update Service in the
disconnected cluster. The image is rebuilt at most once per `pollInterval`, or
immediately on a [recollect](../operations.md#recollect).

## Operator catalogs

Operator content is resolved from the catalog's file-based catalog (FBC): the operator
pulls the catalog image, filters the FBC to the packages you ask for (plus their
dependencies), and mirrors every bundle image and every related image those bundles
reference. Separately, a filtered **catalog image** is built and pushed so the
disconnected cluster gets a `CatalogSource`/`ClusterCatalog` that only advertises
what was mirrored.

### The heads-only default

```yaml
spec:
  mirror:
    operators:
      - catalog: registry.redhat.io/redhat/redhat-operator-index:v4.16
        packages:
          - name: web-terminal
          - name: openshift-pipelines-operator-rh
```

A package without further qualifiers mirrors **the newest bundle of every channel** —
the same behaviour as oc-mirror v2. That is what most users want: the cluster can
install and upgrade to the current version, and the mirror stays small.

### Selecting more than the head

| Goal | Configuration |
|---|---|
| Head plus N previous versions per channel | `previousVersions: 2` |
| Only some channels, all their versions | `channels: [{name: stable-4.16}]` |
| A version range within a channel | `channels: [{name: stable, minVersion: "1.2.0", maxVersion: "1.4.0"}]` |
| A version range across all channels | `minVersion: "1.2.0"` / `maxVersion: "1.4.0"` on the package |
| Change the default channel the catalog advertises | `defaultChannel: stable` |
| Exactly these bundles, by name | `bundles: [{name: web-terminal.v1.11.0}]` |

```yaml
packages:
  - name: advanced-cluster-management
    channels:
      - name: release-2.11
  - name: quay-operator
    minVersion: "3.10.0"
    maxVersion: "3.12.0"
  - name: cert-manager
    previousVersions: 1
```

`previousVersions` only applies in heads-only mode, i.e. when the package has no
`channels`, `minVersion`, `maxVersion` or `bundles`.

In the console plugin's catalog browser, expand a selected package to set
**Default channel** (`defaultChannel`) and **Previous versions** (`previousVersions`,
available in heads-only mode only), or clear either back to its default.

### Selecting individual bundles

`bundles` pins an exact set of bundles, for versions that do not form a contiguous
range (same as `packages[].bundles` in oc-mirror v2):

```yaml
packages:
  - name: web-terminal
    bundles:
      - name: web-terminal.v1.10.1
      - name: web-terminal.v1.11.0
```

Only these bundles (plus their dependencies) are mirrored. The filtered catalog lists
them in every channel they belong to; the upgrade graph is reconnected across the
dropped versions and each channel keeps exactly one head (the highest selected
bundle). A name that does not exist in the catalog fails the entry. `bundles` cannot
be combined with `channels`, `minVersion`, `maxVersion` or `previousVersions` — the API
server rejects that.

In the console plugin's catalog browser, expand a selected package and tick **Pin
specific bundles** to pick the versions from a list; this replaces the package's channel
and version filters.

### Whole catalog

```yaml
operators:
  - catalog: registry.redhat.io/redhat/redhat-operator-index:v4.16
    full: true
```

### Dependencies

Dependencies are resolved transitively from the bundles' properties:
`olm.package.required`, `olm.gvk.required` (mapped to the providing package), and Red
Hat's companion packages (`<name>-dependencies`, `<name>-deps`). Dependency packages are
included in full. Disable this with `skipDependencies: true` when you manage
dependencies explicitly.

### Where the catalog image goes

By default the filtered catalog is pushed to the full source reference under the target
registry (`<registry>/registry.redhat.io/redhat/redhat-operator-index:v4.16`). Override
with:

```yaml
operators:
  - catalog: registry.redhat.io/redhat/redhat-operator-index:v4.16
    targetCatalog: olm/redhat-operators      # path under the target registry
    targetTag: "4.16"
```

Changing `targetCatalog` or `targetTag` rebuilds and pushes the catalog to the new
reference; the old image stays in the registry.

### Catalog versions side by side

Two entries for `…-operator-index:v4.16` and `…-operator-index:v4.17` are kept apart:
each gets its own slug (`redhat-operator-index-v4.16`, `redhat-operator-index-v4.17`),
its own filtered image, and its own `CatalogSource`.

### Verifying the catalog signature

Third-party catalogs can be pinned to a cosign public key. Both cosign v3 Sigstore
bundle referrers (OCI 1.1 referrers API and `sha256-<digest>` fallback index tags) and
legacy `sha256-<digest>.sig` tags are verified. A catalog whose signature does not
verify is skipped on that resolution pass (its previously mirrored state is kept) and
retried on the next poll.

```bash
kubectl create secret generic acme-catalog-key --from-file=cosign.pub=./acme.pub -n oc-mirror-operator
```

```yaml
operators:
  - catalog: registry.acme.example.com/acme/operator-index:v1
    signatureVerification:
      publicKeySecretRef:
        name: acme-catalog-key
        key: cosign.pub
    packages:
      - name: acme-operator
```

In the console plugin's **Operators** tab, tick **Verify catalog signature** on a catalog
entry to configure or clear `publicKeySecretRef` (`name` and `key`). Only the Secret
reference is stored and displayed — Secret contents are never retrieved or exposed.
Unlike ImageSet-wide `requireSignedImages` (which only checks that mirrored images carry
a well-formed cosign signature without pinning a signer), `signatureVerification`
cryptographically verifies the catalog index image against the referenced public key
before resolution.

## Additional images

```yaml
spec:
  mirror:
    additionalImages:
      - name: registry.redhat.io/ubi9/ubi:latest
      - name: quay.io/prometheus/prometheus:v2.53.0
        targetRepo: monitoring/prometheus       # optional path under the target registry
        targetTag: v2.53.0-mirror               # optional tag
      - name: quay.io/org/app@sha256:4f0e…        # digest references are supported
```

Without overrides the full source reference is kept (`<registry>/quay.io/prometheus/…`).
Tag-referenced images are re-checked against upstream during every drift check; if the
tag moved, the image is mirrored again.

## Helm charts

```yaml
spec:
  mirror:
    helm:
      repositories:
        - name: bitnami
          url: https://charts.bitnami.com/bitnami
          charts:
            - name: nginx
              version: "15.5.1"          # empty = latest non-prerelease
            - name: redis
              imagePaths:                 # extra JSONPath expressions
                - "{.spec.extraContainerImage}"
```

Both repository kinds are supported:

- **HTTP(S) repositories** with an `index.yaml`. Download URLs in the index may point at
  plain `.tgz` archives or at `oci://` artifacts (as Bitnami's index does).
- **OCI repositories** (`url: oci://registry-1.docker.io/bitnamicharts`). The chart is
  pulled from `<url>/<name>:<version>`, so `version` is required; there is no index to
  pick the latest version from.

OCI charts are pulled with the manager's registry credentials (the MirrorTarget's
`authSecret`), like images.

Each chart is downloaded from the repository index and **fully rendered** with the Helm
SDK (default values and capabilities, like `helm template`). Every rendered manifest is
then scanned for images at the default JSONPath locations
(`containers[*].image`, `initContainers[*].image`, in pod and pod-template specs) plus
any `imagePaths` you add. In the console, open the ImageSet's **Helm** tab and
enter one Kubernetes JSONPath per line under **Additional image paths** for the
chart. Each expression must be enclosed in braces — for example,
`{.spec.workers[*].image}` reads the image field of each worker. When saving
from the console or REST API, newly added or modified paths are validated for
braces and JSONPath syntax; unchanged paths already present from YAML are left
as-is so they do not block unrelated edits (such as changing a chart version),
though brace-less paths evaluate to nothing and should be wrapped in braces in
YAML or the console to take effect. Clearing the list restores default discovery;
local charts are unsupported. Images are mirrored under their full source reference.

In addition to the images, **the chart archives themselves are mirrored** into the target
registry as OCI artifacts, in the layout `helm push` produces:

```
<registry>/charts/<repository-name>/<chart>:<version>
```

For the example above (repository name `bitnami`, chart `nginx`, version `15.5.1`) the chart
lands at `<registry>/charts/bitnami/nginx:15.5.1` and can be installed from the mirror
with `helm install nginx oci://<registry>/charts/bitnami --version 15.5.1`. An empty
`version` (latest) resolves per poll and is pushed under the resolved version tag.

Charts are mirrored by the same worker pods that mirror images — each chart is tracked as a
state entry with the same Pending → Mirrored → Failed lifecycle, batching, retries and
drift checks as regular images. The pushed artifact uses the standard Helm media types
(`application/vnd.cncf.helm.chart.content.v1.tar+gzip`), so any OCI-capable registry and
Helm ≥ 3.8 can consume it.

A chart whose upstream archive changes under the same version tag (a re-published release)
is detected by its content digest and re-mirrored automatically. Credentials embedded in
the repository URL (`https://user:pass@…`) are stripped before the chart reference is
stored. Chart archives are deliberately not subject to `blockedImages` — that list only
matches container image references.

Charts are re-rendered on every poll; there is no per-chart digest cache. Local charts
(`helm.local`) are **not** supported — the manager pod has no host filesystem.

## Blocked images

```yaml
spec:
  mirror:
    blockedImages:
      - name: openshift4/ose-jenkins-agent-base          # every tag and digest
      - name: redhat/postgresql-operator-bundle:v1        # only this tag
      - name: nvidia/driver@sha256:d4639…                 # only this digest
```

Blocked images are removed from the resolved set regardless of which section produced
them. Matching these literal rules ignores the registry host. An image that was already mirrored becomes an
orphan and is deleted only if the `MirrorTarget` has
[`cleanup-policy: Delete`](mirrortarget.md#cleanup-policy).

### Regular expressions

The rules above are literal. Set `matchMode: Regex` to use a Go/RE2 regular
expression against the source reference as recorded by the resolver, including
registry, tag and digest when present. Matching is unanchored by default. For
example, this excludes only version 1 tags from one registry:

```yaml
spec:
  mirror:
    blockedImages:
      - name: '^quay\.io/team/app:v1([.-].*)?$'
        matchMode: Regex
```

When importing oc-mirror v2 exclusion expressions, explicitly select Regex and
use RE2-compatible syntax. Both live mirroring and offline export reject malformed
expressions before resolving the plan. In the console, use **Blocked Images →
Regular expressions** for regex rules and the name list for literal rules.

In an ImageSet, a malformed expression sets the target's `Ready=False` with reason
`InvalidBlockedImages`; the last saved plan and counts remain until you fix it.

## Requiring signed images

```yaml
spec:
  mirror:
    requireSignedImages: true
```

Right after an image is copied, the manager checks that it carries a well-formed
cosign signature at its destination — either a cosign v3 Sigstore bundle attached as an
OCI referrer or a legacy `sha256-<digest>.sig` tag (digest-bound; self-consistent with
an embedded certificate when present; attestation-only bundles such as SBOMs or OpenVEX
do not satisfy the check). Images referenced by tag are checked at the digest the tag
points to in the target registry. Until the check has passed an image counts as pending,
so `MirrorComplete` stays `False`. Release payload tags and the Helm chart archives
themselves are exempt. Images without a signature are marked `Failed` with a descriptive
error and go through the normal retry cycle. This is a **presence check**, not trust
verification — use `operators[].signatureVerification` to pin a specific key, and note
that release component images are trusted through the GPG-verified payload rather than
individual signatures.

## Limiting architectures

```yaml
spec:
  mirror:
    architectures: [amd64, arm64]   # copy only these of every manifest list
    skipMissingArchitectures: true  # leave out entries missing at the source
```

Multi-architecture images are manifest lists that point at one image per architecture.
By default every architecture is copied.

- `architectures` copies only the listed architectures of each manifest list
  (`amd64`, `arm64`, `ppc64le`, `s390x`, `arm`, `386`, `riscv64`), for every operating
  system (`amd64` also keeps a `windows/amd64` entry). Entries without a platform, such as
  build attestations, are dropped. This saves registry space when the clusters only run
  on some architectures.
- `skipMissingArchitectures` handles broken upstream lists: some vendor images list an
  architecture whose image was never pushed (for example an `s390x` entry that answers
  `404 name unknown`). A full copy fails on such an image. With this switch the missing
  entries are left out and the ones that exist are copied; the worker log names every
  skipped entry. Images whose entries all exist are copied as usual.

Both can be combined, and both keep the **manifest list itself unchanged**: it is pushed
byte for byte, so the mirrored image keeps the digest that bundles and the generated
IDMS/ITMS refer to, and clusters pulling by digest resolve it. The destination then holds
a *sparse* manifest list, one that references images it does not contain. The target
registry has to accept that:

| Registry | Setting |
|---|---|
| Quay / mirror-registry | `FEATURE_SPARSE_INDEX: true` (optionally `SPARSE_INDEX_REQUIRED_ARCHS`) |
| distribution (`registry:3`) | `validation.manifests.indexes.platforms: none` or a platform list |

A registry that rejects it fails the copy with an error that says which platforms were
copied. Single-architecture images are always copied in full. Release payloads are chosen
by `platform.architectures`; these fields only narrow what is copied of each image. For
an image several `ImageSet`s share, the union of their `architectures` is copied (all if
one of them sets none), and missing entries are skipped if any of them sets
`skipMissingArchitectures`. `MirrorExport` ignores both fields.

Signatures and attachments are mirrored as for any other image: the cosign
`sha256-<digest>.sig`, `.att` and `.sbom` tags and the OCI referrers (signatures, attestations, SBOMs) are
attached to the manifest list digest, which stays the same.

In the console, select the architectures under **ImageSet → Overview → OCI image
architectures** and click **Save**; clearing every selection copies all of them. The
release editor selects the release payloads separately.

### Changing `architectures` later

Every mirrored image remembers the architectures it was mirrored with. When the
selection of its `ImageSet`s changes, the manager reconciles the image in the background;
it stays `Mirrored` and in the generated IDMS/ITMS the whole time, and its manifest list
digest does not change:

| Change | What happens |
|---|---|
| Architecture added (or the list removed) | The missing per-architecture images are copied. |
| Architecture removed | With [`cleanup-policy: Delete`](mirrortarget.md#cleanup-policy) on the `MirrorTarget`, the per-architecture images that are no longer selected are deleted at the destination. Without it nothing is deleted. |

Deleting is careful:

- An architecture is only removed from an image when no other image of the
  `MirrorTarget` in the same repository still selects it (manifest lists in one
  repository can share per-architecture images). Once that other image stops selecting
  it, the architecture is removed in a later reconcile.
- Nothing is deleted unless at least one of the image's selected architectures exists at
  the destination, so an image never ends up without a pullable platform.
- Entries without a platform, such as build attestations, are kept. So is every
  per-architecture image a tag of the repository points at directly (a digest a bundle
  references, or a tag such as `app:stable-arm64`), and every per-architecture image
  another tagged manifest list of the repository references — including through nested
  indexes, and including another tag on the *same* list (an alias such as a promoted
  `stable` tag), whoever owns it. Shared per-architecture images are therefore never
  removed.
- Right before deleting, the worker asks the manager to confirm the plan. The manager
  re-reads the `MirrorTarget` and its `ImageSet`s from the cluster: if the cleanup
  policy was removed or any `ImageSet` changed or was recreated since the plan was
  made, nothing is deleted and the reconcile is retried with a fresh plan. Without a confirmation (no
  answer, an error) nothing is deleted either.

The registry frees the space only on its next garbage collection; Quay may keep
per-architecture images alive as long as a manifest list references them.

A failed reconcile is logged by the worker and retried with backoff; the image stays
usable. Images that failed before `skipMissingArchitectures` was set are retried by a
[recollect](../operations.md#recollect).

## How many ImageSets?

Split content along the lines you will change independently — typically one `ImageSet`
per OpenShift minor version for releases, one per catalog version for operators, and one
for miscellaneous images:

```yaml
kind: MirrorTarget
spec:
  imageSets:
    - ocp-4-16-releases
    - ocp-4-16-operators
    - tooling
```

Benefits: a change to one `ImageSet` only re-resolves that one; the catalog build gate
("no pending image left") applies per `ImageSet`, so a slow release mirror does not delay
an operator catalog; cleanup is scoped per `ImageSet`. Images referenced by several
`ImageSet`s are mirrored once and protected from cleanup until no `ImageSet` needs them.

## Editing from the console plugin

On OpenShift the [console plugin](../consuming-results.md#openshift-console-plugin)
edits most of this spec through the Resource API: catalogs and per-catalog
`signatureVerification` public-key Secret references (**Operators**), package filters,
`previousVersions`, `defaultChannel` and bundle pins (**Catalogs**), release channels
(**Releases**), Helm repositories and image paths, additional images, blocked images,
architectures and `requireSignedImages`. Generated `catalogSource` options remain YAML-only.

A malformed exclusion sets the affected target’s ImageSet condition to `Ready=False` with reason `InvalidBlockedImages`. The last saved plan and counts remain available. Edit the expression to resume resolution.
