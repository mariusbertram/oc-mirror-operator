package resources

import (
	"encoding/base64"
	"encoding/json"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/operator-framework/operator-registry/alpha/declcfg"
	"github.com/operator-framework/operator-registry/alpha/property"
	"sigs.k8s.io/yaml"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/imagestate"
)

// yamlMap is a convenience type for unmarshalling YAML into a generic map.
type yamlMap = map[string]interface{}

var _ = Describe("splitImageRef", func() {
	DescribeTable("correctly splits image references",
		func(ref, expectedRepo, expectedTagOrDigest string) {
			repo, tagOrDigest := splitImageRef(ref)
			Expect(repo).To(Equal(expectedRepo))
			Expect(tagOrDigest).To(Equal(expectedTagOrDigest))
		},
		Entry("digest ref",
			"registry.example.com/repo@sha256:abc123",
			"registry.example.com/repo", "@sha256:abc123"),
		Entry("tag ref",
			"registry.example.com/repo:v1.0",
			"registry.example.com/repo", ":v1.0"),
		Entry("no tag or digest",
			"registry.example.com/repo",
			"registry.example.com/repo", ""),
		Entry("registry with port and tag",
			"registry.example.com:5000/repo:v1.0",
			"registry.example.com:5000/repo", ":v1.0"),
		Entry("registry with port, no tag",
			"registry.example.com:5000/repo",
			"registry.example.com:5000/repo", ""),
		Entry("registry with port and digest",
			"registry.example.com:5000/repo@sha256:deadbeef",
			"registry.example.com:5000/repo", "@sha256:deadbeef"),
		Entry("deeply nested repo with tag",
			"registry.io/org/sub/image:latest",
			"registry.io/org/sub/image", ":latest"),
		Entry("deeply nested repo with port and tag",
			"registry.io:8443/org/sub/image:latest",
			"registry.io:8443/org/sub/image", ":latest"),
		Entry("tag and digest combined",
			"registry.example.com/repo:v1.0@sha256:abc123",
			"registry.example.com/repo", "@sha256:abc123"),
		Entry("tag and digest combined, with port",
			"registry.example.com:5000/repo:v1.0@sha256:abc123",
			"registry.example.com:5000/repo", "@sha256:abc123"),
	)
})

var _ = Describe("repoOnly", func() {
	DescribeTable("strips tag or digest",
		func(ref, expected string) {
			Expect(repoOnly(ref)).To(Equal(expected))
		},
		Entry("digest ref", "registry.example.com/repo@sha256:abc123", "registry.example.com/repo"),
		Entry("tag ref", "registry.example.com/repo:v1.0", "registry.example.com/repo"),
		Entry("no tag or digest", "registry.example.com/repo", "registry.example.com/repo"),
		Entry("port and tag", "registry.example.com:5000/repo:v1.0", "registry.example.com:5000/repo"),
		Entry("port, no tag", "registry.example.com:5000/repo", "registry.example.com:5000/repo"),
		Entry("tag and digest combined", "registry.example.com/repo:v1.0@sha256:abc123", "registry.example.com/repo"),
	)
})

var _ = Describe("isDigestRef", func() {
	DescribeTable("detects digest references",
		func(ref string, expected bool) {
			Expect(isDigestRef(ref)).To(Equal(expected))
		},
		Entry("digest ref", "registry/repo@sha256:abc", true),
		Entry("tag ref", "registry/repo:v1.0", false),
		Entry("bare ref", "registry/repo", false),
	)
})

var _ = Describe("isTagRef", func() {
	DescribeTable("detects tag references",
		func(ref string, expected bool) {
			Expect(isTagRef(ref)).To(Equal(expected))
		},
		Entry("tag ref", "registry/repo:v1.0", true),
		Entry("digest ref", "registry/repo@sha256:abc", false),
		Entry("bare ref", "registry/repo", false),
		// Note: isTagRef uses simple string heuristic — "registry:5000/repo"
		// contains ":" and no "@", so it returns true. This is a known
		// limitation; real callers only pass fully qualified refs.
		Entry("port-only (has colon)", "registry:5000/repo", true),
	)
})

