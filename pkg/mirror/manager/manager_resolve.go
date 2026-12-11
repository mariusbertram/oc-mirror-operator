/*
Copyright 2026 Marius Bertram.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package manager

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mariusbertram/oc-mirror-operator/pkg/oclog"

	"github.com/opencontainers/go-digest"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/catalog"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/chartmirror"
	mirrorclient "github.com/mariusbertram/oc-mirror-operator/pkg/mirror/client"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/cosign"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/destpath"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/graph"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/imagestate"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/release"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/resources"
	pkgrelease "github.com/mariusbertram/oc-mirror-operator/pkg/release"
	"github.com/operator-framework/operator-registry/alpha/declcfg"
)

// saveCatalogPackages persists catalog package information in two ConfigMaps:
//   - oc-mirror-<target>-<slug>-packages: filtered packages (all selected bundles)
//   - oc-mirror-<target>-<slug>-upstream-packages: upstream packages (channel heads only)
func (m *MirrorManager) saveCatalogPackages(ctx context.Context, slug string, info resources.CatalogInfo, filtered *declcfg.DeclarativeConfig, upstream *declcfg.DeclarativeConfig) error {
	if err := m.writeCatalogPackagesCM(ctx, slug, info, filtered, false); err != nil {
		return fmt.Errorf("filtered packages: %w", err)
	}
	if err := m.writeCatalogPackagesCM(ctx, slug, info, upstream, true); err != nil {
		return fmt.Errorf("upstream packages: %w", err)
	}
	return nil
}

// ensureUpstreamCatalogPackages loads and saves the upstream catalog package CM
// when a cache hit skips ResolveCatalogFull. Only pulls the catalog image if
// the upstream CM does not yet exist. pinnedCatalog is the digest-pinned
// reference (see resolveOperatorSection) used for the actual pull; info
// (and its human-readable info.SourceCatalog) is used only for display/CM
// content.
func (m *MirrorManager) ensureUpstreamCatalogPackages(ctx context.Context, resolver *catalog.CatalogResolver, slug string, info resources.CatalogInfo, pinnedCatalog string) error {
	cmName := fmt.Sprintf("oc-mirror-%s-%s-upstream-packages", m.TargetName, slug)
	existing := &corev1.ConfigMap{}
	err := m.Client.Get(ctx, client.ObjectKey{Name: cmName, Namespace: m.Namespace}, existing)
	if err == nil {
		return nil // already populated
	}
	if client.IgnoreNotFound(err) != nil {
		return err
	}
	upstream, err := resolver.LoadFBC(ctx, pinnedCatalog)
	if err != nil {
		return fmt.Errorf("load upstream FBC: %w", err)
	}
	return m.writeCatalogPackagesCM(ctx, slug, info, upstream, true)
}

func (m *MirrorManager) writeCatalogPackagesCM(ctx context.Context, slug string, info resources.CatalogInfo, cfg *declcfg.DeclarativeConfig, isUpstream bool) error {
	var resp resources.CatalogPackagesResponse
	if isUpstream {
		resp = resources.BuildUpstreamCatalogPackagesResponse(info, cfg)
	} else {
		resp = resources.BuildCatalogPackagesResponse(info, cfg)
	}

	data, err := json.Marshal(resp)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}

	var cmName string
	if isUpstream {
		cmName = fmt.Sprintf("oc-mirror-%s-%s-upstream-packages", m.TargetName, slug)
	} else {
		cmName = fmt.Sprintf("oc-mirror-%s-%s-packages", m.TargetName, slug)
	}

	labelKey := "oc-mirror.openshift.io/catalog-packages"
	if isUpstream {
		labelKey = "oc-mirror.openshift.io/catalog-upstream-packages"
	}

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cmName,
			Namespace: m.Namespace,
			Labels: map[string]string{
				labelKey:                              slug,
				"oc-mirror.openshift.io/mirrortarget": m.TargetName,
			},
		},
		Data: map[string]string{"packages.json": string(data)},
	}

	// Set OwnerReference if MirrorTarget is available
	mt := &mirrorv1alpha1.MirrorTarget{}
	if err := m.Client.Get(ctx, client.ObjectKey{Name: m.TargetName, Namespace: m.Namespace}, mt); err == nil {
		_ = controllerutil.SetControllerReference(mt, cm, m.Scheme)
	}

	existing := &corev1.ConfigMap{}
	err = m.Client.Get(ctx, client.ObjectKey{Name: cmName, Namespace: m.Namespace}, existing)
	if err != nil {
		if client.IgnoreNotFound(err) != nil {
			return err
		}
		return m.Client.Create(ctx, cm)
	}
	existing.Data = cm.Data
	existing.Labels = cm.Labels
	if mt.UID != "" {
		_ = controllerutil.SetControllerReference(mt, existing, m.Scheme)
	}
	return m.Client.Update(ctx, existing)
}

// releaseResolveResult summarizes the outcome of resolving the release section,
// including cross-major bridge evaluation state.
type releaseResolveResult struct {
	annoChanged        bool
	hadError           bool
	hasCrossMajor      bool
	upgradePathSkipped bool
	warnings           []string
	// problems describes the release channels nothing could be resolved for.
	problems []string
}

// imageSetResolveResult summarizes the outcome of resolving an entire ImageSet.
type imageSetResolveResult struct {
	state              imagestate.ImageState
	stateChanged       bool
	hadError           bool
	hasCrossMajor      bool
	upgradePathSkipped bool
	warnings           []string
	// problems describes the release channels, catalogs and packages that
	// could not be resolved.
	problems []string
}

// resolveImageSet enumerates the upstream content (releases, operator
// catalogs, additional images) referenced by an ImageSet, merges the result
// into the per-ImageSet imagestate ConfigMap, and refreshes the digest cache
// annotations.
//
// Caching: each spec entry has a stable signature (sig) computed via
// api/v1alpha1.OperatorEntrySignature / ReleaseChannelSignature. The ImageSet
// annotations "mirror.openshift.io/{catalog,release}-digest-<sig>" store the
// last-resolved upstream digest (catalog) or resolved-payload-list signature
// (release). On a cache hit the existing imagestate entries with matching
// (Origin, EntrySig) are carried over without doing the expensive component
// extraction or FBC parse.
//
// Partitioning: every entry written by this method records its EntrySig in
// the ImageEntry. carry-over copies only entries whose EntrySig matches the
// hit entry, so a cache-hit on op-A does NOT pull in stale entries that came
// from op-B in a previous resolution.
//
// recollect annotation: "mirror.openshift.io/recollect" forces a full bypass
// of all cache hits for this round; it is removed by this method as a
// one-shot trigger.
//
// Concurrency: the caller releases the manager mutex around resolveImageSet
// because cheap-but-non-zero network I/O happens here. State is merged with
// the live in-memory imagestate after re-acquiring the lock; see
// reconcile() in manager.go for the merge path that preserves concurrent
// worker callbacks.
// The final return value, hadError, reports whether ANY release channel or
// operator catalog entry failed to resolve/probe and had to fall back to
// carrying over its previous state (see carryOverByOriginAndSig call sites in
// resolveReleaseSection/resolveOperatorSection). The caller (manager.go
// Phase B) uses this to avoid marking the ImageSet as successfully polled —
// see the caller's justResolvedISes handling — so a transient probe failure
// does not silently suppress retries for up to a full pollInterval (default
// 24h): without this, a spec change that lands at the same moment as a
// transient upstream hiccup would have its ObservedGeneration/
// LastSuccessfulPollTime advanced anyway, and the newly-added content would
// not be picked up again until the next scheduled poll.
func (m *MirrorManager) resolveImageSet(ctx context.Context, is *mirrorv1alpha1.ImageSet, mt *mirrorv1alpha1.MirrorTarget, currentState imagestate.ImageState) (newState imagestate.ImageState, stateChanged bool, hadError bool, err error) {
	res, err := m.resolveImageSetWithResult(ctx, is, mt, currentState)
	if err != nil {
		return nil, false, res.hadError, err
	}
	return res.state, res.stateChanged, res.hadError, nil
}

func (m *MirrorManager) resolveImageSetWithResult(ctx context.Context, is *mirrorv1alpha1.ImageSet, mt *mirrorv1alpha1.MirrorTarget, currentState imagestate.ImageState) (imageSetResolveResult, error) {
	policy := mirror.PolicyForTarget(mt)
	if err := mirror.ValidateStaticSpec(policy, &is.Spec); err != nil {
		return imageSetResolveResult{}, err
	}
	matches, err := mirror.CompileBlockedImages(is.Spec.Mirror.BlockedImages)
	if err != nil {
		return imageSetResolveResult{hadError: true}, err
	}
	if currentState == nil {
		currentState = make(imagestate.ImageState)
	}

	collector, resolver := m.buildCollector(mt)

	annotations := is.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	_, recollect := annotations[mirrorv1alpha1.RecollectAnnotation]
	// After a change of mt.Spec.Registry or mt.Spec.MaxNestedPaths the cached
	// release/catalog/graph results still describe the old destinations:
	// collect them afresh, the same way a recollect does (#297, #329).
	depthChanged := maxNestedPathsNeedsCollect(is, mt, currentState)
	forceCollect := recollect || hasForeignDestinations(currentState, mt.Spec.Registry) || depthChanged
	newAnnotations := copyMap(annotations)
	if depthChanged {
		dropDigestCacheKeys(newAnnotations)
	}

	newState := make(imagestate.ImageState, len(currentState))
	// Pre-populate with entries this method does NOT own (legacy / unknown
	// origins) so we don't accidentally drop them.
	for dest, entry := range currentState {
		if entry == nil {
			continue
		}
		if !entry.Origin.Resolved() {
			cp := *entry
			newState[dest] = &cp
		}
	}

	// planned tracks every resolved destination before map deduplication in
	// newState so identical collapsed DestRefs from distinct sources are caught
	// as collisions rather than silently overwriting each other in the map.
	var planned []destpath.Entry
	recordImages := func(origin imagestate.ImageOrigin, imgs []mirror.TargetImage) {
		if policy.MaxNestedPaths <= 0 {
			return
		}
		for _, img := range imgs {
			destRepo, _ := destpath.SplitRepoAndSuffix(img.Destination)
			planned = append(planned, destpath.Entry{
				Kind:              string(origin),
				Source:            img.Source,
				UnconstrainedRepo: img.UnconstrainedRepo,
				DestRepo:          destRepo,
				DestRef:           img.Destination,
			})
		}
	}

	relRes, err := m.resolveReleaseSectionWithResult(ctx, collector, is, mt, currentState, newState, newAnnotations, forceCollect, recordImages)
	if err != nil {
		return imageSetResolveResult{}, fmt.Errorf("resolve releases: %w", err)
	}
	hadError := relRes.hadError

	opRes, err := m.resolveOperatorSection(ctx, resolver, is, mt, currentState, newState, newAnnotations, forceCollect, recordImages)
	if err != nil {
		return imageSetResolveResult{}, fmt.Errorf("resolve operators: %w", err)
	}
	hadError = hadError || len(opRes.problems) > 0

	// Additional images are cheap to enumerate; always re-collected.
	additional, err := collector.CollectAdditional(ctx, &is.Spec, mt, nil)
	if err != nil {
		return imageSetResolveResult{}, fmt.Errorf("collect additional images: %w", err)
	}
	recordImages(imagestate.OriginAdditional, additional)
	mergeIntoStateWithSig(newState, additional, imagestate.OriginAdditional, "", "additional", currentState)

	// Helm charts are re-resolved on every call (no separate digest cache,
	// unlike releases/operators) — chart downloads + template rendering are
	// comparatively cheap and this whole method already only runs on the
	// shouldResolve cadence (spec change or pollInterval), not every reconcile tick.
	// The chart archives themselves are also mirrored into the target registry
	// as OCI artifacts by the worker pods, through imagestate entries with
	// origin helm-chart (see resolveHelmCharts).
	helmHadError, err := m.resolveHelmChartsWithRecorder(ctx, collector, is, mt, currentState, newState, recordImages)
	if err != nil {
		return imageSetResolveResult{hadError: hadError}, fmt.Errorf("resolve helm charts: %w", err)
	}
	hadError = hadError || helmHadError

	// Remove any entry matching spec.mirror.blockedImages, regardless of which
	// origin produced it (including entries carried over from a previous
	// resolution or cache hit). Destinations dropped here lose their ImageSet
	// ref during mergeResolvedIntoConsolidated and are picked up by the
	// existing orphan-cleanup path the same way a removed/narrowed ImageSet
	// entry would be.
	filterBlockedImages(newState, matches)

	// Validate depth limits, overrides, and collisions across all resolved
	// entries (including pre-deduplication planned entries and built artifacts)
	// before pushing the graph image or returning state to be copied.
	if policy.MaxNestedPaths > 0 {
		v := destpath.NewValidator(policy)
		for _, e := range planned {
			if matches != nil && matches(e.Source) {
				continue
			}
			if err := v.Add(e); err != nil {
				return imageSetResolveResult{hadError: hadError}, err
			}
		}
		if err := addImageSetStateToValidator(v, policy, is, newState); err != nil {
			return imageSetResolveResult{hadError: hadError}, err
		}
		if err := addTargetExtraArtifactsToValidator(v, policy, mt); err != nil {
			return imageSetResolveResult{hadError: hadError}, err
		}
	}

	// Graph image build failures do not set hadError: they are retried
	// independently with exponential backoff (see shouldRetryGraph /
	// resolveGraphImage) so a broken graph build does not trigger full
	// release/catalog re-resolution on every manager tick, while GraphReady=False
	// still keeps MirrorComplete=False until the graph image is published.
	m.resolveGraphImage(ctx, is, mt, newAnnotations, forceCollect)

	// A resolve with errors leaves a depth change pending, so shouldResolve
	// retries the failed sections on the next tick.
	setMaxNestedPathsMarker(newAnnotations, mt.Spec.MaxNestedPaths, hadError)

	// Drop any annotation whose sig is no longer in spec.
	pruneObsoleteCacheAnnotations(newAnnotations, is)

	// The resolve-cache annotations describe what THIS MirrorTarget resolved;
	// the caller stores them in its own state ConfigMap of the ImageSet
	// (other MirrorTargets may mirror the same ImageSet), never on the
	// ImageSet itself. Recollect bookkeeping is the caller's as well.
	is.Annotations = newAnnotations

	stateChanged := !equalState(currentState, newState)
	return imageSetResolveResult{
		state:              newState,
		stateChanged:       stateChanged,
		hadError:           hadError,
		hasCrossMajor:      relRes.hasCrossMajor,
		upgradePathSkipped: relRes.upgradePathSkipped,
		warnings:           relRes.warnings,
		problems:           slices.Concat(relRes.problems, opRes.problems, opRes.notices),
	}, nil
}

// buildCollector returns a Collector + CatalogResolver pair using
// MirrorTarget-aware client (insecure-host config when set).
func (m *MirrorManager) buildCollector(mt *mirrorv1alpha1.MirrorTarget) (*mirror.Collector, *catalog.CatalogResolver) {
	mc := m.registryClientFor(mt)
	return mirror.NewCollector(mc), catalog.New(mc)
}

// registryClientFor returns a MirrorClient configured for mt's target
// registry, using the insecure-host override when set.
func (m *MirrorManager) registryClientFor(mt *mirrorv1alpha1.MirrorTarget) *mirrorclient.MirrorClient {
	hosts := insecureHostsFor(mt)
	if hosts == nil {
		return m.mirrorClient
	}
	return mirrorclient.NewMirrorClient(hosts, m.authConfigPath)
}

// insecureHostsFor returns the registry host of mt's target when mt sets
// spec.insecure, nil otherwise — the insecure-host list for its clients.
func insecureHostsFor(mt *mirrorv1alpha1.MirrorTarget) []string {
	if !mt.Spec.Insecure {
		return nil
	}
	host, _, _ := strings.Cut(mt.Spec.Registry, "/")
	if host == "" {
		return nil
	}
	return []string{host}
}

// setTargetInsecureHosts records the insecure-host list the manager's own
// registry clients use (see MirrorManager.insecureHosts).
func (m *MirrorManager) setTargetInsecureHosts(hosts []string) {
	m.insecureHosts.Store(&hosts)
}

// targetInsecureHosts returns the insecure-host list recorded by the last
// reconcile (nil before the first one or when the target is not insecure).
func (m *MirrorManager) targetInsecureHosts() []string {
	if p := m.insecureHosts.Load(); p != nil {
		return *p
	}
	return nil
}

// resolveHelmCharts resolves every chart listed in spec.mirror.helm.repositories:
// it downloads each chart once, extracts the component images from its
// rendered templates (merged into newState, origin helm), and records the
// chart archive itself as an imagestate entry (origin helm-chart) so a worker
// pod mirrors it into the target registry as a Helm OCI artifact at
// <registry>/charts/<repoName>/<chart>:<version> — the same
// Pending/Mirrored/Failed lifecycle, batching, retry and drift handling as
// every other entry. The manager never pushes registry content itself; that
// is exclusively the workers' job (see pkg/mirror/worker).
func (m *MirrorManager) resolveHelmCharts(
	ctx context.Context,
	collector *mirror.Collector,
	is *mirrorv1alpha1.ImageSet,
	mt *mirrorv1alpha1.MirrorTarget,
	currentState imagestate.ImageState,
	newState imagestate.ImageState,
) (hadError bool) {
	hadError, _ = m.resolveHelmChartsWithRecorder(ctx, collector, is, mt, currentState, newState, nil)
	return hadError
}

func (m *MirrorManager) resolveHelmChartsWithRecorder(
	ctx context.Context,
	collector *mirror.Collector,
	is *mirrorv1alpha1.ImageSet,
	mt *mirrorv1alpha1.MirrorTarget,
	currentState imagestate.ImageState,
	newState imagestate.ImageState,
	record func(imagestate.ImageOrigin, []mirror.TargetImage),
) (hadError bool, err error) {
	for _, repo := range is.Spec.Mirror.Helm.Repositories {
		for _, chart := range repo.Charts {
			chartHadError, chartErr := m.resolveHelmChart(ctx, collector, mt, currentState, newState, repo, chart, record)
			if chartErr != nil {
				return true, chartErr
			}
			hadError = chartHadError || hadError
		}
	}
	return hadError, nil
}

// resolveHelmChart resolves a single chart entry: it downloads the chart
// once, extracts the component images from its rendered templates (merged
// into newState, origin helm), and records the chart archive itself as an
// imagestate entry (origin helm-chart) for a worker pod to mirror as a Helm
// OCI artifact.
//
// On any resolve failure the chart's previous entries are carried over from
// currentState unchanged (via carryOverByOriginAndSig) and hadError is
// returned as true — the same transient-failure contract as the release and
// operator sections. Without the carry-over, a transient repository outage
// would drop the chart's entries from newState and orphan them in the merge,
// so (with cleanup-policy=Delete) the cleanup Job would delete already
// mirrored content from the target registry; without hadError, the poll
// timestamp would advance and the retry would wait a full pollInterval.
func (m *MirrorManager) resolveHelmChart(
	ctx context.Context,
	collector *mirror.Collector,
	mt *mirrorv1alpha1.MirrorTarget,
	currentState imagestate.ImageState,
	newState imagestate.ImageState,
	repo mirrorv1alpha1.Repository,
	chart mirrorv1alpha1.Chart,
	record func(imagestate.ImageOrigin, []mirror.TargetImage),
) (hadError bool, err error) {
	// Carry this chart's previous entries over unchanged. Both the
	// extracted-image entries (origin helm) and the chart artifact entry
	// (origin helm-chart) are scoped by their OriginRef label
	// ("helm <repo>/<chart>[":<version>]"), which is stable across
	// resolves even when the version pin or the upstream archive digest
	// changes; the EntrySig is deliberately NOT compared here, since a
	// resolve failure must not alter any mirrored-state bookkeeping.
	carryOver := func() {
		originRef := fmt.Sprintf("helm %s/%s", repo.Name, chart.Name)
		carryOverHelmEntriesWithLimit(currentState, newState, imagestate.OriginHelm, originRef, mt.Spec.MaxNestedPaths)
		carryOverHelmEntriesWithLimit(currentState, newState, imagestate.OriginHelmChart, originRef, mt.Spec.MaxNestedPaths)
	}

	policy := mirror.PolicyForTarget(mt)
	res, err := collector.EnumerateHelmChart(ctx, repo.URL, chart)
	if err != nil {
		oclog.Printf("Warning: failed to resolve helm chart %s/%s: %v\n", repo.Name, chart.Name, err)
		carryOver()
		return true, nil
	}
	for _, img := range res.Images {
		dest, unconstrained, mapErr := mirror.HelmImageDestination(policy, img)
		if mapErr != nil {
			return true, mapErr
		}
		ti := []mirror.TargetImage{{Source: img, Destination: dest, UnconstrainedRepo: unconstrained}}
		if record != nil {
			record(imagestate.OriginHelm, ti)
		}
		mergeIntoStateWithSig(newState, ti, imagestate.OriginHelm, "", fmt.Sprintf("helm %s/%s", repo.Name, chart.Name), currentState)
	}

	// Queue the chart archive itself for mirroring by a worker pod.
	// Source is a self-describing helm:// reference encoding the
	// repository URL, chart name and the version the reference resolved
	// to; the worker's chart copier understands it. The EntrySig includes
	// the archive digest, and mergeIntoStateWithSig re-queues a Mirrored
	// entry whose EntrySig changed (re-published upstream content).
	source := mirror.HelmChartSource(repo.URL, chart.Name, res.Version)
	dest, unconstrained, mapErr := chartmirror.ChartDestinationWithPolicy(policy, repo.Name, chart.Name, res.Version)
	if mapErr != nil {
		return true, mapErr
	}
	sig := mirror.HelmChartSignature(repo.Name, chart.Name, res.Version, digest.FromBytes(res.Archive).String())
	chartTI := []mirror.TargetImage{{Source: source, Destination: dest, UnconstrainedRepo: unconstrained}}
	if record != nil {
		record(imagestate.OriginHelmChart, chartTI)
	}
	mergeIntoStateWithSig(newState, chartTI, imagestate.OriginHelmChart, sig, fmt.Sprintf("helm %s/%s:%s", repo.Name, chart.Name, res.Version), currentState)
	return false, nil
}

// resolveGraphImage builds and pushes the Cincinnati graph-data image (see
// pkg/mirror/graph) when spec.mirror.platform.graph is set, throttled to the
// MirrorTarget's pollInterval so it isn't rebuilt on every unrelated spec
// change. Returns true if newAnnotations was modified (the caller is
// responsible for persisting it, same as the release/operator sections).
//
// Unlike releases and operators, the graph image isn't tracked as a
// TargetImage/imagestate entry — it's a single side-effect build, not part of
// the per-image Pending/Mirrored/Failed lifecycle, so a timestamp annotation
// is sufficient to track "last built".
func (m *MirrorManager) resolveGraphImage(ctx context.Context, is *mirrorv1alpha1.ImageSet, mt *mirrorv1alpha1.MirrorTarget, newAnnotations map[string]string, recollect bool) bool {
	if !is.Spec.Mirror.Platform.Graph {
		m.clearGraphFailure(is.Name)
		return false
	}

	now := time.Now()
	if !recollect {
		if builtAtStr := newAnnotations[mirrorv1alpha1.GraphImageBuiltAnnotation]; builtAtStr != "" {
			if builtAt, err := time.Parse(time.RFC3339, builtAtStr); err == nil {
				interval, pollingEnabled := effectivePollInterval(mt)
				if !pollingEnabled || now.Sub(builtAt) < interval {
					return false
				}
			}
		} else if m.inGraphBackoff(is.Name, now) {
			return false
		}
	}

	build := m.buildGraphImage
	if build == nil {
		build = func(ctx context.Context, mt *mirrorv1alpha1.MirrorTarget) (string, error) {
			return graph.New(m.registryClientFor(mt)).BuildAndPushWithPolicy(ctx, mirror.PolicyForTarget(mt))
		}
	}
	digest, err := build(ctx, mt)
	if err != nil {
		delete(newAnnotations, mirrorv1alpha1.GraphImageBuiltAnnotation)
		nextRetry := m.recordGraphFailure(is.Name, now)
		oclog.Printf("Warning: build graph-data image for %s: %v (next retry after %s)\n", is.Name, err, nextRetry.UTC().Format(time.RFC3339))
		return false
	}
	m.clearGraphFailure(is.Name)
	graphTarget, _, _ := graph.TargetImageWithPolicy(mirror.PolicyForTarget(mt))
	oclog.Printf("Graph-data image pushed: %s (digest %s)\n", graphTarget, digest)

	newAnnotations[mirrorv1alpha1.GraphImageBuiltAnnotation] = now.UTC().Format(time.RFC3339)
	return true
}

// The second return value, hadError, reports whether any channel failed to
// probe/collect (as opposed to a legitimate cache hit or an empty match set)
// and had to fall back to carrying over its previous state — see
// resolveImageSet's doc comment for why the caller needs this.
//
//nolint:unparam
func (m *MirrorManager) resolveReleaseSection(
	ctx context.Context,
	collector *mirror.Collector,
	is *mirrorv1alpha1.ImageSet,
	mt *mirrorv1alpha1.MirrorTarget,
	currentState imagestate.ImageState,
	newState imagestate.ImageState,
	annotations map[string]string,
	recollect bool,
) (annoChanged bool, hadError bool, err error) {
	res, err := m.resolveReleaseSectionWithResult(ctx, collector, is, mt, currentState, newState, annotations, recollect, nil)
	return res.annoChanged, res.hadError, err
}

//nolint:unparam
func (m *MirrorManager) resolveReleaseSectionWithResult(
	ctx context.Context,
	collector *mirror.Collector,
	is *mirrorv1alpha1.ImageSet,
	mt *mirrorv1alpha1.MirrorTarget,
	currentState imagestate.ImageState,
	newState imagestate.ImageState,
	annotations map[string]string,
	recollect bool,
	record func(imagestate.ImageOrigin, []mirror.TargetImage),
) (res releaseResolveResult, err error) {
	arch := is.Spec.Mirror.Platform.Architectures
	if len(arch) == 0 {
		arch = []string{"amd64"}
	}

	resolutionsByArch := make(map[string][]release.ChannelResolution, len(arch))
	channelByName := make(map[string]mirrorv1alpha1.ReleaseChannel, len(is.Spec.Mirror.Platform.Channels))
	anyOCPChannelFailed := false

	for _, ch := range is.Spec.Mirror.Platform.Channels {
		sig := mirrorv1alpha1.ReleaseChannelSignature(ch, arch, is.Spec.Mirror.Platform.KubeVirtContainer)
		annoKey := mirrorv1alpha1.ReleaseDigestAnnotationKey(sig)
		cached := annotations[annoKey]
		originRef := fmt.Sprintf("%s [%s]", ch.Name, strings.Join(arch, ","))
		isOCP := ch.Type == "" || ch.Type == mirrorv1alpha1.TypeOCP

		// Every architecture has its own Cincinnati graph and payloads.
		nodesByArch := make(map[string][]release.Node, len(arch))
		graphsByArch := make(map[string]*release.Graph, len(arch))
		var verifiedNodes []release.Node
		var probeErr error
		rejected := false
		for _, a := range arch {
			payloadNodes, g, resolveErr := collector.ResolveReleasePayloadNodesWithGraph(ctx, ch, a)
			if resolveErr != nil {
				probeErr = fmt.Errorf("%s: %w", a, resolveErr)
				break
			}
			verified := m.verifyReleaseNodes(ctx, ch, payloadNodes)
			if len(verified) == 0 && len(payloadNodes) > 0 {
				rejected = true
				break
			}
			nodesByArch[a] = verified
			graphsByArch[a] = g
			verifiedNodes = append(verifiedNodes, verified...)
		}
		if probeErr != nil {
			oclog.Printf("Warning: probe release channel %s: %v\n", ch.Name, probeErr)
			res.problems = append(res.problems, resolveProblem("release channel "+ch.Name+": cannot be resolved: "+probeErr.Error()))
			carryOverByOriginAndSigWithLimit(currentState, newState, imagestate.OriginRelease, sig, originRef, mt.Spec.MaxNestedPaths)
			res.hadError = true
			if isOCP {
				anyOCPChannelFailed = true
			}
			continue
		}
		if rejected || len(verifiedNodes) == 0 {
			why := "no release matches the configured versions"
			if rejected {
				why = "no release passed signature verification"
			}
			oclog.Printf("Warning: release channel %s: %s; skipping\n", ch.Name, why)
			res.problems = append(res.problems, resolveProblem("release channel "+ch.Name+": "+why))
			carryOverByOriginAndSigWithLimit(currentState, newState, imagestate.OriginRelease, sig, originRef, mt.Spec.MaxNestedPaths)
			// Only treat this as a transient failure worth retrying sooner
			// than the next poll when nodes were actually found and rejected
			// by verification — no nodes at all (no versions in the
			// configured range yet) is a legitimate, stable outcome.
			res.hadError = res.hadError || rejected
			if rejected && isOCP {
				anyOCPChannelFailed = true
			}
			continue
		}

		channelByName[ch.Name] = ch
		for _, a := range arch {
			resolutionsByArch[a] = append(resolutionsByArch[a], release.ChannelResolution{
				Channel: mirror.ReleaseChannelSpec(ch),
				Nodes:   nodesByArch[a],
				Graph:   graphsByArch[a],
			})
		}

		freshSig := release.ResolvedSignature(release.NodeImages(verifiedNodes))
		if !recollect && cached != "" && cached == freshSig {
			carryOverByOriginAndSigWithLimit(currentState, newState, imagestate.OriginRelease, sig, originRef, mt.Spec.MaxNestedPaths)
			continue
		}

		images, collectErr := collector.CollectReleasesForChannel(ctx, &is.Spec, mt, ch, nodesByArch)
		if collectErr != nil {
			if destpath.IsPolicyError(collectErr) {
				return res, collectErr
			}
			oclog.Printf("Warning: collect release channel %s: %v\n", ch.Name, collectErr)
			res.problems = append(res.problems, resolveProblem("release channel "+ch.Name+": cannot be collected: "+collectErr.Error()))
			carryOverByOriginAndSigWithLimit(currentState, newState, imagestate.OriginRelease, sig, originRef, mt.Spec.MaxNestedPaths)
			res.hadError = true
			continue
		}
		if record != nil {
			record(imagestate.OriginRelease, images)
		}
		mergeIntoStateWithSig(newState, images, imagestate.OriginRelease, sig, originRef, currentState)

		// Persist the (already downloaded and verified) GPG signatures for the
		// Resource API. Failures here are best-effort — they do not block the
		// main mirroring flow, since verification already happened above.
		m.downloadSignaturesForNodes(ctx, verifiedNodes)

		if annotations[annoKey] != freshSig {
			annotations[annoKey] = freshSig
			res.annoChanged = true
		}
	}

	if len(is.Spec.Mirror.Platform.Channels) > 1 {
		if err := m.resolveCrossMajorBridge(ctx, collector, is, mt, arch, resolutionsByArch, channelByName, anyOCPChannelFailed, currentState, newState, annotations, recollect, record, &res); err != nil {
			return res, err
		}
	}

	return res, nil
}

// resolveCrossMajorBridge resolves required intermediate bridge releases across
// explicit cross-major OCP channel selections (e.g. 4.x -> 5.x) per
// architecture, reusing the graphs already fetched by resolveReleaseSection.
// Bridge releases are verified through the same GPG signature pipeline as
// normal channel releases and tracked under a dedicated bridge cache entry so
// any upstream change in the required bridge path invalidates the cached plan.
func (m *MirrorManager) resolveCrossMajorBridge(
	ctx context.Context,
	collector *mirror.Collector,
	is *mirrorv1alpha1.ImageSet,
	mt *mirrorv1alpha1.MirrorTarget,
	arch []string,
	resolutionsByArch map[string][]release.ChannelResolution,
	channelByName map[string]mirrorv1alpha1.ReleaseChannel,
	anyOCPChannelFailed bool,
	currentState imagestate.ImageState,
	newState imagestate.ImageState,
	annotations map[string]string,
	recollect bool,
	record func(imagestate.ImageOrigin, []mirror.TargetImage),
	res *releaseResolveResult,
) error {
	bridgeSig := mirrorv1alpha1.ReleaseBridgeSignature(is.Spec.Mirror.Platform.Channels, arch, is.Spec.Mirror.Platform.KubeVirtContainer)
	bridgeAnnoKey := mirrorv1alpha1.ReleaseDigestAnnotationKey(bridgeSig)
	bridgeOriginRef := fmt.Sprintf("cross-major bridge [%s]", strings.Join(arch, ","))

	if anyOCPChannelFailed {
		// Preserve previously mirrored bridge images across a transient probe or
		// signature error on one of the participating channels, and signal the
		// caller to keep the previous UpgradePathReady state intact.
		carryOverByOriginAndSigWithLimit(currentState, newState, imagestate.OriginRelease, bridgeSig, bridgeOriginRef, mt.Spec.MaxNestedPaths)
		res.upgradePathSkipped = true
		return nil
	}

	bridgeNodesByArch := make(map[string][]release.Node, len(arch))
	var allVerifiedBridgeNodes []release.Node
	var bridgeWarnings []release.CrossMajorWarning
	bridgeRejected := false

	for _, a := range arch {
		plan := release.ResolveCrossMajorForArch(a, resolutionsByArch[a])
		if plan == nil {
			continue
		}
		res.hasCrossMajor = true
		if plan.Warning != nil {
			oclog.Printf("Warning: %s\n", plan.Warning.Message)
			bridgeWarnings = append(bridgeWarnings, *plan.Warning)
			res.warnings = append(res.warnings, plan.Warning.Message)
		}
		if len(plan.BridgeNodes) == 0 {
			continue
		}
		srcCh := channelByName[plan.SourceChannel]
		tgtCh := channelByName[plan.TargetChannel]
		bridgeCh := mirrorv1alpha1.ReleaseChannel{
			Name:                      fmt.Sprintf("%s->%s bridge", plan.SourceChannel, plan.TargetChannel),
			Type:                      mirrorv1alpha1.TypeOCP,
			SkipSignatureVerification: srcCh.SkipSignatureVerification && tgtCh.SkipSignatureVerification,
		}
		verified := m.verifyReleaseNodes(ctx, bridgeCh, plan.BridgeNodes)
		if len(verified) < len(plan.BridgeNodes) {
			bridgeRejected = true
			msg := fmt.Sprintf("%s: required cross-major bridge release(s) from %s to %s for architecture %s failed signature verification and were skipped",
				release.ReasonNoUpgradePath, plan.FromVersion, plan.ToVersion, a)
			oclog.Printf("Warning: %s\n", msg)
			res.warnings = append(res.warnings, msg)
			continue
		}
		bridgeNodesByArch[a] = verified
		allVerifiedBridgeNodes = append(allVerifiedBridgeNodes, verified...)
	}

	if !res.hasCrossMajor {
		if _, exists := annotations[bridgeAnnoKey]; exists {
			delete(annotations, bridgeAnnoKey)
			res.annoChanged = true
		}
		return nil
	}

	if bridgeRejected {
		carryOverByOriginAndSigWithLimit(currentState, newState, imagestate.OriginRelease, bridgeSig, bridgeOriginRef, mt.Spec.MaxNestedPaths)
		res.hadError = true
		return nil
	}

	freshBridgeSig := release.ResolvedBridgeSignature(bridgeNodesByArch, bridgeWarnings)
	cachedBridge := annotations[bridgeAnnoKey]
	if !recollect && cachedBridge != "" && cachedBridge == freshBridgeSig {
		carryOverByOriginAndSigWithLimit(currentState, newState, imagestate.OriginRelease, bridgeSig, bridgeOriginRef, mt.Spec.MaxNestedPaths)
		return nil
	}

	if len(allVerifiedBridgeNodes) > 0 {
		bridgeImages, bridgeErr := collector.CollectReleasesForNodes(ctx, &is.Spec, mt, bridgeNodesByArch)
		if bridgeErr != nil {
			if destpath.IsPolicyError(bridgeErr) {
				return bridgeErr
			}
			oclog.Printf("Warning: collect cross-major bridge releases: %v\n", bridgeErr)
			carryOverByOriginAndSigWithLimit(currentState, newState, imagestate.OriginRelease, bridgeSig, bridgeOriginRef, mt.Spec.MaxNestedPaths)
			res.hadError = true
			return nil
		}
		if record != nil {
			record(imagestate.OriginRelease, bridgeImages)
		}
		mergeIntoStateWithSig(newState, bridgeImages, imagestate.OriginRelease, bridgeSig, bridgeOriginRef, currentState)
		m.downloadSignaturesForNodes(ctx, allVerifiedBridgeNodes)
	}

	if annotations[bridgeAnnoKey] != freshBridgeSig {
		annotations[bridgeAnnoKey] = freshBridgeSig
		res.annoChanged = true
	}
	return nil
}

// signatureConfigMapName returns the name of the ConfigMap that stores release
// GPG signatures for this MirrorTarget.
func (m *MirrorManager) signatureConfigMapName() string {
	return m.TargetName + "-signatures"
}

// verifyReleaseNodes downloads and cryptographically verifies the GPG
// signature of each release node against the embedded Red Hat release
// signing keys, returning only the nodes that verify successfully. A node
// whose signature cannot be downloaded or fails verification is dropped
// (logged, not mirrored) unless ch.SkipSignatureVerification is set.
//
// This runs before CollectReleasesForChannel/mergeIntoStateWithSig so a
// tampered or unsigned release payload is never queued for mirroring in the
// first place, rather than merely being flagged after the fact.
func (m *MirrorManager) verifyReleaseNodes(ctx context.Context, ch mirrorv1alpha1.ReleaseChannel, nodes []release.Node) []release.Node {
	if ch.Type == mirrorv1alpha1.TypeOKD && !ch.SkipSignatureVerification {
		oclog.Printf("Warning: channel %s has type okd but skipSignatureVerification is false; "+
			"OKD payloads are not signed with the Red Hat release keys, so every node will be rejected. "+
			"Set skipSignatureVerification: true on the channel to mirror OKD releases\n", ch.Name)
	}
	if ch.SkipSignatureVerification || len(nodes) == 0 {
		return nodes
	}

	sigClient := pkgrelease.NewSignatureClient(nil)
	verified := make([]release.Node, 0, len(nodes))
	for _, node := range nodes {
		digest := extractDigest(node.Image)
		if digest == "" {
			oclog.Printf("Warning: release node %s (%s) has no digest, cannot verify signature; skipping\n", ch.Name, node.Image)
			continue
		}
		sigData, err := sigClient.DownloadSignature(ctx, digest)
		if err != nil {
			oclog.Printf("Warning: download signature for %s (channel %s): %v; skipping until signed\n", digest, ch.Name, err)
			continue
		}
		if err := pkgrelease.VerifySignature(sigData, digest); err != nil {
			oclog.Printf("Warning: signature verification failed for %s (channel %s): %v; skipping\n", digest, ch.Name, err)
			continue
		}
		verified = append(verified, node)
	}
	return verified
}

// downloadSignaturesForNodes downloads the GPG signature for each release node
// and persists them in the <mt>-signatures ConfigMap (BinaryData: sha256-<hash>
// → raw GPG bytes). Missing or failed signatures are logged and skipped.
func (m *MirrorManager) downloadSignaturesForNodes(ctx context.Context, nodes []release.Node) {
	if len(nodes) == 0 {
		return
	}
	sigClient := pkgrelease.NewSignatureClient(nil)

	// Load existing signatures so we can skip already-downloaded ones.
	cmName := m.signatureConfigMapName()
	existing := &corev1.ConfigMap{}
	_ = m.Client.Get(ctx, types.NamespacedName{Namespace: m.Namespace, Name: cmName}, existing)
	if existing.BinaryData == nil {
		existing.BinaryData = map[string][]byte{}
	}

	newSigs := map[string][]byte{}
	for _, node := range nodes {
		digest := extractDigest(node.Image)
		if digest == "" {
			continue
		}
		key := strings.ReplaceAll(digest, ":", "-")
		if _, already := existing.BinaryData[key]; already {
			continue
		}
		data, err := sigClient.DownloadSignature(ctx, digest)
		if err != nil {
			oclog.Printf("Warning: download signature for %s: %v\n", digest, err)
			continue
		}
		newSigs[key] = data
	}

	if len(newSigs) == 0 {
		return
	}

	// Merge new signatures into the ConfigMap.
	for k, v := range newSigs {
		existing.BinaryData[k] = v
	}

	mt := &mirrorv1alpha1.MirrorTarget{}
	_ = m.Client.Get(ctx, client.ObjectKey{Name: m.TargetName, Namespace: m.Namespace}, mt)

	if existing.Name == "" {
		existing.Name = cmName
		existing.Namespace = m.Namespace
		existing.ObjectMeta = metav1.ObjectMeta{Name: cmName, Namespace: m.Namespace}
		if mt.UID != "" {
			_ = controllerutil.SetControllerReference(mt, existing, m.Scheme)
		}
		if err := m.Client.Create(ctx, existing); err != nil && !apierrors.IsAlreadyExists(err) {
			oclog.Printf("Warning: create signatures ConfigMap: %v\n", err)
		}
		return
	}
	if mt.UID != "" {
		_ = controllerutil.SetControllerReference(mt, existing, m.Scheme)
	}
	if err := m.Client.Update(ctx, existing); err != nil {
		oclog.Printf("Warning: update signatures ConfigMap: %v\n", err)
	}
}

// extractDigest extracts the sha256 digest from an image reference of the form
// "registry/repo@sha256:<hex>" or "registry/repo:tag@sha256:<hex>".
// Returns "" when no digest is found.
func extractDigest(imageRef string) string {
	idx := strings.Index(imageRef, "@sha256:")
	if idx < 0 {
		return ""
	}
	return imageRef[idx+1:] // "sha256:<hex>"
}

// operatorResolveResult summarizes the outcome of resolving the operator
// section. problems holds one description per catalog that could not be probed,
// verified or resolved and fell back to its previous state.
type operatorResolveResult struct {
	annoChanged bool
	problems    []string
	// notices belong into the status like problems, but resolving again would
	// not help, so they are no reason to retry.
	notices []string
}

// catalogProblem describes for the ImageSet status why a catalog could not be
// used.
func catalogProblem(catalogRef, what string, err error) string {
	return resolveProblem(fmt.Sprintf("catalog %s: %s: %v", catalogRef, what, err))
}

// resolveProblem shortens msg to one line that fits a status message.
func resolveProblem(msg string) string {
	const maxLen = 500
	msg = strings.Join(strings.Fields(msg), " ")
	if r := []rune(msg); len(r) > maxLen {
		msg = string(r[:maxLen]) + "…"
	}
	return msg
}

// resolveOperatorSection resolves the operator catalogs of is into newState. A
// catalog that fails (as opposed to a legitimate cache hit) falls back to its
// previous state and is listed in the result's problems — see
// resolveImageSet's doc comment for why the caller needs this.
func (m *MirrorManager) resolveOperatorSection( //nolint:unparam
	ctx context.Context,
	resolver *catalog.CatalogResolver,
	is *mirrorv1alpha1.ImageSet,
	mt *mirrorv1alpha1.MirrorTarget,
	currentState imagestate.ImageState,
	newState imagestate.ImageState,
	annotations map[string]string,
	recollect bool,
	record func(imagestate.ImageOrigin, []mirror.TargetImage),
) (res operatorResolveResult, err error) { //nolint:unparam
	policy := mirror.PolicyForTarget(mt)
	for _, op := range is.Spec.Mirror.Operators {
		sig := mirrorv1alpha1.OperatorEntrySignature(op)
		annoKey := mirrorv1alpha1.CatalogDigestAnnotationKey(sig)
		cached := annotations[annoKey]

		pkgNames := make([]string, 0, len(op.Packages))
		for _, p := range op.Packages {
			pkgNames = append(pkgNames, p.Name)
		}
		sort.Strings(pkgNames)
		originRef := op.Catalog
		if len(pkgNames) > 0 {
			originRef = fmt.Sprintf("%s [%s]", op.Catalog, strings.Join(pkgNames, ", "))
		}

		freshDigest, err := resolver.GetCatalogDigest(ctx, op.Catalog)
		if err != nil {
			oclog.Printf("Warning: probe catalog %s: %v\n", op.Catalog, err)
			carryOverByOriginAndSigWithLimit(currentState, newState, imagestate.OriginOperator, sig, originRef, mt.Spec.MaxNestedPaths)
			res.problems = append(res.problems, catalogProblem(op.Catalog, "cannot be reached", err))
			continue
		}

		if op.SignatureVerification != nil {
			if err := m.verifyOperatorCatalogSignature(ctx, mt, op, freshDigest); err != nil {
				oclog.Printf("Warning: signature verification failed for catalog %s: %v; skipping until signed\n", op.Catalog, err)
				carryOverByOriginAndSigWithLimit(currentState, newState, imagestate.OriginOperator, sig, originRef, mt.Spec.MaxNestedPaths)
				res.problems = append(res.problems, catalogProblem(op.Catalog, "signature verification failed", err))
				continue
			}
		}

		// Pin the catalog reference to the digest just probed above, so a tag
		// that moves between this point and the ResolveCatalogFull/LoadFBC pull
		// below cannot cause the FBC parse to see different content than what
		// freshDigest (and the resulting cache annotation) reflects. Falls back
		// to the unpinned (tag) reference if the reference cannot be parsed —
		// same behavior as before this pinning was added.
		pinnedCatalog, pinErr := resolver.PinDigest(op.Catalog, freshDigest)
		if pinErr != nil {
			oclog.Printf("Warning: pin catalog digest for %s: %v\n", op.Catalog, pinErr)
			pinnedCatalog = op.Catalog
		}

		catSlug := resources.CatalogSlug(op.Catalog)
		targetImage, _, targetErr := resources.CatalogTargetImageWithPolicy(policy, op)
		if targetErr != nil {
			return res, targetErr
		}
		catInfo := resources.CatalogInfo{
			SourceCatalog: op.Catalog,
			TargetImage:   targetImage,
			DisplayName:   catSlug,
		}

		cacheToken := mirrorv1alpha1.OperatorCacheValue(freshDigest)
		if !recollect && mirrorv1alpha1.OperatorCacheHit(cached, freshDigest) {
			carryOverByOriginAndSigWithLimit(currentState, newState, imagestate.OriginOperator, sig, originRef, mt.Spec.MaxNestedPaths)
			// Ensure upstream packages CM exists even on a cache hit. This handles
			// the first run after the feature was added (existing clusters).
			if err := m.ensureUpstreamCatalogPackages(ctx, resolver, catSlug, catInfo, pinnedCatalog); err != nil {
				oclog.Printf("Warning: failed to ensure upstream catalog packages for %s: %v\n", catSlug, err)
			}
			res.notices = append(res.notices, m.missingPackageNotices(ctx, op, catSlug)...)
			continue
		}

		images, filtered, upstream, err := resolver.ResolveCatalogFull(ctx, pinnedCatalog, op.Packages, catalog.SkipDependencies(op.SkipDependencies))
		if err != nil {
			oclog.Printf("Warning: collect catalog %s: %v\n", op.Catalog, err)
			carryOverByOriginAndSigWithLimit(currentState, newState, imagestate.OriginOperator, sig, originRef, mt.Spec.MaxNestedPaths)
			res.problems = append(res.problems, catalogProblem(op.Catalog, "cannot be resolved", err))
			continue
		}

		targetImages := make([]mirror.TargetImage, 0, len(images))
		for img, info := range images {
			dest, unconstrained, mapErr := mirror.ComponentDestinationWithPolicy(policy, img)
			if mapErr != nil {
				return res, mapErr
			}
			targetImages = append(targetImages, mirror.TargetImage{
				Source:            img,
				BundleRef:         info.Label,
				IsBundleImage:     info.IsBundleImage,
				Destination:       dest,
				UnconstrainedRepo: unconstrained,
			})
		}
		if record != nil {
			record(imagestate.OriginOperator, targetImages)
		}
		mergeIntoStateWithSig(newState, targetImages, imagestate.OriginOperator, sig, originRef, currentState)
		for _, ti := range targetImages {
			if entry := newState[ti.Destination]; entry != nil && entry.Origin == imagestate.OriginOperator {
				entry.Catalog = op.Catalog
			}
		}

		if err := m.saveCatalogPackages(ctx, catSlug, catInfo, filtered, upstream); err != nil {
			oclog.Printf("Warning: failed to save catalog packages for %s: %v\n", catSlug, err)
		}
		res.notices = append(res.notices, m.missingPackageNotices(ctx, op, catSlug)...)

		if annotations[annoKey] != cacheToken {
			annotations[annoKey] = cacheToken
			res.annoChanged = true
		}
	}
	return res, nil
}

// missingPackageNotices names the packages of op that its catalog does not
// contain, going by the saved upstream package list. Without that list there
// is nothing to say.
func (m *MirrorManager) missingPackageNotices(ctx context.Context, op mirrorv1alpha1.Operator, slug string) []string {
	cm := &corev1.ConfigMap{}
	key := client.ObjectKey{Name: fmt.Sprintf("oc-mirror-%s-%s-upstream-packages", m.TargetName, slug), Namespace: m.Namespace}
	var list resources.CatalogPackagesResponse
	if err := m.Client.Get(ctx, key, cm); err != nil || json.Unmarshal([]byte(cm.Data["packages.json"]), &list) != nil {
		return nil
	}
	known := make(map[string]bool, len(list.Packages))
	for _, p := range list.Packages {
		known[p.Name] = true
	}
	var missing []string
	for _, p := range op.Packages {
		if !known[p.Name] {
			missing = append(missing, p.Name)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return []string{resolveProblem(fmt.Sprintf("catalog %s: no such package: %s", op.Catalog, strings.Join(missing, ", ")))}
}

// verifyOperatorCatalogSignature verifies op.Catalog's cosign/sigstore
// signature at catalogDigest against the public key referenced by
// op.SignatureVerification. Unlike release payloads (which are always
// verified against embedded Red Hat keys), this is opt-in per catalog since
// there is no single trusted signer for third-party operator catalogs.
func (m *MirrorManager) verifyOperatorCatalogSignature(ctx context.Context, mt *mirrorv1alpha1.MirrorTarget, op mirrorv1alpha1.Operator, catalogDigest string) error {
	sv := op.SignatureVerification
	secret := &corev1.Secret{}
	secretKey := types.NamespacedName{Namespace: m.Namespace, Name: sv.PublicKeySecretRef.Name}
	if err := m.Client.Get(ctx, secretKey, secret); err != nil {
		return fmt.Errorf("get public key secret %s: %w", sv.PublicKeySecretRef.Name, err)
	}
	pubKeyPEM, ok := secret.Data[sv.PublicKeySecretRef.Key]
	if !ok {
		return fmt.Errorf("secret %s has no key %q", sv.PublicKeySecretRef.Name, sv.PublicKeySecretRef.Key)
	}
	return cosign.VerifyImageSignature(ctx, m.registryClientFor(mt), op.Catalog, catalogDigest, pubKeyPEM)
}

// mergeIntoStateWithSig writes entries into dst, tagging each with origin+sig.
// When the same destination already exists in prev with the same Origin (any
// EntrySig), prior State / RetryCount / LastError are preserved so
// already-mirrored images stay mirrored.
//
// When two different sigs produce the same destination (e.g. two operator
// entries that both depend on a shared bundle), the LAST writer wins for
// EntrySig; the State is preserved across either writer because we look up
// `prev` by destination only.
func mergeIntoStateWithSig(dst imagestate.ImageState, images []mirror.TargetImage, origin imagestate.ImageOrigin, sig, originRef string, prev imagestate.ImageState) {
	for _, img := range images {
		// Per-image bundle reference takes precedence over the spec-level
		// catalog+packages label; fall back to originRef when not set.
		ref := originRef
		if img.BundleRef != "" {
			ref = fmt.Sprintf("%s — %s", originRef, img.BundleRef)
		}
		entry := &imagestate.ImageEntry{
			Source:        img.Source,
			State:         "Pending",
			Origin:        origin,
			EntrySig:      sig,
			OriginRef:     ref,
			IsBundleImage: img.IsBundleImage,
		}
		if existing, ok := prev[img.Destination]; ok && existing != nil && (existing.Origin == origin || existing.Origin == "") {
			// Prefer the existing Source if it looks like a valid reference
			// (i.e. doesn't contain a comma) and the new one might be a bundle list.
			if strings.Contains(entry.Source, ",") && !strings.Contains(existing.Source, ",") {
				entry.Source = existing.Source
			}

			// Only carry forward Mirrored state — work we've already done.
			// Failed entries (including permanently-failed ones) are reset to
			// Pending so they get a fresh attempt whenever the spec changes
			// or recollect is triggered. Cache-hits bypass this function and
			// go through carryOverByOriginAndSig which preserves all states.
			//
			// Helm chart entries are content-addressed by their EntrySig (the
			// archive digest): when the same destination was mirrored against
			// a different upstream archive (a re-published chart version), the
			// mirrored artifact is stale and MUST be re-queued instead of being
			// carried over as Mirrored — otherwise the registry keeps serving
			// outdated chart content forever.
			sigChanged := origin == imagestate.OriginHelmChart && existing.EntrySig != "" && existing.EntrySig != sig
			// Likewise a different source at the same destination (e.g. an
			// additional image re-pinned to another digest behind a fixed
			// targetRepo/targetTag, #298): the destination still holds the
			// old content, so the entry starts over as Pending.
			if existing.State == "Mirrored" && !sigChanged && !sourceReplaced(existing, entry) {
				entry.State = existing.State
				entry.RetryCount = existing.RetryCount
				entry.LastError = existing.LastError
				// What the mirrored image holds, and any reconcile backoff,
				// stay true across a re-resolve (see archreconcile.go).
				copyArchState(entry, existing)
			}
		}
		dst[img.Destination] = entry
	}
}

// carryOverHelmEntries copies the entries of the given Helm origin whose
// OriginRef label matches the originRef prefix ("helm <repo>/<chart>") from
// src into dst. Helm entries carry no usable EntrySig scope (images have an
// empty one, the chart artifact's embeds the archive digest), so the label
// is the only stable per-chart scope; entries with an empty OriginRef
// (written by older versions) are carried over unconditionally so they are
// not dropped. Used when a chart fails to resolve, so a transient repository
// outage neither orphans its already-mirrored entries (the cleanup Job would
// delete them from the target registry) nor resets their state.
func carryOverHelmEntriesWithLimit(src, dst imagestate.ImageState, origin imagestate.ImageOrigin, originRef string, maxNestedPaths int) {
	for dest, entry := range src {
		if entry == nil || entry.Origin != origin {
			continue
		}
		if entry.OriginRef != "" && !strings.HasPrefix(entry.OriginRef, originRef) {
			continue
		}
		if maxNestedPaths > 0 && destpath.RepoDepth(dest) > maxNestedPaths {
			continue
		}
		if _, exists := dst[dest]; exists {
			continue
		}
		cp := *entry
		if cp.OriginRef == "" {
			cp.OriginRef = originRef
		}
		dst[dest] = &cp
	}
}

// carryOverByOriginAndSig copies entries from src into dst that match
// (origin, sig) AND that don't already exist in dst (last writer wins).
//
// originRef is the current spec-level origin label; it is used to back-fill
// any entry whose OriginRef is still empty (written by older controller
// versions before per-image bundle enrichment was introduced).
//
// Backward-compat: entries with empty EntrySig are treated as legacy and
// carried over for any sig matching their Origin so that older state is not
// dropped on first migration. They will be re-tagged with a real sig the
// next time their owning spec entry is re-resolved.
func carryOverByOriginAndSig(src, dst imagestate.ImageState, origin imagestate.ImageOrigin, sig, originRef string) {
	carryOverByOriginAndSigWithLimit(src, dst, origin, sig, originRef, 0)
}

func carryOverByOriginAndSigWithLimit(src, dst imagestate.ImageState, origin imagestate.ImageOrigin, sig, originRef string, maxNestedPaths int) {
	for dest, entry := range src {
		if entry == nil || entry.Origin != origin {
			continue
		}
		if entry.EntrySig != "" && entry.EntrySig != sig {
			continue
		}
		if maxNestedPaths > 0 && destpath.RepoDepth(dest) > maxNestedPaths {
			continue
		}
		if _, exists := dst[dest]; exists {
			continue
		}
		cp := *entry
		// Adopt the current sig for legacy entries so future cache hits work
		// correctly.
		if cp.EntrySig == "" {
			cp.EntrySig = sig
		}
		// Back-fill OriginRef for entries written before per-image bundle refs
		// were introduced so that failedImageDetails.origin is never empty.
		if cp.OriginRef == "" && originRef != "" {
			cp.OriginRef = originRef
		}
		// Back-fill Catalog for operator entries written before it existed.
		if cp.Origin == imagestate.OriginOperator && cp.Catalog == "" {
			cp.Catalog = imagestate.CatalogFromOriginRef(cp.OriginRef)
		}
		dst[dest] = &cp
	}
}

// filterBlockedImages deletes any state entry whose Source matches a
// configured spec.mirror.blockedImages name. See mirror.ImageBlocked for the
// matching rules (registry-agnostic path, with optional tag/digest narrowing).
func filterBlockedImages(state imagestate.ImageState, matches func(string) bool) {
	if matches == nil {
		return
	}
	for dest, entry := range state {
		if entry != nil && matches(entry.Source) {
			delete(state, dest)
		}
	}
}

func pruneObsoleteCacheAnnotations(annotations map[string]string, is *mirrorv1alpha1.ImageSet) bool {
	desired := map[string]bool{}
	arch := is.Spec.Mirror.Platform.Architectures
	if len(arch) == 0 {
		arch = []string{"amd64"}
	}
	for _, ch := range is.Spec.Mirror.Platform.Channels {
		desired[mirrorv1alpha1.ReleaseDigestAnnotationKey(mirrorv1alpha1.ReleaseChannelSignature(ch, arch, is.Spec.Mirror.Platform.KubeVirtContainer))] = true
	}
	if len(is.Spec.Mirror.Platform.Channels) > 1 {
		desired[mirrorv1alpha1.ReleaseDigestAnnotationKey(mirrorv1alpha1.ReleaseBridgeSignature(is.Spec.Mirror.Platform.Channels, arch, is.Spec.Mirror.Platform.KubeVirtContainer))] = true
	}
	for _, op := range is.Spec.Mirror.Operators {
		desired[mirrorv1alpha1.CatalogDigestAnnotationKey(mirrorv1alpha1.OperatorEntrySignature(op))] = true
	}

	removed := false
	for k := range annotations {
		if strings.HasPrefix(k, mirrorv1alpha1.CatalogDigestAnnotationPrefix) ||
			strings.HasPrefix(k, mirrorv1alpha1.ReleaseDigestAnnotationPrefix) {
			if !desired[k] {
				delete(annotations, k)
				removed = true
			}
		} else if k == mirrorv1alpha1.GraphImageBuiltAnnotation && !is.Spec.Mirror.Platform.Graph {
			delete(annotations, k)
			removed = true
		}
	}
	return removed
}

func equalState(a, b imagestate.ImageState) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok {
			return false
		}
		if va == nil || vb == nil {
			if va != vb {
				return false
			}
			continue
		}
		changed := va.Source != vb.Source ||
			va.State != vb.State ||
			va.Origin != vb.Origin ||
			va.EntrySig != vb.EntrySig ||
			va.RetryCount != vb.RetryCount ||
			va.LastError != vb.LastError ||
			va.OriginRef != vb.OriginRef
		if changed {
			return false
		}
	}
	return true
}

func copyMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneImageState(s imagestate.ImageState) imagestate.ImageState {
	out := make(imagestate.ImageState, len(s))
	for k, v := range s {
		if v == nil {
			out[k] = nil
			continue
		}
		entry := *v
		out[k] = &entry
	}
	return out
}

// sourceReplaced reports whether next names different content than prev for
// the same destination. Digest-pinned sources are compared by digest, so
// another spelling of the same image (repo:tag@digest vs repo@digest, a
// mirror of the same repository) is not a replacement; any other source is
// compared as written. An empty source (not recorded) never counts.
func sourceReplaced(prev, next *imagestate.ImageEntry) bool {
	if prev == nil || next == nil || prev.Source == "" || next.Source == "" {
		return false
	}
	return sourceIdentity(prev.Source) != sourceIdentity(next.Source)
}

// sourceIdentity is the digest of a digest-pinned reference, else the
// reference itself.
func sourceIdentity(ref string) string {
	if d := extractDigest(ref); d != "" {
		return d
	}
	return ref
}

// resetLifecycle clears everything entry recorded about copying its previous
// source — state, retries, verification, drift baseline and architecture
// reconcile — and sets its state to state (Pending for a fresh resolve).
func resetLifecycle(entry *imagestate.ImageEntry, state string) {
	if state == "" {
		state = "Pending"
	}
	entry.State = state
	entry.RetryCount = 0
	entry.LastError = ""
	entry.PermanentlyFailed = false
	entry.NextRetryAt = nil
	entry.SignatureVerified = false
	entry.SourceDigest = ""
	entry.Architectures = nil
	entry.ArchRetryCount = 0
	entry.ArchNextRetryAt = nil
}

// mergeWorkerUpdates applies any State/RetryCount/LastError changes that
// happened in `live` (the in-memory map mutated by worker callbacks during
// the resolve unlock window) into `resolved` (the freshly-resolved state).
//
// Rules:
//   - Only destinations present in `resolved` are updated. Destinations
//     that no longer exist in `resolved` are dropped (resolution is the
//     authoritative spec view).
//   - For destinations in both with the same source, fields where `live`
//     carries newer worker observations override `resolved`'s defaults: if `live` is "Mirrored"
//     or "Failed" we adopt that state + retryCount + lastError. We do not
//     downgrade Mirrored/Failed back to Pending from `live`.
//
// This guarantees worker pod status callbacks that fired during resolution
// are not lost.
func mergeWorkerUpdates(resolved, live imagestate.ImageState) imagestate.ImageState {
	if live == nil {
		return resolved
	}
	for dest, rEntry := range resolved {
		if rEntry == nil {
			continue
		}
		lEntry, ok := live[dest]
		if !ok || lEntry == nil {
			continue
		}
		// A worker result for the source this resolve replaced says nothing
		// about the new one (#298).
		if sourceReplaced(lEntry, rEntry) {
			continue
		}
		if lEntry.State == "Mirrored" || lEntry.State == "Failed" {
			rEntry.State = lEntry.State
			rEntry.RetryCount = lEntry.RetryCount
			rEntry.LastError = lEntry.LastError
			rEntry.PermanentlyFailed = lEntry.PermanentlyFailed
			copyArchState(rEntry, lEntry)
		}
	}
	return resolved
}

// shouldResolve gates resolveImageSet calls so we don't hammer upstream
// registries on every 30s reconcile loop. Resolution runs when:
//   - imagestate is empty (initial resolution)
//   - the recollect annotation is set
//   - the spec has changed (Generation > Status.ObservedGeneration)
//   - a cache annotation carries an outdated operatorCacheVersion (operator
//     binary was upgraded and filtering logic changed)
//   - the configured pollInterval has elapsed since LastSuccessfulPollTime
//   - an entry's destination lies outside mt.Spec.Registry (the registry was
//     changed; see hasForeignDestinations)
func shouldResolve(is *mirrorv1alpha1.ImageSet, mt *mirrorv1alpha1.MirrorTarget, currentState imagestate.ImageState) bool {
	if len(currentState) == 0 {
		return true
	}
	if hasForeignDestinations(currentState, mt.Spec.Registry) {
		return true
	}
	if maxNestedPathsChanged(is, mt, currentState) {
		return true
	}
	if is.Annotations != nil {
		if _, ok := is.Annotations[mirrorv1alpha1.RecollectAnnotation]; ok {
			return true
		}
	}
	if is.Generation > is.Status.ObservedGeneration {
		return true
	}
	if hasStaleCacheAnnotations(is) {
		return true
	}
	pollInterval, pollingEnabled := effectivePollInterval(mt)
	if !pollingEnabled {
		return false
	}
	if is.Status.LastSuccessfulPollTime == nil {
		return true
	}
	return time.Since(is.Status.LastSuccessfulPollTime.Time) >= pollInterval
}

// hasForeignDestinations reports whether state holds a resolver-owned entry
// whose destination is not in registry — i.e. MirrorTarget.spec.registry was
// changed after the entry was resolved. Such state must be resolved again,
// bypassing the release/catalog caches, so every image is queued at the new
// destination (#297). The check reads the persisted destinations themselves,
// so it also holds after a manager restart.
func hasForeignDestinations(state imagestate.ImageState, registry string) bool {
	if registry == "" {
		return false
	}
	inReg := inRegistry(registry)
	for dest, entry := range state {
		if entry != nil && entry.Origin.Resolved() && !inReg(dest) {
			return true
		}
	}
	return false
}

// effectivePollInterval returns the effective upstream-polling interval for
// mt (default 24h, floored to 1h when explicitly set) and whether polling is
// enabled at all (mt.Spec.PollInterval == "0" disables it).
func effectivePollInterval(mt *mirrorv1alpha1.MirrorTarget) (time.Duration, bool) {
	pollInterval := 24 * time.Hour
	if mt.Spec.PollInterval == nil {
		return pollInterval, true
	}
	if mt.Spec.PollInterval.Duration <= 0 {
		return 0, false
	}
	pollInterval = mt.Spec.PollInterval.Duration
	if pollInterval < 10*time.Minute {
		pollInterval = 10 * time.Minute
	}
	return pollInterval, true
}

// hasStaleCacheAnnotations returns true if any catalog-digest cache annotation
// on the ImageSet was written with an older mirrorv1alpha1.OperatorCacheVersion.
// This forces re-resolution after an operator binary upgrade that changed the
// filtering logic (e.g. heads-only), even if the ImageSet spec itself hasn't
// changed.
func hasStaleCacheAnnotations(is *mirrorv1alpha1.ImageSet) bool {
	if is.Annotations == nil {
		return false
	}
	prefix := mirrorv1alpha1.OperatorCacheVersion + ":"
	for k, v := range is.Annotations {
		if strings.HasPrefix(k, mirrorv1alpha1.CatalogDigestAnnotationPrefix) {
			if !strings.HasPrefix(v, prefix) {
				return true
			}
		}
	}
	return false
}

// filterByImageSet returns a per-IS view of the manager's live in-memory
// state (m.imageState), scoped to destinations currently owned by isName per
// the owners map. Each returned entry is a copy carrying isName's own spec
// metadata from ownerMeta (see specMeta) when recorded — nil ownerMeta, or no
// record for isName, keeps the entry's own metadata.
func filterByImageSet(state imagestate.ImageState, owners map[string][]string, ownerMeta map[string]map[string]specMeta, isName string) imagestate.ImageState {
	result := make(imagestate.ImageState, len(state)/2)
	for dest, entry := range state {
		if entry == nil || !hasOwner(owners, dest, isName) {
			continue
		}
		cp := *entry
		if meta, ok := ownerMeta[dest][isName]; ok {
			meta.applyTo(&cp)
		}
		result[dest] = &cp
	}
	return result
}

// resetImageSetToPendingLocked resets every image owned by isName back to
// "Pending", regardless of its current state — including already-"Mirrored"
// entries — so Phase D/E of reconcile() re-dispatches all of them to worker
// pods this tick. Used by the ForceResyncAnnotation trigger, which (unlike
// RecollectAnnotation) forces a complete re-verification/re-transfer
// independent of what state each image is currently in.
//
// PermanentlyFailed is intentionally left untouched: per ImageEntry's doc
// comment it is a sticky marker that is never cleared once set, even across
// a Pending retry, so catalog-build gating and failedImageDetails keep
// surfacing the image's history through the resync.
//
// Entries currently being processed by an in-flight worker batch
// (m.inProgress) are left untouched — the worker's eventual callback will
// still mark them Mirrored/Failed as normal, and resetting them here would
// just race that callback without accomplishing anything.
//
// Caller must hold m.mu. Returns true if any entry was changed.
func (m *MirrorManager) resetImageSetToPendingLocked(isName string) bool {
	changed := false
	for dest, entry := range m.imageState {
		if entry == nil || !hasOwner(m.owners, dest, isName) {
			continue
		}
		if m.inProgress[dest] != "" {
			continue
		}
		if entry.State == statePending && entry.RetryCount == 0 && entry.LastError == "" && !entry.SignatureVerified {
			continue
		}
		entry.State = statePending
		entry.RetryCount = 0
		entry.NextRetryAt = nil
		entry.LastError = ""
		entry.SignatureVerified = false
		m.mirrored[dest] = false
		changed = true
	}
	return changed
}

// resetFailedForRecollectLocked gives every Failed image owned by isName —
// including permanently failed ones — a fresh retry cycle after a recollect
// was honored: State Pending, RetryCount 0, LastError cleared. Without this,
// mergeWorkerUpdates and mergeResolvedIntoConsolidated keep the live Failed
// state, so a permanently failed image would never be retried by recollect
// (e.g. after fixing registry credentials). PermanentlyFailed stays set as
// the sticky history marker (see resetImageSetToPendingLocked); already
// Mirrored images are left alone, unlike force-resync.
//
// Caller must hold m.mu. Returns true if any entry was changed.
func (m *MirrorManager) resetFailedForRecollectLocked(isName string) bool {
	changed := false
	for dest, entry := range m.imageState {
		if entry == nil || entry.State != stateFailed || !hasOwner(m.owners, dest, isName) {
			continue
		}
		if m.inProgress[dest] != "" {
			continue
		}
		entry.State = statePending
		entry.RetryCount = 0
		entry.NextRetryAt = nil
		entry.LastError = ""
		changed = true
	}
	return changed
}

// hasOwner reports whether isName is among owners[dest].
func hasOwner(owners map[string][]string, dest, isName string) bool {
	for _, n := range owners[dest] {
		if n == isName {
			return true
		}
	}
	return false
}

// onlyOwner reports whether dest has no owner other than isName.
func onlyOwner(owners map[string][]string, dest, isName string) bool {
	for _, n := range owners[dest] {
		if n != isName {
			return false
		}
	}
	return true
}

// addOwner records isName as an owner of dest, deduplicating.
func addOwner(owners map[string][]string, dest, isName string) {
	if hasOwner(owners, dest, isName) {
		return
	}
	owners[dest] = append(owners[dest], isName)
}

// removeOwner removes isName from owners[dest]. Returns true if isName was
// present (and has now been removed).
func removeOwner(owners map[string][]string, dest, isName string) bool {
	names := owners[dest]
	out := names[:0]
	removed := false
	for _, n := range names {
		if n == isName {
			removed = true
			continue
		}
		out = append(out, n)
	}
	if !removed {
		return false
	}
	if len(out) == 0 {
		delete(owners, dest)
	} else {
		owners[dest] = out
	}
	return true
}

// mergeResolvedIntoConsolidated integrates a freshly-resolved per-IS state
// into the manager's live in-memory state and owners map. It:
//   - Adds/updates isName's ownership of each destination present in perISState.
//   - Removes isName's ownership from destinations no longer in perISState.
//
// Lifecycle fields of existing entries (State, RetryCount, LastError,
// PermanentlyFailed, SourceDigest, SignatureVerified) are preserved — they
// describe the one underlying mirrored image — unless the source changed, in
// which case they are reset (see resetLifecycle). Source is always refreshed.
// The per-spec metadata (Origin, EntrySig, OriginRef, IsBundleImage) is
// refreshed too when isName is the destination's only owner: after a spec
// edit changes an entry's signature, a stale EntrySig would make the next
// cache-hit carry-over (carryOverByOriginAndSig) drop the destination and
// orphan it, and would keep the controller's catalog-build gate waiting for
// a signature no entry ever carries. For destinations shared with other
// ImageSets the existing metadata is kept (single-valued, see
// mergeIntoStateWithSig).
// Destinations that lose their last owner are reported via the returned
// slice so the caller (manager.go Phase D) can move them into the pending
// orphans snapshot for the MirrorTarget controller's cleanup Job — they are
// intentionally left in `state` for the caller to remove.
func mergeResolvedIntoConsolidated(state imagestate.ImageState, owners map[string][]string, perISState imagestate.ImageState, isName string) (orphaned []string) {
	// Step 1: Upsert entries that exist in the new per-IS state.
	for dest, newEntry := range perISState {
		if newEntry == nil {
			continue
		}
		if existing, ok := state[dest]; ok {
			// The destination is to hold different content now (#298):
			// what was mirrored, retried or verified was the old source.
			// Only for a destination isName owns alone: ImageSets that
			// disagree about a shared destination would otherwise restart
			// its copy on each other's every resolve.
			if sourceReplaced(existing, newEntry) && onlyOwner(owners, dest, isName) {
				resetLifecycle(existing, newEntry.State)
			}
			existing.Source = newEntry.Source
			if onlyOwner(owners, dest, isName) {
				existing.Origin = newEntry.Origin
				existing.EntrySig = newEntry.EntrySig
				existing.OriginRef = newEntry.OriginRef
				existing.Catalog = newEntry.Catalog
				existing.IsBundleImage = newEntry.IsBundleImage
			}
		} else {
			e := *newEntry
			state[dest] = &e
		}
		addOwner(owners, dest, isName)
	}

	// Step 2: Remove stale ownership for destinations no longer in perISState.
	for dest := range state {
		if _, inNew := perISState[dest]; inNew {
			continue
		}
		if !removeOwner(owners, dest, isName) {
			continue
		}
		if len(owners[dest]) == 0 {
			orphaned = append(orphaned, dest)
		}
	}
	return orphaned
}

// loadPartitionedState initialises m.imageState and m.owners by loading each
// referenced ImageSet's own state ConfigMap and merging them into the
// manager's single in-memory working set — kept dest-keyed for O(1) worker
// status/should-mirror lookups. m.owners tracks which ImageSet(s) each
// destination currently belongs to, mirroring (without persisting as) the
// on-disk shared-image index. Runs the one-time legacy-consolidated-ConfigMap
// migration first.
// Caller must hold m.mu.
func (m *MirrorManager) loadPartitionedState(ctx context.Context, mt *mirrorv1alpha1.MirrorTarget, imageSets *mirrorv1alpha1.ImageSetList) {
	migrated := true
	if err := imagestate.MigrateConsolidatedToPerImageSet(ctx, m.Client, m.Namespace, m.TargetName, mt, m.Scheme); err != nil {
		oclog.Printf("Warning: failed to migrate legacy consolidated state: %v\n", err)
		migrated = false
	}

	// Needed to decide which MirrorTarget adopts legacy per-ImageSet state.
	mtList := &mirrorv1alpha1.MirrorTargetList{}
	if err := m.Client.List(ctx, mtList, client.InNamespace(m.Namespace)); err != nil {
		oclog.Printf("Warning: failed to list MirrorTargets: %v\n", err)
		mtList = nil
	}

	complete := migrated
	imageState := make(imagestate.ImageState)
	owners := make(map[string][]string)
	ownerMeta := make(map[string]map[string]specMeta)
	catalogDigests := make(map[string]map[string]string)
	loaded := 0
	for _, is := range imageSets.Items {
		if !containsString(mt.Spec.ImageSets, is.Name) {
			continue
		}
		if _, err := imagestate.AdoptLegacyImageSetState(ctx, m.Client, m.Namespace, m.TargetName, is.Name,
			m.mayAdoptLegacyState(mt, is.Name, mtList), inRegistry(mt.Spec.Registry), mt, m.Scheme); err != nil {
			oclog.Printf("Warning: failed to adopt legacy state of ImageSet %s: %v\n", is.Name, err)
			complete = false
		}
		isState, digests, loadErr := imagestate.LoadWithCatalogDigests(ctx, m.Client, m.Namespace, m.TargetName, is.Name)
		if loadErr != nil {
			oclog.Printf("Warning: failed to load state for ImageSet %s: %v\n", is.Name, loadErr)
			complete = false
			continue
		}
		if len(digests) == 0 && len(isState) > 0 {
			// State written before digests were recorded alongside it: adopt
			// the ImageSet's own cache annotations once, which were written by
			// the same resolve that produced this state.
			digests = resolveCacheOf(is.Annotations)
		}
		catalogDigests[is.Name] = digests
		for dest, entry := range isState {
			if entry == nil {
				continue
			}
			addOwner(owners, dest, is.Name)
			if ownerMeta[dest] == nil {
				ownerMeta[dest] = make(map[string]specMeta)
			}
			ownerMeta[dest][is.Name] = specMetaOf(entry)
			imageState[dest] = mergeLoadedEntry(imageState[dest], entry)
		}
		loaded += len(isState)
	}
	m.imageState = imageState
	m.stateLoaded = complete
	m.owners = owners
	m.ownerMeta = ownerMeta
	m.catalogDigests = catalogDigests
	if loaded > 0 {
		oclog.Printf("Loaded %d image entries across %d ImageSets\n", len(imageState), len(imageSets.Items))
	}
}

// mergeLoadedEntry resolves a rare divergence between two ImageSets' own
// copies of a shared destination (possible only if a manager crash landed
// between writing some but not all owners during a prior flush — writes
// across owning ConfigMaps are not atomic, see
// docs/design/imagestate-per-imageset-partitioning.md §4): prefer whichever
// copy reflects more progress (Mirrored, then higher RetryCount).
func mergeLoadedEntry(existing, incoming *imagestate.ImageEntry) *imagestate.ImageEntry {
	if existing == nil {
		return incoming
	}
	if incoming.State == stateMirrored || existing.State == stateMirrored {
		if incoming.State == stateMirrored {
			return incoming
		}
		return existing
	}
	if incoming.RetryCount > existing.RetryCount {
		return incoming
	}
	return existing
}
