package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/mariusbertram/oc-mirror-operator/pkg/oclog"

	"github.com/regclient/regclient"
	"github.com/regclient/regclient/config"
	"github.com/regclient/regclient/scheme"
	"github.com/regclient/regclient/types/blob"
	"github.com/regclient/regclient/types/descriptor"
	"github.com/regclient/regclient/types/errs"
	"github.com/regclient/regclient/types/manifest"
	"github.com/regclient/regclient/types/mediatype"
	"github.com/regclient/regclient/types/platform"
	"github.com/regclient/regclient/types/ref"
	"github.com/regclient/regclient/types/referrer"
)

// MirrorClient handles image mirroring using regclient
type MirrorClient struct {
	rc         *regclient.RegClient
	rcFallback *regclient.RegClient // HTTPS (skip-verify) fallback for insecure hosts

	// buffered is a sibling client configured for monolithic blob PUTs. It
	// backs CopyImageBuffered and is built on first use (see bufferedClient).
	buffered     *MirrorClient
	bufferedOnce sync.Once
	newBuffered  func() *MirrorClient
}

// withFallback runs call against the primary client and, if that fails and an
// insecure-host fallback client exists, once more against the fallback. The
// primary client speaks plain HTTP to insecure hosts and the fallback HTTPS
// without certificate verification, so for a registry that only speaks one of
// the two, one leg always fails at the transport layer. When both legs fail,
// both errors are returned: previously only the fallback's error survived, so
// against an HTTP-only registry every failure — whatever its real cause —
// surfaced as "server gave HTTP response to HTTPS client" (#186). No fallback
// is attempted once ctx is done: the second leg would fail on the same
// expired context and only bury the original error.
func withFallback[T any](ctx context.Context, c *MirrorClient, call func(*regclient.RegClient) (T, error)) (T, error) {
	v, err := call(c.rc)
	if err == nil || c.rcFallback == nil || ctx.Err() != nil {
		return v, err
	}
	fv, ferr := call(c.rcFallback)
	if ferr == nil {
		return fv, nil
	}
	return fv, fallbackError(err, ferr)
}

// fallbackError combines the primary and fallback errors of withFallback;
// errors.Is/As match either.
func fallbackError(primary, fallback error) error {
	return fmt.Errorf("%w (insecure-registry fallback over HTTPS also failed: %w)", primary, fallback)
}

// Blob upload strategy for destination registries.
//
// Blobs up to largeBlobThreshold are pushed with a single monolithic PUT,
// streamed straight from the source registry.
//
// Larger blobs are streamed as a chunked upload (PATCH requests of
// streamChunkSize, then a final zero-length PUT). Streaming them as one long
// monolithic PUT does not work reliably against Quay: if the PUT fails part
// way — a proxy/route timeout, a dropped connection, a slow source — Quay
// cancels the upload session (complete_when_uploaded), so regclient's
// chunked fallback on the same session ends in BLOB_UPLOAD_UNKNOWN. A chunked
// upload never holds a request open for long, each chunk is kept in memory so
// a failed PATCH is simply resent, and Quay keeps the session across chunk
// errors and resumes at the offset it reports. Memory use is bounded by
// streamChunkSize per concurrent blob upload; nothing is written to disk.
// streamChunkSize stays above S3's 5 MiB minimum multipart part size so Quay
// can assemble the chunks server-side.
//
// CopyImageBuffered keeps the previous strategy — pre-buffer large blobs to
// disk and push them with one monolithic PUT — as a fallback.
var (
	largeBlobThreshold int64 = 100 * 1024 * 1024 // 100 MiB
	streamChunkSize    int64 = 16 * 1024 * 1024  // 16 MiB
)

// blobBufferDir is the directory used for temporary blob buffer files by
// CopyImageBuffered. Worker pods mount an emptyDir volume here.
var blobBufferDir = "/tmp/blob-buffer"

// destHostConfig returns the regclient host settings for a destination or
// insecure registry. monolithic disables chunked uploads (BlobMax=-1), which
// is only used by the disk-buffered client.
func destHostConfig(name string, tls config.TLSConf, monolithic bool) config.Host {
	h := config.Host{
		Name:      name,
		TLS:       tls,
		BlobMax:   largeBlobThreshold,
		BlobChunk: streamChunkSize,
	}
	if monolithic {
		h.BlobMax = -1
		h.BlobChunk = 0
	}
	return h
}

// NewMirrorClient creates a new MirrorClient.
// insecureHosts: registry hostnames where TLS verification is skipped. The
// primary client uses plain HTTP (TLSDisabled) because most insecure registries
// are HTTP-only (e.g. in-cluster registry:5000). Trying HTTPS first would waste
// ~60s per request on a TLS handshake that can never succeed. The fallback client
// uses HTTPS without certificate validation (TLSInsecure) for registries that have
// a self-signed certificate.
// destHosts: registry hostnames of destination registries; configured to stream
// blobs above largeBlobThreshold as chunked uploads (see destHostConfig).
// authConfigPath: path to a Docker credential store directory (mounted secret).
func NewMirrorClient(insecureHosts []string, authConfigPath string, destHosts ...string) *MirrorClient {
	mc := newMirrorClient(insecureHosts, authConfigPath, destHosts, false)
	mc.newBuffered = func() *MirrorClient {
		return newMirrorClient(insecureHosts, authConfigPath, destHosts, true)
	}
	return mc
}

