package resources

import (
	"errors"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/imagestate"
)

func TestGenerateUpdateService(t *testing.T) {
	t.Run("deterministic YAML with defaults and custom registry prefix", func(t *testing.T) {
		spec := UpdateServiceSpec{
			Releases:       "registry.example.com:5000/corp/mirror/openshift/release-images",
			GraphDataImage: "registry.example.com:5000/corp/mirror/openshift/graph-image:latest",
		}

		first, err := GenerateUpdateService(spec)
		if err != nil {
			t.Fatalf("GenerateUpdateService() error = %v", err)
		}
		second, err := GenerateUpdateService(spec)
		if err != nil {
			t.Fatalf("second GenerateUpdateService() error = %v", err)
		}
		if string(first) != string(second) {
			t.Fatalf("output is not deterministic:\nfirst:\n%s\nsecond:\n%s", first, second)
		}

		want := "apiVersion: updateservice.operator.openshift.io/v1\n" +
			"kind: UpdateService\n" +
			"metadata:\n" +
			"  name: update-service-oc-mirror\n" +
			"spec:\n" +
			"  graphDataImage: registry.example.com:5000/corp/mirror/openshift/graph-image:latest\n" +
			"  releases: registry.example.com:5000/corp/mirror/openshift/release-images\n" +
			"  replicas: 2\n"
		if string(first) != want {
			t.Fatalf("unexpected YAML:\ngot:\n%s\nwant:\n%s", first, want)
		}
	})

	t.Run("normalizes duplicate slashes and strips tag from releases", func(t *testing.T) {
		out, err := GenerateUpdateService(UpdateServiceSpec{
			Name:           "custom-osus",
			Namespace:      "openshift-update-service",
			Replicas:       3,
			Releases:       "registry.example.com:5000/mirror//openshift/release-images:4.16.20-x86_64",
			GraphDataImage: "registry.example.com:5000/mirror//openshift/graph-image:latest",
		})
		if err != nil {
			t.Fatalf("GenerateUpdateService() error = %v", err)
		}

		var got map[string]any
		if err := yaml.Unmarshal(out, &got); err != nil {
			t.Fatalf("yaml.Unmarshal() error = %v", err)
		}
		meta := got["metadata"].(map[string]any)
		if meta["name"] != "custom-osus" {
			t.Errorf("metadata.name = %v, want custom-osus", meta["name"])
		}
		if meta["namespace"] != "openshift-update-service" {
			t.Errorf("metadata.namespace = %v, want openshift-update-service", meta["namespace"])
		}
		spec := got["spec"].(map[string]any)
		if spec["releases"] != "registry.example.com:5000/mirror/openshift/release-images" {
			t.Errorf("spec.releases = %v", spec["releases"])
		}
		if spec["graphDataImage"] != "registry.example.com:5000/mirror/openshift/graph-image:latest" {
			t.Errorf("spec.graphDataImage = %v", spec["graphDataImage"])
		}
		if spec["replicas"] != float64(3) {
			t.Errorf("spec.replicas = %v, want 3", spec["replicas"])
		}
	})

	t.Run("rejects empty graphDataImage", func(t *testing.T) {
		_, err := GenerateUpdateService(UpdateServiceSpec{
			Releases: "registry.example.com/openshift/release-images",
		})
		if !errors.Is(err, ErrMissingGraphDataImage) {
			t.Fatalf("err = %v, want ErrMissingGraphDataImage", err)
		}
	})

	t.Run("rejects empty releases", func(t *testing.T) {
		_, err := GenerateUpdateService(UpdateServiceSpec{
			GraphDataImage: "registry.example.com/openshift/graph-image:latest",
		})
		if !errors.Is(err, ErrNoReleaseRepository) {
			t.Fatalf("err = %v, want ErrNoReleaseRepository", err)
		}
	})
}

