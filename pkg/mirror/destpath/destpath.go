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

// Package destpath provides the single deterministic destination-repository
// mapping and collision-validation logic shared across image collection,
// catalog builds, IDMS/ITMS/UpdateService generation, graph/chart/scanner-db
// targets, and MirrorExport.
//
// When Policy.MaxNestedPaths is 0 (the default), all existing destination paths
// are preserved verbatim. When Policy.MaxNestedPaths > 0, destination
// repositories are constrained to at most MaxNestedPaths path segments after
// the registry host (counting any path prefix in Policy.Registry) by joining
// excess trailing segments with "-", matching oc-mirror v2's
// --max-nested-paths behavior. Explicit user overrides (targetRepo,
// targetCatalog) that exceed MaxNestedPaths are rejected rather than silently
// rewritten, and any destination collisions are detected before copying.
package destpath

import (
	"errors"
	"fmt"
	"strings"
)

var (
	// ErrInvalidPolicy indicates an invalid MaxNestedPaths configuration
	// (negative value, or a target registry path prefix whose depth leaves no
	// room for repository segments).
	ErrInvalidPolicy = errors.New("invalid path-depth policy")

	// ErrIncompatibleOverride indicates an explicit per-image or per-catalog
	// override (targetRepo, targetCatalog) whose resulting path exceeds
	// MaxNestedPaths.
	ErrIncompatibleOverride = errors.New("override exceeds maxNestedPaths")

	// ErrPathCollision indicates two distinct repositories collapsed to the
	// same destination repository, or two distinct source identities mapped to
	// the same destination reference.
	ErrPathCollision = errors.New("destination path collision")
)

// Policy configures destination repository mapping against a target registry.
type Policy struct {
	// Registry is the target registry with optional path prefix
	// (e.g. "registry.example.com" or "registry.example.com:5000/mirror").
	Registry string

	// MaxNestedPaths limits the number of repository path segments after the
	// registry host (including any prefix segments in Registry). Zero disables
	// depth limiting.
	MaxNestedPaths int
}

// SplitRegistry splits a registry string ("host[:port][/prefix...]") into its
// host[:port] and non-empty prefix path segments.
func SplitRegistry(registry string) (host string, prefix []string) {
	trimmed := strings.TrimRight(strings.TrimSpace(registry), "/")
	if trimmed == "" {
		return "", nil
	}
	parts := strings.Split(trimmed, "/")
	host = parts[0]
	for _, seg := range parts[1:] {
		if seg != "" {
			prefix = append(prefix, seg)
		}
	}
	return host, prefix
}

// SplitRepoAndSuffix splits an image reference (with or without a registry
// host) into its repository portion and its trailing tag/digest suffix.
//
// Examples:
//
//	"quay.io/a/b:v1"                  → ("quay.io/a/b", ":v1")
//	"quay.io/a/b@sha256:abc"          → ("quay.io/a/b", "@sha256:abc")
//	"quay.io/a/b:v1@sha256:abc"       → ("quay.io/a/b", ":v1@sha256:abc")
//	"localhost:5000/a/b"              → ("localhost:5000/a/b", "")
//	"localhost:5000/a/b:v1"           → ("localhost:5000/a/b", ":v1")
//	"openshift/release-images:4.16-x" → ("openshift/release-images", ":4.16-x")
func SplitRepoAndSuffix(ref string) (repo, suffix string) {
	head := ref
	var digest string
	if idx := strings.Index(head, "@"); idx >= 0 {
		digest = head[idx:]
		head = head[:idx]
	}
	var tag string
	if lastColon := strings.LastIndex(head, ":"); lastColon >= 0 {
		if !strings.Contains(head[lastColon+1:], "/") {
			tag = head[lastColon:]
			head = head[:lastColon]
		}
	}
	return head, tag + digest
}

// RepoDepth returns the number of repository path segments after the registry
// host in fullRef (which may carry a tag or digest suffix).
//
//	"registry.example.com/a/b:v1"      → 2
//	"registry.example.com/a/b/c@sha256:…" → 3
//	"registry.example.com"             → 0
func RepoDepth(fullRef string) int {
	repo, _ := SplitRepoAndSuffix(strings.TrimSpace(fullRef))
	_, segs := SplitRegistry(repo)
	return len(segs)
}

// Validate checks that p is internally consistent: MaxNestedPaths >= 0, and
// when MaxNestedPaths > 0 the registry path prefix leaves at least one segment
// available for repositories.
func (p Policy) Validate() error {
	if p.MaxNestedPaths < 0 {
		return fmt.Errorf("%w: maxNestedPaths must be >= 0, got %d", ErrInvalidPolicy, p.MaxNestedPaths)
	}
	if p.MaxNestedPaths == 0 {
		return nil
	}
	host, prefix := SplitRegistry(p.Registry)
	if host == "" {
		return fmt.Errorf("%w: target registry is required when maxNestedPaths=%d", ErrInvalidPolicy, p.MaxNestedPaths)
	}
	if len(prefix) >= p.MaxNestedPaths {
		return fmt.Errorf(
			"%w: target registry %q has %d path segment(s), leaving no room for repositories under maxNestedPaths=%d (require maxNestedPaths >= %d)",
			ErrInvalidPolicy, p.Registry, len(prefix), p.MaxNestedPaths, len(prefix)+1,
		)
	}
	return nil
}