func newMirrorClient(insecureHosts []string, authConfigPath string, destHosts []string, monolithic bool) *MirrorClient {
	hostMap := make(map[string]config.Host)
	for _, h := range destHosts {
		if h == "" {
			continue
		}
		hostMap[h] = destHostConfig(h, config.TLSUndefined, monolithic)
	}
	// Primary: plain HTTP for insecure hosts. An HTTP request to an HTTPS-only
	// server fails immediately (TLS alert / connection reset), so the fallback
	// triggers with negligible delay. Conversely, an HTTPS request to an
	// HTTP-only server hangs for the full TCP/TLS timeout (~60s).
	for _, h := range insecureHosts {
		if h == "" {
			continue
		}
		hostMap[h] = destHostConfig(h, config.TLSDisabled, monolithic)
	}

	mc := &MirrorClient{
		rc: newRegClient(authConfigPath, hostMap),
	}

	// Fallback: HTTPS skip-verify (TLSInsecure) for insecure hosts that have a
	// self-signed certificate. Used when the primary HTTP attempt fails.
	if len(insecureHosts) > 0 {
		fallbackHostMap := make(map[string]config.Host)
		for k, v := range hostMap {
			fallbackHostMap[k] = v
		}
		for _, h := range insecureHosts {
			if h == "" {
				continue
			}
			fallbackHostMap[h] = destHostConfig(h, config.TLSInsecure, monolithic)
		}
		mc.rcFallback = newRegClient(authConfigPath, fallbackHostMap)
	}

	return mc
}

// newRegClient builds a regclient with the given host settings and the Docker
// credentials at authConfigPath (or the default Docker config when empty).
func newRegClient(authConfigPath string, hostMap map[string]config.Host) *regclient.RegClient {
	var opts []regclient.Opt
	if authConfigPath != "" {
		opts = append(opts, regclient.WithDockerCredsFile(authConfigPath+"/config.json"))
	} else {
		opts = append(opts, regclient.WithDockerCreds())
	}
	if len(hostMap) > 0 {
		hostConfigs := make([]config.Host, 0, len(hostMap))
		for _, hc := range hostMap {
			hostConfigs = append(hostConfigs, hc)
		}
		opts = append(opts, regclient.WithConfigHost(hostConfigs...))
	}
	return regclient.New(opts...)
}

// DownloadToOCILayout copies a remote image into a local OCI directory layout.
// This is used to cache the image locally before processing, avoiding multiple
// network round-trips for individual blob operations. All subsequent BlobGet,
// ManifestGet, and ImageConfig calls using an "ocidir://" ref pointing at
// ociDir will read from the local filesystem with zero network I/O.
//
// When platforms are given and the source is a manifest list, only the child
// manifests (and their blobs) matching those platforms are downloaded; the
// top-level index is preserved so platform resolution against the local layout
// still works. Single-platform images are unaffected.
func (c *MirrorClient) DownloadToOCILayout(ctx context.Context, src string, ociDir string, platforms ...string) error {
	srcRef, err := ref.New(src)
	if err != nil {
		return fmt.Errorf("failed to parse source reference %s: %w", src, err)
	}
	dstRef, err := ref.New(fmt.Sprintf("ocidir://%s:source", ociDir))
	if err != nil {
		return fmt.Errorf("failed to build ocidir reference for %s: %w", ociDir, err)
	}
	var opts []regclient.ImageOpts
	if len(platforms) > 0 {
		opts = append(opts, regclient.ImageWithPlatforms(platforms))
	}
	_, err = withFallback(ctx, c, func(rc *regclient.RegClient) (struct{}, error) {
		return struct{}{}, rc.ImageCopy(ctx, srcRef, dstRef, opts...)
	})
	if err != nil {
		return fmt.Errorf("failed to download %s to OCI layout: %w", src, err)
	}
	return nil
}

// CopyImage copies an image from source to destination, including signatures.
// It returns the effective destination reference that was actually pushed (which may
// differ from dest when src is a digest-only reference and a tag is synthesized).
//
// All blobs are streamed from the source to the destination registry without
// touching local disk; blobs above largeBlobThreshold use a chunked upload
// (see destHostConfig).
func (c *MirrorClient) CopyImage(ctx context.Context, src, dest string) (string, error) {
	return c.copyImage(ctx, src, dest)
}

// CopyImageBuffered is CopyImage with the disk-buffered upload strategy: blobs
// above largeBlobThreshold are first written to blobBufferDir and then pushed
// with a single monolithic PUT. It is the fallback for registries that reject
// the streamed chunked upload of CopyImage.
func (c *MirrorClient) CopyImageBuffered(ctx context.Context, src, dest string) (string, error) {
	return c.bufferedClient().copyImage(ctx, src, dest, regclient.ImageWithBlobReaderHook(bufferLargeBlobs))
}