var _ = Describe("GenerateIDMS", func() {
	It("produces an empty IDMS for empty state", func() {
		out, err := GenerateIDMS("test-idms", imagestate.ImageState{})
		Expect(err).NotTo(HaveOccurred())

		var m yamlMap
		Expect(yaml.Unmarshal(out, &m)).To(Succeed())
		Expect(m["apiVersion"]).To(Equal("config.openshift.io/v1"))
		Expect(m["kind"]).To(Equal("ImageDigestMirrorSet"))

		spec := m["spec"].(yamlMap)
		Expect(spec["imageDigestMirrors"]).To(BeEmpty())
	})

	It("generates correct mirror entries for Mirrored digest images", func() {
		state := imagestate.ImageState{
			"mirror.example.com/repo@sha256:abc123": &imagestate.ImageEntry{
				Source: "source.example.com/repo@sha256:abc123",
				State:  "Mirrored",
			},
		}
		out, err := GenerateIDMS("test-idms", state)
		Expect(err).NotTo(HaveOccurred())

		var m yamlMap
		Expect(yaml.Unmarshal(out, &m)).To(Succeed())

		meta := m["metadata"].(yamlMap)
		Expect(meta["name"]).To(Equal("test-idms"))

		spec := m["spec"].(yamlMap)
		mirrors := spec["imageDigestMirrors"].([]interface{})
		Expect(mirrors).To(HaveLen(1))

		entry := mirrors[0].(yamlMap)
		Expect(entry["source"]).To(Equal("source.example.com/repo"))
		entryMirrors := entry["mirrors"].([]interface{})
		Expect(entryMirrors).To(ContainElement("mirror.example.com/repo"))
	})

	It("skips non-Mirrored entries", func() {
		state := imagestate.ImageState{
			"mirror.example.com/repo@sha256:abc123": &imagestate.ImageEntry{
				Source: "source.example.com/repo@sha256:abc123",
				State:  "Pending",
			},
			"mirror.example.com/repo2@sha256:def456": &imagestate.ImageEntry{
				Source: "source.example.com/repo2@sha256:def456",
				State:  "Failed",
			},
		}
		out, err := GenerateIDMS("test-idms", state)
		Expect(err).NotTo(HaveOccurred())

		var m yamlMap
		Expect(yaml.Unmarshal(out, &m)).To(Succeed())
		spec := m["spec"].(yamlMap)
		Expect(spec["imageDigestMirrors"]).To(BeEmpty())
	})

	It("skips tag-based refs (only digests go to IDMS)", func() {
		state := imagestate.ImageState{
			"mirror.example.com/repo:v1.0": &imagestate.ImageEntry{
				Source: "source.example.com/repo:v1.0",
				State:  "Mirrored",
			},
		}
		out, err := GenerateIDMS("test-idms", state)
		Expect(err).NotTo(HaveOccurred())

		var m yamlMap
		Expect(yaml.Unmarshal(out, &m)).To(Succeed())
		spec := m["spec"].(yamlMap)
		Expect(spec["imageDigestMirrors"]).To(BeEmpty())
	})

	It("skips entries where source repo equals destination repo", func() {
		state := imagestate.ImageState{
			"registry.example.com/repo@sha256:abc123": &imagestate.ImageEntry{
				Source: "registry.example.com/repo@sha256:abc123",
				State:  "Mirrored",
			},
		}
		out, err := GenerateIDMS("test-idms", state)
		Expect(err).NotTo(HaveOccurred())

		var m yamlMap
		Expect(yaml.Unmarshal(out, &m)).To(Succeed())
		spec := m["spec"].(yamlMap)
		Expect(spec["imageDigestMirrors"]).To(BeEmpty())
	})

	It("produces deterministically sorted output for multiple sources", func() {
		state := imagestate.ImageState{
			"mirror.example.com/z-repo@sha256:111": &imagestate.ImageEntry{
				Source: "upstream.io/z-repo@sha256:111",
				State:  "Mirrored",
			},
			"mirror.example.com/a-repo@sha256:222": &imagestate.ImageEntry{
				Source: "upstream.io/a-repo@sha256:222",
				State:  "Mirrored",
			},
		}
		out, err := GenerateIDMS("sorted-idms", state)
		Expect(err).NotTo(HaveOccurred())

		var m yamlMap
		Expect(yaml.Unmarshal(out, &m)).To(Succeed())
		spec := m["spec"].(yamlMap)
		mirrors := spec["imageDigestMirrors"].([]interface{})
		Expect(mirrors).To(HaveLen(2))
		// a-repo should come first
		Expect(mirrors[0].(yamlMap)["source"]).To(Equal("upstream.io/a-repo"))
		Expect(mirrors[1].(yamlMap)["source"]).To(Equal("upstream.io/z-repo"))
	})

	It("merges multiple destinations into a single source entry", func() {
		state := imagestate.ImageState{
			"mirror1.example.com/repo@sha256:abc": &imagestate.ImageEntry{
				Source: "upstream.io/repo@sha256:abc",
				State:  "Mirrored",
			},
			"mirror2.example.com/repo@sha256:abc": &imagestate.ImageEntry{
				Source: "upstream.io/repo@sha256:abc",
				State:  "Mirrored",
			},
		}
		out, err := GenerateIDMS("merge-idms", state)
		Expect(err).NotTo(HaveOccurred())

		var m yamlMap
		Expect(yaml.Unmarshal(out, &m)).To(Succeed())
		spec := m["spec"].(yamlMap)
		mirrors := spec["imageDigestMirrors"].([]interface{})
		Expect(mirrors).To(HaveLen(1))
		entryMirrors := mirrors[0].(yamlMap)["mirrors"].([]interface{})
		Expect(entryMirrors).To(HaveLen(2))
	})
})