// MapRepo maps an automatically derived repository path relative to p.Registry
// (e.g. "openshift/release-images" or "quay.io/org/sub/app") into a destination
// repository complying with p.MaxNestedPaths, and also returns the
// unconstrained destination repository (before depth collapsing).
//
// When p.MaxNestedPaths == 0, existing paths are preserved verbatim without
// normalization so unset policies retain exact pre-existing behavior.
func (p Policy) MapRepo(relRepo string) (destRepo, unconstrainedRepo string, err error) {
	if p.MaxNestedPaths < 0 {
		return "", "", p.Validate()
	}
	if p.MaxNestedPaths == 0 {
		raw := fmt.Sprintf("%s/%s", p.Registry, relRepo)
		return raw, raw, nil
	}
	if err := p.Validate(); err != nil {
		return "", "", err
	}
	host, prefix := SplitRegistry(p.Registry)
	repoSegs := splitSegments(relRepo)
	if len(repoSegs) == 0 {
		return "", "", fmt.Errorf("%w: empty destination repository path", ErrInvalidPolicy)
	}

	allSegs := make([]string, 0, len(prefix)+len(repoSegs))
	allSegs = append(allSegs, prefix...)
	allSegs = append(allSegs, repoSegs...)

	unconstrainedRepo = host + "/" + strings.Join(allSegs, "/")
	if len(allSegs) <= p.MaxNestedPaths {
		return unconstrainedRepo, unconstrainedRepo, nil
	}

	collapsed := make([]string, 0, p.MaxNestedPaths)
	collapsed = append(collapsed, allSegs[:p.MaxNestedPaths-1]...)
	collapsed = append(collapsed, strings.Join(allSegs[p.MaxNestedPaths-1:], "-"))
	destRepo = host + "/" + strings.Join(collapsed, "/")
	return destRepo, unconstrainedRepo, nil
}

// MapOverrideRepo validates an explicit user-supplied repository override
// (such as additionalImages[].targetRepo or operators[].targetCatalog) against
// p.MaxNestedPaths without silently rewriting it.
//
// When p.MaxNestedPaths == 0, existing paths are preserved verbatim.
// When p.MaxNestedPaths > 0, an override whose combined depth with p.Registry
// exceeds p.MaxNestedPaths fails with ErrIncompatibleOverride.
func (p Policy) MapOverrideRepo(overrideField, relRepo string) (destRepo, unconstrainedRepo string, err error) {
	if p.MaxNestedPaths < 0 {
		return "", "", p.Validate()
	}
	if p.MaxNestedPaths == 0 {
		raw := fmt.Sprintf("%s/%s", p.Registry, relRepo)
		return raw, raw, nil
	}
	if err := p.Validate(); err != nil {
		return "", "", err
	}
	host, prefix := SplitRegistry(p.Registry)
	repoSegs := splitSegments(relRepo)
	if len(repoSegs) == 0 {
		return "", "", fmt.Errorf("%w: %s %q has no repository path segments", ErrIncompatibleOverride, overrideField, relRepo)
	}

	allSegs := make([]string, 0, len(prefix)+len(repoSegs))
	allSegs = append(allSegs, prefix...)
	allSegs = append(allSegs, repoSegs...)

	fullRepo := host + "/" + strings.Join(allSegs, "/")
	if len(allSegs) > p.MaxNestedPaths {
		return "", "", fmt.Errorf(
			"%w: %s %q produces %d path segments (%s), exceeding maxNestedPaths=%d (registry prefix uses %d, leaving %d)",
			ErrIncompatibleOverride, overrideField, relRepo, len(allSegs), fullRepo,
			p.MaxNestedPaths, len(prefix), p.MaxNestedPaths-len(prefix),
		)
	}
	return fullRepo, fullRepo, nil
}

// MapRef maps an automatically derived relative image reference ("repo",
// "repo:tag", "repo@sha256:…", or "repo:tag@sha256:…") under p.Registry.
func (p Policy) MapRef(relRef string) (destRef, destRepo, unconstrainedRepo string, err error) {
	if p.MaxNestedPaths == 0 {
		raw := fmt.Sprintf("%s/%s", p.Registry, relRef)
		repo, _ := SplitRepoAndSuffix(raw)
		return raw, repo, repo, nil
	}
	relRepo, suffix := SplitRepoAndSuffix(relRef)
	destRepo, unconstrainedRepo, err = p.MapRepo(relRepo)
	if err != nil {
		return "", "", "", err
	}
	return destRepo + suffix, destRepo, unconstrainedRepo, nil
}