// CopyFilter selects which child manifests of a manifest list
// CopyImageFiltered copies. The zero value copies everything, like CopyImage.
type CopyFilter struct {
	// Architectures limits the copy to children with one of these CPU
	// architectures (e.g. "amd64", "arm64"). Empty means all.
	Architectures []string
	// SkipMissing leaves out children that do not exist at the source
	// registry instead of failing the copy on them.
	SkipMissing bool
	// ForceRecursive copies the selected children even when the manifest
	// list already exists at the destination. Without it regclient skips an
	// image whose list digest is already there, so children added to the
	// selection later (a widened Architectures) would never be copied.
	ForceRecursive bool
}

// IsZero reports whether f is a plain copy of everything.
func (f CopyFilter) IsZero() bool {
	return len(f.Architectures) == 0 && !f.SkipMissing && !f.ForceRecursive
}

// CopyImageFiltered is CopyImage (or, with buffered, CopyImageBuffered) that
// copies only the child manifests of a manifest list selected by f — those
// with an architecture in f.Architectures and, with f.SkipMissing, only
// those that exist at the source (a vendor index can list e.g. an s390x
// image that was never pushed, which fails a full copy with 404).
//
// The source manifest list itself is pushed byte-for-byte unchanged, so the
// mirrored image keeps the source digest that bundles and IDMS/ITMS refer
// to. When children are left out the destination therefore holds a sparse
// manifest list, which registries that validate list children reject (Quay
// needs FEATURE_SPARSE_INDEX, distribution needs
// validation.manifests.indexes.platforms relaxed).
//
// missing lists the children skipped because they do not exist at the
// source ("<platform> <digest>"). Single-architecture images, and lists the
// filter does not narrow, are copied as by CopyImage.
func (c *MirrorClient) CopyImageFiltered(ctx context.Context, src, dest string, f CopyFilter, buffered bool) (effectiveDest string, missing []string, err error) {
	var platforms []string
	if len(f.Architectures) > 0 || f.SkipMissing {
		platforms, missing, err = c.selectPlatforms(ctx, src, f)
		if err != nil {
			return "", nil, err
		}
	}
	var opts []regclient.ImageOpts
	if platforms != nil {
		opts = append(opts, regclient.ImageWithPlatforms(platforms))
	}
	if f.ForceRecursive {
		opts = append(opts, regclient.ImageWithForceRecursive())
	}
	if buffered {
		opts = append(opts, regclient.ImageWithBlobReaderHook(bufferLargeBlobs))
		effectiveDest, err = c.bufferedClient().copyImage(ctx, src, dest, opts...)
	} else {
		effectiveDest, err = c.copyImage(ctx, src, dest, opts...)
	}
	if err != nil && platforms != nil {
		err = fmt.Errorf("%w (copied only platforms %s; the destination registry must accept sparse manifest lists)",
			err, strings.Join(platforms, ", "))
	}
	return effectiveDest, missing, err
}

// selectPlatforms applies f to the manifest list src. It returns the
// platforms to pass to regclient.ImageWithPlatforms — nil when src is not a
// list or f leaves out no child — and the children skipped as missing.
//
// It refuses to filter when a child to leave out cannot be told apart by
// platform from one to keep (regclient filters by platform, not digest),
// when no child is left, or when a child's existence cannot be determined
// (auth, network) — dropping content on a guess is worse than failing.
func (c *MirrorClient) selectPlatforms(ctx context.Context, src string, f CopyFilter) (platforms, missing []string, err error) {
	srcRef, err := ref.New(src)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to parse source reference %s: %w", src, err)
	}
	m, err := c.ManifestGet(ctx, srcRef)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get source manifest %s: %w", src, err)
	}
	idx, ok := m.(manifest.Indexer)
	if !ok || !m.IsList() {
		return nil, nil, nil
	}
	children, err := idx.GetManifestList()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read manifest list %s: %w", src, err)
	}

	var keep, drop []descriptor.Descriptor
	for _, d := range children {
		if len(f.Architectures) > 0 && !archSelected(d.Platform, f.Architectures) {
			drop = append(drop, d)
			continue
		}
		if f.SkipMissing {
			_, err := c.ManifestHead(ctx, srcRef.SetDigest(d.Digest.String()))
			switch {
			case errors.Is(err, errs.ErrNotFound):
				drop = append(drop, d)
				missing = append(missing, describeChild(d))
				continue
			case err != nil:
				return nil, nil, fmt.Errorf("failed to check child manifest %s of %s: %w", d.Digest, src, err)
			}
		}
		keep = append(keep, d)
	}
	if len(drop) == 0 {
		return nil, nil, nil
	}
	if len(keep) == 0 {
		return nil, nil, fmt.Errorf("no child manifest of %s is left to copy (architectures %v, missing at source: %v)",
			src, f.Architectures, missing)
	}
	for _, d := range drop {
		for _, k := range keep {
			if samePlatform(d.Platform, k.Platform) {
				return nil, nil, fmt.Errorf("child manifest %s of %s to leave out has the same platform %q as child %s to copy; cannot filter it by platform",
					d.Digest, src, platformString(d.Platform), k.Digest)
			}
		}
	}
	seen := map[string]bool{}
	for _, k := range keep {
		if p := platformString(k.Platform); !seen[p] {
			seen[p] = true
			platforms = append(platforms, p)
		}
	}
	return platforms, missing, nil
}

