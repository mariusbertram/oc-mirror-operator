/*
Copyright 2026 Marius Bertram.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package manager

import (
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/destpath"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/graph"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/imagestate"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/resources"
)

const (
	reasonInvalidPathPolicy        = "InvalidPathPolicy"
	reasonIncompatiblePathOverride = "IncompatiblePathOverride"
	reasonPathCollision            = "PathCollision"
)

// pathPolicyFailure remembers the last path-depth policy/override/collision
// failure for an ImageSet so subsequent reconcile ticks do not re-probe
// upstream registries until either the ImageSet, the MirrorTarget or another
// ImageSet of the target changes, a recollect annotation is set, or
// pathPolicyRetryInterval has passed (a collision can also end because the
// upstream content changed).
type pathPolicyFailure struct {
	isGen          int64
	registry       string
	maxNestedPaths int
	peers          string
	at             time.Time
	reason         string
	message        string
}

// pathPolicyRetryInterval bounds how long a pathPolicyFailure is reused.
const pathPolicyRetryInterval = 15 * time.Minute

func (f pathPolicyFailure) matches(is *mirrorv1alpha1.ImageSet, mt *mirrorv1alpha1.MirrorTarget, peers string, now time.Time) bool {
	return f.reason != "" &&
		f.isGen == is.Generation &&
		f.registry == mt.Spec.Registry &&
		f.maxNestedPaths == mt.Spec.MaxNestedPaths &&
		f.peers == peers &&
		now.Sub(f.at) < pathPolicyRetryInterval
}

// pathPolicyPeers identifies the specs a path collision on mt can depend on:
// the MirrorTarget itself and every ImageSet it lists.
func pathPolicyPeers(mt *mirrorv1alpha1.MirrorTarget, imageSets *mirrorv1alpha1.ImageSetList) string {
	peers := make([]string, 0, len(imageSets.Items))
	for i := range imageSets.Items {
		is := &imageSets.Items[i]
		if containsString(mt.Spec.ImageSets, is.Name) {
			peers = append(peers, is.Name+"@"+strconv.FormatInt(is.Generation, 10))
		}
	}
	sort.Strings(peers)
	return strconv.FormatInt(mt.Generation, 10) + ";" + strings.Join(peers, ",")
}

// recordPathPolicyFailureLocked remembers a policy failure of is.
// Caller must hold m.mu.
func (m *MirrorManager) recordPathPolicyFailureLocked(mt *mirrorv1alpha1.MirrorTarget, is *mirrorv1alpha1.ImageSet, peers, reason, message string) {
	if m.pathPolicyFailures == nil {
		m.pathPolicyFailures = make(map[string]pathPolicyFailure)
	}
	m.pathPolicyFailures[is.Name] = pathPolicyFailure{
		isGen: is.Generation, registry: mt.Spec.Registry, maxNestedPaths: mt.Spec.MaxNestedPaths,
		peers: peers, at: time.Now(), reason: reason, message: message,
	}
}

func pathPolicyReason(err error) string {
	switch {
	case errors.Is(err, destpath.ErrIncompatibleOverride):
		return reasonIncompatiblePathOverride
	case errors.Is(err, destpath.ErrPathCollision):
		return reasonPathCollision
	default:
		return reasonInvalidPathPolicy
	}
}

func resolvedMaxNestedPathsValue(maxNestedPaths int) string {
	if maxNestedPaths <= 0 {
		return ""
	}
	return strconv.Itoa(maxNestedPaths)
}

// pendingMaxNestedPathsValue marks a path-depth change whose resolve had
// errors: every section with a cache key has been collected for the new depth,
// the failed ones have none and are collected once their source is back.
func pendingMaxNestedPathsValue(maxNestedPaths int) string {
	return "pending:" + strconv.Itoa(maxNestedPaths)
}

// maxNestedPathsNeedsCollect reports whether the cached resolve results still
// describe another path depth. Unlike maxNestedPathsChanged it is false while
// a change is only waiting for failed sections, so a source that stays broken
// does not force a full collection on every tick.
func maxNestedPathsNeedsCollect(is *mirrorv1alpha1.ImageSet, mt *mirrorv1alpha1.MirrorTarget, currentState imagestate.ImageState) bool {
	return is.Annotations[mirrorv1alpha1.ResolvedMaxNestedPathsAnnotation] != pendingMaxNestedPathsValue(mt.Spec.MaxNestedPaths) &&
		maxNestedPathsChanged(is, mt, currentState)
}

// setMaxNestedPathsMarker records in annotations the path depth that was just
// resolved, or that its change is still pending when the resolve had errors.
func setMaxNestedPathsMarker(annotations map[string]string, maxNestedPaths int, hadError bool) {
	want := resolvedMaxNestedPathsValue(maxNestedPaths)
	switch {
	case hadError && annotations[mirrorv1alpha1.ResolvedMaxNestedPathsAnnotation] == want:
		// Not a depth change; keep the marker.
	case hadError:
		annotations[mirrorv1alpha1.ResolvedMaxNestedPathsAnnotation] = pendingMaxNestedPathsValue(maxNestedPaths)
	case want == "":
		delete(annotations, mirrorv1alpha1.ResolvedMaxNestedPathsAnnotation)
	default:
		annotations[mirrorv1alpha1.ResolvedMaxNestedPathsAnnotation] = want
	}
}

// dropDigestCacheKeys removes the release and catalog digest cache keys, so a
// section that fails now is not taken for unchanged later.
func dropDigestCacheKeys(annotations map[string]string) {
	for k := range annotations {
		if strings.HasPrefix(k, mirrorv1alpha1.CatalogDigestAnnotationPrefix) ||
			strings.HasPrefix(k, mirrorv1alpha1.ReleaseDigestAnnotationPrefix) {
			delete(annotations, k)
		}
	}
}

// maxNestedPathsChanged reports whether mt.Spec.MaxNestedPaths differs from the
// policy under which is's currentState was resolved (covering tightening,
// loosening, and disabling), or whether any resolved entry in currentState
// violates mt.Spec.MaxNestedPaths.
func maxNestedPathsChanged(is *mirrorv1alpha1.ImageSet, mt *mirrorv1alpha1.MirrorTarget, currentState imagestate.ImageState) bool {
	if len(currentState) == 0 {
		return false
	}
	cached := ""
	if is.Annotations != nil {
		cached = is.Annotations[mirrorv1alpha1.ResolvedMaxNestedPathsAnnotation]
	}
	if cached != resolvedMaxNestedPathsValue(mt.Spec.MaxNestedPaths) {
		return true
	}
	if mt.Spec.MaxNestedPaths > 0 {
		for dest, entry := range currentState {
			if entry != nil && entry.Origin.Resolved() && destpath.RepoDepth(dest) > mt.Spec.MaxNestedPaths {
				return true
			}
		}
	}
	return false
}

// validateCrossImageSetCollisionsLocked ensures that committing newPerISState
// for resolvedIS does not introduce a path-depth collision with entries or
// built artifacts owned by other ImageSets on the same MirrorTarget.
// Caller must hold m.mu.
func (m *MirrorManager) validateCrossImageSetCollisionsLocked(
	mt *mirrorv1alpha1.MirrorTarget,
	imageSets *mirrorv1alpha1.ImageSetList,
	resolvedIS *mirrorv1alpha1.ImageSet,
	newPerISState imagestate.ImageState,
) error {
	policy := mirror.PolicyForTarget(mt)
	if err := policy.Validate(); err != nil {
		return err
	}
	if policy.MaxNestedPaths <= 0 {
		return nil
	}

	v := destpath.NewValidator(policy)
	if err := addTargetExtraArtifactsToValidator(v, policy, mt); err != nil {
		return err
	}

	byName := make(map[string]*mirrorv1alpha1.ImageSet, len(imageSets.Items))
	for i := range imageSets.Items {
		is := &imageSets.Items[i]
		if containsString(mt.Spec.ImageSets, is.Name) {
			byName[is.Name] = is
		}
	}

	// Add entries owned by other ImageSets first (deterministic order).
	otherNames := make([]string, 0, len(byName))
	for name := range byName {
		if name != resolvedIS.Name {
			otherNames = append(otherNames, name)
		}
	}
	sort.Strings(otherNames)
	wantDepthMarker := resolvedMaxNestedPathsValue(mt.Spec.MaxNestedPaths)
	for _, name := range otherNames {
		otherIS := byName[name]
		otherView := m.filterByImageSetLocked(name)
		// Skip stale entries from an older registry/depth policy while other
		// ImageSets are still waiting to be re-resolved on this tick.
		// Check m.catalogDigests[name] (live in-memory) rather than
		// otherIS.Annotations (projected before Phase B began) so an ImageSet
		// resolved earlier in this same tick is included in collision checks.
		if len(otherView) > 0 && (hasForeignDestinations(otherView, mt.Spec.Registry) ||
			m.catalogDigests[name][mirrorv1alpha1.ResolvedMaxNestedPathsAnnotation] != wantDepthMarker) {
			continue
		}
		if err := addImageSetStateToValidator(v, policy, otherIS, otherView); err != nil {
			return err
		}
	}

	return addImageSetStateToValidator(v, policy, resolvedIS, newPerISState)
}

func addImageSetStateToValidator(v *destpath.Validator, policy destpath.Policy, is *mirrorv1alpha1.ImageSet, state imagestate.ImageState) error {
	dests := make([]string, 0, len(state))
	for dest := range state {
		dests = append(dests, dest)
	}
	sort.Strings(dests)

	for _, dest := range dests {
		entry := state[dest]
		if entry == nil || !entry.Origin.Resolved() {
			continue
		}
		destRepo, _ := destpath.SplitRepoAndSuffix(dest)
		unconstrained := unconstrainedRepoForEntry(policy, is, dest, entry)
		kind := string(entry.Origin)
		if kind == "" {
			kind = "image"
		}
		if err := v.Add(destpath.Entry{
			Kind:              kind,
			Source:            entry.Source,
			UnconstrainedRepo: unconstrained,
			DestRepo:          destRepo,
			DestRef:           dest,
		}); err != nil {
			return err
		}
	}

	if is == nil {
		return nil
	}
	for _, op := range is.Spec.Mirror.Operators {
		if op.Catalog == "" {
			continue
		}
		destRef, unconstrained, err := resources.CatalogTargetImageWithPolicy(policy, op)
		if err != nil {
			return err
		}
		destRepo, _ := destpath.SplitRepoAndSuffix(destRef)
		if err := v.Add(destpath.Entry{
			Kind:              "catalog",
			Source:            op.Catalog,
			UnconstrainedRepo: unconstrained,
			DestRepo:          destRepo,
			DestRef:           destRef,
		}); err != nil {
			return err
		}
	}
	if is.Spec.Mirror.Platform.Graph {
		destRef, unconstrained, err := graph.TargetImageWithPolicy(policy)
		if err != nil {
			return err
		}
		destRepo, _ := destpath.SplitRepoAndSuffix(destRef)
		if err := v.Add(destpath.Entry{
			Kind:              "graph",
			Source:            "openshift/graph-image",
			UnconstrainedRepo: unconstrained,
			DestRepo:          destRepo,
			DestRef:           destRef,
		}); err != nil {
			return err
		}
	}
	return nil
}

func addTargetExtraArtifactsToValidator(v *destpath.Validator, policy destpath.Policy, mt *mirrorv1alpha1.MirrorTarget) error {
	if mt == nil || mt.Spec.ACSScannerDB == nil {
		return nil
	}
	destRepo, unconstrained, err := policy.MapRepo("rhacs/scanner-db")
	if err != nil {
		return err
	}
	return v.Add(destpath.Entry{
		Kind:              "scanner-db",
		Source:            "rhacs/scanner-db",
		UnconstrainedRepo: unconstrained,
		DestRepo:          destRepo,
		DestRef:           destRepo + ":latest",
	})
}

func unconstrainedRepoForEntry(policy destpath.Policy, is *mirrorv1alpha1.ImageSet, dest string, entry *imagestate.ImageEntry) string {
	host, prefix := destpath.SplitRegistry(policy.Registry)
	base := host
	if len(prefix) > 0 {
		base += "/" + strings.Join(prefix, "/")
	}
	destRepo, _ := destpath.SplitRepoAndSuffix(dest)

	switch entry.Origin {
	case imagestate.OriginRelease:
		if payloadRepo, payloadUnconstrained, err := policy.MapRepo("openshift/release-images"); err == nil && destRepo == payloadRepo {
			return payloadUnconstrained
		}
		if compRepo, compUnconstrained, err := policy.MapRepo("openshift/release"); err == nil && destRepo == compRepo {
			return compUnconstrained
		}
		if _, unconstrained, err := policy.MapRepo(mirror.ImageNamePath(entry.Source)); err == nil {
			return unconstrained
		}
	case imagestate.OriginOperator:
		if _, unconstrained, err := policy.MapRepo(mirror.ImageNamePath(entry.Source)); err == nil {
			return unconstrained
		}
	case imagestate.OriginAdditional:
		if is != nil {
			for _, img := range is.Spec.Mirror.AdditionalImages {
				if img.Name != entry.Source {
					continue
				}
				if d, unconstrained, err := mirror.AdditionalImageDestination(policy, img); err == nil && d == dest {
					return unconstrained
				}
			}
		}
		srcRepo, _ := destpath.SplitRepoAndSuffix(entry.Source)
		if _, unconstrained, err := policy.MapRepo(srcRepo); err == nil {
			return unconstrained
		}
	case imagestate.OriginHelm:
		srcRepo, _ := destpath.SplitRepoAndSuffix(entry.Source)
		if _, unconstrained, err := policy.MapRepo(srcRepo); err == nil {
			return unconstrained
		}
	case imagestate.OriginHelmChart:
		if rest, ok := strings.CutPrefix(entry.OriginRef, "helm "); ok {
			repoAndChart, _ := destpath.SplitRepoAndSuffix(rest)
			if repoAndChart != "" {
				return base + "/charts/" + repoAndChart
			}
		}
	}
	return destRepo
}