func TestResolveReleaseRepository(t *testing.T) {
	tests := []struct {
		name        string
		state       imagestate.ImageState
		wantRepo    string
		wantErr     error
		wantContain []string
	}{
		{
			name: "single release repo with multiple versions, architectures, components and operators",
			state: imagestate.ImageState{
				"registry.example.com/openshift/release-images:4.16.20-x86_64": {
					Source: "quay.io/openshift-release-dev/ocp-release@sha256:1111",
					State:  "Mirrored",
					Origin: imagestate.OriginRelease,
				},
				"registry.example.com/openshift/release-images:4.16.21-aarch64": {
					Source: "quay.io/openshift-release-dev/ocp-release@sha256:2222",
					State:  "Pending",
					Origin: imagestate.OriginRelease,
				},
				"registry.example.com/openshift/release:4.16.20-x86_64-etcd": {
					Source: "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:3333",
					State:  "Mirrored",
					Origin: imagestate.OriginRelease,
				},
				"registry.example.com/openshift/release:4.16.20-x86_64-kube-virt-container": {
					Source: "registry.redhat.io/container-native-virtualization/virt@sha256:4444",
					State:  "Mirrored",
					Origin: imagestate.OriginRelease,
				},
				"registry.example.com/redhat/operator-bundle:sha256-5555": {
					Source: "registry.redhat.io/redhat/operator-bundle@sha256:5555",
					State:  "Mirrored",
					Origin: imagestate.OriginOperator,
				},
			},
			wantRepo: "registry.example.com/openshift/release-images",
		},
		{
			name: "custom registry prefix with port",
			state: imagestate.ImageState{
				"registry.internal:8443/team/ocp-mirror/openshift/release-images:4.18.1-x86_64": {
					Source: "quay.io/openshift-release-dev/ocp-release@sha256:aaaa",
					State:  "Mirrored",
					Origin: imagestate.OriginRelease,
				},
				"registry.internal:8443/team/ocp-mirror/openshift/release:4.18.1-x86_64-cli": {
					Source: "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:bbbb",
					State:  "Mirrored",
					Origin: imagestate.OriginRelease,
				},
			},
			wantRepo: "registry.internal:8443/team/ocp-mirror/openshift/release-images",
		},
		{
			name:    "absent release data - empty state",
			state:   imagestate.ImageState{},
			wantErr: ErrNoReleaseRepository,
		},
		{
			name: "absent release data - only operators and additional images",
			state: imagestate.ImageState{
				"registry.example.com/openshift/release-images:4.16.20-x86_64": {
					Source: "quay.io/openshift-release-dev/ocp-release@sha256:1111",
					State:  "Mirrored",
					Origin: imagestate.OriginAdditional,
				},
				"registry.example.com/redhat/op:v1": {
					Source: "registry.redhat.io/redhat/op:v1",
					State:  "Mirrored",
					Origin: imagestate.OriginOperator,
				},
			},
			wantErr: ErrNoReleaseRepository,
		},
		{
			name: "absent release payload - only release components",
			state: imagestate.ImageState{
				"registry.example.com/openshift/release:4.16.20-x86_64-etcd": {
					Source: "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:3333",
					State:  "Mirrored",
					Origin: imagestate.OriginRelease,
				},
			},
			wantErr: ErrNoReleaseRepository,
		},
		{
			name: "ambiguous release repositories across prefixes",
			state: imagestate.ImageState{
				"registry.example.com/team-b/openshift/release-images:4.16.21-x86_64": {
					Source: "quay.io/openshift-release-dev/ocp-release@sha256:2222",
					State:  "Mirrored",
					Origin: imagestate.OriginRelease,
				},
				"registry.example.com/team-a/openshift/release-images:4.16.20-x86_64": {
					Source: "quay.io/openshift-release-dev/ocp-release@sha256:1111",
					State:  "Mirrored",
					Origin: imagestate.OriginRelease,
				},
			},
			wantErr: ErrAmbiguousReleaseRepository,
			wantContain: []string{
				"registry.example.com/team-a/openshift/release-images, registry.example.com/team-b/openshift/release-images",
			},
		},
		{
			name: "ambiguous custom release repositories from ocp-release source",
			state: imagestate.ImageState{
				"registry.example.com/custom-a:4.16.20-x86_64": {
					Source: "quay.io/openshift-release-dev/ocp-release@sha256:1111",
					State:  "Mirrored",
					Origin: imagestate.OriginRelease,
				},
				"registry.example.com/custom-b:4.16.21-x86_64": {
					Source: "quay.io/openshift-release-dev/ocp-release@sha256:2222",
					State:  "Mirrored",
					Origin: imagestate.OriginRelease,
				},
			},
			wantErr: ErrAmbiguousReleaseRepository,
			wantContain: []string{
				"registry.example.com/custom-a, registry.example.com/custom-b",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ResolveReleaseRepository(tt.state)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("ResolveReleaseRepository() error = %v, want %v", err, tt.wantErr)
				}
				for _, sub := range tt.wantContain {
					if !strings.Contains(err.Error(), sub) {
						t.Errorf("error %q does not contain %q", err.Error(), sub)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveReleaseRepository() unexpected error = %v", err)
			}
			if got != tt.wantRepo {
				t.Errorf("ResolveReleaseRepository() = %q, want %q", got, tt.wantRepo)
			}
		})
	}
}

func TestGenerateUpdateServiceFromState(t *testing.T) {
	state := imagestate.ImageState{
		"registry.example.com:5000/mirror/openshift/release-images:4.17.5-x86_64": {
			Source: "quay.io/openshift-release-dev/ocp-release@sha256:1111",
			State:  "Mirrored",
			Origin: imagestate.OriginRelease,
		},
	}

	out, err := GenerateUpdateServiceFromState(
		"",
		"registry.example.com:5000/mirror/openshift/graph-image:latest",
		state,
	)
	if err != nil {
		t.Fatalf("GenerateUpdateServiceFromState() error = %v", err)
	}

	var doc map[string]any
	if err := yaml.Unmarshal(out, &doc); err != nil {
		t.Fatalf("yaml.Unmarshal() error = %v", err)
	}
	if doc["apiVersion"] != UpdateServiceAPIVersion {
		t.Errorf("apiVersion = %v, want %s", doc["apiVersion"], UpdateServiceAPIVersion)
	}
	if doc["kind"] != UpdateServiceKind {
		t.Errorf("kind = %v, want %s", doc["kind"], UpdateServiceKind)
	}
	spec := doc["spec"].(map[string]any)
	if spec["releases"] != "registry.example.com:5000/mirror/openshift/release-images" {
		t.Errorf("spec.releases = %v", spec["releases"])
	}
	if spec["graphDataImage"] != "registry.example.com:5000/mirror/openshift/graph-image:latest" {
		t.Errorf("spec.graphDataImage = %v", spec["graphDataImage"])
	}

	if _, err := GenerateUpdateServiceFromState("", "", state); !errors.Is(err, ErrMissingGraphDataImage) {
		t.Errorf("missing graphDataImage err = %v, want ErrMissingGraphDataImage", err)
	}
}