// PruneArchitectures deletes from dest's repository the child manifests of
// the manifest list at dest whose CPU architecture is not in retain. The
// list itself is left unchanged (its digest stays valid), so the destination
// keeps a sparse manifest list. It returns the deleted children
// ("<platform> <digest>"); a single-architecture image is left alone.
//
// want is the image's own architecture selection. Nothing is deleted unless
// at least one child of a wanted architecture exists at dest, so a prune can
// never leave the image without a pullable platform.
//
// The child list is read from the destination, so pruning works even when
// the source is gone. Never deleted are children without an architecture
// (e.g. build attestations), children any tag of the repository points at
// directly — a per-architecture image mirrored on its own (a digest
// reference under its synthesized sha256-<hex> tag, or a tag such as
// app:stable-arm64) — and children of any other manifest list a tag of the
// repository points at, whoever owns it: another MirrorTarget or an
// independent publisher may share the child. retain must cover every
// architecture that any image of this MirrorTarget in dest's repository still
// needs. The first failure aborts and is returned.
func (c *MirrorClient) PruneArchitectures(ctx context.Context, dest string, want, retain []string) (deleted []string, err error) {
	if len(want) == 0 || len(retain) == 0 {
		return nil, fmt.Errorf("refusing to prune %s without an architecture selection to keep", dest)
	}
	destRef, err := ref.New(dest)
	if err != nil {
		return nil, fmt.Errorf("failed to parse destination reference %s: %w", dest, err)
	}
	m, err := c.ManifestGet(ctx, destRef)
	if err != nil {
		return nil, fmt.Errorf("failed to get destination manifest %s: %w", dest, err)
	}
	idx, ok := m.(manifest.Indexer)
	if !ok || !m.IsList() {
		return nil, nil
	}
	children, err := idx.GetManifestList()
	if err != nil {
		return nil, fmt.Errorf("failed to read manifest list %s: %w", dest, err)
	}
	ownDigest := m.GetDescriptor().Digest.String()
	if ownDigest == "" {
		return nil, fmt.Errorf("refusing to prune %s: its manifest list digest is unknown", dest)
	}

	var candidates []descriptor.Descriptor
	wantedPresent := false
	for _, d := range children {
		if !hasArch(d.Platform) {
			continue
		}
		if archSelected(d.Platform, want) {
			if !wantedPresent {
				exists, err := c.CheckExist(ctx, destRef.SetDigest(d.Digest.String()).CommonName())
				if err != nil {
					return nil, fmt.Errorf("failed to check child manifest %s of %s: %w", d.Digest, dest, err)
				}
				wantedPresent = exists
			}
			continue
		}
		if !archSelected(d.Platform, retain) {
			candidates = append(candidates, d)
		}
	}
	if !wantedPresent {
		return nil, fmt.Errorf("refusing to prune %s: none of the selected architectures %v exists at the destination", dest, want)
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	// The tags this prune is about: dest's own tag, and the synthesized
	// sha256-<hex> tag a digest-referenced dest is pushed under.
	ownTags := []string{strings.Replace(ownDigest, ":", "-", 1)}
	if destRef.Tag != "" {
		ownTags = append(ownTags, destRef.Tag)
	}
	protected, err := c.protectedDigests(ctx, destRef, ownDigest, ownTags)
	if err != nil {
		return nil, err
	}
	for _, d := range candidates {
		if why, ok := protected[d.Digest.String()]; ok {
			oclog.Printf("Keeping child %s of %s: %s\n", d.Digest, dest, why)
			continue
		}
		child := destRef.SetDigest(d.Digest.String()).CommonName()
		exists, err := c.CheckExist(ctx, child)
		if err != nil {
			return deleted, fmt.Errorf("failed to check child manifest %s: %w", child, err)
		}
		if !exists {
			continue
		}
		if err := c.DeleteManifest(ctx, child); err != nil {
			return deleted, fmt.Errorf("failed to delete child manifest %s: %w", child, err)
		}
		deleted = append(deleted, describeChild(d))
	}
	return deleted, nil
}

// protectedDigests returns the manifests of r's repository that a prune of
// the manifest list ownDigest must not delete, each with the reason: every
// manifest a tag points at directly, and everything reachable from a tagged
// manifest list — nested indexes included — except the direct children of
// the list being pruned. That list is only exempt under its own tags
// (ownTags): another tag pointing at the same digest is an alias with
// unknown requirements (e.g. a promoted release tag), so its children stay.
// Each tag is fetched (GET computes the digest from the content even when a
// registry omits Docker-Content-Digest); a tag that cannot be resolved to a
// digest, a nested index that cannot be read, or any other failure aborts —
// pruning must not guess.
func (c *MirrorClient) protectedDigests(ctx context.Context, r ref.Ref, ownDigest string, ownTags []string) (map[string]string, error) {
	tags, err := c.TagList(ctx, r.SetTag(""))
	if err != nil {
		return nil, fmt.Errorf("failed to list tags of %s: %w", r.CommonName(), err)
	}
	out := map[string]string{}
	visited := map[string]bool{}
	for _, tag := range tags {
		m, err := c.ManifestGet(ctx, r.SetTag(tag))
		if err != nil {
			if errors.Is(err, errs.ErrNotFound) {
				continue
			}
			return nil, fmt.Errorf("failed to resolve tag %s of %s: %w", tag, r.CommonName(), err)
		}
		dig := m.GetDescriptor().Digest.String()
		if dig == "" {
			return nil, fmt.Errorf("failed to resolve tag %s of %s to a digest", tag, r.CommonName())
		}
		if _, seen := out[dig]; !seen {
			out[dig] = "tag " + tag + " points at it"
		}
		// The list being pruned, under one of its own tags: only its nested
		// indexes are walked, its direct children are the prune candidates.
		exemptChildren := dig == ownDigest && slices.Contains(ownTags, tag)
		if err := c.protectReachable(ctx, r, m, tag, exemptChildren, visited, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// protectReachable marks everything reachable from the manifest list m
// (tagged tag) as protected in out, descending into each nested index once
// (visited). With exemptChildren, m's direct platform children are left
// unmarked — they are the prune candidates — but nested indexes below m
// are still walked and protected with all their descendants. A single image
// manifest has nothing to walk.
func (c *MirrorClient) protectReachable(ctx context.Context, r ref.Ref, m manifest.Manifest, tag string, exemptChildren bool, visited map[string]bool, out map[string]string) error {
	idx, ok := m.(manifest.Indexer)
	if !ok || !m.IsList() {
		return nil
	}
	dig := m.GetDescriptor().Digest.String()
	key := dig
	if exemptChildren {
		key += "#exempt"
	}
	if visited[key] {
		return nil
	}
	visited[key] = true
	children, err := idx.GetManifestList()
	if err != nil {
		return fmt.Errorf("failed to read manifest list %s (tag %s): %w", dig, tag, err)
	}
	for _, d := range children {
		child := d.Digest.String()
		nested := d.MediaType == mediatype.OCI1ManifestList || d.MediaType == mediatype.Docker2ManifestList
		if !exemptChildren || nested {
			if _, seen := out[child]; !seen {
				out[child] = "the manifest list tagged " + tag + " also references it"
			}
		}
		if !nested {
			continue
		}
		inner, err := c.ManifestGet(ctx, r.SetDigest(child))
		if err != nil {
			return fmt.Errorf("failed to read nested index %s of the manifest list tagged %s: %w", child, tag, err)
		}
		if err := c.protectReachable(ctx, r, inner, tag, false, visited, out); err != nil {
			return err
		}
	}
	return nil
}

// hasArch reports whether p names a real CPU architecture (build
// attestations use "unknown/unknown").
func hasArch(p *platform.Platform) bool {
	return p != nil && p.Architecture != "" && p.Architecture != "unknown"
}

// archSelected reports whether p's CPU architecture is in archs. Children
// without a platform (e.g. build attestations) are never selected by an
// architecture list.
func archSelected(p *platform.Platform, archs []string) bool {
	if p == nil || p.Architecture == "" {
		return false
	}
	for _, a := range archs {
		if strings.EqualFold(normalizeArch(a), normalizeArch(p.Architecture)) {
			return true
		}
	}
	return false
}

// normalizeArch maps common aliases to Go/OCI architecture names.
func normalizeArch(a string) string {
	switch strings.ToLower(a) {
	case "x86_64", "x86-64":
		return "amd64"
	case "aarch64":
		return "arm64"
	}
	return a
}

// describeChild renders a list entry as "<platform> <digest>".
func describeChild(d descriptor.Descriptor) string {
	p := platformString(d.Platform)
	if p == "" {
		p = "unknown-platform"
	}
	return p + " " + d.Digest.String()
}

// platformString renders p for regclient.ImageWithPlatforms; "" selects
// children without a platform. The OS version is kept (",osver=..."):
// Platform.String drops it, and a Windows child whose version is missing
// from the filter is not matched by it.
func platformString(p *platform.Platform) string {
	if p == nil || p.OS == "" {
		return ""
	}
	if p.OSVersion != "" {
		return p.String() + ",osver=" + p.OSVersion
	}
	return p.String()
}

// samePlatform reports whether regclient's platform filter would select a
// and b together, i.e. whether one cannot be left out without the other.
func samePlatform(a, b *platform.Platform) bool {
	aUnset, bUnset := a == nil || a.OS == "", b == nil || b.OS == ""
	if aUnset || bUnset {
		return aUnset && bUnset
	}
	return platform.Match(*a, *b) || platform.Match(*b, *a)
}

// bufferedClient returns the monolithic-PUT sibling client, building it on
// first use. Clients not built by NewMirrorClient fall back to themselves.
func (c *MirrorClient) bufferedClient() *MirrorClient {
	c.bufferedOnce.Do(func() {
		if c.newBuffered != nil {
			c.buffered = c.newBuffered()
		} else {
			c.buffered = c
		}
	})
	return c.buffered
}

func (c *MirrorClient) copyImage(ctx context.Context, src, dest string, opts ...regclient.ImageOpts) (string, error) {
	return withFallback(ctx, c, func(rc *regclient.RegClient) (string, error) {
		effectiveDest, err := c.copyImageWith(ctx, rc, src, dest, opts...)
		if err != nil && rc == c.rc && c.rcFallback != nil && ctx.Err() == nil {
			oclog.Printf("HTTP failed for %s, falling back to HTTPS (skip-verify): %v\n", dest, err)
		}
		return effectiveDest, err
	})
}

func (c *MirrorClient) copyImageWith(ctx context.Context, rc *regclient.RegClient, src, dest string, opts ...regclient.ImageOpts) (string, error) {
	srcRef, err := ref.New(src)
	if err != nil {
		return "", fmt.Errorf("failed to parse source reference %s: %w", src, err)
	}

	destRef, err := ref.New(dest)
	if err != nil {
		return "", fmt.Errorf("failed to parse destination reference %s: %w", dest, err)
	}

	// Synthesise a tag from the source digest only when the destination has no explicit tag.
	if srcRef.Digest != "" && srcRef.Tag == "" && destRef.Tag == "" {
		tag := strings.Replace(srcRef.Digest, ":", "-", 1)
		destRef.Tag = tag
	}

	// The image itself is copied without ImageWithReferrers: with that option
	// regclient lists the source's referrers and returns the listing error as
	// fatal, so a registry whose referrers fallback tag (sha256-<hex>) resolves
	// to a non-index manifest (e.g. registry.gitlab.com) fails the whole copy
	// with "manifest is not an OCI index" (#278). Referrers are copied
	// best-effort below instead.
	err = rc.ImageCopy(ctx, srcRef, destRef, opts...)
	if err != nil {
		return "", fmt.Errorf("failed to copy image %s to %s: %w", src, dest, err)
	}

	effectiveDest := destRef.CommonName()

	c.copyReferrersBestEffort(ctx, rc, srcRef, destRef)

	c.copyCosignTagsBestEffort(ctx, rc, srcRef, destRef)

	return effectiveDest, nil
}

// cosignTagSuffixes are the tag suffixes cosign uses for objects stored as
// tags next to an image (sha256-<hex><suffix>): signatures, attestations
// (cosign attest) and attached SBOMs (cosign attach sbom).
var cosignTagSuffixes = []string{".sig", ".att", ".sbom"}

// copyCosignTagsBestEffort copies cosign's tag-based signatures, attestations
// and SBOMs of the just-copied image. They are not returned by the OCI
// referrers API, so copyReferrersBestEffort does not see them. The tags are
// named after the source manifest digest, which is resolved when src was
// given by tag. Missing tags — the common case — are skipped silently; other
// failures are logged, never returned, because the image itself has already
// been copied.
func (c *MirrorClient) copyCosignTagsBestEffort(ctx context.Context, rc *regclient.RegClient, srcRef, destRef ref.Ref) {
	srcDigest := srcRef.Digest
	if srcDigest == "" {
		m, err := rc.ManifestHead(ctx, srcRef, regclient.WithManifestRequireDigest())
		if err != nil {
			oclog.Printf("Could not resolve digest of %s, skipping cosign tag copy: %v\n", srcRef.CommonName(), err)
			return
		}
		srcDigest = m.GetDescriptor().Digest.String()
	}
	base := strings.Replace(srcDigest, ":", "-", 1)
	for _, suffix := range cosignTagSuffixes {
		tag := base + suffix
		srcTagRef := srcRef.SetTag(tag)
		if _, err := rc.ManifestHead(ctx, srcTagRef); err != nil {
			if !errors.Is(err, errs.ErrNotFound) {
				oclog.Printf("Could not check cosign tag %s of %s: %v\n", tag, srcRef.CommonName(), err)
			}
			continue
		}
		if err := rc.ImageCopy(ctx, srcTagRef, destRef.SetTag(tag)); err != nil {
			oclog.Printf("Could not copy cosign tag %s of %s: %v\n", tag, srcRef.CommonName(), err)
			continue
		}
		oclog.Printf("Copied cosign %s\n", tag)
	}
}

// copyReferrersBestEffort copies the referrers (e.g. cosign signatures) of the
// just-copied image from srcRef's repository to destRef's repository. It is
// strictly best-effort: any failure — the source registry not implementing the
// referrers API, its fallback tag resolving to a non-index manifest (GitLab,
// #278), or an individual referrer failing to copy — is only logged, never
// returned, because the image itself has already been copied successfully.
func (c *MirrorClient) copyReferrersBestEffort(ctx context.Context, rc *regclient.RegClient, srcRef, destRef ref.Ref) {
	srcDigest := srcRef.Digest
	if srcDigest == "" {
		if m, err := rc.ManifestHead(ctx, srcRef); err == nil {
			srcDigest = m.GetDescriptor().Digest.String()
		}
	}
	if srcDigest == "" {
		return
	}
	subject := srcRef.SetDigest(srcDigest)
	rl, err := rc.ReferrerList(ctx, subject)
	if err != nil {
		oclog.Printf("Could not list referrers of %s, skipping referrer copy: %v\n", srcRef.CommonName(), err)
		return
	}
	for _, d := range rl.Descriptors {
		rSrc := srcRef.SetDigest(d.Digest.String())
		rDst := destRef.SetDigest(d.Digest.String())
		if err := rc.ImageCopy(ctx, rSrc, rDst); err != nil {
			oclog.Printf("Could not copy referrer %s of %s: %v\n", d.Digest.String(), srcRef.CommonName(), err)
		}
	}
}

// CheckExist checks if an image exists at the destination registry.
// Returns (true, nil) if the image exists, (false, nil) if it does not exist
// (404/MANIFEST_UNKNOWN), or (false, err) for other errors (auth, network).
func (c *MirrorClient) CheckExist(ctx context.Context, image string) (bool, error) {
	return withFallback(ctx, c, func(rc *regclient.RegClient) (bool, error) {
		return c.checkExistWith(ctx, rc, image)
	})
}

func (c *MirrorClient) checkExistWith(ctx context.Context, rc *regclient.RegClient, image string) (bool, error) {
	r, err := ref.New(image)
	if err != nil {
		return false, err
	}

	_, err = rc.ManifestHead(ctx, r)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return false, nil
		}
		return false, fmt.Errorf("manifest head for %s: %w", image, err)
	}

	return true, nil
}

// GetDigest returns the digest of an image
func (c *MirrorClient) GetDigest(ctx context.Context, image string) (string, error) {
	return withFallback(ctx, c, func(rc *regclient.RegClient) (string, error) {
		return c.getDigestWith(ctx, rc, image)
	})
}

func (c *MirrorClient) getDigestWith(ctx context.Context, rc *regclient.RegClient, image string) (string, error) {
	r, err := ref.New(image)
	if err != nil {
		return "", err
	}

	m, err := rc.ManifestHead(ctx, r)
	if err != nil {
		return "", err
	}

	return m.GetDescriptor().Digest.String(), nil
}

// BlobExists reports whether a blob is already present in the repository of r.
// Errors (auth, network, 404) are treated as "not present" so callers can
// simply fall back to uploading the blob.
func (c *MirrorClient) BlobExists(ctx context.Context, r ref.Ref, d descriptor.Descriptor) bool {
	if br, err := c.rc.BlobHead(ctx, r, d); err == nil {
		_ = br.Close()
		return true
	}
	if c.rcFallback != nil {
		if br, err := c.rcFallback.BlobHead(ctx, r, d); err == nil {
			_ = br.Close()
			return true
		}
	}
	return false
}

// ManifestHead performs a HEAD request for a manifest, returning its descriptor
// without downloading the body.
func (c *MirrorClient) ManifestHead(ctx context.Context, r ref.Ref) (manifest.Manifest, error) {
	return withFallback(ctx, c, func(rc *regclient.RegClient) (manifest.Manifest, error) {
		return rc.ManifestHead(ctx, r)
	})
}

// ManifestGet retrieves a manifest from the registry.
func (c *MirrorClient) ManifestGet(ctx context.Context, r ref.Ref) (manifest.Manifest, error) {
	return withFallback(ctx, c, func(rc *regclient.RegClient) (manifest.Manifest, error) {
		return rc.ManifestGet(ctx, r)
	})
}

// ReferrerList retrieves OCI 1.1 referrers (falling back to the sha256-<hex>
// index tag when the registry does not support the referrers API) for r.
func (c *MirrorClient) ReferrerList(ctx context.Context, r ref.Ref, opts ...scheme.ReferrerOpts) (referrer.ReferrerList, error) {
	return withFallback(ctx, c, func(rc *regclient.RegClient) (referrer.ReferrerList, error) {
		return rc.ReferrerList(ctx, r, opts...)
	})
}

// TagList returns the tags of the repository of r.
func (c *MirrorClient) TagList(ctx context.Context, r ref.Ref) ([]string, error) {
	return withFallback(ctx, c, func(rc *regclient.RegClient) ([]string, error) {
		tl, err := rc.TagList(ctx, r)
		if err != nil {
			return nil, err
		}
		return tl.GetTags()
	})
}

// ManifestPut pushes a manifest to the registry.
func (c *MirrorClient) ManifestPut(ctx context.Context, r ref.Ref, m manifest.Manifest) error {
	_, err := withFallback(ctx, c, func(rc *regclient.RegClient) (struct{}, error) {
		return struct{}{}, rc.ManifestPut(ctx, r, m)
	})
	return err
}

// BlobGet retrieves a blob from the registry.
func (c *MirrorClient) BlobGet(ctx context.Context, r ref.Ref, d descriptor.Descriptor) (blob.Reader, error) {
	return withFallback(ctx, c, func(rc *regclient.RegClient) (blob.Reader, error) {
		return rc.BlobGet(ctx, r, d)
	})
}

// BlobPut pushes a blob to the registry.
func (c *MirrorClient) BlobPut(ctx context.Context, r ref.Ref, d descriptor.Descriptor, rdr io.Reader) (descriptor.Descriptor, error) {
	return withFallback(ctx, c, func(rc *regclient.RegClient) (descriptor.Descriptor, error) {
		if rc != c.rc {
			// Reset reader for fallback if possible (e.g. *bytes.Reader).
			if seeker, ok := rdr.(io.Seeker); ok {
				_, _ = seeker.Seek(0, io.SeekStart)
			}
		}
		return rc.BlobPut(ctx, r, d, rdr)
	})
}

// BlobCopy copies a blob from src to dst, using cross-repo mount when possible.
// The blob is streamed; blobs above largeBlobThreshold use a chunked upload.
func (c *MirrorClient) BlobCopy(ctx context.Context, src, dst ref.Ref, d descriptor.Descriptor) error {
	_, err := withFallback(ctx, c, func(rc *regclient.RegClient) (struct{}, error) {
		return struct{}{}, rc.BlobCopy(ctx, src, dst, d)
	})
	return err
}

// ImageConfig retrieves the OCI image config for a given ref and platform.
func (c *MirrorClient) ImageConfig(ctx context.Context, r ref.Ref) (*blob.BOCIConfig, error) {
	return withFallback(ctx, c, func(rc *regclient.RegClient) (*blob.BOCIConfig, error) {
		return rc.ImageConfig(ctx, r, regclient.ImageWithPlatform("linux/amd64"))
	})
}

// DeleteManifest deletes an image from the registry by reference. Returns nil
// if the image was already gone (404).
//
// Tag references only remove that tag (regclient TagDelete: the OCI tag
// delete API where supported, otherwise the tag is re-pointed at a unique
// throw-away manifest which is then deleted). Deleting the manifest by digest
// instead would remove every tag sharing that digest — e.g. the unchanged
// components of a remaining release version in openshift/release. Digest
// references delete the manifest itself.
func (c *MirrorClient) DeleteManifest(ctx context.Context, image string) error {
	_, err := withFallback(ctx, c, func(rc *regclient.RegClient) (struct{}, error) {
		return struct{}{}, c.deleteManifestWith(ctx, rc, image)
	})
	return err
}

func (c *MirrorClient) deleteManifestWith(ctx context.Context, rc *regclient.RegClient, image string) error {
	r, err := ref.New(image)
	if err != nil {
		return fmt.Errorf("failed to parse reference %s: %w", image, err)
	}

	if r.Digest == "" {
		err = rc.TagDelete(ctx, r)
		if err != nil {
			if errors.Is(err, errs.ErrNotFound) {
				return nil // already gone
			}
			return fmt.Errorf("failed to delete tag %s: %w", image, err)
		}
		return nil
	}

	err = rc.ManifestDelete(ctx, r)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return nil // already gone
		}
		return fmt.Errorf("failed to delete manifest %s: %w", image, err)
	}
	return nil
}

