// Package chartmirror pushes downloaded Helm chart archives into the target
// registry as OCI artifacts (media type application/vnd.cncf.helm.chart.content.v1.tar+gzip),
// the same layout `helm push` produces, so disconnected clusters can install
// the mirrored charts via `oci://<registry>/...`.
package chartmirror

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/regclient/regclient/types/descriptor"
	"github.com/regclient/regclient/types/manifest"
	"github.com/regclient/regclient/types/mediatype"
	v1 "github.com/regclient/regclient/types/oci/v1"
	"github.com/regclient/regclient/types/ref"

	mirrorclient "github.com/mariusbertram/oc-mirror-operator/pkg/mirror/client"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/destpath"
)

// ChartLayerMediaType is the layer media type of a Helm chart archive in an
// OCI artifact (what helm push uses today).
const ChartLayerMediaType = "application/vnd.cncf.helm.chart.content.v1.tar+gzip"

// chartConfigMediaType is the config blob media type of a Helm chart OCI
// artifact. Its content is the (empty) JSON object, as written by helm push.
const chartConfigMediaType = "application/vnd.cncf.helm.config.v1+json"

// chartRepoPrefix is the repository namespace under the target registry all
// mirrored charts are pushed to: <registry>/charts/<repoName>/<chart>:<version>.
const chartRepoPrefix = "charts"

// ChartDestination returns the target OCI reference a chart archive is
// mirrored to: <registry>/charts/<repoName>/<chartName>:<chartVersion>, the
// layout helm push produces.
func ChartDestination(registry, repoName, chartName, chartVersion string) string {
	dest, _, _ := ChartDestinationWithPolicy(destpath.Policy{Registry: registry}, repoName, chartName, chartVersion)
	return dest
}

// ChartDestinationWithPolicy returns the target OCI reference a chart archive
// is mirrored to under policy, applying MaxNestedPaths when > 0.
func ChartDestinationWithPolicy(policy destpath.Policy, repoName, chartName, chartVersion string) (destRef, unconstrainedRepo string, err error) {
	relRepo := fmt.Sprintf("%s/%s/%s", chartRepoPrefix, repoName, chartName)
	destRepo, unconstrained, err := policy.MapRepo(relRepo)
	if err != nil {
		return "", "", err
	}
	return fmt.Sprintf("%s:%s", destRepo, chartVersion), unconstrained, nil
}

// ParseChartDestination splits a reference produced by ChartDestination
// back into its registry, repository name, chart name and chart version.
// The charts/ namespace segment is located by name (not position), so the
// registry may contain a port and/or a repository path prefix (e.g.
// "registry.example.com:5000/mirror/charts/bitnami/nginx:15.5.1").
func ParseChartDestination(dest string) (registry, repoName, chartName, chartVersion string, err error) {
	rest := dest
	if i := strings.LastIndex(rest, ":"); i >= 0 && !strings.Contains(rest[i+1:], "/") {
		chartVersion = rest[i+1:]
		rest = rest[:i]
	}
	if chartVersion == "" {
		return "", "", "", "", fmt.Errorf("invalid chart destination %q: no chart version", dest)
	}
	parts := strings.Split(rest, "/")
	for idx := 1; idx+2 < len(parts); idx++ {
		if parts[idx] != chartRepoPrefix {
			continue
		}
		registry, repoName, chartName := strings.Join(parts[:idx], "/"), parts[idx+1], parts[idx+2]
		// Guard against a registry path that itself contains a charts/
		// segment: only the LAST charts/ before the chart name yields a
		// reference that ChartDestination reproduces verbatim.
		if ChartDestination(registry, repoName, chartName, chartVersion) == dest {
			return registry, repoName, chartName, chartVersion, nil
		}
	}
	return "", "", "", "", fmt.Errorf("invalid chart destination %q", dest)
}

// Pusher pushes chart archives into the target registry as OCI artifacts.
type Pusher struct {
	client *mirrorclient.MirrorClient
}