var _ = Describe("GenerateITMS", func() {
	It("produces an empty ITMS for empty state", func() {
		out, err := GenerateITMS("test-itms", imagestate.ImageState{})
		Expect(err).NotTo(HaveOccurred())

		var m yamlMap
		Expect(yaml.Unmarshal(out, &m)).To(Succeed())
		Expect(m["apiVersion"]).To(Equal("config.openshift.io/v1"))
		Expect(m["kind"]).To(Equal("ImageTagMirrorSet"))
		spec := m["spec"].(yamlMap)
		Expect(spec["imageTagMirrors"]).To(BeEmpty())
	})

	It("generates correct mirror entries for Mirrored tag images", func() {
		state := imagestate.ImageState{
			"mirror.example.com/repo:v1.0": &imagestate.ImageEntry{
				Source: "source.example.com/repo:v1.0",
				State:  "Mirrored",
			},
		}
		out, err := GenerateITMS("test-itms", state)
		Expect(err).NotTo(HaveOccurred())

		var m yamlMap
		Expect(yaml.Unmarshal(out, &m)).To(Succeed())

		meta := m["metadata"].(yamlMap)
		Expect(meta["name"]).To(Equal("test-itms"))

		spec := m["spec"].(yamlMap)
		mirrors := spec["imageTagMirrors"].([]interface{})
		Expect(mirrors).To(HaveLen(1))

		entry := mirrors[0].(yamlMap)
		Expect(entry["source"]).To(Equal("source.example.com/repo"))
		entryMirrors := entry["mirrors"].([]interface{})
		Expect(entryMirrors).To(ContainElement("mirror.example.com/repo"))
	})

	It("skips Helm chart archives, whose source is not an image", func() {
		state := imagestate.ImageState{
			"mirror.example.com/charts/podinfo:6.9.0": &imagestate.ImageEntry{
				Source: "helm://https://charts.example.com/podinfo?version=6.9.0",
				State:  "Mirrored",
				Origin: imagestate.OriginHelmChart,
			},
		}
		out, err := GenerateITMS("test-itms", state)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(out)).NotTo(ContainSubstring("helm:"))
	})

	It("skips digest refs (only tags go to ITMS)", func() {
		state := imagestate.ImageState{
			"mirror.example.com/repo@sha256:abc": &imagestate.ImageEntry{
				Source: "source.example.com/repo@sha256:abc",
				State:  "Mirrored",
			},
		}
		out, err := GenerateITMS("test-itms", state)
		Expect(err).NotTo(HaveOccurred())

		var m yamlMap
		Expect(yaml.Unmarshal(out, &m)).To(Succeed())
		spec := m["spec"].(yamlMap)
		Expect(spec["imageTagMirrors"]).To(BeEmpty())
	})

	It("skips non-Mirrored entries", func() {
		state := imagestate.ImageState{
			"mirror.example.com/repo:v1.0": &imagestate.ImageEntry{
				Source: "source.example.com/repo:v1.0",
				State:  "Pending",
			},
		}
		out, err := GenerateITMS("test-itms", state)
		Expect(err).NotTo(HaveOccurred())

		var m yamlMap
		Expect(yaml.Unmarshal(out, &m)).To(Succeed())
		spec := m["spec"].(yamlMap)
		Expect(spec["imageTagMirrors"]).To(BeEmpty())
	})

	It("skips self-mirror entries", func() {
		state := imagestate.ImageState{
			"registry.example.com/repo:v1.0": &imagestate.ImageEntry{
				Source: "registry.example.com/repo:v1.0",
				State:  "Mirrored",
			},
		}
		out, err := GenerateITMS("test-itms", state)
		Expect(err).NotTo(HaveOccurred())

		var m yamlMap
		Expect(yaml.Unmarshal(out, &m)).To(Succeed())
		spec := m["spec"].(yamlMap)
		Expect(spec["imageTagMirrors"]).To(BeEmpty())
	})

	It("produces sorted output for multiple sources", func() {
		state := imagestate.ImageState{
			"mirror.example.com/z-repo:v1": &imagestate.ImageEntry{
				Source: "upstream.io/z-repo:v1",
				State:  "Mirrored",
			},
			"mirror.example.com/a-repo:v2": &imagestate.ImageEntry{
				Source: "upstream.io/a-repo:v2",
				State:  "Mirrored",
			},
		}
		out, err := GenerateITMS("sorted-itms", state)
		Expect(err).NotTo(HaveOccurred())

		var m yamlMap
		Expect(yaml.Unmarshal(out, &m)).To(Succeed())
		spec := m["spec"].(yamlMap)
		mirrors := spec["imageTagMirrors"].([]interface{})
		Expect(mirrors).To(HaveLen(2))
		Expect(mirrors[0].(yamlMap)["source"]).To(Equal("upstream.io/a-repo"))
		Expect(mirrors[1].(yamlMap)["source"]).To(Equal("upstream.io/z-repo"))
	})
})