// tempFileReader wraps an os.File and removes the file on Close.
type tempFileReader struct {
	*os.File
}

func (r *tempFileReader) Close() error {
	err := r.File.Close()
	_ = os.Remove(r.Name())
	return err
}

// bufferLargeBlobs is a regclient BlobReaderHook used by CopyImageBuffered
// that pre-buffers large blobs to disk before they are pushed to the
// destination with a single monolithic PUT (BlobMax=-1) streaming from local
// disk. It is the fallback for registries that reject the streamed chunked
// upload used by CopyImage.
func bufferLargeBlobs(br *blob.BReader) (*blob.BReader, error) {
	d := br.GetDescriptor()
	if d.Size > 0 && d.Size <= largeBlobThreshold {
		return br, nil
	}

	oclog.Printf("Buffering large blob (%d bytes) to disk before upload\n", d.Size)

	f, err := os.CreateTemp(blobBufferDir, "blob-*.tmp")
	if err != nil {
		_ = br.Close()
		return nil, fmt.Errorf("failed to create temp file for blob buffer: %w", err)
	}

	n, err := io.Copy(f, br)
	_ = br.Close()
	if err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return nil, fmt.Errorf("failed to buffer blob to disk: %w", err)
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return nil, fmt.Errorf("failed to seek blob buffer file: %w", err)
	}

	if d.Size <= 0 {
		d.Size = n
	}

	return blob.NewReader(
		blob.WithReader(&tempFileReader{f}),
		blob.WithDesc(d),
	), nil
}