// NewPusher returns a Pusher pushing through client (the manager's registry
// client for the MirrorTarget, so auth/insecure handling matches images).
func NewPusher(client *mirrorclient.MirrorClient) *Pusher {
	return &Pusher{client: client}
}

// PushChart pushes the chart archive data (a .tgz, as downloaded from its
// repository) as a Helm OCI artifact to
// <registry>/<chartRepoPrefix>/<repoName>/<chartName>:<chartVersion>, the
// layout helm push produces, and returns the pushed reference. A nil client
// (e.g. from a nil MirrorClient) returns a clear error instead of panicking.
func (p *Pusher) PushChart(ctx context.Context, registry, repoName, chartName, chartVersion string, archive []byte) (string, error) {
	if p == nil || p.client == nil {
		return "", fmt.Errorf("push chart %s: no registry client configured", chartName)
	}
	if chartName == "" || chartVersion == "" {
		return "", fmt.Errorf("push chart: name %q and version %q are required", chartName, chartVersion)
	}
	if repoName == "" {
		return "", fmt.Errorf("push chart %s: repository name is required", chartName)
	}
	if registry == "" {
		return "", fmt.Errorf("push chart %s: target registry is required", chartName)
	}

	dest := fmt.Sprintf("%s/%s/%s/%s:%s", registry, chartRepoPrefix, repoName, chartName, chartVersion)
	return p.PushChartRef(ctx, dest, archive)
}

// PushChartRef pushes the chart archive data as a Helm OCI artifact directly to
// dest (which must include a tag/version, e.g.
// "<registry>/charts/<repo>/<chart>:<version>" or its depth-collapsed form).
func (p *Pusher) PushChartRef(ctx context.Context, dest string, archive []byte) (string, error) {
	if p == nil || p.client == nil {
		return "", fmt.Errorf("push chart %s: no registry client configured", dest)
	}
	if strings.TrimSpace(dest) == "" {
		return "", fmt.Errorf("push chart: destination reference is required")
	}
	_, suffix := destpath.SplitRepoAndSuffix(dest)
	if !strings.HasPrefix(suffix, ":") || len(suffix) <= 1 {
		return "", fmt.Errorf("invalid chart destination %q: no chart version", dest)
	}

	destRef, err := ref.New(dest)
	if err != nil {
		return "", fmt.Errorf("parse chart destination %s: %w", dest, err)
	}

	layerDesc := descriptor.Descriptor{MediaType: ChartLayerMediaType, Digest: digest.FromBytes(archive), Size: int64(len(archive))}
	layerCtx, layerCancel := context.WithTimeout(ctx, 5*time.Minute)
	_, err = p.client.BlobPut(layerCtx, destRef, layerDesc, bytes.NewReader(archive))
	layerCancel()
	if err != nil {
		return "", fmt.Errorf("push chart layer of %s: %w", dest, err)
	}

	cfgData := []byte("{}")
	cfgDesc := descriptor.Descriptor{MediaType: chartConfigMediaType, Digest: digest.FromBytes(cfgData), Size: int64(len(cfgData))}
	cfgCtx, cfgCancel := context.WithTimeout(ctx, 2*time.Minute)
	_, err = p.client.BlobPut(cfgCtx, destRef, cfgDesc, bytes.NewReader(cfgData))
	cfgCancel()
	if err != nil {
		return "", fmt.Errorf("push chart config of %s: %w", dest, err)
	}

	ociManifest := v1.Manifest{
		Versioned: v1.ManifestSchemaVersion,
		MediaType: mediatype.OCI1Manifest,
		Config:    cfgDesc,
		Layers:    []descriptor.Descriptor{layerDesc},
	}
	m, err := manifest.New(manifest.WithOrig(ociManifest))
	if err != nil {
		return "", fmt.Errorf("create chart manifest for %s: %w", dest, err)
	}

	mfCtx, mfCancel := context.WithTimeout(ctx, 2*time.Minute)
	err = p.client.ManifestPut(mfCtx, destRef, m)
	mfCancel()
	if err != nil {
		return "", fmt.Errorf("push chart manifest %s: %w", dest, err)
	}
	return dest, nil
}