var _ = Describe("CatalogTargetImage", func() {
	const reg = "mirror.example.com"

	DescribeTable("derives the correct target catalog reference",
		func(catalog, targetTag, targetCatalog, expected string) {
			op := mirrorv1alpha1.Operator{
				Catalog:       catalog,
				TargetTag:     targetTag,
				TargetCatalog: targetCatalog,
			}
			Expect(CatalogTargetImage(reg, op)).To(Equal(expected))
		},
		// tag-only catalog: the source registry hostname must NOT leak into
		// the target path — only the repository path survives.
		Entry("tag-only", "quay.io/redhat/catalog:v4.21", "", "",
			"mirror.example.com/redhat/catalog:v4.21"),
		// digest-only catalog → defaults to "latest"
		Entry("digest-only", "quay.io/redhat/catalog@sha256:abc", "", "",
			"mirror.example.com/redhat/catalog:latest"),
		// tag AND digest → preserves the tag
		Entry("tag and digest", "quay.io/redhat/catalog:v4.21@sha256:abc", "", "",
			"mirror.example.com/redhat/catalog:v4.21"),
		// explicit TargetTag overrides everything
		Entry("explicit TargetTag", "quay.io/redhat/catalog:v4.21@sha256:abc", "custom", "",
			"mirror.example.com/redhat/catalog:custom"),
		// explicit TargetCatalog with tag@digest source
		Entry("TargetCatalog with tag@digest", "quay.io/redhat/catalog:v4.21@sha256:abc", "", "my/catalog",
			"mirror.example.com/my/catalog:v4.21"),
		// multi-segment registry host (e.g. registry.redhat.io/redhat/...):
		// only the first path segment (the host) is stripped, not the whole
		// source repo — this is the exact bug this function fixes.
		Entry("multi-segment source registry", "registry.redhat.io/redhat/redhat-operator-index:v4.21", "", "",
			"mirror.example.com/redhat/redhat-operator-index:v4.21"),
	)
})