// MapOverrideRef validates an explicit user-supplied relative image reference
// override (e.g. additionalImages[].targetRepo with optional ":tag") under
// p.Registry without rewriting its path segments.
func (p Policy) MapOverrideRef(overrideField, relRef string) (destRef, destRepo, unconstrainedRepo string, err error) {
	if p.MaxNestedPaths == 0 {
		raw := fmt.Sprintf("%s/%s", p.Registry, relRef)
		repo, _ := SplitRepoAndSuffix(raw)
		return raw, repo, repo, nil
	}
	relRepo, suffix := SplitRepoAndSuffix(relRef)
	destRepo, unconstrainedRepo, err = p.MapOverrideRepo(overrideField, relRepo)
	if err != nil {
		return "", "", "", err
	}
	return destRepo + suffix, destRepo, unconstrainedRepo, nil
}

// Entry describes one planned destination artifact for collision validation.
type Entry struct {
	// Kind identifies the artifact class (e.g. "image", "catalog", "graph", "helm-chart", "scanner-db").
	Kind string
	// Source identifies the upstream source (image ref, catalog ref, helm:// ref, etc.).
	Source string
	// UnconstrainedRepo is the full destination repository path before depth collapsing.
	UnconstrainedRepo string
	// DestRepo is the final destination repository path (after depth collapsing).
	DestRepo string
	// DestRef is the full destination reference including tag/digest.
	DestRef string
}

// Validator detects path-depth violations and destination collisions across a
// set of planned artifacts before any image copy or catalog build starts.
type Validator struct {
	policy     Policy
	byDestRepo map[string]Entry
	byDestRef  map[string]Entry
}

// NewValidator returns a collision/depth validator bound to policy.
func NewValidator(policy Policy) *Validator {
	return &Validator{
		policy:     policy,
		byDestRepo: make(map[string]Entry),
		byDestRef:  make(map[string]Entry),
	}
}

// Add validates e against policy and checks for collisions with previously
// added entries. When policy.MaxNestedPaths == 0, Add is a no-op.
func (v *Validator) Add(e Entry) error {
	if v.policy.MaxNestedPaths <= 0 {
		return nil
	}
	if e.DestRepo == "" && e.DestRef != "" {
		e.DestRepo, _ = SplitRepoAndSuffix(e.DestRef)
	}
	if e.UnconstrainedRepo == "" {
		e.UnconstrainedRepo = e.DestRepo
	}
	if e.Kind == "" {
		e.Kind = "image"
	}

	if e.DestRepo != "" {
		if depth := RepoDepth(e.DestRepo); depth > v.policy.MaxNestedPaths {
			return fmt.Errorf("%w: destination %q (%s %q) has %d path segments, exceeding maxNestedPaths=%d",
				ErrInvalidPolicy, e.DestRepo, e.Kind, e.Source, depth, v.policy.MaxNestedPaths)
		}
		if prev, ok := v.byDestRepo[e.DestRepo]; ok {
			if prev.UnconstrainedRepo != e.UnconstrainedRepo {
				return fmt.Errorf("%w: destination repository %q is claimed by both %q (%s %q) and %q (%s %q)",
					ErrPathCollision, e.DestRepo,
					prev.UnconstrainedRepo, prev.Kind, prev.Source,
					e.UnconstrainedRepo, e.Kind, e.Source)
			}
		} else {
			v.byDestRepo[e.DestRepo] = e
		}
	}

	if e.DestRef != "" {
		if prev, ok := v.byDestRef[e.DestRef]; ok {
			if sourceIdentity(prev.Source) != sourceIdentity(e.Source) {
				return fmt.Errorf("%w: destination %q is claimed by both %s %q and %s %q",
					ErrPathCollision, e.DestRef, prev.Kind, prev.Source, e.Kind, e.Source)
			}
		} else {
			v.byDestRef[e.DestRef] = e
		}
	}
	return nil
}

// IsPolicyError reports whether err is a path-depth policy, override, or
// collision error returned by this package.
func IsPolicyError(err error) bool {
	return errors.Is(err, ErrInvalidPolicy) ||
		errors.Is(err, ErrIncompatibleOverride) ||
		errors.Is(err, ErrPathCollision)
}

func splitSegments(path string) []string {
	raw := strings.Split(strings.TrimSpace(path), "/")
	out := make([]string, 0, len(raw))
	for _, seg := range raw {
		if seg != "" {
			out = append(out, seg)
		}
	}
	return out
}

func sourceIdentity(src string) string {
	if idx := strings.Index(src, "@sha256:"); idx >= 0 {
		return src[idx+1:]
	}
	return src
}
