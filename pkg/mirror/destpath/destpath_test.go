package destpath

import (
	"errors"
	"strings"
	"testing"
)

func TestSplitRegistry(t *testing.T) {
	tests := []struct {
		registry   string
		wantHost   string
		wantPrefix []string
	}{
		{"registry.example.com", "registry.example.com", nil},
		{"registry.example.com/", "registry.example.com", nil},
		{"registry.example.com/mirror", "registry.example.com", []string{"mirror"}},
		{"registry.example.com:5000/org/team/", "registry.example.com:5000", []string{"org", "team"}},
		{"", "", nil},
	}
	for _, tc := range tests {
		t.Run(tc.registry, func(t *testing.T) {
			host, prefix := SplitRegistry(tc.registry)
			if host != tc.wantHost {
				t.Errorf("host = %q, want %q", host, tc.wantHost)
			}
			if len(prefix) != len(tc.wantPrefix) {
				t.Fatalf("prefix = %v, want %v", prefix, tc.wantPrefix)
			}
			for i := range prefix {
				if prefix[i] != tc.wantPrefix[i] {
					t.Errorf("prefix[%d] = %q, want %q", i, prefix[i], tc.wantPrefix[i])
				}
			}
		})
	}
}

func TestPolicyValidate(t *testing.T) {
	tests := []struct {
		name    string
		policy  Policy
		wantErr error
	}{
		{
			name:   "unset policy allows any registry",
			policy: Policy{Registry: "registry.example.com/a/b/c", MaxNestedPaths: 0},
		},
		{
			name:    "negative maxNestedPaths rejected",
			policy:  Policy{Registry: "registry.example.com", MaxNestedPaths: -1},
			wantErr: ErrInvalidPolicy,
		},
		{
			name:   "host-only registry with maxNestedPaths=1 is valid",
			policy: Policy{Registry: "registry.example.com", MaxNestedPaths: 1},
		},
		{
			name:   "1-segment prefix with maxNestedPaths=2 is valid",
			policy: Policy{Registry: "registry.example.com/mirror", MaxNestedPaths: 2},
		},
		{
			name:    "1-segment prefix with maxNestedPaths=1 leaves no room",
			policy:  Policy{Registry: "registry.example.com/mirror", MaxNestedPaths: 1},
			wantErr: ErrInvalidPolicy,
		},
		{
			name:    "2-segment prefix with maxNestedPaths=2 leaves no room",
			policy:  Policy{Registry: "registry.example.com/org/team", MaxNestedPaths: 2},
			wantErr: ErrInvalidPolicy,
		},
		{
			name:   "2-segment prefix with maxNestedPaths=3 is valid",
			policy: Policy{Registry: "registry.example.com/org/team", MaxNestedPaths: 3},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.policy.Validate()
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestPolicyMapRef(t *testing.T) {
	tests := []struct {
		name              string
		policy            Policy
		relRef            string
		wantDestRef       string
		wantUnconstrained string
		wantDepth         int
	}{
		{
			name:              "unset retains exact deep path",
			policy:            Policy{Registry: "reg.io/mirror", MaxNestedPaths: 0},
			relRef:            "openshift-release-dev/ocp-v4.0-art-dev:sha256-abc",
			wantDestRef:       "reg.io/mirror/openshift-release-dev/ocp-v4.0-art-dev:sha256-abc",
			wantUnconstrained: "reg.io/mirror/openshift-release-dev/ocp-v4.0-art-dev",
			wantDepth:         3,
		},
		{
			name:              "no prefix max=2 preserves 2-segment path",
			policy:            Policy{Registry: "reg.io", MaxNestedPaths: 2},
			relRef:            "openshift/release-images:4.16.1-x86_64",
			wantDestRef:       "reg.io/openshift/release-images:4.16.1-x86_64",
			wantUnconstrained: "reg.io/openshift/release-images",
			wantDepth:         2,
		},
		{
			name:              "no prefix max=2 collapses 3 segments",
			policy:            Policy{Registry: "reg.io", MaxNestedPaths: 2},
			relRef:            "a/b/c:v1",
			wantDestRef:       "reg.io/a/b-c:v1",
			wantUnconstrained: "reg.io/a/b/c",
			wantDepth:         2,
		},
		{
			name:              "no prefix max=1 collapses all segments",
			policy:            Policy{Registry: "reg.io", MaxNestedPaths: 1},
			relRef:            "openshift/release-images:4.16.1-x86_64",
			wantDestRef:       "reg.io/openshift-release-images:4.16.1-x86_64",
			wantUnconstrained: "reg.io/openshift/release-images",
			wantDepth:         1,
		},
		{
			name:              "1-segment prefix max=2 collapses trailing segments",
			policy:            Policy{Registry: "reg.io/mirror", MaxNestedPaths: 2},
			relRef:            "openshift/release-images:4.16.1-x86_64",
			wantDestRef:       "reg.io/mirror/openshift-release-images:4.16.1-x86_64",
			wantUnconstrained: "reg.io/mirror/openshift/release-images",
			wantDepth:         2,
		},
		{
			name:              "1-segment prefix with port max=2 collapses additional image with host",
			policy:            Policy{Registry: "reg.io:5000/mirror", MaxNestedPaths: 2},
			relRef:            "quay.io/org/sub/app@sha256:1234",
			wantDestRef:       "reg.io:5000/mirror/quay.io-org-sub-app@sha256:1234",
			wantUnconstrained: "reg.io:5000/mirror/quay.io/org/sub/app",
			wantDepth:         2,
		},
		{
			name:              "1-segment prefix max=3 preserves 2-seg repo and collapses 3-seg repo",
			policy:            Policy{Registry: "reg.io/mirror", MaxNestedPaths: 3},
			relRef:            "quay.io/org/sub/app:v1@sha256:1234",
			wantDestRef:       "reg.io/mirror/quay.io/org-sub-app:v1@sha256:1234",
			wantUnconstrained: "reg.io/mirror/quay.io/org/sub/app",
			wantDepth:         3,
		},
		{
			name:              "2-segment prefix max=3 collapses under prefix",
			policy:            Policy{Registry: "reg.io/org/team", MaxNestedPaths: 3},
			relRef:            "charts/bitnami/nginx:15.5.1",
			wantDestRef:       "reg.io/org/team/charts-bitnami-nginx:15.5.1",
			wantUnconstrained: "reg.io/org/team/charts/bitnami/nginx",
			wantDepth:         3,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			destRef, destRepo, unconstrained, err := tc.policy.MapRef(tc.relRef)
			if err != nil {
				t.Fatalf("MapRef(%q) error: %v", tc.relRef, err)
			}
			if destRef != tc.wantDestRef {
				t.Errorf("destRef = %q, want %q", destRef, tc.wantDestRef)
			}
			if unconstrained != tc.wantUnconstrained {
				t.Errorf("unconstrained = %q, want %q", unconstrained, tc.wantUnconstrained)
			}
			if gotDepth := RepoDepth(destRepo); gotDepth != tc.wantDepth {
				t.Errorf("RepoDepth(%q) = %d, want %d", destRepo, gotDepth, tc.wantDepth)
			}
		})
	}
}

func TestPolicyMapOverrideRef(t *testing.T) {
	p := Policy{Registry: "reg.io/mirror", MaxNestedPaths: 2}

	t.Run("compatible override succeeds verbatim", func(t *testing.T) {
		destRef, _, _, err := p.MapOverrideRef("additionalImages.targetRepo", "my-app:v1")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if destRef != "reg.io/mirror/my-app:v1" {
			t.Errorf("destRef = %q, want %q", destRef, "reg.io/mirror/my-app:v1")
		}
	})

	t.Run("incompatible override fails with ErrIncompatibleOverride", func(t *testing.T) {
		_, _, _, err := p.MapOverrideRef("additionalImages.targetRepo", "team/my-app:v1")
		if !errors.Is(err, ErrIncompatibleOverride) {
			t.Fatalf("error = %v, want ErrIncompatibleOverride", err)
		}
		if !strings.Contains(err.Error(), "additionalImages.targetRepo") || !strings.Contains(err.Error(), "maxNestedPaths=2") {
			t.Errorf("error message missing diagnostic details: %v", err)
		}
	})

	t.Run("unset maxNestedPaths allows deep override", func(t *testing.T) {
		unset := Policy{Registry: "reg.io/mirror", MaxNestedPaths: 0}
		destRef, _, _, err := unset.MapOverrideRef("additionalImages.targetRepo", "a/b/c:v1")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if destRef != "reg.io/mirror/a/b/c:v1" {
			t.Errorf("destRef = %q", destRef)
		}
	})
}

func TestValidatorCollisions(t *testing.T) {
	p := Policy{Registry: "reg.io/mirror", MaxNestedPaths: 2}

	t.Run("collapsed repository collision detected (a/b/c vs a/b-c)", func(t *testing.T) {
		v := NewValidator(p)
		d1, r1, u1, err := p.MapRef("a/b/c:sha256-111")
		if err != nil {
			t.Fatal(err)
		}
		d2, r2, u2, err := p.MapRef("a/b-c:sha256-222")
		if err != nil {
			t.Fatal(err)
		}
		if err := v.Add(Entry{Kind: "image", Source: "quay.io/a/b/c@sha256:111", UnconstrainedRepo: u1, DestRepo: r1, DestRef: d1}); err != nil {
			t.Fatalf("first entry failed: %v", err)
		}
		err = v.Add(Entry{Kind: "image", Source: "quay.io/a/b-c@sha256:222", UnconstrainedRepo: u2, DestRepo: r2, DestRef: d2})
		if !errors.Is(err, ErrPathCollision) {
			t.Fatalf("expected ErrPathCollision, got %v", err)
		}
	})

	t.Run("same unconstrained repo with distinct tags is allowed", func(t *testing.T) {
		v := NewValidator(p)
		d1, r1, u1, _ := p.MapRef("openshift/release:4.16.1-x86_64-etcd")
		d2, r2, u2, _ := p.MapRef("openshift/release:4.16.1-x86_64-apiserver")
		if err := v.Add(Entry{Kind: "image", Source: "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:111", UnconstrainedRepo: u1, DestRepo: r1, DestRef: d1}); err != nil {
			t.Fatal(err)
		}
		if err := v.Add(Entry{Kind: "image", Source: "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:222", UnconstrainedRepo: u2, DestRepo: r2, DestRef: d2}); err != nil {
			t.Fatalf("expected distinct release component tags to succeed, got %v", err)
		}
	})

	t.Run("same digest identity repeated across entries is allowed", func(t *testing.T) {
		v := NewValidator(p)
		d1, r1, u1, _ := p.MapRef("org/app:sha256-111")
		if err := v.Add(Entry{Kind: "image", Source: "quay.io/org/app@sha256:111", UnconstrainedRepo: u1, DestRepo: r1, DestRef: d1}); err != nil {
			t.Fatal(err)
		}
		if err := v.Add(Entry{Kind: "image", Source: "quay.io/org/app:v1@sha256:111", UnconstrainedRepo: u1, DestRepo: r1, DestRef: d1}); err != nil {
			t.Fatalf("expected same digest to be deduplicated without collision, got %v", err)
		}
	})

	t.Run("distinct sources targeting same dest ref via override detected", func(t *testing.T) {
		v := NewValidator(p)
		d1, r1, u1, _ := p.MapOverrideRef("additionalImages.targetRepo", "shared:v1")
		if err := v.Add(Entry{Kind: "image", Source: "quay.io/a/one:v1", UnconstrainedRepo: u1, DestRepo: r1, DestRef: d1}); err != nil {
			t.Fatal(err)
		}
		err := v.Add(Entry{Kind: "image", Source: "quay.io/b/two:v1", UnconstrainedRepo: u1, DestRepo: r1, DestRef: d1})
		if !errors.Is(err, ErrPathCollision) {
			t.Fatalf("expected ErrPathCollision, got %v", err)
		}
	})

	t.Run("catalog colliding with collapsed image repo detected", func(t *testing.T) {
		v := NewValidator(p)
		d1, r1, u1, _ := p.MapRef("openshift/release:4.16.1-x86_64-etcd")
		d2, r2, u2, _ := p.MapOverrideRef("operators.targetCatalog", "openshift-release:v4.16")
		if err := v.Add(Entry{Kind: "image", Source: "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:111", UnconstrainedRepo: u1, DestRepo: r1, DestRef: d1}); err != nil {
			t.Fatal(err)
		}
		err := v.Add(Entry{Kind: "catalog", Source: "registry.redhat.io/redhat/index:v4.16", UnconstrainedRepo: u2, DestRepo: r2, DestRef: d2})
		if !errors.Is(err, ErrPathCollision) {
			t.Fatalf("expected ErrPathCollision, got %v", err)
		}
	})
}