var _ = Describe("GenerateCatalogSource", func() {
	catalog := CatalogInfo{
		SourceCatalog: "registry.redhat.io/redhat/redhat-operator-index:v4.21",
		TargetImage:   "mirror.example.com/redhat-operator-index:v4.21",
		DisplayName:   "Red Hat Operators",
	}

	It("generates valid CatalogSource YAML with all fields", func() {
		out, err := GenerateCatalogSource("my-catalog", "openshift-marketplace", catalog, "my-pull-secret")
		Expect(err).NotTo(HaveOccurred())

		var m yamlMap
		Expect(yaml.Unmarshal(out, &m)).To(Succeed())

		Expect(m["apiVersion"]).To(Equal("operators.coreos.com/v1alpha1"))
		Expect(m["kind"]).To(Equal("CatalogSource"))

		meta := m["metadata"].(yamlMap)
		Expect(meta["name"]).To(Equal("my-catalog"))
		Expect(meta["namespace"]).To(Equal("openshift-marketplace"))

		spec := m["spec"].(yamlMap)
		Expect(spec["sourceType"]).To(Equal("grpc"))
		Expect(spec["image"]).To(Equal("mirror.example.com/redhat-operator-index:v4.21"))
		Expect(spec["displayName"]).To(Equal("Red Hat Operators"))
		Expect(spec["publisher"]).To(Equal("oc-mirror-operator"))

		// Verify secrets field is present
		secrets := spec["secrets"].([]interface{})
		Expect(secrets).To(ContainElement("my-pull-secret"))

		// Verify updateStrategy
		updateStrategy := spec["updateStrategy"].(yamlMap)
		registryPoll := updateStrategy["registryPoll"].(yamlMap)
		Expect(registryPoll["interval"]).To(Equal("10m"))
	})

	It("applies per-catalog options and rejects invalid settings", func() {
		configured := catalog
		minutes := int32(30)
		configured.Options = &mirrorv1alpha1.CatalogSourceOptions{PollIntervalMinutes: &minutes, SecurityContextConfig: "restricted"}
		out, err := GenerateCatalogSource("catalog", "marketplace", configured, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(string(out)).To(ContainSubstring("interval: 30m"))
		Expect(string(out)).To(ContainSubstring("securityContextConfig: restricted"))
		Expect(string(out)).To(ContainSubstring(catalog.TargetImage))
		minutes = 0
		_, err = GenerateCatalogSource("catalog", "marketplace", configured, "")
		Expect(err).To(HaveOccurred())
		minutes = 10
		configured.Options.SecurityContextConfig = "invalid"
		_, err = GenerateCatalogSource("catalog", "marketplace", configured, "")
		Expect(err).To(HaveOccurred())
	})

	It("omits secrets field when pullSecretName is empty", func() {
		out, err := GenerateCatalogSource("my-catalog", "openshift-marketplace", catalog, "")
		Expect(err).NotTo(HaveOccurred())

		var m yamlMap
		Expect(yaml.Unmarshal(out, &m)).To(Succeed())
		spec := m["spec"].(yamlMap)
		Expect(spec).NotTo(HaveKey("secrets"))
	})
})

var _ = Describe("GenerateClusterCatalog", func() {
	It("generates valid ClusterCatalog YAML", func() {
		catalog := CatalogInfo{
			SourceCatalog: "registry.redhat.io/redhat/redhat-operator-index:v4.21",
			TargetImage:   "mirror.example.com/redhat-operator-index:v4.21",
			DisplayName:   "Red Hat Operators",
		}

		out, err := GenerateClusterCatalog("my-cluster-catalog", catalog)
		Expect(err).NotTo(HaveOccurred())

		var m yamlMap
		Expect(yaml.Unmarshal(out, &m)).To(Succeed())

		Expect(m["apiVersion"]).To(Equal("olm.operatorframework.io/v1"))
		Expect(m["kind"]).To(Equal("ClusterCatalog"))

		meta := m["metadata"].(yamlMap)
		Expect(meta["name"]).To(Equal("my-cluster-catalog"))

		spec := m["spec"].(yamlMap)
		source := spec["source"].(yamlMap)
		Expect(source["type"]).To(Equal("Image"))
		image := source["image"].(yamlMap)
		Expect(image["ref"]).To(Equal("mirror.example.com/redhat-operator-index:v4.21"))
	})
})

var _ = Describe("GenerateSignatureConfigMaps", func() {
	It("returns a comment for empty signatures", func() {
		out, err := GenerateSignatureConfigMaps(SignatureData{})
		Expect(err).NotTo(HaveOccurred())
		Expect(string(out)).To(Equal("# No release signatures available\n"))
	})

	It("returns a comment for nil signatures", func() {
		out, err := GenerateSignatureConfigMaps(nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(out)).To(Equal("# No release signatures available\n"))
	})

	It("generates a valid ConfigMap for a single signature", func() {
		digest := "sha256:aabbccddee112233445566778899aabbccddee112233445566778899aabbccdd"
		sigData := []byte("fake-signature-data")

		out, err := GenerateSignatureConfigMaps(SignatureData{digest: sigData})
		Expect(err).NotTo(HaveOccurred())

		var m yamlMap
		Expect(yaml.Unmarshal(out, &m)).To(Succeed())

		Expect(m["apiVersion"]).To(Equal("v1"))
		Expect(m["kind"]).To(Equal("ConfigMap"))

		meta := m["metadata"].(yamlMap)
		// Name: sha256-<first 12 hex chars>-1
		Expect(meta["name"]).To(Equal("sha256-aabbccddee11-1"))
		Expect(meta["namespace"]).To(Equal("openshift-config-managed"))

		labels := meta["labels"].(yamlMap)
		Expect(labels).To(HaveKey("release.openshift.io/verification-signatures"))

		// binaryData key: sha256-<full hash>-1
		hashPart := "aabbccddee112233445566778899aabbccddee112233445566778899aabbccdd"
		expectedKey := "sha256-" + hashPart + "-1"
		binaryData := m["binaryData"].(yamlMap)
		Expect(binaryData).To(HaveKey(expectedKey))

		// The value is base64-encoded by YAML marshalling of []byte
		b64Value := binaryData[expectedKey].(string)
		decoded, err := base64.StdEncoding.DecodeString(b64Value)
		Expect(err).NotTo(HaveOccurred())
		Expect(decoded).To(Equal(sigData))
	})

	It("generates multi-document YAML for multiple signatures, sorted by digest", func() {
		sigs := SignatureData{
			"sha256:zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz1": []byte("sig-z"),
			"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa": []byte("sig-a"),
		}
		out, err := GenerateSignatureConfigMaps(sigs)
		Expect(err).NotTo(HaveOccurred())

		// Split on the multi-document separator
		raw := string(out)
		Expect(raw).To(ContainSubstring("---\n"))

		// Parse each document — split on "---\n"
		docs := splitYAMLDocs(raw)
		Expect(docs).To(HaveLen(2))

		var first, second yamlMap
		Expect(yaml.Unmarshal([]byte(docs[0]), &first)).To(Succeed())
		Expect(yaml.Unmarshal([]byte(docs[1]), &second)).To(Succeed())

		// "aaaa..." sorts before "zzzz..."
		Expect(first["metadata"].(yamlMap)["name"]).To(Equal("sha256-aaaaaaaaaaaa-1"))
		Expect(second["metadata"].(yamlMap)["name"]).To(HavePrefix("sha256-zzzzzzzzzzzz"))
	})
})

var _ = Describe("GenerateSignatureConfigMapsBase64", func() {
	It("decodes base64 and delegates to GenerateSignatureConfigMaps", func() {
		sigBytes := []byte("test-signature")
		b64 := base64.StdEncoding.EncodeToString(sigBytes)
		digest := "sha256:aabbccddee112233445566778899aabbccddee112233445566778899aabbccdd"

		out, err := GenerateSignatureConfigMapsBase64(map[string]string{digest: b64})
		Expect(err).NotTo(HaveOccurred())

		var m yamlMap
		Expect(yaml.Unmarshal(out, &m)).To(Succeed())
		Expect(m["kind"]).To(Equal("ConfigMap"))

		hashPart := "aabbccddee112233445566778899aabbccddee112233445566778899aabbccdd"
		expectedKey := "sha256-" + hashPart + "-1"
		binaryData := m["binaryData"].(yamlMap)
		Expect(binaryData).To(HaveKey(expectedKey))

		// Verify the actual signature bytes
		b64Value := binaryData[expectedKey].(string)
		decoded, err := base64.StdEncoding.DecodeString(b64Value)
		Expect(err).NotTo(HaveOccurred())
		Expect(decoded).To(Equal(sigBytes))
	})

	It("returns an error for invalid base64", func() {
		_, err := GenerateSignatureConfigMapsBase64(map[string]string{
			"sha256:abc123": "!!!not-valid-base64!!!",
		})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("failed to decode signature"))
	})

	It("returns empty comment for empty map", func() {
		out, err := GenerateSignatureConfigMapsBase64(map[string]string{})
		Expect(err).NotTo(HaveOccurred())
		Expect(string(out)).To(Equal("# No release signatures available\n"))
	})
})

