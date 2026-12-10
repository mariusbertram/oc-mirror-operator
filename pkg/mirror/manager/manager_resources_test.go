package manager

import (
	"context"
	"encoding/json"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/imagestate"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/resources"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var _ = Describe("Manager Global Resources", func() {
	var (
		m      *MirrorManager
		scheme *runtime.Scheme
		ctx    context.Context
	)

	BeforeEach(func() {
		scheme = runtime.NewScheme()
		_ = mirrorv1alpha1.AddToScheme(scheme)
		_ = corev1.AddToScheme(scheme)
		ctx = context.TODO()

		c := fake.NewClientBuilder().WithScheme(scheme).Build()
		cs := k8sfake.NewSimpleClientset()

		m = NewWithClients(c, cs, "test-mt", "default", "test-image:latest", "", scheme)
	})

	It("should generate and save IDMS, ITMS and CatalogSource to ConfigMap", func() {
		mt := &mirrorv1alpha1.MirrorTarget{
			ObjectMeta: metav1.ObjectMeta{Name: "test-mt", Namespace: "default"},
			Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.io"},
		}

		m.imageState["reg.io/mirror/img@sha256:123"] = &imagestate.ImageEntry{
			Source:    "quay.io/img@sha256:123",
			State:     "Mirrored",
			Origin:    imagestate.OriginOperator,
			OriginRef: "quay.io/catalog [pkg1]",
		}

		err := m.saveGlobalResources(ctx, mt, &mirrorv1alpha1.ImageSetList{})
		Expect(err).NotTo(HaveOccurred())

		cm := &corev1.ConfigMap{}
		err = m.Client.Get(ctx, types.NamespacedName{Name: "oc-mirror-test-mt-resources", Namespace: "default"}, cm)
		Expect(err).NotTo(HaveOccurred())

		Expect(cm.Data).To(HaveKey("idms.yaml"))
		Expect(cm.Data).To(HaveKey("itms.yaml"))
		Expect(cm.Data).To(HaveKey("catalogsource-catalog.yaml"))

		Expect(cm.Data["idms.yaml"]).To(ContainSubstring("ImageDigestMirrorSet"))
		Expect(cm.Data["catalogsource-catalog.yaml"]).To(ContainSubstring("CatalogSource"))

		// Regression: the CatalogSource image must NOT embed the source
		// registry hostname ("quay.io") in the target path — only the
		// repository name survives, matching the actual catalog-builder Job
		// push target (resources.CatalogTargetImage).
		Expect(cm.Data["catalogsource-catalog.yaml"]).To(ContainSubstring("image: reg.io/catalog:latest"))
		Expect(cm.Data["catalogsource-catalog.yaml"]).NotTo(ContainSubstring("quay.io"))
	})

	It("uses the ImageSet's Operator.TargetCatalog/TargetTag overrides for the CatalogSource image", func() {
		mt := &mirrorv1alpha1.MirrorTarget{
			ObjectMeta: metav1.ObjectMeta{Name: "test-mt", Namespace: "default"},
			Spec: mirrorv1alpha1.MirrorTargetSpec{
				Registry:  "reg.io",
				ImageSets: []string{"is-1"},
			},
		}
		imageSets := &mirrorv1alpha1.ImageSetList{
			Items: []mirrorv1alpha1.ImageSet{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "is-1", Namespace: "default"},
					Spec: mirrorv1alpha1.ImageSetSpec{
						Mirror: mirrorv1alpha1.Mirror{
							Operators: []mirrorv1alpha1.Operator{
								{
									Catalog:       "registry.redhat.io/redhat/redhat-operator-index:v4.21",
									TargetCatalog: "custom/catalog-path",
									TargetTag:     "custom-tag",
								},
							},
						},
					},
				},
			},
		}

		m.imageState["reg.io/mirror/img@sha256:123"] = &imagestate.ImageEntry{
			Source:    "quay.io/img@sha256:123",
			State:     "Mirrored",
			Origin:    imagestate.OriginOperator,
			OriginRef: "registry.redhat.io/redhat/redhat-operator-index:v4.21 [pkg1]",
		}

		err := m.saveGlobalResources(ctx, mt, imageSets)
		Expect(err).NotTo(HaveOccurred())

		cm := &corev1.ConfigMap{}
		err = m.Client.Get(ctx, types.NamespacedName{Name: "oc-mirror-test-mt-resources", Namespace: "default"}, cm)
		Expect(err).NotTo(HaveOccurred())

		slug := "redhat-operator-index-v4.21"
		Expect(cm.Data).To(HaveKey("catalogsource-" + slug + ".yaml"))
		Expect(cm.Data["catalogsource-"+slug+".yaml"]).To(ContainSubstring("image: reg.io/custom/catalog-path:custom-tag"))
		Expect(cm.Data).To(HaveKey("clustercatalog-" + slug + ".yaml"))
		Expect(cm.Data["clustercatalog-"+slug+".yaml"]).To(ContainSubstring("ref: reg.io/custom/catalog-path:custom-tag"))
	})

	It("generates update-service.yaml with custom registry prefix when graph is built and release repo is unambiguous, and removes it when disabled", func() {
		mt := &mirrorv1alpha1.MirrorTarget{
			ObjectMeta: metav1.ObjectMeta{Name: "test-mt", Namespace: "default"},
			Spec: mirrorv1alpha1.MirrorTargetSpec{
				Registry:  "registry.example.com:5000/corp/mirror/",
				ImageSets: []string{"is-rel"},
			},
		}
		imageSets := &mirrorv1alpha1.ImageSetList{
			Items: []mirrorv1alpha1.ImageSet{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "is-rel", Namespace: "default"},
					Spec: mirrorv1alpha1.ImageSetSpec{
						Mirror: mirrorv1alpha1.Mirror{
							Platform: mirrorv1alpha1.Platform{Graph: true},
						},
					},
				},
			},
		}
		m.catalogDigests = map[string]map[string]string{
			"is-rel": {
				mirrorv1alpha1.GraphImageBuiltAnnotation: "2026-04-01T00:00:00Z",
			},
		}
		m.imageState = imagestate.ImageState{
			"registry.example.com:5000/corp/mirror/openshift/release-images:4.16.20-x86_64": {
				Source: "quay.io/openshift-release-dev/ocp-release@sha256:1111",
				State:  stateMirrored,
				Origin: imagestate.OriginRelease,
			},
			"registry.example.com:5000/corp/mirror/openshift/release:4.16.20-x86_64-etcd": {
				Source: "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:2222",
				State:  stateMirrored,
				Origin: imagestate.OriginRelease,
			},
		}

		Expect(m.saveGlobalResources(ctx, mt, imageSets)).To(Succeed())

		cm := &corev1.ConfigMap{}
		Expect(m.Client.Get(ctx, types.NamespacedName{Name: "oc-mirror-test-mt-resources", Namespace: "default"}, cm)).To(Succeed())
		Expect(cm.Data).To(HaveKey(resources.UpdateServiceResourceKey))
		Expect(cm.Data[resources.UpdateServiceResourceKey]).To(ContainSubstring("apiVersion: updateservice.operator.openshift.io/v1"))
		Expect(cm.Data[resources.UpdateServiceResourceKey]).To(ContainSubstring("kind: UpdateService"))
		Expect(cm.Data[resources.UpdateServiceResourceKey]).To(ContainSubstring("name: update-service-oc-mirror"))
		Expect(cm.Data[resources.UpdateServiceResourceKey]).To(ContainSubstring("graphDataImage: registry.example.com:5000/corp/mirror/openshift/graph-image:latest"))
		Expect(cm.Data[resources.UpdateServiceResourceKey]).To(ContainSubstring("releases: registry.example.com:5000/corp/mirror/openshift/release-images"))
		Expect(cm.Data[resources.UpdateServiceResourceKey]).To(ContainSubstring("replicas: 2"))
		Expect(cm.Annotations).NotTo(HaveKey(resources.UpdateServiceDiagnosticAnnotation))

		var idx struct {
			Resources   []string          `json:"resources"`
			Diagnostics map[string]string `json:"diagnostics"`
		}
		Expect(json.Unmarshal([]byte(cm.Data["index.json"]), &idx)).To(Succeed())
		Expect(idx.Resources).To(ContainElement(resources.UpdateServiceResourceKey))
		Expect(idx.Diagnostics).To(BeEmpty())

		// Disabling graph removes the stale update-service.yaml without recording a diagnostic.
		imageSets.Items[0].Spec.Mirror.Platform.Graph = false
		Expect(m.saveGlobalResources(ctx, mt, imageSets)).To(Succeed())

		cm = &corev1.ConfigMap{}
		Expect(m.Client.Get(ctx, types.NamespacedName{Name: "oc-mirror-test-mt-resources", Namespace: "default"}, cm)).To(Succeed())
		Expect(cm.Data).NotTo(HaveKey(resources.UpdateServiceResourceKey))
		Expect(cm.Annotations).NotTo(HaveKey(resources.UpdateServiceDiagnosticAnnotation))
	})

	It("omits update-service.yaml and records a diagnostic when graph is enabled but not built yet", func() {
		mt := &mirrorv1alpha1.MirrorTarget{
			ObjectMeta: metav1.ObjectMeta{Name: "test-mt", Namespace: "default"},
			Spec: mirrorv1alpha1.MirrorTargetSpec{
				Registry:  "reg.io/mirror",
				ImageSets: []string{"is-rel"},
			},
		}
		imageSets := &mirrorv1alpha1.ImageSetList{
			Items: []mirrorv1alpha1.ImageSet{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "is-rel", Namespace: "default"},
					Spec: mirrorv1alpha1.ImageSetSpec{
						Mirror: mirrorv1alpha1.Mirror{
							Platform: mirrorv1alpha1.Platform{Graph: true},
						},
					},
				},
			},
		}
		m.imageState = imagestate.ImageState{
			"reg.io/mirror/openshift/release-images:4.16.20-x86_64": {
				Source: "quay.io/openshift-release-dev/ocp-release@sha256:1111",
				State:  stateMirrored,
				Origin: imagestate.OriginRelease,
			},
		}

		Expect(m.saveGlobalResources(ctx, mt, imageSets)).To(Succeed())

		cm := &corev1.ConfigMap{}
		Expect(m.Client.Get(ctx, types.NamespacedName{Name: "oc-mirror-test-mt-resources", Namespace: "default"}, cm)).To(Succeed())
		Expect(cm.Data).NotTo(HaveKey(resources.UpdateServiceResourceKey))
		Expect(cm.Annotations[resources.UpdateServiceDiagnosticAnnotation]).To(ContainSubstring("graph-data image has not been built"))
	})

	It("omits update-service.yaml and records a diagnostic when release data is absent or ambiguous", func() {
		mt := &mirrorv1alpha1.MirrorTarget{
			ObjectMeta: metav1.ObjectMeta{Name: "test-mt", Namespace: "default"},
			Spec: mirrorv1alpha1.MirrorTargetSpec{
				Registry:  "reg.io/mirror",
				ImageSets: []string{"is-rel"},
			},
		}
		imageSets := &mirrorv1alpha1.ImageSetList{
			Items: []mirrorv1alpha1.ImageSet{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "is-rel", Namespace: "default"},
					Spec: mirrorv1alpha1.ImageSetSpec{
						Mirror: mirrorv1alpha1.Mirror{
							Platform: mirrorv1alpha1.Platform{Graph: true},
						},
					},
				},
			},
		}
		m.catalogDigests = map[string]map[string]string{
			"is-rel": {
				mirrorv1alpha1.GraphImageBuiltAnnotation: "2026-04-01T00:00:00Z",
			},
		}

		// Absent release payload data (empty state).
		m.imageState = imagestate.ImageState{}
		Expect(m.saveGlobalResources(ctx, mt, imageSets)).To(Succeed())

		cm := &corev1.ConfigMap{}
		Expect(m.Client.Get(ctx, types.NamespacedName{Name: "oc-mirror-test-mt-resources", Namespace: "default"}, cm)).To(Succeed())
		Expect(cm.Data).NotTo(HaveKey(resources.UpdateServiceResourceKey))
		Expect(cm.Annotations[resources.UpdateServiceDiagnosticAnnotation]).To(ContainSubstring("no resolved release payload repository"))

		// Ambiguous release payload repositories.
		m.imageState = imagestate.ImageState{
			"reg.io/prefix-a/openshift/release-images:4.16.20-x86_64": {
				Source: "quay.io/openshift-release-dev/ocp-release@sha256:1111",
				State:  stateMirrored,
				Origin: imagestate.OriginRelease,
			},
			"reg.io/prefix-b/openshift/release-images:4.16.21-x86_64": {
				Source: "quay.io/openshift-release-dev/ocp-release@sha256:2222",
				State:  stateMirrored,
				Origin: imagestate.OriginRelease,
			},
		}
		Expect(m.saveGlobalResources(ctx, mt, imageSets)).To(Succeed())

		cm = &corev1.ConfigMap{}
		Expect(m.Client.Get(ctx, types.NamespacedName{Name: "oc-mirror-test-mt-resources", Namespace: "default"}, cm)).To(Succeed())
		Expect(cm.Data).NotTo(HaveKey(resources.UpdateServiceResourceKey))
		Expect(cm.Annotations[resources.UpdateServiceDiagnosticAnnotation]).To(ContainSubstring("ambiguous release payload repositories"))
		Expect(cm.Annotations[resources.UpdateServiceDiagnosticAnnotation]).To(ContainSubstring("reg.io/prefix-a/openshift/release-images"))
		Expect(cm.Annotations[resources.UpdateServiceDiagnosticAnnotation]).To(ContainSubstring("reg.io/prefix-b/openshift/release-images"))

		var idx struct {
			Resources   []string          `json:"resources"`
			Diagnostics map[string]string `json:"diagnostics"`
		}
		Expect(json.Unmarshal([]byte(cm.Data["index.json"]), &idx)).To(Succeed())
		Expect(idx.Resources).NotTo(ContainElement(resources.UpdateServiceResourceKey))
		Expect(idx.Diagnostics[resources.UpdateServiceResourceKey]).To(ContainSubstring("ambiguous"))
	})
})
