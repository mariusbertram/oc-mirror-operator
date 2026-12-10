package resourceapi_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/gorilla/mux"
	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/imagestate"
	"github.com/mariusbertram/oc-mirror-operator/pkg/resourceapi"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var _ = Describe("ResourceAPI Server", func() {
	var (
		router *mux.Router
		ns     = "test-ns"
		mtName = "test-mt"
	)

	BeforeEach(func() {
		scheme := runtime.NewScheme()
		_ = corev1.AddToScheme(scheme)
		_ = mirrorv1alpha1.AddToScheme(scheme)

		mt := &mirrorv1alpha1.MirrorTarget{
			ObjectMeta: metav1.ObjectMeta{
				Name:      mtName,
				Namespace: ns,
			},
			Spec: mirrorv1alpha1.MirrorTargetSpec{
				Registry:  "registry.example.com/mirror",
				ImageSets: []string{"is-one", "is-two"},
			},
			Status: mirrorv1alpha1.MirrorTargetStatus{
				TotalImages:    100,
				MirroredImages: 80,
				PendingImages:  15,
				FailedImages:   5,
				ImageSetStatuses: []mirrorv1alpha1.ImageSetStatusSummary{
					{Name: "is-one", Found: true, Total: 60, Mirrored: 50, Pending: 8, Failed: 2},
					{Name: "is-two", Found: true, Total: 40, Mirrored: 30, Pending: 7, Failed: 3},
				},
			},
		}

		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("oc-mirror-%s-resources", mtName),
				Namespace: ns,
			},
			Data: map[string]string{
				"idms.yaml":                "kind: ImageDigestMirrorSet\nmetadata:\n  name: test",
				"itms.yaml":                "kind: ImageTagMirrorSet\nmetadata:\n  name: test",
				"catalogsource-test.yaml":  "kind: CatalogSource\nmetadata:\n  name: test",
				"clustercatalog-test.yaml": "kind: ClusterCatalog\nmetadata:\n  name: test",
			},
		}

		packagesCm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("oc-mirror-%s-test-slug-packages", mtName),
				Namespace: ns,
				Labels: map[string]string{
					"oc-mirror.openshift.io/mirrortarget":     mtName,
					"oc-mirror.openshift.io/catalog-packages": "test-slug",
				},
			},
			Data: map[string]string{
				"packages.json": `{"catalog":"test","packages":[]}`,
			},
		}

		sigCM := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("%s-signatures", mtName),
				Namespace: ns,
			},
			BinaryData: map[string][]byte{
				"sha256-aabbccddee112233445566778899aabbccddee112233445566778899aabbccdd": []byte("fake-gpg-signature"),
			},
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mt, cm, packagesCm, sigCM).Build()
		s := resourceapi.NewServerForTest(c, ns)

		router = mux.NewRouter()
		s.RegisterRoutes(router)
	})

	Describe("API endpoints - JSON metadata", func() {
		It("lists all targets", func() {
			req := httptest.NewRequest("GET", "/api/v1/targets", nil)
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)

			Expect(rr.Code).To(Equal(http.StatusOK))

			var targets []resourceapi.TargetSummary
			Expect(json.Unmarshal(rr.Body.Bytes(), &targets)).To(Succeed())
			Expect(targets).To(HaveLen(1))
			Expect(targets[0].Name).To(Equal(mtName))
		})

		It("returns target detail", func() {
			req := httptest.NewRequest("GET", fmt.Sprintf("/api/v1/targets/%s", mtName), nil)
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)

			Expect(rr.Code).To(Equal(http.StatusOK))

			var detail resourceapi.TargetDetail
			Expect(json.Unmarshal(rr.Body.Bytes(), &detail)).To(Succeed())
			Expect(detail.Name).To(Equal(mtName))
			// IDMS + ITMS + CatalogSource-test + ClusterCatalog-test + Packages(test-slug) + Signatures
			Expect(detail.Resources).To(HaveLen(6))
			// Verify UI link format for static resources
			Expect(detail.Resources[0].URL).To(ContainSubstring("/imagesets/latest/"))
		})

		It("returns conditions in target detail", func() {
			req := httptest.NewRequest("GET", fmt.Sprintf("/api/v1/targets/%s", mtName), nil)
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)

			Expect(rr.Code).To(Equal(http.StatusOK))

			var detail resourceapi.TargetDetail
			Expect(json.Unmarshal(rr.Body.Bytes(), &detail)).To(Succeed())
			// MirrorTarget in test has no conditions set — field must be present but empty
			Expect(detail.Conditions).NotTo(BeNil())
		})

		It("returns 404 for nonexistent target", func() {
			req := httptest.NewRequest("GET", "/api/v1/targets/nonexistent", nil)
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)

			Expect(rr.Code).To(Equal(http.StatusNotFound))
		})
	})

	Describe("handleGetMirrorTargetSpec / handlePatchMirrorTargetSpec", func() {
		It("returns the current editable spec fields", func() {
			url := fmt.Sprintf("/api/v1/targets/%s/%s/spec", ns, mtName)
			req := httptest.NewRequest("GET", url, nil)
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusOK))
			Expect(rr.Body.String()).To(ContainSubstring("registry.example.com/mirror"))
		})

		It("returns 404 for a non-existent MirrorTarget on GET", func() {
			url := fmt.Sprintf("/api/v1/targets/%s/ghost-mt/spec", ns)
			req := httptest.NewRequest("GET", url, nil)
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusNotFound))
		})

		It("updates the editable spec fields", func() {
			url := fmt.Sprintf("/api/v1/targets/%s/%s/spec", ns, mtName)
			body := `{"registry":"registry.example.com/mirror2","concurrency":5,"batchSize":20,"pollInterval":"12h"}`
			req := writeRequest("PATCH", url, bytes.NewBufferString(body))
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusNoContent))

			getReq := httptest.NewRequest("GET", url, nil)
			getRR := httptest.NewRecorder()
			router.ServeHTTP(getRR, getReq)
			Expect(getRR.Body.String()).To(ContainSubstring("registry.example.com/mirror2"))
			Expect(getRR.Body.String()).To(ContainSubstring(`"concurrency":5`))
			Expect(getRR.Body.String()).To(ContainSubstring(`"batchSize":20`))
			Expect(getRR.Body.String()).To(ContainSubstring("12h0m0s"))
		})

		It("leaves fields absent from the PATCH body unchanged and resets null fields (#151)", func() {
			url := fmt.Sprintf("/api/v1/targets/%s/%s/spec", ns, mtName)
			get := func() string {
				rr := httptest.NewRecorder()
				router.ServeHTTP(rr, httptest.NewRequest("GET", url, nil))
				return rr.Body.String()
			}
			patchBody := func(body string) {
				rr := httptest.NewRecorder()
				router.ServeHTTP(rr, writeRequest("PATCH", url, bytes.NewBufferString(body)))
				Expect(rr.Code).To(Equal(http.StatusNoContent), rr.Body.String())
			}

			patchBody(`{"registry":"registry.example.com/mirror","concurrency":3,"batchSize":20,"pollInterval":"12h","checkExistInterval":"2h","authSecret":"pull"}`)

			// Only batchSize: everything else must survive.
			patchBody(`{"batchSize":30}`)
			spec := get()
			Expect(spec).To(ContainSubstring(`"batchSize":30`))
			Expect(spec).To(ContainSubstring(`"concurrency":3`))
			Expect(spec).To(ContainSubstring("12h0m0s"))
			Expect(spec).To(ContainSubstring("2h0m0s"))
			Expect(spec).To(ContainSubstring(`"authSecret":"pull"`))
			Expect(spec).To(ContainSubstring("registry.example.com/mirror"))

			// null resets to the default.
			patchBody(`{"concurrency":null,"pollInterval":null,"authSecret":null}`)
			spec = get()
			Expect(spec).NotTo(ContainSubstring(`"concurrency"`))
			Expect(spec).NotTo(ContainSubstring("12h0m0s"))
			Expect(spec).NotTo(ContainSubstring(`"authSecret"`))
			Expect(spec).To(ContainSubstring(`"batchSize":30`))
			Expect(spec).To(ContainSubstring("2h0m0s"))
		})

		It("returns 400 for a PATCH value of the wrong type", func() {
			url := fmt.Sprintf("/api/v1/targets/%s/%s/spec", ns, mtName)
			for _, body := range []string{`{"concurrency":"five"}`, `{"insecure":"yes"}`, `{"registry":null}`, `[]`} {
				rr := httptest.NewRecorder()
				router.ServeHTTP(rr, writeRequest("PATCH", url, bytes.NewBufferString(body)))
				Expect(rr.Code).To(Equal(http.StatusBadRequest), body)
			}
		})

		It("returns 400 when registry is empty on PATCH", func() {
			url := fmt.Sprintf("/api/v1/targets/%s/%s/spec", ns, mtName)
			req := writeRequest("PATCH", url, bytes.NewBufferString(`{"registry":""}`))
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusBadRequest))
		})

		It("returns 400 for an invalid pollInterval on PATCH", func() {
			url := fmt.Sprintf("/api/v1/targets/%s/%s/spec", ns, mtName)
			body := `{"registry":"registry.example.com/mirror","pollInterval":"not-a-duration"}`
			req := writeRequest("PATCH", url, bytes.NewBufferString(body))
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusBadRequest))
		})

		It("returns 404 for a non-existent MirrorTarget on PATCH", func() {
			url := fmt.Sprintf("/api/v1/targets/%s/ghost-mt/spec", ns)
			req := writeRequest("PATCH", url, bytes.NewBufferString(`{"registry":"r"}`))
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusNotFound))
		})
	})

	Describe("API endpoints - raw resources", func() {
		It("serves IDMS", func() {
			url := fmt.Sprintf("/api/v1/targets/%s/imagesets/is-one/idms.yaml", mtName)
			req := httptest.NewRequest("GET", url, nil)
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)

			Expect(rr.Code).To(Equal(http.StatusOK))
			Expect(rr.Body.String()).To(ContainSubstring("kind: ImageDigestMirrorSet"))
			Expect(rr.Header().Get("Content-Type")).To(Equal("text/yaml"))
		})

		It("serves ITMS", func() {
			url := fmt.Sprintf("/api/v1/targets/%s/imagesets/is-one/itms.yaml", mtName)
			req := httptest.NewRequest("GET", url, nil)
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)

			Expect(rr.Code).To(Equal(http.StatusOK))
			Expect(rr.Body.String()).To(ContainSubstring("kind: ImageTagMirrorSet"))
		})

		It("serves CatalogSource", func() {
			url := fmt.Sprintf("/api/v1/targets/%s/imagesets/is-one/catalogs/test/catalogsource.yaml", mtName)
			req := httptest.NewRequest("GET", url, nil)
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)

			Expect(rr.Code).To(Equal(http.StatusOK))
			Expect(rr.Body.String()).To(ContainSubstring("kind: CatalogSource"))
		})

		It("serves ClusterCatalog", func() {
			url := fmt.Sprintf("/api/v1/targets/%s/imagesets/is-one/catalogs/test/clustercatalog.yaml", mtName)
			req := httptest.NewRequest("GET", url, nil)
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)

			Expect(rr.Code).To(Equal(http.StatusOK))
			Expect(rr.Body.String()).To(ContainSubstring("kind: ClusterCatalog"))
		})

		It("serves Catalog Packages", func() {
			// slug is used for CM lookup
			url := fmt.Sprintf("/api/v1/targets/%s/imagesets/any/catalogs/test-slug/packages.json", mtName)
			req := httptest.NewRequest("GET", url, nil)
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)

			Expect(rr.Code).To(Equal(http.StatusOK))
			Expect(rr.Body.String()).To(ContainSubstring(`{"catalog":"test","packages":[]}`))
			Expect(rr.Header().Get("Content-Type")).To(Equal("application/json"))
		})

		It("serves signatures as multi-document ConfigMap YAML", func() {
			url := fmt.Sprintf("/api/v1/targets/%s/signatures.yaml", mtName)
			req := httptest.NewRequest("GET", url, nil)
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)

			Expect(rr.Code).To(Equal(http.StatusOK))
			Expect(rr.Header().Get("Content-Type")).To(Equal("text/yaml"))
			Expect(rr.Body.String()).To(ContainSubstring("kind: ConfigMap"))
			Expect(rr.Body.String()).To(ContainSubstring("release.openshift.io/verification-signatures"))
		})

		It("returns 404 for signatures when target has no signatures CM", func() {
			url := "/api/v1/targets/nonexistent/signatures.yaml"
			req := httptest.NewRequest("GET", url, nil)
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)

			Expect(rr.Code).To(Equal(http.StatusNotFound))
		})

		It("returns 410 Gone for legacy redirects", func() {
			req := httptest.NewRequest("GET", "/resources/test-is/idms.yaml", nil)
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)

			Expect(rr.Code).To(Equal(http.StatusGone))
		})
	})

	Describe("Image Failures API", func() {
		It("returns empty failed and pending images when ImageState ConfigMap does not exist", func() {
			req := httptest.NewRequest("GET", fmt.Sprintf("/api/v1/targets/%s/image-failures", mtName), nil)
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)

			Expect(rr.Code).To(Equal(http.StatusOK))

			var response resourceapi.ImageFailuresResponse
			Expect(json.Unmarshal(rr.Body.Bytes(), &response)).To(Succeed())
			Expect(response.Failed).To(BeEmpty())
			Expect(response.Pending).To(BeEmpty())
		})

		It("returns 404 for nonexistent target", func() {
			req := httptest.NewRequest("GET", "/api/v1/targets/nonexistent/image-failures", nil)
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)

			Expect(rr.Code).To(Equal(http.StatusNotFound))
		})

		It("returns failed and pending images with full details", func() {
			// Create ImageState with mixed states
			scheme := runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)
			_ = mirrorv1alpha1.AddToScheme(scheme)

			// Each ImageSet owns its own state ConfigMap. img2 is shared — it
			// appears in both is-one's and is-two's own state.
			isOneState := imagestate.ImageState{
				"registry.example.com/img1": {
					Source:            "quay.io/source1",
					State:             "Pending",
					LastError:         "",
					RetryCount:        2,
					PermanentlyFailed: false,
					Origin:            imagestate.OriginRelease,
				},
				"registry.example.com/img2": {
					Source:            "quay.io/source2",
					State:             "Failed",
					LastError:         "connection timeout",
					RetryCount:        10,
					PermanentlyFailed: true,
					Origin:            imagestate.OriginOperator,
				},
			}
			isTwoState := imagestate.ImageState{
				"registry.example.com/img2": {
					Source:            "quay.io/source2",
					State:             "Failed",
					LastError:         "connection timeout",
					RetryCount:        10,
					PermanentlyFailed: true,
					Origin:            imagestate.OriginOperator,
				},
				"registry.example.com/img3": {
					Source:            "quay.io/source3",
					State:             "Mirrored",
					RetryCount:        0,
					PermanentlyFailed: false,
				},
			}

			gzipEncode := func(state imagestate.ImageState) []byte {
				var buf bytes.Buffer
				gz := gzip.NewWriter(&buf)
				_ = json.NewEncoder(gz).Encode(state)
				_ = gz.Close()
				return buf.Bytes()
			}

			isOneCM := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: imagestate.ConfigMapName(mtName, "is-one"), Namespace: ns},
				BinaryData: map[string][]byte{"images.json.gz": gzipEncode(isOneState)},
			}
			isTwoCM := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: imagestate.ConfigMapName(mtName, "is-two"), Namespace: ns},
				BinaryData: map[string][]byte{"images.json.gz": gzipEncode(isTwoState)},
			}

			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
				&mirrorv1alpha1.MirrorTarget{
					ObjectMeta: metav1.ObjectMeta{Name: mtName, Namespace: ns},
					Spec: mirrorv1alpha1.MirrorTargetSpec{
						Registry:  "registry.example.com",
						ImageSets: []string{"is-one", "is-two"},
					},
				},
				isOneCM,
				isTwoCM,
			).Build()

			s := resourceapi.NewServerForTest(c, ns)
			router := mux.NewRouter()
			s.RegisterRoutes(router)

			req := httptest.NewRequest("GET", fmt.Sprintf("/api/v1/targets/%s/image-failures", mtName), nil)
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)

			Expect(rr.Code).To(Equal(http.StatusOK))

			var response resourceapi.ImageFailuresResponse
			Expect(json.Unmarshal(rr.Body.Bytes(), &response)).To(Succeed())

			// Should have 1 pending image (img1)
			Expect(response.Pending).To(HaveLen(1))
			Expect(response.Pending[0].Destination).To(Equal("registry.example.com/img1"))
			Expect(response.Pending[0].Source).To(Equal("quay.io/source1"))
			Expect(response.Pending[0].State).To(Equal("Pending"))
			Expect(response.Pending[0].RetryCount).To(Equal(2))
			Expect(response.Pending[0].ImageSet).To(Equal("is-one"))
			Expect(response.Pending[0].PermanentlyFailed).To(BeFalse())

			// Should have 2 failed images (img2 in is-one and is-two)
			Expect(response.Failed).To(HaveLen(2))
			Expect(response.Failed[0].Destination).To(Equal("registry.example.com/img2"))
			Expect(response.Failed[0].Source).To(Equal("quay.io/source2"))
			Expect(response.Failed[0].LastError).To(Equal("connection timeout"))
			Expect(response.Failed[0].RetryCount).To(Equal(10))
			Expect(response.Failed[0].PermanentlyFailed).To(BeTrue())

			// img3 (Mirrored) should not appear
			for _, f := range response.Failed {
				Expect(f.Destination).NotTo(Equal("registry.example.com/img3"))
			}
			for _, p := range response.Pending {
				Expect(p.Destination).NotTo(Equal("registry.example.com/img3"))
			}
		})
	})

	Describe("lookupMirrorTarget", func() {
		var (
			ns     = "lookup-test-ns"
			mtName = "lookup-test-mt"
		)

		It("should find MirrorTarget by name in namespace-bound mode", func() {
			scheme := runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)
			_ = mirrorv1alpha1.AddToScheme(scheme)

			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{
					Name:      mtName,
					Namespace: ns,
				},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry: "registry.example.com/mirror",
				},
			}

			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mt).Build()
			server := resourceapi.NewServerForTest(c, ns)

			ctx := context.Background()
			found, err := server.LookupMirrorTarget(ctx, c, mtName)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).NotTo(BeNil())
			Expect(found.Name).To(Equal(mtName))
			Expect(found.Namespace).To(Equal(ns))
		})

		It("should return error for non-existent MirrorTarget in namespace-bound mode", func() {
			scheme := runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)
			_ = mirrorv1alpha1.AddToScheme(scheme)

			c := fake.NewClientBuilder().WithScheme(scheme).Build()
			server := resourceapi.NewServerForTest(c, ns)

			ctx := context.Background()
			found, err := server.LookupMirrorTarget(ctx, c, "nonexistent")
			Expect(err).To(HaveOccurred())
			Expect(found).NotTo(BeNil()) // LookupMirrorTarget returns empty object on error
		})

		It("should find MirrorTarget by name in cluster-wide mode", func() {
			scheme := runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)
			_ = mirrorv1alpha1.AddToScheme(scheme)

			mt1 := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{
					Name:      mtName,
					Namespace: "ns1",
				},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry: "registry.example.com/mirror",
				},
			}

			mt2 := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "other-target",
					Namespace: "ns2",
				},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry: "registry.example.com/other",
				},
			}

			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mt1, mt2).Build()
			server := resourceapi.NewServerClusterWide(c)

			ctx := context.Background()
			found, err := server.LookupMirrorTarget(ctx, c, mtName)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).NotTo(BeNil())
			Expect(found.Name).To(Equal(mtName))
			Expect(found.Namespace).To(Equal("ns1"))
		})

		It("should return error for non-existent MirrorTarget in cluster-wide mode", func() {
			scheme := runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)
			_ = mirrorv1alpha1.AddToScheme(scheme)

			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{
					Name:      mtName,
					Namespace: "ns1",
				},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry: "registry.example.com/mirror",
				},
			}

			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mt).Build()
			server := resourceapi.NewServerClusterWide(c)

			ctx := context.Background()
			found, err := server.LookupMirrorTarget(ctx, c, "nonexistent")
			Expect(err).To(HaveOccurred())
			Expect(found).To(BeNil())
		})
	})

	Describe("NewServerClusterWide", func() {
		It("should initialize server with cluster-wide namespace", func() {
			scheme := runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)
			_ = mirrorv1alpha1.AddToScheme(scheme)

			c := fake.NewClientBuilder().WithScheme(scheme).Build()
			server := resourceapi.NewServerClusterWide(c)

			Expect(server).NotTo(BeNil())
			// Verify that the server is cluster-wide by checking that it can search across namespaces
			// (We verify this indirectly by testing lookupMirrorTarget with multiple namespaces in next test)
		})

		It("should search across multiple namespaces", func() {
			scheme := runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)
			_ = mirrorv1alpha1.AddToScheme(scheme)

			mt1 := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "target-a",
					Namespace: "namespace-a",
				},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry: "registry.example.com/a",
				},
			}

			mt2 := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "target-b",
					Namespace: "namespace-b",
				},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry: "registry.example.com/b",
				},
			}

			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mt1, mt2).Build()
			server := resourceapi.NewServerClusterWide(c)

			ctx := context.Background()

			By("finding target-a in namespace-a")
			found1, err := server.LookupMirrorTarget(ctx, c, "target-a")
			Expect(err).NotTo(HaveOccurred())
			Expect(found1.Name).To(Equal("target-a"))
			Expect(found1.Namespace).To(Equal("namespace-a"))

			By("finding target-b in namespace-b")
			found2, err := server.LookupMirrorTarget(ctx, c, "target-b")
			Expect(err).NotTo(HaveOccurred())
			Expect(found2.Name).To(Equal("target-b"))
			Expect(found2.Namespace).To(Equal("namespace-b"))
		})
	})

	// ─── serveConfigMapResource missing key ────────────────────────────────────

	Describe("serveConfigMapResource missing key", func() {
		It("returns 404 when ConfigMap exists but key is absent", func() {
			// CM exists but does NOT have "itms.yaml" key
			scheme := runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)
			_ = mirrorv1alpha1.AddToScheme(scheme)

			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "nokey-mt", Namespace: ns},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.example.com"},
			}
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "oc-mirror-nokey-mt-resources",
					Namespace: ns,
				},
				Data: map[string]string{
					"idms.yaml": "kind: ImageDigestMirrorSet",
					// "itms.yaml" intentionally absent
				},
			}

			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mt, cm).Build()
			s := resourceapi.NewServerForTest(c, ns)
			r := mux.NewRouter()
			s.RegisterAPIRoutes(r)

			req := httptest.NewRequest("GET", "/api/v1/targets/nokey-mt/imagesets/any/itms.yaml", nil)
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, req)

			Expect(rr.Code).To(Equal(http.StatusNotFound))
		})
	})

	// ─── handleTargetDetail with no resources CM ────────────────────────────────

	Describe("handleTargetDetail without resources ConfigMap", func() {
		It("returns 200 with empty resources when the resources ConfigMap does not exist", func() {
			scheme := runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)
			_ = mirrorv1alpha1.AddToScheme(scheme)

			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "bare-mt", Namespace: ns},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.example.com"},
			}

			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mt).Build()
			s := resourceapi.NewServerForTest(c, ns)
			r := mux.NewRouter()
			s.RegisterAPIRoutes(r)

			req := httptest.NewRequest("GET", "/api/v1/targets/bare-mt", nil)
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, req)

			Expect(rr.Code).To(Equal(http.StatusOK))
			var detail resourceapi.TargetDetail
			Expect(json.Unmarshal(rr.Body.Bytes(), &detail)).To(Succeed())
			Expect(detail.Resources).To(BeEmpty())
		})
	})

	// ─── clientForRequest with token header ────────────────────────────────────

	Describe("clientForRequest with auth headers", func() {
		It("does not panic when Authorization header is present", func() {
			// When a Bearer token is sent, clientForRequest tries to create a
			// token-scoped client. In a unit-test context (no real cluster) the
			// client may or may not work, but the handler must not panic.
			req := httptest.NewRequest("GET", fmt.Sprintf("/api/v1/targets/%s", mtName), nil)
			req.Header.Set("Authorization", "Bearer some-dummy-token")
			rr := httptest.NewRecorder()
			Expect(func() { router.ServeHTTP(rr, req) }).NotTo(Panic())
			Expect(rr.Code).To(BeNumerically(">=", 200))
		})

		It("does not panic when X-Forwarded-Access-Token header is present", func() {
			req := httptest.NewRequest("GET", fmt.Sprintf("/api/v1/targets/%s", mtName), nil)
			req.Header.Set("X-Forwarded-Access-Token", "forwarded-token-value")
			rr := httptest.NewRecorder()
			Expect(func() { router.ServeHTTP(rr, req) }).NotTo(Panic())
			Expect(rr.Code).To(BeNumerically(">=", 200))
		})
	})

	// ─── resolveNamespace (cluster-wide mode) ──────────────────────────────────

	Describe("resolveNamespace via cluster-wide server", func() {
		It("looks up MirrorTarget namespace in cluster-wide mode", func() {
			scheme := runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)
			_ = mirrorv1alpha1.AddToScheme(scheme)

			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "cw-mt", Namespace: "cw-ns"},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.example.com/mirror"},
			}
			resourcesCM := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "oc-mirror-cw-mt-resources",
					Namespace: "cw-ns",
				},
				Data: map[string]string{"idms.yaml": "kind: ImageDigestMirrorSet"},
			}

			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mt, resourcesCM).Build()
			s := resourceapi.NewServerClusterWide(c)
			r := mux.NewRouter()
			s.RegisterAPIRoutes(r)

			req := httptest.NewRequest("GET", "/api/v1/targets/cw-mt/imagesets/any/idms.yaml", nil)
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, req)

			Expect(rr.Code).To(Equal(http.StatusOK))
		})

		It("returns 404 when MirrorTarget is not found in cluster-wide mode", func() {
			scheme := runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)
			_ = mirrorv1alpha1.AddToScheme(scheme)

			c := fake.NewClientBuilder().WithScheme(scheme).Build()
			s := resourceapi.NewServerClusterWide(c)
			r := mux.NewRouter()
			s.RegisterAPIRoutes(r)

			req := httptest.NewRequest("GET", "/api/v1/targets/nonexistent/imagesets/any/idms.yaml", nil)
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, req)

			Expect(rr.Code).To(Equal(http.StatusNotFound))
		})
	})

	// ─── Upstream Catalog Packages ─────────────────────────────────────────────

	Describe("handleUpstreamCatalogPackages", func() {
		It("serves upstream packages from ConfigMap", func() {
			scheme := runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)
			_ = mirrorv1alpha1.AddToScheme(scheme)

			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: mtName, Namespace: ns},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "registry.example.com/mirror"},
			}
			upstreamCM := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("oc-mirror-%s-my-slug-upstream-packages", mtName),
					Namespace: ns,
				},
				Data: map[string]string{
					"packages.json": `{"catalog":"upstream-catalog","packages":[]}`,
				},
			}

			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mt, upstreamCM).Build()
			s := resourceapi.NewServerForTest(c, ns)
			r := mux.NewRouter()
			s.RegisterAPIRoutes(r)

			req := httptest.NewRequest("GET", fmt.Sprintf("/api/v1/targets/%s/catalogs/my-slug/upstream-packages.json", mtName), nil)
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, req)

			Expect(rr.Code).To(Equal(http.StatusOK))
			Expect(rr.Body.String()).To(ContainSubstring("upstream-catalog"))
		})

		It("returns 404 when upstream packages ConfigMap does not exist", func() {
			req := httptest.NewRequest("GET", fmt.Sprintf("/api/v1/targets/%s/catalogs/nonexistent-slug/upstream-packages.json", mtName), nil)
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusNotFound))
		})
	})

	// ─── Edit handlers ─────────────────────────────────────────────────────────

	Describe("handleGetPackageConstraints", func() {
		It("returns package constraints for an existing catalog slug", func() {
			scheme := runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)
			_ = mirrorv1alpha1.AddToScheme(scheme)

			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{Name: "my-is", Namespace: ns},
				Spec: mirrorv1alpha1.ImageSetSpec{
					Mirror: mirrorv1alpha1.Mirror{
						Operators: []mirrorv1alpha1.Operator{
							{
								// CatalogSlug("registry.redhat.io/redhat/redhat-operator-index:v4.12") == "redhat-operator-index-v4.12"
								Catalog: "registry.redhat.io/redhat/redhat-operator-index:v4.12",
								IncludeConfig: mirrorv1alpha1.IncludeConfig{
									Packages: []mirrorv1alpha1.IncludePackage{
										{Name: "openshift-pipelines-operator-rh", IncludeBundle: mirrorv1alpha1.IncludeBundle{MinVersion: "1.0.0"}},
									},
								},
							},
						},
					},
				},
			}

			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(is).Build()
			s := resourceapi.NewServerForTest(c, ns)
			r := mux.NewRouter()
			s.RegisterAPIRoutes(r)

			url := fmt.Sprintf("/api/v1/imagesets/%s/my-is/catalogs/redhat-operator-index-v4.12/packages", ns)
			req := httptest.NewRequest("GET", url, nil)
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, req)

			Expect(rr.Code).To(Equal(http.StatusOK))
			Expect(rr.Body.String()).To(ContainSubstring("openshift-pipelines-operator-rh"))
		})

		It("returns empty array when catalog slug matches no operator", func() {
			scheme := runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)
			_ = mirrorv1alpha1.AddToScheme(scheme)

			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{Name: "my-is2", Namespace: ns},
			}

			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(is).Build()
			s := resourceapi.NewServerForTest(c, ns)
			r := mux.NewRouter()
			s.RegisterAPIRoutes(r)

			url := fmt.Sprintf("/api/v1/imagesets/%s/my-is2/catalogs/no-match/packages", ns)
			req := httptest.NewRequest("GET", url, nil)
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, req)

			Expect(rr.Code).To(Equal(http.StatusOK))
			Expect(rr.Body.String()).To(ContainSubstring("[]"))
		})

		It("returns 404 for a non-existent ImageSet", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/nonexistent/catalogs/any-slug/packages", ns)
			req := httptest.NewRequest("GET", url, nil)
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusNotFound))
		})
	})

	Describe("handlePatchCatalogPackages", func() {
		var patchRouter http.Handler

		BeforeEach(func() {
			sc := runtime.NewScheme()
			_ = corev1.AddToScheme(sc)
			_ = mirrorv1alpha1.AddToScheme(sc)
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{Name: "patch-is", Namespace: ns},
				Spec: mirrorv1alpha1.ImageSetSpec{
					Mirror: mirrorv1alpha1.Mirror{
						Operators: []mirrorv1alpha1.Operator{
							// CatalogSlug == "redhat-operator-index-v4.12"
							{Catalog: "registry.redhat.io/redhat/redhat-operator-index:v4.12"},
						},
					},
				},
			}
			c := fake.NewClientBuilder().WithScheme(sc).WithObjects(is).Build()
			s := resourceapi.NewServerForTest(c, ns)
			r := mux.NewRouter()
			s.RegisterAPIRoutes(r)
			patchRouter = r
		})

		It("updates package filter with include list format", func() {
			body := `{"include":["pkg-a","pkg-b"],"exclude":[]}`
			url := fmt.Sprintf("/api/v1/imagesets/%s/patch-is/catalogs/redhat-operator-index-v4.12/packages", ns)
			req := writeRequest("PATCH", url, bytes.NewBufferString(body))
			rr := httptest.NewRecorder()
			patchRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusNoContent))
		})

		It("updates package filter with extended packages format", func() {
			body := `{"packages":[{"name":"my-pkg","minVersion":"1.0.0","channels":[{"name":"stable","minVersion":"1.0.0"}]}],"exclude":[]}`
			url := fmt.Sprintf("/api/v1/imagesets/%s/patch-is/catalogs/redhat-operator-index-v4.12/packages", ns)
			req := writeRequest("PATCH", url, bytes.NewBufferString(body))
			rr := httptest.NewRecorder()
			patchRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusNoContent))
		})

		It("returns 400 for invalid JSON body", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/patch-is/catalogs/redhat-operator-index-v4.12/packages", ns)
			req := writeRequest("PATCH", url, bytes.NewBufferString("{invalid json"))
			rr := httptest.NewRecorder()
			patchRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusBadRequest))
		})

		It("returns 404 for a non-existent ImageSet", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/ghost-is/catalogs/any/packages", ns)
			req := writeRequest("PATCH", url, bytes.NewBufferString(`{"exclude":[]}`))
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusNotFound))
		})

		It("returns 404 when catalog slug not found in existing ImageSet", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/patch-is/catalogs/wrong-slug/packages", ns)
			req := writeRequest("PATCH", url, bytes.NewBufferString(`{"exclude":[]}`))
			rr := httptest.NewRecorder()
			patchRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusNotFound))
		})
	})

	Describe("handleGetReleases / handlePatchReleases", func() {
		var releasesRouter http.Handler

		BeforeEach(func() {
			sc := runtime.NewScheme()
			_ = corev1.AddToScheme(sc)
			_ = mirrorv1alpha1.AddToScheme(sc)
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{Name: "releases-is", Namespace: ns},
				Spec: mirrorv1alpha1.ImageSetSpec{
					Mirror: mirrorv1alpha1.Mirror{
						Platform: mirrorv1alpha1.Platform{
							Graph:             true,
							KubeVirtContainer: true,
							Architectures:     []string{"amd64"},
							Channels: []mirrorv1alpha1.ReleaseChannel{
								{Name: "stable-4.14", Type: mirrorv1alpha1.TypeOCP, MinVersion: "4.14.0", MaxVersion: "4.14.10", SkipSignatureVerification: true},
							},
						},
					},
				},
			}
			c := fake.NewClientBuilder().WithScheme(sc).WithObjects(is).Build()
			s := resourceapi.NewServerForTest(c, ns)
			r := mux.NewRouter()
			s.RegisterAPIRoutes(r)
			releasesRouter = r
		})

		It("returns the current platform/release configuration", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/releases-is/releases", ns)
			req := httptest.NewRequest("GET", url, nil)
			rr := httptest.NewRecorder()
			releasesRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusOK))
			Expect(rr.Body.String()).To(ContainSubstring("stable-4.14"))
			Expect(rr.Body.String()).To(ContainSubstring(`"graph":true`))
		})

		It("returns 404 for a non-existent ImageSet on GET", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/ghost-is/releases", ns)
			req := httptest.NewRequest("GET", url, nil)
			rr := httptest.NewRecorder()
			releasesRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusNotFound))
		})

		It("replaces the platform/release configuration", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/releases-is/releases", ns)
			body := `{"graph":false,"architectures":["amd64","arm64"],"channels":[{"name":"fast-4.15","minVersion":"4.15.0"}]}`
			req := writeRequest("PATCH", url, bytes.NewBufferString(body))
			rr := httptest.NewRecorder()
			releasesRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusNoContent))

			getReq := httptest.NewRequest("GET", url, nil)
			getRR := httptest.NewRecorder()
			releasesRouter.ServeHTTP(getRR, getReq)
			Expect(getRR.Body.String()).To(ContainSubstring("fast-4.15"))
			Expect(getRR.Body.String()).To(ContainSubstring("arm64"))
			Expect(getRR.Body.String()).To(ContainSubstring(`"graph":false`))
			Expect(getRR.Body.String()).NotTo(ContainSubstring("stable-4.14"))
		})

		It("defaults an empty channel type to ocp", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/releases-is/releases", ns)
			body := `{"graph":false,"channels":[{"name":"stable-4.16"}]}`
			req := writeRequest("PATCH", url, bytes.NewBufferString(body))
			rr := httptest.NewRecorder()
			releasesRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusNoContent))

			getReq := httptest.NewRequest("GET", url, nil)
			getRR := httptest.NewRecorder()
			releasesRouter.ServeHTTP(getRR, getReq)
			Expect(getRR.Body.String()).To(ContainSubstring(`"type":"ocp"`))
		})

		It("preserves architectures when the patch omits them", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/releases-is/releases", ns)
			body := `{"graph":true,"channels":[]}`
			req := writeRequest("PATCH", url, bytes.NewBufferString(body))
			rr := httptest.NewRecorder()
			releasesRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusNoContent))

			getReq := httptest.NewRequest("GET", url, nil)
			getRR := httptest.NewRecorder()
			releasesRouter.ServeHTTP(getRR, getReq)
			Expect(getRR.Body.String()).To(ContainSubstring("amd64"))
		})

		It("round-trips the release signature and KubeVirt settings and clears architectures explicitly", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/releases-is/releases", ns)
			patch := func(body string) {
				rr := httptest.NewRecorder()
				releasesRouter.ServeHTTP(rr, writeRequest("PATCH", url, bytes.NewBufferString(body)))
				Expect(rr.Code).To(Equal(http.StatusNoContent))
			}
			get := func() string {
				rr := httptest.NewRecorder()
				releasesRouter.ServeHTTP(rr, httptest.NewRequest("GET", url, nil))
				Expect(rr.Code).To(Equal(http.StatusOK))
				return rr.Body.String()
			}
			patch(`{"graph":true,"channels":[{"name":"stable-4.14","minVersion":"4.14.2"}]}`)
			Expect(get()).To(ContainSubstring(`"skipSignatureVerification":true`))
			Expect(get()).To(ContainSubstring(`"kubeVirtContainer":true`))
			patch(`{"graph":true,"kubeVirtContainer":false,"architectures":[],"channels":[{"name":"stable-4.14","skipSignatureVerification":false}]}`)
			Expect(get()).To(ContainSubstring(`"skipSignatureVerification":false`))
			Expect(get()).To(ContainSubstring(`"kubeVirtContainer":false`))
			Expect(get()).NotTo(ContainSubstring(`"amd64"`))
		})

		It("returns 400 for invalid JSON body on PATCH", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/releases-is/releases", ns)
			req := writeRequest("PATCH", url, bytes.NewBufferString("{invalid json"))
			rr := httptest.NewRecorder()
			releasesRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusBadRequest))
		})

		It("returns 404 for a non-existent ImageSet on PATCH", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/ghost-is/releases", ns)
			req := writeRequest("PATCH", url, bytes.NewBufferString(`{"channels":[]}`))
			rr := httptest.NewRecorder()
			releasesRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusNotFound))
		})
	})

	Describe("handleGetHelm / handlePatchHelm", func() {
		var helmRouter http.Handler

		BeforeEach(func() {
			sc := runtime.NewScheme()
			_ = corev1.AddToScheme(sc)
			_ = mirrorv1alpha1.AddToScheme(sc)
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{Name: "helm-is", Namespace: ns},
				Spec: mirrorv1alpha1.ImageSetSpec{
					Mirror: mirrorv1alpha1.Mirror{
						Helm: mirrorv1alpha1.Helm{
							Repositories: []mirrorv1alpha1.Repository{
								{
									Name: "bitnami",
									URL:  "https://charts.bitnami.com/bitnami",
									Charts: []mirrorv1alpha1.Chart{
										{Name: "nginx", Version: "1.2.3"},
									},
								},
							},
						},
					},
				},
			}
			c := fake.NewClientBuilder().WithScheme(sc).WithObjects(is).Build()
			s := resourceapi.NewServerForTest(c, ns)
			r := mux.NewRouter()
			s.RegisterAPIRoutes(r)
			helmRouter = r
		})

		It("returns the current helm repositories", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/helm-is/helm", ns)
			req := httptest.NewRequest("GET", url, nil)
			rr := httptest.NewRecorder()
			helmRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusOK))
			Expect(rr.Body.String()).To(ContainSubstring("bitnami"))
			Expect(rr.Body.String()).To(ContainSubstring("nginx"))
		})

		It("returns 404 for a non-existent ImageSet on GET", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/ghost-is/helm", ns)
			req := httptest.NewRequest("GET", url, nil)
			rr := httptest.NewRecorder()
			helmRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusNotFound))
		})

		It("replaces the helm repositories", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/helm-is/helm", ns)
			body := `{"repositories":[{"name":"newrepo","url":"https://example.com/charts","charts":[{"name":"mychart","version":"2.0.0"}]}]}`
			req := writeRequest("PATCH", url, bytes.NewBufferString(body))
			rr := httptest.NewRecorder()
			helmRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusNoContent))

			getReq := httptest.NewRequest("GET", url, nil)
			getRR := httptest.NewRecorder()
			helmRouter.ServeHTTP(getRR, getReq)
			Expect(getRR.Body.String()).To(ContainSubstring("newrepo"))
			Expect(getRR.Body.String()).To(ContainSubstring("mychart"))
			Expect(getRR.Body.String()).NotTo(ContainSubstring("bitnami"))
		})

		It("round-trips paths on version edits, rejects malformed paths and allows clearing", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/helm-is/helm", ns)
			save := func(version, paths string, status int) {
				body := fmt.Sprintf(`{"repositories":[{"name":"repo","charts":[{"name":"chart","version":%q,"imagePaths":%s}]}]}`, version, paths)
				rr := httptest.NewRecorder()
				helmRouter.ServeHTTP(rr, writeRequest("PATCH", url, bytes.NewBufferString(body)))
				Expect(rr.Code).To(Equal(status))
			}
			load := func() string {
				rr := httptest.NewRecorder()
				helmRouter.ServeHTTP(rr, httptest.NewRequest("GET", url, nil))
				Expect(rr.Code).To(Equal(http.StatusOK))
				return rr.Body.String()
			}
			for _, version := range []string{"1", "2"} {
				save(version, `["{.spec.workers[*].image}"]`, http.StatusNoContent)
				Expect(load()).To(ContainSubstring("{.spec.workers[*].image}"))
			}
			save("3", `["{.spec.workers[}"]`, http.StatusBadRequest)
			Expect(load()).To(ContainSubstring("{.spec.workers[*].image}"))
			save("3", "[]", http.StatusNoContent)
			Expect(load()).NotTo(ContainSubstring("imagePaths"))
		})

		It("allows unchanged legacy brace-less imagePaths on version edits while rejecting new or modified brace-less paths", func() {
			legacyRouter := buildServerRouter(ns, &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{Name: "legacy-helm-is", Namespace: ns},
				Spec: mirrorv1alpha1.ImageSetSpec{
					Mirror: mirrorv1alpha1.Mirror{
						Helm: mirrorv1alpha1.Helm{
							Repositories: []mirrorv1alpha1.Repository{
								{
									Name: "bitnami",
									URL:  "https://charts.bitnami.com/bitnami",
									Charts: []mirrorv1alpha1.Chart{
										{
											Name:       "nginx",
											Version:    "1.0.0",
											ImagePaths: []string{".spec.workers[*].image"},
										},
									},
								},
							},
						},
					},
				},
			})
			url := fmt.Sprintf("/api/v1/imagesets/%s/legacy-helm-is/helm", ns)

			By("allowing a chart version bump when the existing brace-less imagePath is unchanged")
			bumpBody := `{"repositories":[{"name":"bitnami","url":"https://charts.bitnami.com/bitnami","charts":[{"name":"nginx","version":"1.1.0","imagePaths":[".spec.workers[*].image"]}]}]}`
			rr := httptest.NewRecorder()
			legacyRouter.ServeHTTP(rr, writeRequest("PATCH", url, bytes.NewBufferString(bumpBody)))
			Expect(rr.Code).To(Equal(http.StatusNoContent))

			getRR := httptest.NewRecorder()
			legacyRouter.ServeHTTP(getRR, httptest.NewRequest("GET", url, nil))
			Expect(getRR.Code).To(Equal(http.StatusOK))
			Expect(getRR.Body.String()).To(ContainSubstring(`"version":"1.1.0"`))
			Expect(getRR.Body.String()).To(ContainSubstring(`.spec.workers[*].image`))

			By("rejecting a modified brace-less imagePath on the same chart")
			modBody := `{"repositories":[{"name":"bitnami","url":"https://charts.bitnami.com/bitnami","charts":[{"name":"nginx","version":"1.1.0","imagePaths":[".spec.other[*].image"]}]}]}`
			rr = httptest.NewRecorder()
			legacyRouter.ServeHTTP(rr, writeRequest("PATCH", url, bytes.NewBufferString(modBody)))
			Expect(rr.Code).To(Equal(http.StatusBadRequest))
			Expect(rr.Body.String()).To(ContainSubstring("nginx"))
			Expect(rr.Body.String()).To(ContainSubstring(".spec.other[*].image"))

			By("rejecting a newly added brace-less imagePath on another chart")
			addBody := `{"repositories":[{"name":"bitnami","url":"https://charts.bitnami.com/bitnami","charts":[{"name":"nginx","version":"1.1.0","imagePaths":[".spec.workers[*].image"]},{"name":"redis","version":"2.0.0","imagePaths":[".spec.redis.image"]}]}]}`
			rr = httptest.NewRecorder()
			legacyRouter.ServeHTTP(rr, writeRequest("PATCH", url, bytes.NewBufferString(addBody)))
			Expect(rr.Code).To(Equal(http.StatusBadRequest))
			Expect(rr.Body.String()).To(ContainSubstring("redis"))
			Expect(rr.Body.String()).To(ContainSubstring(".spec.redis.image"))

			By("accepting the path once enclosed in braces")
			fixBody := `{"repositories":[{"name":"bitnami","url":"https://charts.bitnami.com/bitnami","charts":[{"name":"nginx","version":"1.1.0","imagePaths":["{.spec.workers[*].image}"]}]}]}`
			rr = httptest.NewRecorder()
			legacyRouter.ServeHTTP(rr, writeRequest("PATCH", url, bytes.NewBufferString(fixBody)))
			Expect(rr.Code).To(Equal(http.StatusNoContent))
		})

		It("returns 400 for invalid JSON body on PATCH", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/helm-is/helm", ns)
			req := writeRequest("PATCH", url, bytes.NewBufferString("{invalid json"))
			rr := httptest.NewRecorder()
			helmRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusBadRequest))
		})

		It("returns 404 for a non-existent ImageSet on PATCH", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/ghost-is/helm", ns)
			req := writeRequest("PATCH", url, bytes.NewBufferString(`{"repositories":[]}`))
			rr := httptest.NewRecorder()
			helmRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusNotFound))
		})
	})

	Describe("handleGetBlockedImages / handlePatchBlockedImages", func() {
		var blockedRouter http.Handler

		BeforeEach(func() {
			sc := runtime.NewScheme()
			_ = corev1.AddToScheme(sc)
			_ = mirrorv1alpha1.AddToScheme(sc)
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{Name: "blocked-is", Namespace: ns},
				Spec: mirrorv1alpha1.ImageSetSpec{
					Mirror: mirrorv1alpha1.Mirror{
						BlockedImages: []mirrorv1alpha1.BlockedImage{
							{Name: "quay.io/foo/bar"},
						},
					},
				},
			}
			c := fake.NewClientBuilder().WithScheme(sc).WithObjects(is).Build()
			s := resourceapi.NewServerForTest(c, ns)
			r := mux.NewRouter()
			s.RegisterAPIRoutes(r)
			blockedRouter = r
		})

		It("returns the current blocked images list", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/blocked-is/blocked-images", ns)
			req := httptest.NewRequest("GET", url, nil)
			rr := httptest.NewRecorder()
			blockedRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusOK))
			Expect(rr.Body.String()).To(ContainSubstring("quay.io/foo/bar"))
		})

		It("returns 404 for a non-existent ImageSet on GET", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/ghost-is/blocked-images", ns)
			req := httptest.NewRequest("GET", url, nil)
			rr := httptest.NewRecorder()
			blockedRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusNotFound))
		})

		It("replaces the blocked images list", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/blocked-is/blocked-images", ns)
			body := `{"blockedImages":["quay.io/new/one","quay.io/new/two"]}`
			req := writeRequest("PATCH", url, bytes.NewBufferString(body))
			rr := httptest.NewRecorder()
			blockedRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusNoContent))

			getReq := httptest.NewRequest("GET", url, nil)
			getRR := httptest.NewRecorder()
			blockedRouter.ServeHTTP(getRR, getReq)
			Expect(getRR.Body.String()).To(ContainSubstring("quay.io/new/one"))
			Expect(getRR.Body.String()).To(ContainSubstring("quay.io/new/two"))
			Expect(getRR.Body.String()).NotTo(ContainSubstring("quay.io/foo/bar"))
		})

		It("returns 400 for invalid JSON body on PATCH", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/blocked-is/blocked-images", ns)
			req := writeRequest("PATCH", url, bytes.NewBufferString("{invalid json"))
			rr := httptest.NewRecorder()
			blockedRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusBadRequest))
		})

		It("returns 404 for a non-existent ImageSet on PATCH", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/ghost-is/blocked-images", ns)
			req := writeRequest("PATCH", url, bytes.NewBufferString(`{"blockedImages":[]}`))
			rr := httptest.NewRecorder()
			blockedRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusNotFound))
		})
	})

	Describe("handleGetAdditionalImages / handlePatchAdditionalImages", func() {
		var additionalRouter http.Handler

		BeforeEach(func() {
			sc := runtime.NewScheme()
			_ = corev1.AddToScheme(sc)
			_ = mirrorv1alpha1.AddToScheme(sc)
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{Name: "additional-is", Namespace: ns},
				Spec: mirrorv1alpha1.ImageSetSpec{
					Mirror: mirrorv1alpha1.Mirror{
						AdditionalImages: []mirrorv1alpha1.AdditionalImage{
							{Name: "quay.io/foo/bar:v1", TargetRepo: "mirrored/bar", TargetTag: "v1"},
						},
					},
				},
			}
			c := fake.NewClientBuilder().WithScheme(sc).WithObjects(is).Build()
			s := resourceapi.NewServerForTest(c, ns)
			r := mux.NewRouter()
			s.RegisterAPIRoutes(r)
			additionalRouter = r
		})

		It("returns the current additional images list", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/additional-is/additional-images", ns)
			req := httptest.NewRequest("GET", url, nil)
			rr := httptest.NewRecorder()
			additionalRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusOK))
			Expect(rr.Body.String()).To(ContainSubstring("quay.io/foo/bar:v1"))
			Expect(rr.Body.String()).To(ContainSubstring("mirrored/bar"))
		})

		It("returns 404 for a non-existent ImageSet on GET", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/ghost-is/additional-images", ns)
			req := httptest.NewRequest("GET", url, nil)
			rr := httptest.NewRecorder()
			additionalRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusNotFound))
		})

		It("replaces the additional images list", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/additional-is/additional-images", ns)
			body := `{"additionalImages":[{"name":"quay.io/new/one:latest"},{"name":"quay.io/new/two","targetTag":"custom"}]}`
			req := writeRequest("PATCH", url, bytes.NewBufferString(body))
			rr := httptest.NewRecorder()
			additionalRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusNoContent))

			getReq := httptest.NewRequest("GET", url, nil)
			getRR := httptest.NewRecorder()
			additionalRouter.ServeHTTP(getRR, getReq)
			Expect(getRR.Body.String()).To(ContainSubstring("quay.io/new/one:latest"))
			Expect(getRR.Body.String()).To(ContainSubstring("quay.io/new/two"))
			Expect(getRR.Body.String()).To(ContainSubstring("custom"))
			Expect(getRR.Body.String()).NotTo(ContainSubstring("quay.io/foo/bar:v1"))
		})

		It("drops entries with an empty name on PATCH", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/additional-is/additional-images", ns)
			body := `{"additionalImages":[{"name":""},{"name":"quay.io/kept:v1"}]}`
			req := writeRequest("PATCH", url, bytes.NewBufferString(body))
			rr := httptest.NewRecorder()
			additionalRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusNoContent))

			getReq := httptest.NewRequest("GET", url, nil)
			getRR := httptest.NewRecorder()
			additionalRouter.ServeHTTP(getRR, getReq)
			Expect(getRR.Body.String()).To(ContainSubstring("quay.io/kept:v1"))
		})

		It("returns 400 for invalid JSON body on PATCH", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/additional-is/additional-images", ns)
			req := writeRequest("PATCH", url, bytes.NewBufferString("{invalid json"))
			rr := httptest.NewRecorder()
			additionalRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusBadRequest))
		})

		It("returns 404 for a non-existent ImageSet on PATCH", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/ghost-is/additional-images", ns)
			req := writeRequest("PATCH", url, bytes.NewBufferString(`{"additionalImages":[]}`))
			rr := httptest.NewRecorder()
			additionalRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusNotFound))
		})
	})

	Describe("handleGetOperators / handlePatchOperators", func() {
		var operatorsRouter http.Handler

		BeforeEach(func() {
			sc := runtime.NewScheme()
			_ = corev1.AddToScheme(sc)
			_ = mirrorv1alpha1.AddToScheme(sc)
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{Name: "operators-is", Namespace: ns},
				Spec: mirrorv1alpha1.ImageSetSpec{
					Mirror: mirrorv1alpha1.Mirror{
						Operators: []mirrorv1alpha1.Operator{
							{
								Catalog:       "registry.redhat.io/redhat/redhat-operator-index:v4.21",
								Full:          false,
								CatalogSource: &mirrorv1alpha1.CatalogSourceOptions{SecurityContextConfig: "restricted"},
								IncludeConfig: mirrorv1alpha1.IncludeConfig{
									Packages: []mirrorv1alpha1.IncludePackage{{Name: "web-terminal"}},
								},
							},
						},
					},
				},
			}
			c := fake.NewClientBuilder().WithScheme(sc).WithObjects(is).Build()
			s := resourceapi.NewServerForTest(c, ns)
			r := mux.NewRouter()
			s.RegisterAPIRoutes(r)
			operatorsRouter = r
		})

		It("returns the current operators list with a packagesConfigured hint", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/operators-is/operators", ns)
			req := httptest.NewRequest("GET", url, nil)
			rr := httptest.NewRecorder()
			operatorsRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusOK))
			Expect(rr.Body.String()).To(ContainSubstring("redhat-operator-index"))
			Expect(rr.Body.String()).To(ContainSubstring(`"packagesConfigured":true`))
		})

		It("returns 404 for a non-existent ImageSet on GET", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/ghost-is/operators", ns)
			req := httptest.NewRequest("GET", url, nil)
			rr := httptest.NewRecorder()
			operatorsRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusNotFound))
		})

		It("adds a new catalog while preserving the existing one's package filters", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/operators-is/operators", ns)
			body := `{"operators":[
				{"catalog":"registry.redhat.io/redhat/redhat-operator-index:v4.21"},
				{"catalog":"registry.redhat.io/redhat/certified-operator-index:v4.21","full":true}
			]}`
			req := writeRequest("PATCH", url, bytes.NewBufferString(body))
			rr := httptest.NewRecorder()
			operatorsRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusNoContent))

			getReq := httptest.NewRequest("GET", url, nil)
			getRR := httptest.NewRecorder()
			operatorsRouter.ServeHTTP(getRR, getReq)
			var resp struct {
				Operators []struct {
					Catalog                 string `json:"catalog"`
					Full                    bool   `json:"full"`
					PackagesConfigured      bool   `json:"packagesConfigured"`
					CatalogSourceConfigured bool   `json:"catalogSourceConfigured"`
				} `json:"operators"`
			}
			Expect(json.Unmarshal(getRR.Body.Bytes(), &resp)).To(Succeed())
			Expect(resp.Operators).To(HaveLen(2))
			Expect(resp.Operators[0].Catalog).To(Equal("registry.redhat.io/redhat/redhat-operator-index:v4.21"))
			Expect(resp.Operators[0].CatalogSourceConfigured).To(BeTrue())
			Expect(resp.Operators[1].CatalogSourceConfigured).To(BeFalse())
			Expect(resp.Operators[0].PackagesConfigured).To(BeTrue(), "existing package filters must survive a PATCH that omits them")
			Expect(resp.Operators[1].Catalog).To(Equal("registry.redhat.io/redhat/certified-operator-index:v4.21"))
			Expect(resp.Operators[1].Full).To(BeTrue())
			Expect(resp.Operators[1].PackagesConfigured).To(BeFalse())
		})

		It("removes a catalog omitted from the PATCH body", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/operators-is/operators", ns)
			req := writeRequest("PATCH", url, bytes.NewBufferString(`{"operators":[]}`))
			rr := httptest.NewRecorder()
			operatorsRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusNoContent))

			getReq := httptest.NewRequest("GET", url, nil)
			getRR := httptest.NewRecorder()
			operatorsRouter.ServeHTTP(getRR, getReq)
			Expect(getRR.Body.String()).To(ContainSubstring(`"operators":[]`))
		})

		It("returns 400 for invalid JSON body on PATCH", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/operators-is/operators", ns)
			req := writeRequest("PATCH", url, bytes.NewBufferString("{invalid json"))
			rr := httptest.NewRecorder()
			operatorsRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusBadRequest))
		})

		It("returns 404 for a non-existent ImageSet on PATCH", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/ghost-is/operators", ns)
			req := writeRequest("PATCH", url, bytes.NewBufferString(`{"operators":[]}`))
			rr := httptest.NewRecorder()
			operatorsRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusNotFound))
		})
	})

	Describe("handleGetImageSetSettings / handlePatchImageSetSettings", func() {
		var settingsRouter http.Handler

		BeforeEach(func() {
			sc := runtime.NewScheme()
			_ = corev1.AddToScheme(sc)
			_ = mirrorv1alpha1.AddToScheme(sc)
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{Name: "settings-is", Namespace: ns},
				Spec: mirrorv1alpha1.ImageSetSpec{
					Mirror: mirrorv1alpha1.Mirror{RequireSignedImages: false},
				},
			}
			c := fake.NewClientBuilder().WithScheme(sc).WithObjects(is).Build()
			s := resourceapi.NewServerForTest(c, ns)
			r := mux.NewRouter()
			s.RegisterAPIRoutes(r)
			settingsRouter = r
		})

		It("returns the current requireSignedImages value", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/settings-is/settings", ns)
			req := httptest.NewRequest("GET", url, nil)
			rr := httptest.NewRecorder()
			settingsRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusOK))
			Expect(rr.Body.String()).To(ContainSubstring(`"requireSignedImages":false`))
		})

		It("returns 404 for a non-existent ImageSet on GET", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/ghost-is/settings", ns)
			req := httptest.NewRequest("GET", url, nil)
			rr := httptest.NewRecorder()
			settingsRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusNotFound))
		})

		It("preserves architecture selection on independent edits and resets it to all", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/settings-is/settings", ns)
			patch := func(body string) {
				rr := httptest.NewRecorder()
				settingsRouter.ServeHTTP(rr, writeRequest("PATCH", url, bytes.NewBufferString(body)))
				Expect(rr.Code).To(Equal(http.StatusNoContent))
			}
			read := func() string {
				rr := httptest.NewRecorder()
				settingsRouter.ServeHTTP(rr, httptest.NewRequest("GET", url, nil))
				return rr.Body.String()
			}
			patch(`{"architectures":["amd64","arm64"],"skipMissingArchitectures":true}`)
			patch(`{"requireSignedImages":true}`)
			Expect(read()).To(MatchJSON(`{"architectures":["amd64","arm64"],"skipMissingArchitectures":true,"requireSignedImages":true}`))
			patch(`{"architectures":[],"skipMissingArchitectures":false}`)
			Expect(read()).To(MatchJSON(`{"skipMissingArchitectures":false,"requireSignedImages":true}`))
		})

		It("updates requireSignedImages", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/settings-is/settings", ns)
			req := writeRequest("PATCH", url, bytes.NewBufferString(`{"requireSignedImages":true}`))
			rr := httptest.NewRecorder()
			settingsRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusNoContent))

			getReq := httptest.NewRequest("GET", url, nil)
			getRR := httptest.NewRecorder()
			settingsRouter.ServeHTTP(getRR, getReq)
			Expect(getRR.Body.String()).To(ContainSubstring(`"requireSignedImages":true`))
		})

		It("returns 404 for a non-existent ImageSet on PATCH", func() {
			url := fmt.Sprintf("/api/v1/imagesets/%s/ghost-is/settings", ns)
			req := writeRequest("PATCH", url, bytes.NewBufferString(`{"requireSignedImages":true}`))
			rr := httptest.NewRecorder()
			settingsRouter.ServeHTTP(rr, req)
			Expect(rr.Code).To(Equal(http.StatusNotFound))
		})
	})

	Describe("write handlers (recollect and delete)", func() {
		var (
			withIsRouter http.Handler
			emptyRouter  http.Handler
		)

		BeforeEach(func() {
			withIsRouter = buildServerRouter(ns,
				&mirrorv1alpha1.ImageSet{ObjectMeta: metav1.ObjectMeta{Name: "my-is", Namespace: ns}},
			)
			emptyRouter = buildServerRouter(ns)
		})

		Context("handleTriggerRecollect", func() {
			It("sets the recollect annotation on an existing ImageSet", func() {
				url := fmt.Sprintf("/api/v1/imagesets/%s/my-is/recollect", ns)
				req := writeRequest("PATCH", url, nil)
				rr := httptest.NewRecorder()
				withIsRouter.ServeHTTP(rr, req)
				Expect(rr.Code).To(Equal(http.StatusNoContent))
			})

			It("returns 404 for a non-existent ImageSet", func() {
				url := fmt.Sprintf("/api/v1/imagesets/%s/ghost-is/recollect", ns)
				req := writeRequest("PATCH", url, nil)
				rr := httptest.NewRecorder()
				emptyRouter.ServeHTTP(rr, req)
				Expect(rr.Code).To(Equal(http.StatusNotFound))
			})
		})

		Context("handleTriggerForceResync", func() {
			It("sets the force-resync annotation on an existing ImageSet", func() {
				url := fmt.Sprintf("/api/v1/imagesets/%s/my-is/force-resync", ns)
				req := writeRequest("PATCH", url, nil)
				rr := httptest.NewRecorder()
				withIsRouter.ServeHTTP(rr, req)
				Expect(rr.Code).To(Equal(http.StatusNoContent))
			})

			It("returns 404 for a non-existent ImageSet", func() {
				url := fmt.Sprintf("/api/v1/imagesets/%s/ghost-is/force-resync", ns)
				req := writeRequest("PATCH", url, nil)
				rr := httptest.NewRecorder()
				emptyRouter.ServeHTTP(rr, req)
				Expect(rr.Code).To(Equal(http.StatusNotFound))
			})
		})

		Context("handleDeleteImageSet", func() {
			It("deletes an existing ImageSet", func() {
				url := fmt.Sprintf("/api/v1/imagesets/%s/my-is", ns)
				req := writeRequest("DELETE", url, nil)
				rr := httptest.NewRecorder()
				withIsRouter.ServeHTTP(rr, req)
				Expect(rr.Code).To(Equal(http.StatusNoContent))
			})

			It("returns 404 when ImageSet does not exist", func() {
				url := fmt.Sprintf("/api/v1/imagesets/%s/nonexistent", ns)
				req := writeRequest("DELETE", url, nil)
				rr := httptest.NewRecorder()
				emptyRouter.ServeHTTP(rr, req)
				Expect(rr.Code).To(Equal(http.StatusNotFound))
			})
		})
	})
})

// buildServerRouter builds a mux.Router backed by a fake client containing the given objects.
func buildServerRouter(namespace string, objs ...client.Object) http.Handler {
	sc := runtime.NewScheme()
	_ = corev1.AddToScheme(sc)
	_ = mirrorv1alpha1.AddToScheme(sc)
	c := fake.NewClientBuilder().WithScheme(sc).WithObjects(objs...).Build()
	// NewServerForTest leaves baseCfg nil, so requests carrying a Bearer
	// token use the fake client instead of building a real client against
	// whatever cluster the developer's/CI's kubeconfig points at — the
	// write handlers then report 500s (or worse, touch a live cluster).
	s := resourceapi.NewServerForTest(c, namespace)
	r := mux.NewRouter()
	s.RegisterAPIRoutes(r)
	return r
}

// writeRequest builds a mutating test request carrying a Bearer token, which
// the API requires for writes (see requireTokenForWrites).
func writeRequest(method, target string, body io.Reader) *http.Request {
	req := httptest.NewRequest(method, target, body)
	req.Header.Set("Authorization", "Bearer test-token")
	return req
}