// splitYAMLDocs splits a multi-document YAML string by "---\n".
// It handles the fact that the join uses "---\n" between docs.
func splitYAMLDocs(raw string) []string {
	parts := make([]string, 0)
	// The generator joins with "---\n", so split on that
	for _, chunk := range splitOn(raw, "---\n") {
		trimmed := trimSpaceAndNewlines(chunk)
		if trimmed != "" {
			parts = append(parts, chunk)
		}
	}
	return parts
}

func splitOn(s, sep string) []string {
	var result []string
	for {
		idx := indexOf(s, sep)
		if idx == -1 {
			result = append(result, s)
			break
		}
		result = append(result, s[:idx])
		s = s[idx+len(sep):]
	}
	return result
}

func indexOf(s, sub string) int {
	for i := 0; i <= len(s)-len(sub); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func trimSpaceAndNewlines(s string) string {
	result := s
	for len(result) > 0 && (result[0] == ' ' || result[0] == '\n' || result[0] == '\r' || result[0] == '\t') {
		result = result[1:]
	}
	for len(result) > 0 && (result[len(result)-1] == ' ' || result[len(result)-1] == '\n' || result[len(result)-1] == '\r' || result[len(result)-1] == '\t') {
		result = result[:len(result)-1]
	}
	return result
}

var _ = Describe("CatalogSlug", func() {
	It("includes tag in slug for tag-based refs", func() {
		Expect(CatalogSlug("registry.redhat.io/redhat/redhat-operator-index:v4.21")).
			To(Equal("redhat-operator-index-v4.21"))
	})

	It("includes tag in slug for single-segment path", func() {
		Expect(CatalogSlug("my-catalog:v1.0")).To(Equal("my-catalog-v1.0"))
	})

	It("omits digest suffix from slug", func() {
		Expect(CatalogSlug("registry.redhat.io/redhat/redhat-operator-index@sha256:abc123")).
			To(Equal("redhat-operator-index"))
	})
})

var _ = Describe("BuildCatalogPackagesResponse", func() {
	It("builds complete response from DeclarativeConfig", func() {
		cfg := &declcfg.DeclarativeConfig{
			Packages: []declcfg.Package{
				{Schema: "olm.package", Name: "operator-a", DefaultChannel: "stable"},
			},
			Channels: []declcfg.Channel{
				{
					Schema:  "olm.channel",
					Name:    "stable",
					Package: "operator-a",
					Entries: []declcfg.ChannelEntry{
						{Name: "operator-a.v1.0.0"},
					},
				},
			},
			Bundles: []declcfg.Bundle{
				{
					Schema: "olm.bundle",
					Name:   "operator-a.v1.0.0",
					Properties: []property.Property{
						{Type: "olm.package", Value: json.RawMessage(`{"packageName":"operator-a","version":"1.0.0"}`)},
					},
				},
			},
		}

		cat := CatalogInfo{SourceCatalog: "registry.redhat.io/redhat/redhat-operator-index:v4.21", TargetImage: "mirror/index"}
		resp := BuildCatalogPackagesResponse(cat, cfg)

		Expect(resp.Catalog).To(Equal("registry.redhat.io/redhat/redhat-operator-index:v4.21"))
		Expect(resp.TargetImage).To(Equal("mirror/index"))
		Expect(resp.Packages).To(HaveLen(1))
		Expect(resp.Packages[0].Name).To(Equal("operator-a"))
		Expect(resp.Packages[0].DefaultChannel).To(Equal("stable"))
		Expect(resp.Packages[0].Channels).To(HaveLen(1))
		Expect(resp.Packages[0].Channels[0].Entries).To(HaveLen(1))
		Expect(resp.Packages[0].Channels[0].Entries[0].Version).To(Equal("1.0.0"))
	})

	It("handles empty DeclarativeConfig", func() {
		cfg := &declcfg.DeclarativeConfig{}
		cat := CatalogInfo{SourceCatalog: "test", TargetImage: "mirror/test"}
		resp := BuildCatalogPackagesResponse(cat, cfg)
		Expect(resp.Packages).To(BeEmpty())
	})

	It("sorts packages alphabetically", func() {
		cfg := &declcfg.DeclarativeConfig{
			Packages: []declcfg.Package{
				{Schema: "olm.package", Name: "z-operator"},
				{Schema: "olm.package", Name: "a-operator"},
			},
		}
		resp := BuildCatalogPackagesResponse(CatalogInfo{}, cfg)
		Expect(resp.Packages).To(HaveLen(2))
		Expect(resp.Packages[0].Name).To(Equal("a-operator"))
		Expect(resp.Packages[1].Name).To(Equal("z-operator"))
	})
})

var _ = Describe("bundleVersion", func() {
	It("extracts version from olm.package property", func() {
		b := declcfg.Bundle{
			Properties: []property.Property{
				{Type: "olm.package", Value: json.RawMessage(`{"packageName":"test","version":"2.3.4"}`)},
			},
		}
		Expect(bundleVersion(b)).To(Equal("2.3.4"))
	})

	It("returns empty when no olm.package property", func() {
		b := declcfg.Bundle{
			Properties: []property.Property{
				{Type: "olm.gvk", Value: json.RawMessage(`{"group":"apps","version":"v1","kind":"Deployment"}`)},
			},
		}
		Expect(bundleVersion(b)).To(BeEmpty())
	})
})

var _ = Describe("channelHeadNames", func() {
	DescribeTable("correctly identifies channel heads",
		func(entries []declcfg.ChannelEntry, expectedHeads []string) {
			ch := declcfg.Channel{Entries: entries}
			heads := channelHeadNames(ch)
			Expect(heads).To(ConsistOf(expectedHeads))
		},
		Entry("single entry with no replaces is the head",
			[]declcfg.ChannelEntry{
				{Name: "op.v1.0.0"},
			},
			[]string{"op.v1.0.0"},
		),
		Entry("linear chain: only latest is head",
			[]declcfg.ChannelEntry{
				{Name: "op.v1.1.0", Replaces: "op.v1.0.0"},
				{Name: "op.v1.0.0"},
			},
			[]string{"op.v1.1.0"},
		),
		Entry("skips are treated as replaced",
			[]declcfg.ChannelEntry{
				{Name: "op.v2.0.0", Skips: []string{"op.v1.0.0", "op.v1.1.0"}},
				{Name: "op.v1.0.0"},
				{Name: "op.v1.1.0"},
			},
			[]string{"op.v2.0.0"},
		),
		Entry("multiple independent heads (branched channel)",
			[]declcfg.ChannelEntry{
				{Name: "op.v1.1.0", Replaces: "op.v1.0.0"},
				{Name: "op.v2.0.0"},
				{Name: "op.v1.0.0"},
			},
			[]string{"op.v1.1.0", "op.v2.0.0"},
		),
		Entry("empty channel returns empty",
			[]declcfg.ChannelEntry{},
			[]string{},
		),
		Entry("all entries replace each other (cycle) falls back to last entry",
			[]declcfg.ChannelEntry{
				{Name: "op.v1.0.0", Replaces: "op.v1.1.0"},
				{Name: "op.v1.1.0", Replaces: "op.v1.0.0"},
			},
			[]string{"op.v1.1.0"},
		),
	)
})

var _ = Describe("BuildUpstreamCatalogPackagesResponse", func() {
	It("includes only head bundles per channel", func() {
		cfg := &declcfg.DeclarativeConfig{
			Packages: []declcfg.Package{
				{Schema: "olm.package", Name: "operator-a", DefaultChannel: "stable"},
			},
			Channels: []declcfg.Channel{
				{
					Schema:  "olm.channel",
					Name:    "stable",
					Package: "operator-a",
					Entries: []declcfg.ChannelEntry{
						{Name: "operator-a.v1.2.0", Replaces: "operator-a.v1.1.0"},
						{Name: "operator-a.v1.1.0", Replaces: "operator-a.v1.0.0"},
						{Name: "operator-a.v1.0.0"},
					},
				},
			},
			Bundles: []declcfg.Bundle{
				{
					Schema: "olm.bundle",
					Name:   "operator-a.v1.2.0",
					Properties: []property.Property{
						{Type: "olm.package", Value: json.RawMessage(`{"packageName":"operator-a","version":"1.2.0"}`)},
					},
				},
			},
		}

		cat := CatalogInfo{SourceCatalog: "registry.redhat.io/redhat/redhat-operator-index:v4.21", TargetImage: "mirror/index"}
		resp := BuildUpstreamCatalogPackagesResponse(cat, cfg)

		Expect(resp.Catalog).To(Equal("registry.redhat.io/redhat/redhat-operator-index:v4.21"))
		Expect(resp.Packages).To(HaveLen(1))
		Expect(resp.Packages[0].Name).To(Equal("operator-a"))
		Expect(resp.Packages[0].DefaultChannel).To(Equal("stable"))
		Expect(resp.Packages[0].Channels).To(HaveLen(1))
		// Only the head (v1.2.0) should be included, not all 3 entries
		Expect(resp.Packages[0].Channels[0].Entries).To(HaveLen(1))
		Expect(resp.Packages[0].Channels[0].Entries[0].Name).To(Equal("operator-a.v1.2.0"))
		Expect(resp.Packages[0].Channels[0].Entries[0].Version).To(Equal("1.2.0"))
	})

	It("handles multiple packages and channels, sorts alphabetically", func() {
		cfg := &declcfg.DeclarativeConfig{
			Packages: []declcfg.Package{
				{Schema: "olm.package", Name: "z-operator", DefaultChannel: "alpha"},
				{Schema: "olm.package", Name: "a-operator", DefaultChannel: "stable"},
			},
			Channels: []declcfg.Channel{
				{
					Schema:  "olm.channel",
					Name:    "stable",
					Package: "a-operator",
					Entries: []declcfg.ChannelEntry{{Name: "a-operator.v1.0.0"}},
				},
				{
					Schema:  "olm.channel",
					Name:    "alpha",
					Package: "z-operator",
					Entries: []declcfg.ChannelEntry{{Name: "z-operator.v2.0.0"}},
				},
			},
		}

		resp := BuildUpstreamCatalogPackagesResponse(CatalogInfo{}, cfg)

		Expect(resp.Packages).To(HaveLen(2))
		Expect(resp.Packages[0].Name).To(Equal("a-operator"))
		Expect(resp.Packages[1].Name).To(Equal("z-operator"))
	})

	It("handles empty DeclarativeConfig", func() {
		resp := BuildUpstreamCatalogPackagesResponse(CatalogInfo{}, &declcfg.DeclarativeConfig{})
		Expect(resp.Packages).To(BeEmpty())
	})

	It("lists bundle names only where they differ from <package>.v<version>", func() {
		bundle := func(name, version string) declcfg.Bundle {
			return declcfg.Bundle{Schema: "olm.bundle", Name: name, Package: "op", Properties: []property.Property{
				{Type: "olm.package", Value: json.RawMessage(`{"packageName":"op","version":"` + version + `"}`)},
			}}
		}
		cfg := &declcfg.DeclarativeConfig{
			Packages: []declcfg.Package{{Schema: "olm.package", Name: "op", DefaultChannel: "stable"}},
			Channels: []declcfg.Channel{{Schema: "olm.channel", Name: "stable", Package: "op", Entries: []declcfg.ChannelEntry{
				{Name: "op.v1.0.0"},
				{Name: "op.1.1.0", Replaces: "op.v1.0.0"},
				{Name: "op-unversioned"},
			}}},
			Bundles: []declcfg.Bundle{bundle("op.v1.0.0", "1.0.0"), bundle("op.1.1.0", "1.1.0")},
		}

		ch := BuildUpstreamCatalogPackagesResponse(CatalogInfo{}, cfg).Packages[0].Channels[0]
		Expect(ch.Versions).To(Equal([]string{"1.0.0", "1.1.0"}))
		Expect(ch.BundleNames).To(Equal(map[string]string{"1.1.0": "op.1.1.0"}))
		Expect(ConventionalBundleName("op", "1.0.0")).To(Equal("op.v1.0.0"))
	})
})

// Ensure json import is used.
var _ = json.Unmarshal
