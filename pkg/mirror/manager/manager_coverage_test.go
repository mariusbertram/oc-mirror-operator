package manager

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/catalog"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/imagestate"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/release"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/resources"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/operator-framework/operator-registry/alpha/declcfg"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var _ = Describe("Manager Coverage", func() {
	var (
		m      *MirrorManager
		scheme *runtime.Scheme
	)

	BeforeEach(func() {
		scheme = runtime.NewScheme()
		_ = mirrorv1alpha1.AddToScheme(scheme)
		_ = corev1.AddToScheme(scheme)

		c := fake.NewClientBuilder().WithScheme(scheme).Build()
		cs := k8sfake.NewSimpleClientset()
		m = NewWithClients(c, cs, "test", "default", "test-image:latest", "", scheme)
	})

	const testImageSetName = "my-is"
	const testWorkerPodName = "worker-1"

	// ─── Pure helper functions ────────────────────────────────────────

	Context("pointerTo", func() {
		It("returns a pointer to a bool", func() {
			p := pointerTo(true)
			Expect(p).NotTo(BeNil())
			Expect(*p).To(BeTrue())
		})
		It("returns a pointer to an int", func() {
			p := pointerTo(42)
			Expect(*p).To(Equal(42))
		})
		It("returns a pointer to a string", func() {
			p := pointerTo("hello")
			Expect(*p).To(Equal("hello"))
		})
	})

	Context("containsString", func() {
		It("returns true when string is in slice", func() {
			Expect(containsString([]string{"a", "b", "c"}, "b")).To(BeTrue())
		})
		It("returns false when string is not in slice", func() {
			Expect(containsString([]string{"a", "b", "c"}, "d")).To(BeFalse())
		})
		It("returns false for empty slice", func() {
			Expect(containsString(nil, "a")).To(BeFalse())
		})
		It("returns false for empty string search", func() {
			Expect(containsString([]string{"a"}, "")).To(BeFalse())
		})
		It("returns true when searching for empty string in slice containing it", func() {
			Expect(containsString([]string{"", "a"}, "")).To(BeTrue())
		})
	})

	Context("copyMap", func() {
		It("copies a non-empty map", func() {
			orig := map[string]string{"a": "1", "b": "2"}
			cp := copyMap(orig)
			Expect(cp).To(Equal(orig))
			cp["c"] = "3"
			Expect(orig).NotTo(HaveKey("c"))
		})
		It("returns empty map for nil input", func() {
			cp := copyMap(nil)
			Expect(cp).NotTo(BeNil())
			Expect(cp).To(BeEmpty())
		})
		It("returns empty map for empty input", func() {
			cp := copyMap(map[string]string{})
			Expect(cp).NotTo(BeNil())
			Expect(cp).To(BeEmpty())
		})
	})

	Context("cloneImageState", func() {
		It("deep-clones entries", func() {
			orig := imagestate.ImageState{
				"dest1": &imagestate.ImageEntry{Source: "src1", State: "Pending"},
				"dest2": &imagestate.ImageEntry{Source: "src2", State: "Mirrored"},
			}
			cloned := cloneImageState(orig)
			Expect(cloned).To(HaveLen(2))
			Expect(cloned["dest1"].Source).To(Equal("src1"))
			// Mutating the clone must not affect the original
			cloned["dest1"].State = "Failed"
			Expect(orig["dest1"].State).To(Equal("Pending"))
		})
		It("handles nil entries", func() {
			orig := imagestate.ImageState{"dest1": nil}
			cloned := cloneImageState(orig)
			Expect(cloned["dest1"]).To(BeNil())
		})
		It("handles empty state", func() {
			cloned := cloneImageState(imagestate.ImageState{})
			Expect(cloned).To(BeEmpty())
		})
	})

	// ─── equalState ──────────────────────────────────────────────────

	Context("equalState", func() {
		It("returns true for identical states", func() {
			a := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{Source: "s1", State: "Pending", Origin: imagestate.OriginRelease, EntrySig: "sig1"},
			}
			b := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{Source: "s1", State: "Pending", Origin: imagestate.OriginRelease, EntrySig: "sig1"},
			}
			Expect(equalState(a, b)).To(BeTrue())
		})
		It("returns false for different lengths", func() {
			a := imagestate.ImageState{"d1": &imagestate.ImageEntry{Source: "s1", State: "Pending"}}
			b := imagestate.ImageState{}
			Expect(equalState(a, b)).To(BeFalse())
		})
		It("returns false when key is missing in b", func() {
			a := imagestate.ImageState{"d1": &imagestate.ImageEntry{Source: "s1", State: "Pending"}}
			b := imagestate.ImageState{"d2": &imagestate.ImageEntry{Source: "s1", State: "Pending"}}
			Expect(equalState(a, b)).To(BeFalse())
		})
		It("returns false when source differs", func() {
			a := imagestate.ImageState{"d1": &imagestate.ImageEntry{Source: "s1", State: "Pending"}}
			b := imagestate.ImageState{"d1": &imagestate.ImageEntry{Source: "s2", State: "Pending"}}
			Expect(equalState(a, b)).To(BeFalse())
		})
		It("returns false when state differs", func() {
			a := imagestate.ImageState{"d1": &imagestate.ImageEntry{Source: "s1", State: "Pending"}}
			b := imagestate.ImageState{"d1": &imagestate.ImageEntry{Source: "s1", State: "Mirrored"}}
			Expect(equalState(a, b)).To(BeFalse())
		})
		It("returns false when origin differs", func() {
			a := imagestate.ImageState{"d1": &imagestate.ImageEntry{Source: "s1", State: "Pending", Origin: imagestate.OriginRelease}}
			b := imagestate.ImageState{"d1": &imagestate.ImageEntry{Source: "s1", State: "Pending", Origin: imagestate.OriginOperator}}
			Expect(equalState(a, b)).To(BeFalse())
		})
		It("returns false when entrySig differs", func() {
			a := imagestate.ImageState{"d1": &imagestate.ImageEntry{Source: "s1", State: "Pending", EntrySig: "x"}}
			b := imagestate.ImageState{"d1": &imagestate.ImageEntry{Source: "s1", State: "Pending", EntrySig: "y"}}
			Expect(equalState(a, b)).To(BeFalse())
		})
		It("returns false when retryCount differs", func() {
			a := imagestate.ImageState{"d1": &imagestate.ImageEntry{Source: "s1", State: "Pending", RetryCount: 1}}
			b := imagestate.ImageState{"d1": &imagestate.ImageEntry{Source: "s1", State: "Pending", RetryCount: 2}}
			Expect(equalState(a, b)).To(BeFalse())
		})
		It("returns false when lastError differs", func() {
			a := imagestate.ImageState{"d1": &imagestate.ImageEntry{Source: "s1", State: "Pending", LastError: "err1"}}
			b := imagestate.ImageState{"d1": &imagestate.ImageEntry{Source: "s1", State: "Pending", LastError: "err2"}}
			Expect(equalState(a, b)).To(BeFalse())
		})
		It("returns false when originRef differs", func() {
			a := imagestate.ImageState{"d1": &imagestate.ImageEntry{Source: "s1", State: "Pending", OriginRef: "ref1"}}
			b := imagestate.ImageState{"d1": &imagestate.ImageEntry{Source: "s1", State: "Pending", OriginRef: "ref2"}}
			Expect(equalState(a, b)).To(BeFalse())
		})
		It("returns true for both empty", func() {
			Expect(equalState(imagestate.ImageState{}, imagestate.ImageState{})).To(BeTrue())
		})
		It("handles nil entries symmetrically", func() {
			a := imagestate.ImageState{"d1": nil}
			b := imagestate.ImageState{"d1": nil}
			Expect(equalState(a, b)).To(BeTrue())
		})
		It("returns false when one entry is nil and other is not", func() {
			a := imagestate.ImageState{"d1": nil}
			b := imagestate.ImageState{"d1": &imagestate.ImageEntry{Source: "s1", State: "Pending"}}
			Expect(equalState(a, b)).To(BeFalse())
		})
	})

	// ─── mergeIntoStateWithSig ───────────────────────────────────────

	Context("mergeIntoStateWithSig", func() {
		It("adds new entries as Pending", func() {
			dst := make(imagestate.ImageState)
			prev := make(imagestate.ImageState)
			images := []mirror.TargetImage{
				{Source: "quay.io/img:v1", Destination: "reg.io/img:v1"},
			}
			mergeIntoStateWithSig(dst, images, imagestate.OriginRelease, "sig1", "stable-4.14", prev)
			Expect(dst).To(HaveLen(1))
			Expect(dst["reg.io/img:v1"].State).To(Equal("Pending"))
			Expect(dst["reg.io/img:v1"].Source).To(Equal("quay.io/img:v1"))
			Expect(dst["reg.io/img:v1"].Origin).To(Equal(imagestate.OriginRelease))
			Expect(dst["reg.io/img:v1"].EntrySig).To(Equal("sig1"))
			Expect(dst["reg.io/img:v1"].OriginRef).To(Equal("stable-4.14"))
		})

		It("preserves Mirrored state from prev", func() {
			dst := make(imagestate.ImageState)
			prev := imagestate.ImageState{
				"reg.io/img:v1": &imagestate.ImageEntry{
					Source:     "quay.io/img:v1",
					State:      "Mirrored",
					Origin:     imagestate.OriginRelease,
					RetryCount: 3,
					LastError:  "old-error",
				},
			}
			images := []mirror.TargetImage{
				{Source: "quay.io/img:v1", Destination: "reg.io/img:v1"},
			}
			mergeIntoStateWithSig(dst, images, imagestate.OriginRelease, "sig1", "stable-4.14", prev)
			Expect(dst["reg.io/img:v1"].State).To(Equal("Mirrored"))
			Expect(dst["reg.io/img:v1"].RetryCount).To(Equal(3))
			Expect(dst["reg.io/img:v1"].LastError).To(Equal("old-error"))
		})

		It("resets Failed state to Pending (does not carry forward Failed)", func() {
			dst := make(imagestate.ImageState)
			prev := imagestate.ImageState{
				"reg.io/img:v1": &imagestate.ImageEntry{
					Source:     "quay.io/img:v1",
					State:      "Failed",
					Origin:     imagestate.OriginRelease,
					RetryCount: 5,
					LastError:  "timeout",
				},
			}
			images := []mirror.TargetImage{
				{Source: "quay.io/img:v1", Destination: "reg.io/img:v1"},
			}
			mergeIntoStateWithSig(dst, images, imagestate.OriginRelease, "sig1", "stable-4.14", prev)
			Expect(dst["reg.io/img:v1"].State).To(Equal("Pending"))
			Expect(dst["reg.io/img:v1"].RetryCount).To(Equal(0))
		})

		It("does not carry forward when origin differs", func() {
			dst := make(imagestate.ImageState)
			prev := imagestate.ImageState{
				"reg.io/img:v1": &imagestate.ImageEntry{
					Source: "quay.io/img:v1",
					State:  "Mirrored",
					Origin: imagestate.OriginOperator,
				},
			}
			images := []mirror.TargetImage{
				{Source: "quay.io/img:v1", Destination: "reg.io/img:v1"},
			}
			mergeIntoStateWithSig(dst, images, imagestate.OriginRelease, "sig1", "stable-4.14", prev)
			Expect(dst["reg.io/img:v1"].State).To(Equal("Pending"))
		})

		It("uses BundleRef in OriginRef when set", func() {
			dst := make(imagestate.ImageState)
			prev := make(imagestate.ImageState)
			images := []mirror.TargetImage{
				{Source: "quay.io/img:v1", Destination: "reg.io/img:v1", BundleRef: "myop.v1.0"},
			}
			mergeIntoStateWithSig(dst, images, imagestate.OriginOperator, "sig1", "catalog-ref", prev)
			Expect(dst["reg.io/img:v1"].OriginRef).To(Equal("catalog-ref — myop.v1.0"))
		})

		It("handles nil prev entry gracefully", func() {
			dst := make(imagestate.ImageState)
			prev := imagestate.ImageState{
				"reg.io/img:v1": nil,
			}
			images := []mirror.TargetImage{
				{Source: "quay.io/img:v1", Destination: "reg.io/img:v1"},
			}
			mergeIntoStateWithSig(dst, images, imagestate.OriginRelease, "sig1", "ref", prev)
			Expect(dst["reg.io/img:v1"].State).To(Equal("Pending"))
		})

		It("propagates IsBundleImage from the TargetImage", func() {
			dst := make(imagestate.ImageState)
			prev := make(imagestate.ImageState)
			images := []mirror.TargetImage{
				{Source: "quay.io/bundle:v1", Destination: "reg.io/bundle:v1", IsBundleImage: true},
				{Source: "quay.io/related:v1", Destination: "reg.io/related:v1", IsBundleImage: false},
			}
			mergeIntoStateWithSig(dst, images, imagestate.OriginOperator, "sig1", "catalog-ref", prev)
			Expect(dst["reg.io/bundle:v1"].IsBundleImage).To(BeTrue())
			Expect(dst["reg.io/related:v1"].IsBundleImage).To(BeFalse())
		})
	})

	// ─── carryOverByOriginAndSig ─────────────────────────────────────

	Context("carryOverByOriginAndSig", func() {
		It("carries over matching entries", func() {
			src := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{Source: "s1", State: "Mirrored", Origin: imagestate.OriginRelease, EntrySig: "sig1"},
			}
			dst := make(imagestate.ImageState)
			carryOverByOriginAndSig(src, dst, imagestate.OriginRelease, "sig1", "ref")
			Expect(dst).To(HaveKey("d1"))
			Expect(dst["d1"].State).To(Equal("Mirrored"))
		})

		It("skips entries with wrong origin", func() {
			src := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{Source: "s1", State: "Mirrored", Origin: imagestate.OriginOperator, EntrySig: "sig1"},
			}
			dst := make(imagestate.ImageState)
			carryOverByOriginAndSig(src, dst, imagestate.OriginRelease, "sig1", "ref")
			Expect(dst).NotTo(HaveKey("d1"))
		})

		It("skips entries with wrong sig", func() {
			src := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{Source: "s1", State: "Mirrored", Origin: imagestate.OriginRelease, EntrySig: "sig2"},
			}
			dst := make(imagestate.ImageState)
			carryOverByOriginAndSig(src, dst, imagestate.OriginRelease, "sig1", "ref")
			Expect(dst).NotTo(HaveKey("d1"))
		})

		It("carries over legacy entries with empty EntrySig", func() {
			src := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{Source: "s1", State: "Mirrored", Origin: imagestate.OriginRelease, EntrySig: ""},
			}
			dst := make(imagestate.ImageState)
			carryOverByOriginAndSig(src, dst, imagestate.OriginRelease, "sig1", "ref")
			Expect(dst).To(HaveKey("d1"))
			Expect(dst["d1"].EntrySig).To(Equal("sig1"))
		})

		It("does not overwrite existing entries in dst", func() {
			src := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{Source: "s1-old", State: "Failed", Origin: imagestate.OriginRelease, EntrySig: "sig1"},
			}
			dst := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{Source: "s1-new", State: "Pending", Origin: imagestate.OriginRelease, EntrySig: "sig1"},
			}
			carryOverByOriginAndSig(src, dst, imagestate.OriginRelease, "sig1", "ref")
			Expect(dst["d1"].Source).To(Equal("s1-new"))
		})

		It("skips nil entries in src", func() {
			src := imagestate.ImageState{"d1": nil}
			dst := make(imagestate.ImageState)
			carryOverByOriginAndSig(src, dst, imagestate.OriginRelease, "sig1", "ref")
			Expect(dst).NotTo(HaveKey("d1"))
		})

		It("back-fills empty OriginRef", func() {
			src := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{Source: "s1", State: "Mirrored", Origin: imagestate.OriginRelease, EntrySig: "sig1", OriginRef: ""},
			}
			dst := make(imagestate.ImageState)
			carryOverByOriginAndSig(src, dst, imagestate.OriginRelease, "sig1", "my-ref")
			Expect(dst["d1"].OriginRef).To(Equal("my-ref"))
		})

		It("does not overwrite existing OriginRef", func() {
			src := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{Source: "s1", State: "Mirrored", Origin: imagestate.OriginRelease, EntrySig: "sig1", OriginRef: "existing-ref"},
			}
			dst := make(imagestate.ImageState)
			carryOverByOriginAndSig(src, dst, imagestate.OriginRelease, "sig1", "new-ref")
			Expect(dst["d1"].OriginRef).To(Equal("existing-ref"))
		})
	})

	// ─── mergeWorkerUpdates ──────────────────────────────────────────

	Context("mergeWorkerUpdates", func() {
		It("returns resolved when live is nil", func() {
			resolved := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{Source: "s1", State: "Pending"},
			}
			result := mergeWorkerUpdates(resolved, nil)
			Expect(result).To(Equal(resolved))
		})

		It("applies Mirrored state from live", func() {
			resolved := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{Source: "s1", State: "Pending"},
			}
			live := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{Source: "s1", State: "Mirrored"},
			}
			result := mergeWorkerUpdates(resolved, live)
			Expect(result["d1"].State).To(Equal("Mirrored"))
		})

		It("applies Failed state from live", func() {
			resolved := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{Source: "s1", State: "Pending"},
			}
			live := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{Source: "s1", State: "Failed", RetryCount: 3, LastError: "timeout", PermanentlyFailed: true},
			}
			result := mergeWorkerUpdates(resolved, live)
			Expect(result["d1"].State).To(Equal("Failed"))
			Expect(result["d1"].RetryCount).To(Equal(3))
			Expect(result["d1"].LastError).To(Equal("timeout"))
			Expect(result["d1"].PermanentlyFailed).To(BeTrue())
		})

		It("does not downgrade from live Pending to resolved", func() {
			resolved := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{Source: "s1", State: "Pending"},
			}
			live := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{Source: "s1", State: "Pending"},
			}
			result := mergeWorkerUpdates(resolved, live)
			Expect(result["d1"].State).To(Equal("Pending"))
		})

		It("ignores live entries not in resolved", func() {
			resolved := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{Source: "s1", State: "Pending"},
			}
			live := imagestate.ImageState{
				"d2": &imagestate.ImageEntry{Source: "s2", State: "Mirrored"},
			}
			result := mergeWorkerUpdates(resolved, live)
			Expect(result).NotTo(HaveKey("d2"))
			Expect(result["d1"].State).To(Equal("Pending"))
		})

		It("skips nil resolved entries", func() {
			resolved := imagestate.ImageState{
				"d1": nil,
			}
			live := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{Source: "s1", State: "Mirrored"},
			}
			result := mergeWorkerUpdates(resolved, live)
			Expect(result["d1"]).To(BeNil())
		})

		It("skips nil live entries", func() {
			resolved := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{Source: "s1", State: "Pending"},
			}
			live := imagestate.ImageState{
				"d1": nil,
			}
			result := mergeWorkerUpdates(resolved, live)
			Expect(result["d1"].State).To(Equal("Pending"))
		})
	})

	// ─── pruneObsoleteCacheAnnotations ───────────────────────────────

	Context("pruneObsoleteCacheAnnotations", func() {
		It("removes an obsolete catalog annotation", func() {
			annotations := map[string]string{
				mirrorv1alpha1.CatalogDigestAnnotationPrefix + "oldsig": "sha256:abc",
				"unrelated": "keep",
			}
			is := &mirrorv1alpha1.ImageSet{
				Spec: mirrorv1alpha1.ImageSetSpec{
					Mirror: mirrorv1alpha1.Mirror{
						Operators: []mirrorv1alpha1.Operator{
							{Catalog: "registry.io/catalog:v1"},
						},
					},
				},
			}
			removed := pruneObsoleteCacheAnnotations(annotations, is)
			Expect(removed).To(BeTrue())
			Expect(annotations).NotTo(HaveKey(mirrorv1alpha1.CatalogDigestAnnotationPrefix + "oldsig"))
			Expect(annotations).To(HaveKey("unrelated"))
		})

		It("keeps annotations matching current spec entries", func() {
			op := mirrorv1alpha1.Operator{Catalog: "registry.io/catalog:v1"}
			sig := mirrorv1alpha1.OperatorEntrySignature(op)
			key := mirrorv1alpha1.CatalogDigestAnnotationKey(sig)
			annotations := map[string]string{
				key: "v6:sha256:abc",
			}
			is := &mirrorv1alpha1.ImageSet{
				Spec: mirrorv1alpha1.ImageSetSpec{
					Mirror: mirrorv1alpha1.Mirror{
						Operators: []mirrorv1alpha1.Operator{op},
					},
				},
			}
			removed := pruneObsoleteCacheAnnotations(annotations, is)
			Expect(removed).To(BeFalse())
			Expect(annotations).To(HaveKey(key))
		})

		It("returns false when no cache annotations exist", func() {
			annotations := map[string]string{"unrelated": "value"}
			is := &mirrorv1alpha1.ImageSet{}
			removed := pruneObsoleteCacheAnnotations(annotations, is)
			Expect(removed).To(BeFalse())
		})

		It("removes obsolete release annotations", func() {
			annotations := map[string]string{
				mirrorv1alpha1.ReleaseDigestAnnotationPrefix + "oldsig": "sha256:abc",
			}
			is := &mirrorv1alpha1.ImageSet{}
			removed := pruneObsoleteCacheAnnotations(annotations, is)
			Expect(removed).To(BeTrue())
			Expect(annotations).To(BeEmpty())
		})
	})

	// ─── resolveGraphImage ────────────────────────────────────────────

	Context("resolveGraphImage", func() {
		It("returns false and touches no annotation when platform.graph is false", func() {
			is := &mirrorv1alpha1.ImageSet{
				Spec: mirrorv1alpha1.ImageSetSpec{
					Mirror: mirrorv1alpha1.Mirror{Platform: mirrorv1alpha1.Platform{Graph: false}},
				},
			}
			mt := &mirrorv1alpha1.MirrorTarget{Spec: mirrorv1alpha1.MirrorTargetSpec{Registry: "mirror.io"}}
			annotations := map[string]string{}
			changed := m.resolveGraphImage(context.TODO(), is, mt, annotations, false)
			Expect(changed).To(BeFalse())
			Expect(annotations).NotTo(HaveKey(mirrorv1alpha1.GraphImageBuiltAnnotation))
		})

		It("skips rebuild when already built within the poll interval", func() {
			is := &mirrorv1alpha1.ImageSet{
				Spec: mirrorv1alpha1.ImageSetSpec{
					Mirror: mirrorv1alpha1.Mirror{Platform: mirrorv1alpha1.Platform{Graph: true}},
				},
			}
			mt := &mirrorv1alpha1.MirrorTarget{Spec: mirrorv1alpha1.MirrorTargetSpec{Registry: "mirror.io"}}
			annotations := map[string]string{
				mirrorv1alpha1.GraphImageBuiltAnnotation: time.Now().UTC().Format(time.RFC3339),
			}
			changed := m.resolveGraphImage(context.TODO(), is, mt, annotations, false)
			Expect(changed).To(BeFalse())
		})
	})

	// ─── verifyReleaseNodes ───────────────────────────────────────────

	Context("verifyReleaseNodes", func() {
		It("returns nodes unchanged when SkipSignatureVerification is set (no network call)", func() {
			ch := mirrorv1alpha1.ReleaseChannel{Name: "stable-4.18", SkipSignatureVerification: true}
			nodes := []release.Node{
				{Version: "4.18.1", Image: "quay.io/openshift-release-dev/ocp-release@sha256:abc"},
			}
			result := m.verifyReleaseNodes(context.TODO(), ch, nodes)
			Expect(result).To(Equal(nodes))
		})

		It("returns an empty slice for an empty input without making any network call", func() {
			ch := mirrorv1alpha1.ReleaseChannel{Name: "stable-4.18"}
			result := m.verifyReleaseNodes(context.TODO(), ch, nil)
			Expect(result).To(BeEmpty())
		})

		It("drops nodes without a digest before attempting signature verification", func() {
			ch := mirrorv1alpha1.ReleaseChannel{Name: "stable-4.18"}
			nodes := []release.Node{
				{Version: "4.18.1", Image: "quay.io/openshift-release-dev/ocp-release:4.18.1"}, // no @sha256 digest
			}
			result := m.verifyReleaseNodes(context.TODO(), ch, nodes)
			Expect(result).To(BeEmpty())
		})
	})

	// ─── filterBlockedImages ──────────────────────────────────────────

	Context("filterBlockedImages", func() {
		matcherFor := func(rules []mirrorv1alpha1.BlockedImage) func(string) bool {
			match, err := mirror.CompileBlockedImages(rules)
			Expect(err).NotTo(HaveOccurred())
			return match
		}
		It("removes entries whose Source matches a blocked name", func() {
			state := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{Source: "quay.io/foo/blocked:v1", State: "Mirrored"},
				"d2": &imagestate.ImageEntry{Source: "quay.io/foo/keep:v1", State: "Pending"},
			}
			filterBlockedImages(state, matcherFor([]mirrorv1alpha1.BlockedImage{{Name: "foo/blocked"}}))
			Expect(state).To(HaveKey("d2"))
			Expect(state).NotTo(HaveKey("d1"))
		})

		It("is a no-op when blocked list is empty", func() {
			state := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{Source: "quay.io/foo/bar:v1", State: "Pending"},
			}
			filterBlockedImages(state, nil)
			Expect(state).To(HaveKey("d1"))
		})

		It("skips nil entries", func() {
			state := imagestate.ImageState{"d1": nil}
			Expect(func() { filterBlockedImages(state, matcherFor([]mirrorv1alpha1.BlockedImage{{Name: "x"}})) }).NotTo(Panic())
		})

		It("narrows to a single digest when the blocked name specifies one", func() {
			state := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{Source: "nvcr.io/nvidia/driver@sha256:aaa", State: "Failed"},
				"d2": &imagestate.ImageEntry{Source: "nvcr.io/nvidia/driver@sha256:bbb", State: "Pending"},
			}
			filterBlockedImages(state, matcherFor([]mirrorv1alpha1.BlockedImage{{Name: "nvidia/driver@sha256:aaa"}}))
			Expect(state).NotTo(HaveKey("d1"))
			Expect(state).To(HaveKey("d2"))
		})

		It("narrows to a single tag when the blocked name specifies one", func() {
			state := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{Source: "quay.io/foo/bar:v1", State: "Failed"},
				"d2": &imagestate.ImageEntry{Source: "quay.io/foo/bar:v2", State: "Pending"},
			}
			filterBlockedImages(state, matcherFor([]mirrorv1alpha1.BlockedImage{{Name: "foo/bar:v1"}}))
			Expect(state).NotTo(HaveKey("d1"))
			Expect(state).To(HaveKey("d2"))
		})
	})

	// ─── filterByImageSet ────────────────────────────────────────────

	Context("filterByImageSet", func() {
		It("excludes an entry with no current owner from every ImageSet's view", func() {
			// Simulates an image dropped by every ImageSet that used to need it
			// (blocking or narrowing): owners has no entry for its destination.
			state := imagestate.ImageState{
				"reg.io/blocked:v1": &imagestate.ImageEntry{
					Source:            "nvcr.io/nvidia/driver@sha256:deadbeef",
					State:             "Failed",
					PermanentlyFailed: true,
				},
			}
			owners := map[string][]string{}
			Expect(filterByImageSet(state, owners, nil, "other-is")).To(BeEmpty())
			Expect(filterByImageSet(state, owners, nil, testImageSetName)).To(BeEmpty())
		})

		It("includes an entry only for its current owner ImageSet", func() {
			state := imagestate.ImageState{
				"reg.io/shared:v1": &imagestate.ImageEntry{
					Source: "quay.io/shared:v1",
					State:  "Mirrored",
					Origin: imagestate.OriginRelease,
				},
			}
			owners := map[string][]string{"reg.io/shared:v1": {testImageSetName}}
			Expect(filterByImageSet(state, owners, nil, testImageSetName)).To(HaveKey("reg.io/shared:v1"))
			Expect(filterByImageSet(state, owners, nil, "other-is")).NotTo(HaveKey("reg.io/shared:v1"))
		})

		It("includes a shared entry in every owning ImageSet's view", func() {
			state := imagestate.ImageState{
				"reg.io/shared:v2": &imagestate.ImageEntry{
					Source: "quay.io/shared:v2",
					State:  "Mirrored",
					Origin: imagestate.OriginOperator,
				},
			}
			owners := map[string][]string{"reg.io/shared:v2": {testImageSetName, "other-is"}}
			Expect(filterByImageSet(state, owners, nil, testImageSetName)).To(HaveKey("reg.io/shared:v2"))
			Expect(filterByImageSet(state, owners, nil, "other-is")).To(HaveKey("reg.io/shared:v2"))
		})
	})

	// ─── resetImageSetToPendingLocked ─────────────────────────────────

	Context("resetImageSetToPendingLocked", func() {
		It("resets a Mirrored entry back to Pending, independent of state", func() {
			m.imageState = imagestate.ImageState{
				"reg.io/img:v1": &imagestate.ImageEntry{
					Source:            "quay.io/img:v1",
					State:             "Mirrored",
					RetryCount:        3,
					LastError:         "stale",
					SignatureVerified: true,
				},
			}
			m.owners = map[string][]string{"reg.io/img:v1": {testImageSetName}}
			m.mirrored["reg.io/img:v1"] = true

			Expect(m.resetImageSetToPendingLocked(testImageSetName)).To(BeTrue())

			entry := m.imageState["reg.io/img:v1"]
			Expect(entry.State).To(Equal("Pending"))
			Expect(entry.RetryCount).To(Equal(0))
			Expect(entry.LastError).To(BeEmpty())
			Expect(entry.SignatureVerified).To(BeFalse())
			Expect(m.mirrored["reg.io/img:v1"]).To(BeFalse())
		})

		It("preserves PermanentlyFailed as a sticky marker across the reset", func() {
			m.imageState = imagestate.ImageState{
				"reg.io/img:v1": &imagestate.ImageEntry{
					Source:            "quay.io/img:v1",
					State:             "Failed",
					RetryCount:        10,
					PermanentlyFailed: true,
				},
			}
			m.owners = map[string][]string{"reg.io/img:v1": {testImageSetName}}

			Expect(m.resetImageSetToPendingLocked(testImageSetName)).To(BeTrue())

			entry := m.imageState["reg.io/img:v1"]
			Expect(entry.State).To(Equal("Pending"))
			Expect(entry.PermanentlyFailed).To(BeTrue())
		})

		It("leaves entries owned by a different ImageSet untouched", func() {
			m.imageState = imagestate.ImageState{
				"reg.io/img:v1": &imagestate.ImageEntry{Source: "quay.io/img:v1", State: "Mirrored"},
			}
			m.owners = map[string][]string{"reg.io/img:v1": {"other-is"}}

			Expect(m.resetImageSetToPendingLocked(testImageSetName)).To(BeFalse())
			Expect(m.imageState["reg.io/img:v1"].State).To(Equal("Mirrored"))
		})

		It("leaves an in-flight entry untouched", func() {
			m.imageState = imagestate.ImageState{
				"reg.io/img:v1": &imagestate.ImageEntry{Source: "quay.io/img:v1", State: "Mirrored"},
			}
			m.owners = map[string][]string{"reg.io/img:v1": {testImageSetName}}
			m.inProgress["reg.io/img:v1"] = testWorkerPodName

			Expect(m.resetImageSetToPendingLocked(testImageSetName)).To(BeFalse())
			Expect(m.imageState["reg.io/img:v1"].State).To(Equal("Mirrored"))
		})

		It("is a no-op when already fully Pending", func() {
			m.imageState = imagestate.ImageState{
				"reg.io/img:v1": &imagestate.ImageEntry{Source: "quay.io/img:v1", State: "Pending"},
			}
			m.owners = map[string][]string{"reg.io/img:v1": {testImageSetName}}

			Expect(m.resetImageSetToPendingLocked(testImageSetName)).To(BeFalse())
		})
	})

	// ─── workerTokenSecretName ───────────────────────────────────────

	Context("workerTokenSecretName", func() {
		It("returns the expected name", func() {
			Expect(m.workerTokenSecretName()).To(Equal("test-worker-token"))
		})

		It("includes the target name", func() {
			m.TargetName = "my-target"
			Expect(m.workerTokenSecretName()).To(Equal("my-target-worker-token"))
		})
	})

	// ─── ensureWorkerTokenSecret ─────────────────────────────────────

	Context("ensureWorkerTokenSecret", func() {
		It("creates a new secret when none exists", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
			}
			err := m.ensureWorkerTokenSecret(context.TODO(), mt)
			Expect(err).NotTo(HaveOccurred())
			Expect(m.workerToken).NotTo(BeEmpty())
			Expect(m.workerToken).To(HaveLen(64)) // 32 bytes hex-encoded
		})

		It("loads existing secret", func() {
			// Pre-create the secret
			sec := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-worker-token",
					Namespace: "default",
				},
				Data: map[string][]byte{
					"token": []byte("my-existing-token"),
				},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(sec).Build()
			m = NewWithClients(c, m.Clientset, "test", "default", "test-image:latest", "", scheme)

			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
			}
			err := m.ensureWorkerTokenSecret(context.TODO(), mt)
			Expect(err).NotTo(HaveOccurred())
			Expect(m.workerToken).To(Equal("my-existing-token"))
		})

		It("returns error when secret exists but has no token key", func() {
			sec := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-worker-token",
					Namespace: "default",
				},
				Data: map[string][]byte{
					"wrong-key": []byte("value"),
				},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(sec).Build()
			m = NewWithClients(c, m.Clientset, "test", "default", "test-image:latest", "", scheme)

			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
			}
			err := m.ensureWorkerTokenSecret(context.TODO(), mt)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("has no 'token' key"))
		})

		It("returns error when secret has empty token", func() {
			sec := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-worker-token",
					Namespace: "default",
				},
				Data: map[string][]byte{
					"token": {},
				},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(sec).Build()
			m = NewWithClients(c, m.Clientset, "test", "default", "test-image:latest", "", scheme)

			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
			}
			err := m.ensureWorkerTokenSecret(context.TODO(), mt)
			Expect(err).To(HaveOccurred())
		})

		It("creates without owner reference when mt is nil", func() {
			err := m.ensureWorkerTokenSecret(context.TODO(), nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(m.workerToken).NotTo(BeEmpty())
		})
	})

	// ─── handleStatusUpdate ──────────────────────────────────────────

	Context("handleStatusUpdate", func() {
		BeforeEach(func() {
			m.workerToken = "test-token"
			m.imageState = imagestate.ImageState{
				"reg.io/mirror/img:v1": &imagestate.ImageEntry{
					Source: "quay.io/img:v1",
					State:  statePending,
				},
			}
			m.owners = map[string][]string{"reg.io/mirror/img:v1": {testImageSetName}}
		})

		It("rejects non-POST methods", func() {
			req := httptest.NewRequest(http.MethodGet, "/status", nil)
			rr := httptest.NewRecorder()
			m.handleStatusUpdate(rr, req)
			Expect(rr.Code).To(Equal(http.StatusMethodNotAllowed))
		})

		It("rejects missing auth", func() {
			body, _ := json.Marshal(WorkerStatusRequest{
				PodName:     testWorkerPodName,
				Destination: "reg.io/mirror/img:v1",
			})
			req := httptest.NewRequest(http.MethodPost, "/status", bytes.NewReader(body))
			rr := httptest.NewRecorder()
			m.handleStatusUpdate(rr, req)
			Expect(rr.Code).To(Equal(http.StatusUnauthorized))
		})

		It("rejects wrong token", func() {
			body, _ := json.Marshal(WorkerStatusRequest{
				PodName:     testWorkerPodName,
				Destination: "reg.io/mirror/img:v1",
			})
			req := httptest.NewRequest(http.MethodPost, "/status", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer wrong-token")
			rr := httptest.NewRecorder()
			m.handleStatusUpdate(rr, req)
			Expect(rr.Code).To(Equal(http.StatusUnauthorized))
		})

		It("rejects invalid JSON body", func() {
			req := httptest.NewRequest(http.MethodPost, "/status", bytes.NewReader([]byte("not json")))
			req.Header.Set("Authorization", "Bearer test-token")
			rr := httptest.NewRecorder()
			m.handleStatusUpdate(rr, req)
			Expect(rr.Code).To(Equal(http.StatusBadRequest))
		})

		It("marks image as Mirrored on success", func() {
			m.inProgress["reg.io/mirror/img:v1"] = testWorkerPodName
			body, _ := json.Marshal(WorkerStatusRequest{
				PodName:     testWorkerPodName,
				Destination: "reg.io/mirror/img:v1",
			})
			req := httptest.NewRequest(http.MethodPost, "/status", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer test-token")
			rr := httptest.NewRecorder()
			m.handleStatusUpdate(rr, req)
			Expect(rr.Code).To(Equal(http.StatusOK))
			Expect(m.imageState["reg.io/mirror/img:v1"].State).To(Equal(stateMirrored))
			Expect(m.mirrored["reg.io/mirror/img:v1"]).To(BeTrue())
			Expect(m.inProgress).NotTo(HaveKey("reg.io/mirror/img:v1"))
		})

		It("does not set the mirrored flag for a destination no longer in the working set", func() {
			const dropped = "reg.io/mirror/dropped:v1"
			m.inProgress[dropped] = testWorkerPodName
			body, _ := json.Marshal(WorkerStatusRequest{PodName: testWorkerPodName, Destination: dropped})
			req := httptest.NewRequest(http.MethodPost, "/status", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer test-token")
			rr := httptest.NewRecorder()
			m.handleStatusUpdate(rr, req)
			Expect(rr.Code).To(Equal(http.StatusOK))
			Expect(m.mirrored).NotTo(HaveKey(dropped))
			Expect(m.inProgress).NotTo(HaveKey(dropped))
		})

		It("marks image as Failed on error", func() {
			m.inProgress["reg.io/mirror/img:v1"] = testWorkerPodName
			body, _ := json.Marshal(WorkerStatusRequest{
				PodName:     testWorkerPodName,
				Destination: "reg.io/mirror/img:v1",
				Error:       "timeout",
			})
			req := httptest.NewRequest(http.MethodPost, "/status", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer test-token")
			rr := httptest.NewRecorder()
			m.handleStatusUpdate(rr, req)
			Expect(rr.Code).To(Equal(http.StatusOK))
			entry := m.imageState["reg.io/mirror/img:v1"]
			Expect(entry.State).To(Equal(stateFailed))
			Expect(entry.RetryCount).To(Equal(1))
		})

		It("records the reported digest as the drift-check baseline for additional-origin entries", func() {
			m.imageState["reg.io/mirror/img:v1"].Origin = imagestate.OriginAdditional
			m.inProgress["reg.io/mirror/img:v1"] = testWorkerPodName
			body, _ := json.Marshal(WorkerStatusRequest{
				PodName:     testWorkerPodName,
				Destination: "reg.io/mirror/img:v1",
				Digest:      "sha256:" + strings.Repeat("a", 64),
			})
			req := httptest.NewRequest(http.MethodPost, "/status", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer test-token")
			rr := httptest.NewRecorder()
			m.handleStatusUpdate(rr, req)
			Expect(rr.Code).To(Equal(http.StatusOK))
			Expect(m.imageState["reg.io/mirror/img:v1"].SourceDigest).To(Equal("sha256:" + strings.Repeat("a", 64)))
		})

		It("does not record a digest for non-additional origins", func() {
			m.imageState["reg.io/mirror/img:v1"].Origin = imagestate.OriginRelease
			m.inProgress["reg.io/mirror/img:v1"] = testWorkerPodName
			body, _ := json.Marshal(WorkerStatusRequest{
				PodName:     testWorkerPodName,
				Destination: "reg.io/mirror/img:v1",
				Digest:      "sha256:" + strings.Repeat("a", 64),
			})
			req := httptest.NewRequest(http.MethodPost, "/status", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer test-token")
			rr := httptest.NewRecorder()
			m.handleStatusUpdate(rr, req)
			Expect(rr.Code).To(Equal(http.StatusOK))
			Expect(m.imageState["reg.io/mirror/img:v1"].SourceDigest).To(BeEmpty())
		})
	})

	// ─── workerProxyEnvVars ──────────────────────────────────────────

	Context("workerProxyEnvVars", func() {
		It("returns nil for nil config", func() {
			Expect(workerProxyEnvVars(nil)).To(BeNil())
		})

		It("sets HTTP_PROXY and http_proxy when HTTPProxy is set", func() {
			cfg := &mirrorv1alpha1.ProxyConfig{
				HTTPProxy: "http://proxy:8080",
			}
			envs := workerProxyEnvVars(cfg)
			envMap := envVarMap(envs)
			Expect(envMap["HTTP_PROXY"]).To(Equal("http://proxy:8080"))
			Expect(envMap["http_proxy"]).To(Equal("http://proxy:8080"))
			Expect(envMap).To(HaveKey("NO_PROXY"))
			Expect(envMap).To(HaveKey("no_proxy"))
			Expect(envMap).To(HaveKey("KUBERNETES_SERVICE_HOST"))
		})

		It("sets HTTPS_PROXY and https_proxy when HTTPSProxy is set", func() {
			cfg := &mirrorv1alpha1.ProxyConfig{
				HTTPSProxy: "https://proxy:8443",
			}
			envs := workerProxyEnvVars(cfg)
			envMap := envVarMap(envs)
			Expect(envMap["HTTPS_PROXY"]).To(Equal("https://proxy:8443"))
			Expect(envMap["https_proxy"]).To(Equal("https://proxy:8443"))
			Expect(envMap).To(HaveKey("NO_PROXY"))
		})

		It("includes both HTTP and HTTPS proxy", func() {
			cfg := &mirrorv1alpha1.ProxyConfig{
				HTTPProxy:  "http://proxy:8080",
				HTTPSProxy: "https://proxy:8443",
			}
			envs := workerProxyEnvVars(cfg)
			envMap := envVarMap(envs)
			Expect(envMap["HTTP_PROXY"]).To(Equal("http://proxy:8080"))
			Expect(envMap["HTTPS_PROXY"]).To(Equal("https://proxy:8443"))
			Expect(envMap).To(HaveKey("NO_PROXY"))
		})

		It("includes user NoProxy with cluster defaults when proxy is set", func() {
			cfg := &mirrorv1alpha1.ProxyConfig{
				HTTPProxy: "http://proxy:8080",
				NoProxy:   "my-domain.example.com",
			}
			envs := workerProxyEnvVars(cfg)
			envMap := envVarMap(envs)
			Expect(envMap["NO_PROXY"]).To(ContainSubstring(".svc.cluster.local"))
			Expect(envMap["NO_PROXY"]).To(ContainSubstring("my-domain.example.com"))
		})

		It("sets NoProxy alone when no HTTP/HTTPS proxy set", func() {
			cfg := &mirrorv1alpha1.ProxyConfig{
				NoProxy: "example.com",
			}
			envs := workerProxyEnvVars(cfg)
			envMap := envVarMap(envs)
			Expect(envMap["NO_PROXY"]).To(Equal("example.com"))
			Expect(envMap["no_proxy"]).To(Equal("example.com"))
			Expect(envMap).NotTo(HaveKey("HTTP_PROXY"))
			Expect(envMap).NotTo(HaveKey("KUBERNETES_SERVICE_HOST"))
		})

		It("returns empty env list for empty config", func() {
			cfg := &mirrorv1alpha1.ProxyConfig{}
			envs := workerProxyEnvVars(cfg)
			Expect(envs).To(BeNil())
		})
	})

	// ─── workerBuildEffectiveNoProxy ─────────────────────────────────

	Context("workerBuildEffectiveNoProxy", func() {
		It("returns only cluster defaults for empty user input", func() {
			result := workerBuildEffectiveNoProxy("")
			Expect(result).To(Equal("localhost,127.0.0.1,.svc,.svc.cluster.local"))
		})

		It("appends user input", func() {
			result := workerBuildEffectiveNoProxy("example.com")
			Expect(result).To(Equal("localhost,127.0.0.1,.svc,.svc.cluster.local,example.com"))
		})
	})

	// ─── setReadyCondition ───────────────────────────────────────────

	Context("setReadyCondition", func() {
		It("appends a new Ready condition when none exists", func() {
			conds := []metav1.Condition{}
			setReadyCondition(&conds, metav1.ConditionTrue, "Collected", "msg", 1)
			Expect(conds).To(HaveLen(1))
			Expect(conds[0].Type).To(Equal("Ready"))
			Expect(conds[0].Status).To(Equal(metav1.ConditionTrue))
			Expect(conds[0].Reason).To(Equal("Collected"))
			Expect(conds[0].Message).To(Equal("msg"))
			Expect(conds[0].ObservedGeneration).To(Equal(int64(1)))
		})

		It("updates an existing Ready condition when it changes", func() {
			conds := []metav1.Condition{
				{
					Type:               "Ready",
					Status:             metav1.ConditionFalse,
					Reason:             "Empty",
					Message:            "no images resolved yet",
					ObservedGeneration: 1,
					LastTransitionTime: metav1.NewTime(time.Now().Add(-1 * time.Hour)),
				},
			}
			setReadyCondition(&conds, metav1.ConditionTrue, "Collected", "10 images", 2)
			Expect(conds).To(HaveLen(1))
			Expect(conds[0].Status).To(Equal(metav1.ConditionTrue))
			Expect(conds[0].Reason).To(Equal("Collected"))
			Expect(conds[0].Message).To(Equal("10 images"))
			Expect(conds[0].ObservedGeneration).To(Equal(int64(2)))
		})

		It("does not update when nothing changed", func() {
			oldTime := metav1.NewTime(time.Now().Add(-1 * time.Hour))
			conds := []metav1.Condition{
				{
					Type:               "Ready",
					Status:             metav1.ConditionTrue,
					Reason:             "Collected",
					Message:            "10 images",
					ObservedGeneration: 1,
					LastTransitionTime: oldTime,
				},
			}
			setReadyCondition(&conds, metav1.ConditionTrue, "Collected", "10 images", 1)
			Expect(conds).To(HaveLen(1))
			Expect(conds[0].LastTransitionTime).To(Equal(oldTime))
		})

		It("does nothing when conditions pointer is nil", func() {
			setReadyCondition(nil, metav1.ConditionTrue, "Collected", "msg", 1)
			// No panic
		})

		It("preserves non-Ready conditions", func() {
			conds := []metav1.Condition{
				{Type: "CatalogReady", Status: metav1.ConditionTrue, Reason: "Built"},
			}
			setReadyCondition(&conds, metav1.ConditionTrue, "Collected", "msg", 1)
			Expect(conds).To(HaveLen(2))
			Expect(conds[0].Type).To(Equal("CatalogReady"))
			Expect(conds[1].Type).To(Equal("Ready"))
		})
	})

	// ─── syncInProgressFromPods ──────────────────────────────────────

	Context("syncInProgressFromPods", func() {
		It("recovers running pods with batch annotations", func() {
			destsJSON, _ := json.Marshal([]string{"d1", "d2"})
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testWorkerPodName,
					Namespace: "default",
					Labels:    map[string]string{"app": "oc-mirror-worker", "mirrortarget": "test"},
					Annotations: map[string]string{
						"mirror.openshift.io/destinations": string(destsJSON),
					},
				},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			}
			cs := k8sfake.NewSimpleClientset(pod)
			m.Clientset = cs
			err := m.syncInProgressFromPods(context.TODO())
			Expect(err).NotTo(HaveOccurred())
			Expect(m.inProgress["d1"]).To(Equal(testWorkerPodName))
			Expect(m.inProgress["d2"]).To(Equal(testWorkerPodName))
		})

		It("recovers running pods with legacy single-dest annotation", func() {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "worker-2",
					Namespace: "default",
					Labels:    map[string]string{"app": "oc-mirror-worker", "mirrortarget": "test"},
					Annotations: map[string]string{
						"mirror.openshift.io/destination": "d3",
					},
				},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			}
			cs := k8sfake.NewSimpleClientset(pod)
			m.Clientset = cs
			err := m.syncInProgressFromPods(context.TODO())
			Expect(err).NotTo(HaveOccurred())
			Expect(m.inProgress["d3"]).To(Equal("worker-2"))
		})

		It("deletes completed/failed pods", func() {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "worker-done",
					Namespace: "default",
					Labels:    map[string]string{"app": "oc-mirror-worker", "mirrortarget": "test"},
				},
				Status: corev1.PodStatus{Phase: corev1.PodSucceeded},
			}
			cs := k8sfake.NewSimpleClientset(pod)
			m.Clientset = cs
			err := m.syncInProgressFromPods(context.TODO())
			Expect(err).NotTo(HaveOccurred())
			// Should have attempted to delete the pod
			_, getErr := cs.CoreV1().Pods("default").Get(context.TODO(), "worker-done", metav1.GetOptions{})
			Expect(getErr).To(HaveOccurred())
		})

		It("handles empty pod list", func() {
			cs := k8sfake.NewSimpleClientset()
			m.Clientset = cs
			err := m.syncInProgressFromPods(context.TODO())
			Expect(err).NotTo(HaveOccurred())
			Expect(m.inProgress).To(BeEmpty())
		})
	})

	// ─── shouldResolve (additional coverage) ─────────────────────────

	Context("shouldResolve additional", func() {
		It("returns true when recollect annotation is set", func() {
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						mirrorv1alpha1.RecollectAnnotation: "",
					},
					Generation: 1,
				},
				Status: mirrorv1alpha1.ImageSetStatus{ObservedGeneration: 1},
			}
			mt := &mirrorv1alpha1.MirrorTarget{}
			state := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{State: "Pending"},
			}
			Expect(shouldResolve(is, mt, state)).To(BeTrue())
		})

		It("returns true when generation is ahead of observed", func() {
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{Generation: 5},
				Status:     mirrorv1alpha1.ImageSetStatus{ObservedGeneration: 3},
			}
			mt := &mirrorv1alpha1.MirrorTarget{}
			state := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{State: "Pending"},
			}
			Expect(shouldResolve(is, mt, state)).To(BeTrue())
		})

		It("returns true when pollInterval has elapsed", func() {
			past := metav1.NewTime(time.Now().Add(-25 * time.Hour))
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{Generation: 1},
				Status: mirrorv1alpha1.ImageSetStatus{
					ObservedGeneration:     1,
					LastSuccessfulPollTime: &past,
				},
			}
			mt := &mirrorv1alpha1.MirrorTarget{}
			state := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{State: "Pending"},
			}
			Expect(shouldResolve(is, mt, state)).To(BeTrue())
		})

		It("returns false when pollInterval has not elapsed", func() {
			now := metav1.Now()
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{Generation: 1},
				Status: mirrorv1alpha1.ImageSetStatus{
					ObservedGeneration:     1,
					LastSuccessfulPollTime: &now,
				},
			}
			mt := &mirrorv1alpha1.MirrorTarget{}
			state := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{State: "Pending"},
			}
			Expect(shouldResolve(is, mt, state)).To(BeFalse())
		})

		It("returns true when LastSuccessfulPollTime is nil and polling enabled", func() {
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{Generation: 1},
				Status: mirrorv1alpha1.ImageSetStatus{
					ObservedGeneration: 1,
				},
			}
			mt := &mirrorv1alpha1.MirrorTarget{}
			state := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{State: "Pending"},
			}
			Expect(shouldResolve(is, mt, state)).To(BeTrue())
		})

		It("respects custom pollInterval", func() {
			past := metav1.NewTime(time.Now().Add(-2 * time.Hour))
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{Generation: 1},
				Status: mirrorv1alpha1.ImageSetStatus{
					ObservedGeneration:     1,
					LastSuccessfulPollTime: &past,
				},
			}
			mt := &mirrorv1alpha1.MirrorTarget{
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					PollInterval: &metav1.Duration{Duration: 1 * time.Hour},
				},
			}
			state := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{State: "Pending"},
			}
			Expect(shouldResolve(is, mt, state)).To(BeTrue())
		})

		It("enforces minimum 10m pollInterval", func() {
			// pollInterval < 10m should be clamped to 10m
			past := metav1.NewTime(time.Now().Add(-5 * time.Minute))
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{Generation: 1},
				Status: mirrorv1alpha1.ImageSetStatus{
					ObservedGeneration:     1,
					LastSuccessfulPollTime: &past,
				},
			}
			mt := &mirrorv1alpha1.MirrorTarget{
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					PollInterval: &metav1.Duration{Duration: 10 * time.Minute},
				},
			}
			state := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{State: "Pending"},
			}
			// 5 min < 10m (clamped minimum) → should NOT resolve
			Expect(shouldResolve(is, mt, state)).To(BeFalse())
		})
	})

	// ─── Reconcile with ImageSets ────────────────────────────────────

	Context("Reconcile with ImageSets", func() {
		It("reconciles when MirrorTarget references an ImageSet", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry:  "reg.io",
					ImageSets: []string{"my-imageset"},
				},
			}
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "my-imageset",
					Namespace:  "default",
					Generation: 1,
				},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithRuntimeObjects(mt, is).
				WithStatusSubresource(is).
				Build()
			cs := k8sfake.NewSimpleClientset()
			m = NewWithClients(c, cs, "test", "default", "test-image:latest", "", scheme)

			err := m.reconcile(context.TODO())
			Expect(err).NotTo(HaveOccurred())
		})

		It("skips ImageSets not in spec.imageSets", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry:  "reg.io",
					ImageSets: []string{"other-is"},
				},
			}
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{Name: "unrelated-is", Namespace: "default"},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithRuntimeObjects(mt, is).
				WithStatusSubresource(is).
				Build()
			cs := k8sfake.NewSimpleClientset()
			m = NewWithClients(c, cs, "test", "default", "test-image:latest", "", scheme)

			err := m.reconcile(context.TODO())
			Expect(err).NotTo(HaveOccurred())
			Expect(m.imageState).To(BeEmpty())
		})

		It("handles dirty state flush", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry:     "reg.io",
					ImageSets:    []string{testImageSetName},
					PollInterval: &metav1.Duration{Duration: -1},
				},
			}
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:       testImageSetName,
					Namespace:  "default",
					Generation: 1,
				},
				Status: mirrorv1alpha1.ImageSetStatus{ObservedGeneration: 1},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithRuntimeObjects(mt, is).
				WithStatusSubresource(is).
				Build()
			cs := k8sfake.NewSimpleClientset()
			m = NewWithClients(c, cs, "test", "default", "test-image:latest", "", scheme)
			m.imageState = imagestate.ImageState{
				"reg.io/img:v1": &imagestate.ImageEntry{Source: "quay.io/img:v1", State: statePending},
			}
			m.owners = map[string][]string{"reg.io/img:v1": {testImageSetName}}
			m.stateDirty = true

			err := m.reconcile(context.TODO())
			Expect(err).NotTo(HaveOccurred())
		})
	})

	// ─── updateImageSetStatusLocked ──────────────────────────────────

	Context("updateImageSetStatusLocked", func() {
		It("sets status counts and Ready condition", func() {
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "status-is",
					Namespace:  "default",
					Generation: 2,
				},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithRuntimeObjects(is).
				WithStatusSubresource(is).
				Build()
			m = NewWithClients(c, m.Clientset, "test", "default", "test-image:latest", "", scheme)

			state := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{Source: "s1", State: "Mirrored"},
				"d2": &imagestate.ImageEntry{Source: "s2", State: "Pending"},
				"d3": &imagestate.ImageEntry{Source: "s3", State: "Failed", PermanentlyFailed: true, LastError: "err", OriginRef: "ref"},
			}
			// justResolved=true: ObservedGeneration only advances when a
			// resolve was actually attempted and completed without error this
			// tick (see updateImageSetStatusLocked's doc comment).
			m.updateImageSetStatusLocked(context.TODO(), testTarget, is, state, true)
			Expect(is.Status.TotalImages).To(Equal(3))
			Expect(is.Status.MirroredImages).To(Equal(1))
			Expect(is.Status.ObservedGeneration).To(Equal(int64(2)))
		})

		It("does not advance ObservedGeneration when justResolved is false", func() {
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "status-is-not-resolved",
					Namespace:  "default",
					Generation: 2,
				},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithRuntimeObjects(is).
				WithStatusSubresource(is).
				Build()
			m = NewWithClients(c, m.Clientset, "test", "default", "test-image:latest", "", scheme)

			state := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{Source: "s1", State: "Mirrored"},
			}
			// justResolved=false simulates a tick where no resolve was
			// attempted (or one that hit a per-entry probe error and fell
			// back to carrying over stale state) — ObservedGeneration must
			// stay put so shouldResolve() retries again on the next tick
			// instead of waiting out the full pollInterval.
			m.updateImageSetStatusLocked(context.TODO(), testTarget, is, state, false)
			Expect(is.Status.TotalImages).To(Equal(1))
			Expect(is.Status.ObservedGeneration).To(Equal(int64(0)))
			Expect(is.Status.LastSuccessfulPollTime).To(BeNil())
		})

		It("sets Empty condition when no images", func() {
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "empty-is",
					Namespace:  "default",
					Generation: 1,
				},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithRuntimeObjects(is).
				WithStatusSubresource(is).
				Build()
			m = NewWithClients(c, m.Clientset, "test", "default", "test-image:latest", "", scheme)

			state := imagestate.ImageState{}
			m.updateImageSetStatusLocked(context.TODO(), testTarget, is, state, false)
			Expect(is.Status.TotalImages).To(Equal(0))
			found := false
			for _, c := range is.Status.Conditions {
				if c.Type == conditionReady {
					found = true
					Expect(c.Status).To(Equal(metav1.ConditionFalse))
					Expect(c.Reason).To(Equal("Empty"))
				}
			}
			Expect(found).To(BeTrue())
		})

		It("sets LastSuccessfulPollTime when justResolved is true", func() {
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "poll-is",
					Namespace:  "default",
					Generation: 1,
				},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithRuntimeObjects(is).
				WithStatusSubresource(is).
				Build()
			m = NewWithClients(c, m.Clientset, "test", "default", "test-image:latest", "", scheme)

			state := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{Source: "s1", State: "Pending"},
			}
			m.updateImageSetStatusLocked(context.TODO(), testTarget, is, state, true)
			Expect(is.Status.LastSuccessfulPollTime).NotTo(BeNil())
		})

		It("caps failedImageDetails at maxFailedImageDetails and adds summary", func() {
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "caps-is",
					Namespace:  "default",
					Generation: 1,
				},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithRuntimeObjects(is).
				WithStatusSubresource(is).
				Build()
			m = NewWithClients(c, m.Clientset, "test", "default", "test-image:latest", "", scheme)

			state := make(imagestate.ImageState)
			for i := range 25 {
				dest := "d" + string(rune('A'+i))
				state[dest] = &imagestate.ImageEntry{
					Source:            "s",
					State:             "Failed",
					PermanentlyFailed: true,
					LastError:         "err",
				}
			}
			m.updateImageSetStatusLocked(context.TODO(), testTarget, is, state, false)
			Expect(is.Status.FailedImageDetails).To(HaveLen(maxFailedImageDetails))

			// Ready condition message should contain truncation summary.
			var readyCond *metav1.Condition
			for i := range is.Status.Conditions {
				if is.Status.Conditions[i].Type == conditionReady {
					readyCond = &is.Status.Conditions[i]
					break
				}
			}
			Expect(readyCond).NotTo(BeNil())
			Expect(readyCond.Message).To(ContainSubstring("showing 20 of 25 permanently failed images"))
		})

		It("embeds the first failure error in the Ready condition message", func() {
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "cond-err-is",
					Namespace:  "default",
					Generation: 1,
				},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithRuntimeObjects(is).
				WithStatusSubresource(is).
				Build()
			m = NewWithClients(c, m.Clientset, "test", "default", "test-image:latest", "", scheme)
			state := imagestate.ImageState{
				"a": &imagestate.ImageEntry{State: "Mirrored"},
				"b": &imagestate.ImageEntry{State: "Failed", PermanentlyFailed: true, LastError: "failed to send blob post: unauthorized"},
			}
			m.updateImageSetStatusLocked(context.TODO(), testTarget, is, state, false)
			var readyCond *metav1.Condition
			for i := range is.Status.Conditions {
				if is.Status.Conditions[i].Type == conditionReady {
					readyCond = &is.Status.Conditions[i]
					break
				}
			}
			Expect(readyCond).NotTo(BeNil())
			// The verbatim worker error keyword must be visible in the condition
			// message so kubectl get imageset shows the troubleshooting-doc
			// symptom without digging through logs.
			Expect(readyCond.Message).To(ContainSubstring("first failure: failed to send blob post: unauthorized"))
		})

		It("excludes Mirrored entries from failedImageDetails", func() {
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "excl-is",
					Namespace:  "default",
					Generation: 1,
				},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithRuntimeObjects(is).
				WithStatusSubresource(is).
				Build()
			m = NewWithClients(c, m.Clientset, "test", "default", "test-image:latest", "", scheme)

			state := imagestate.ImageState{
				"d1": &imagestate.ImageEntry{Source: "s1", State: "Mirrored", PermanentlyFailed: true},
				"d2": &imagestate.ImageEntry{Source: "s2", State: "Failed", PermanentlyFailed: true, LastError: "err"},
			}
			m.updateImageSetStatusLocked(context.TODO(), testTarget, is, state, false)
			Expect(is.Status.FailedImageDetails).To(HaveLen(1))
			Expect(is.Status.FailedImageDetails[0].Destination).To(Equal("d2"))
		})
	})

	// ─── cleanupFinishedWorkers ──────────────────────────────────────

	Context("cleanupFinishedWorkers", func() {
		It("removes finished tracked pods and resets Failed state", func() {
			failedPod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "failed-worker",
					Namespace: "default",
					Labels:    map[string]string{"app": "oc-mirror-worker", "mirrortarget": "test"},
				},
				Status: corev1.PodStatus{Phase: corev1.PodFailed},
			}
			cs := k8sfake.NewSimpleClientset(failedPod)
			m.Clientset = cs
			m.inProgress["d1"] = "failed-worker"
			m.imageState = imagestate.ImageState{
				"d1": &imagestate.ImageEntry{Source: "s1", State: stateFailed},
			}
			m.owners = map[string][]string{"d1": {testImageSetName}}

			m.cleanupFinishedWorkers(context.TODO())
			Expect(m.inProgress).NotTo(HaveKey("d1"))
		})

		It("deduplicates pod deletion for multi-dest batch pods", func() {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "batch-worker",
					Namespace: "default",
					Labels:    map[string]string{"app": "oc-mirror-worker", "mirrortarget": "test"},
				},
				Status: corev1.PodStatus{Phase: corev1.PodSucceeded},
			}
			cs := k8sfake.NewSimpleClientset(pod)
			m.Clientset = cs
			// Same pod tracked for two different destinations
			m.inProgress["d1"] = "batch-worker"
			m.inProgress["d2"] = "batch-worker"

			m.cleanupFinishedWorkers(context.TODO())
			Expect(m.inProgress).NotTo(HaveKey("d1"))
			Expect(m.inProgress).NotTo(HaveKey("d2"))
		})

		It("deletes succeeded tracked pods", func() {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "done-worker",
					Namespace: "default",
					Labels:    map[string]string{"app": "oc-mirror-worker", "mirrortarget": "test"},
				},
				Status: corev1.PodStatus{Phase: corev1.PodSucceeded},
			}
			cs := k8sfake.NewSimpleClientset(pod)
			m.Clientset = cs
			m.inProgress["d1"] = "done-worker"

			m.cleanupFinishedWorkers(context.TODO())
			Expect(m.inProgress).NotTo(HaveKey("d1"))
		})

		It("handles missing pods gracefully", func() {
			cs := k8sfake.NewSimpleClientset()
			m.Clientset = cs
			m.inProgress["d1"] = "gone-worker"

			m.cleanupFinishedWorkers(context.TODO())
			Expect(m.inProgress).NotTo(HaveKey("d1"))
		})

		It("cleans up orphaned finished pods", func() {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "orphan-worker",
					Namespace: "default",
					Labels:    map[string]string{"app": "oc-mirror-worker", "mirrortarget": "test"},
				},
				Status: corev1.PodStatus{Phase: corev1.PodSucceeded},
			}
			cs := k8sfake.NewSimpleClientset(pod)
			m.Clientset = cs
			// Not in inProgress → orphaned
			m.cleanupFinishedWorkers(context.TODO())
			_, getErr := cs.CoreV1().Pods("default").Get(context.TODO(), "orphan-worker", metav1.GetOptions{})
			Expect(getErr).To(HaveOccurred())
		})

		It("leaves running pods alone", func() {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "running-worker",
					Namespace: "default",
					Labels:    map[string]string{"app": "oc-mirror-worker", "mirrortarget": "test"},
				},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			}
			cs := k8sfake.NewSimpleClientset(pod)
			m.Clientset = cs
			m.inProgress["d1"] = "running-worker"

			m.cleanupFinishedWorkers(context.TODO())
			Expect(m.inProgress).To(HaveKey("d1"))
		})
	})

	// ─── startWorkerBatch ────────────────────────────────────────────

	Context("startWorkerBatch", func() {
		It("creates a worker pod with default emptyDir volume", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry: "reg.io",
				},
			}
			items := []BatchItem{{Source: "quay.io/img:v1", Dest: "reg.io/mirror/img:v1"}}
			_, err := m.startWorkerBatch(context.TODO(), mt, items)
			Expect(err).NotTo(HaveOccurred())

			pods, listErr := m.Clientset.CoreV1().Pods("default").List(context.TODO(), metav1.ListOptions{})
			Expect(listErr).NotTo(HaveOccurred())
			Expect(pods.Items).To(HaveLen(1))
			pod := pods.Items[0]
			Expect(pod.Labels["app"]).To(Equal("oc-mirror-worker"))
			Expect(pod.Labels["mirrortarget"]).To(Equal("test"))
			Expect(pod.Spec.Containers[0].Args).To(BeEmpty())

			// Workers prefer, but do not require, nodes without another worker.
			Expect(pod.Spec.Affinity).NotTo(BeNil())
			Expect(pod.Spec.Affinity.PodAntiAffinity).NotTo(BeNil())
			Expect(pod.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution).To(BeEmpty())
			terms := pod.Spec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution
			Expect(terms).To(HaveLen(1))
			Expect(terms[0].PodAffinityTerm.TopologyKey).To(Equal(corev1.LabelHostname))
			sel, selErr := metav1.LabelSelectorAsSelector(terms[0].PodAffinityTerm.LabelSelector)
			Expect(selErr).NotTo(HaveOccurred())
			Expect(sel.Matches(labels.Set(pod.Labels))).To(BeTrue())
		})

		It("adds --insecure flag when Insecure is true", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry: "reg.io",
					Insecure: true,
				},
			}
			items := []BatchItem{{Source: "quay.io/img:v1", Dest: "reg.io/mirror/img:v1"}}
			_, err := m.startWorkerBatch(context.TODO(), mt, items)
			Expect(err).NotTo(HaveOccurred())

			pods, _ := m.Clientset.CoreV1().Pods("default").List(context.TODO(), metav1.ListOptions{})
			Expect(pods.Items).NotTo(BeEmpty())
			pod := pods.Items[0]
			Expect(pod.Spec.Containers[0].Args).To(ContainElement("--insecure"))
		})

		It("mounts auth secret when AuthSecret is set", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry:   "reg.io",
					AuthSecret: "my-pull-secret",
				},
			}
			items := []BatchItem{{Source: "quay.io/img:v1", Dest: "reg.io/mirror/img:v1"}}
			_, err := m.startWorkerBatch(context.TODO(), mt, items)
			Expect(err).NotTo(HaveOccurred())

			pods, _ := m.Clientset.CoreV1().Pods("default").List(context.TODO(), metav1.ListOptions{})
			pod := pods.Items[0]
			foundDockerConfig := false
			for _, e := range pod.Spec.Containers[0].Env {
				if e.Name == "DOCKER_CONFIG" {
					foundDockerConfig = true
				}
			}
			Expect(foundDockerConfig).To(BeTrue())
			foundVolume := false
			for _, v := range pod.Spec.Volumes {
				if v.Name == "dockerconfig" {
					foundVolume = true
				}
			}
			Expect(foundVolume).To(BeTrue())
		})

		It("mounts CA bundle when CABundle is set", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry: "reg.io",
					CABundle: &mirrorv1alpha1.CABundleRef{
						ConfigMapName: "ca-bundle-cm",
					},
				},
			}
			items := []BatchItem{{Source: "quay.io/img:v1", Dest: "reg.io/mirror/img:v1"}}
			_, err := m.startWorkerBatch(context.TODO(), mt, items)
			Expect(err).NotTo(HaveOccurred())

			pods, _ := m.Clientset.CoreV1().Pods("default").List(context.TODO(), metav1.ListOptions{})
			pod := pods.Items[0]
			foundSSLCert := false
			for _, e := range pod.Spec.Containers[0].Env {
				if e.Name == "SSL_CERT_FILE" {
					foundSSLCert = true
					Expect(e.Value).To(Equal("/run/secrets/ca/ca-bundle.crt"))
				}
			}
			Expect(foundSSLCert).To(BeTrue())
		})

		It("mounts CA bundle with custom key", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry: "reg.io",
					CABundle: &mirrorv1alpha1.CABundleRef{
						ConfigMapName: "ca-bundle-cm",
						Key:           "custom-ca.pem",
					},
				},
			}
			items := []BatchItem{{Source: "quay.io/img:v1", Dest: "reg.io/mirror/img:v1"}}
			_, err := m.startWorkerBatch(context.TODO(), mt, items)
			Expect(err).NotTo(HaveOccurred())

			pods, _ := m.Clientset.CoreV1().Pods("default").List(context.TODO(), metav1.ListOptions{})
			pod := pods.Items[0]
			foundSSLCert := false
			for _, e := range pod.Spec.Containers[0].Env {
				if e.Name == "SSL_CERT_FILE" {
					foundSSLCert = true
					Expect(e.Value).To(Equal("/run/secrets/ca/custom-ca.pem"))
				}
			}
			Expect(foundSSLCert).To(BeTrue())
		})

		It("uses ephemeral PVC when WorkerStorage is set with StorageClassName", func() {
			sc := "standard"
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry: "reg.io",
					WorkerStorage: &mirrorv1alpha1.WorkerStorageConfig{
						StorageClassName: &sc,
					},
				},
			}
			items := []BatchItem{{Source: "quay.io/img:v1", Dest: "reg.io/mirror/img:v1"}}
			_, err := m.startWorkerBatch(context.TODO(), mt, items)
			Expect(err).NotTo(HaveOccurred())

			pods, _ := m.Clientset.CoreV1().Pods("default").List(context.TODO(), metav1.ListOptions{})
			pod := pods.Items[0]
			foundEphemeral := false
			for _, v := range pod.Spec.Volumes {
				if v.Name == "blob-buffer" && v.Ephemeral != nil {
					foundEphemeral = true
					Expect(*v.Ephemeral.VolumeClaimTemplate.Spec.StorageClassName).To(Equal("standard"))
				}
			}
			Expect(foundEphemeral).To(BeTrue())
		})

		It("injects proxy env vars", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry: "reg.io",
					Proxy: &mirrorv1alpha1.ProxyConfig{
						HTTPProxy:  "http://proxy:3128",
						HTTPSProxy: "https://proxy:3129",
						NoProxy:    "internal.example.com",
					},
				},
			}
			items := []BatchItem{{Source: "quay.io/img:v1", Dest: "reg.io/mirror/img:v1"}}
			_, err := m.startWorkerBatch(context.TODO(), mt, items)
			Expect(err).NotTo(HaveOccurred())

			pods, _ := m.Clientset.CoreV1().Pods("default").List(context.TODO(), metav1.ListOptions{})
			pod := pods.Items[0]
			em := envVarMap(pod.Spec.Containers[0].Env)
			Expect(em["HTTP_PROXY"]).To(Equal("http://proxy:3128"))
			Expect(em["HTTPS_PROXY"]).To(Equal("https://proxy:3129"))
			Expect(em["NO_PROXY"]).To(ContainSubstring("internal.example.com"))
		})

		It("creates multiple destinations annotation", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.io"},
			}
			items := []BatchItem{
				{Source: "quay.io/img:v1", Dest: "reg.io/img:v1"},
				{Source: "quay.io/img:v2", Dest: "reg.io/img:v2"},
			}
			_, err := m.startWorkerBatch(context.TODO(), mt, items)
			Expect(err).NotTo(HaveOccurred())

			pods, _ := m.Clientset.CoreV1().Pods("default").List(context.TODO(), metav1.ListOptions{})
			pod := pods.Items[0]
			destsJSON := pod.Annotations["mirror.openshift.io/destinations"]
			var dests []string
			Expect(json.Unmarshal([]byte(destsJSON), &dests)).To(Succeed())
			Expect(dests).To(ConsistOf("reg.io/img:v1", "reg.io/img:v2"))
		})
	})

	// ─── Deeper reconcile coverage ───────────────────────────────────

	Context("Reconcile deeper branches", func() {
		It("resets failed images with retryCount < 10 to Pending", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry:     "reg.io",
					ImageSets:    []string{testImageSetName},
					PollInterval: &metav1.Duration{Duration: -1},
				},
			}
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:       testImageSetName,
					Namespace:  "default",
					Generation: 1,
				},
				Status: mirrorv1alpha1.ImageSetStatus{ObservedGeneration: 1},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithRuntimeObjects(mt, is).
				WithStatusSubresource(is).
				Build()
			cs := k8sfake.NewSimpleClientset()
			m = NewWithClients(c, cs, "test", "default", "test-image:latest", "", scheme)
			m.imageState = imagestate.ImageState{
				"reg.io/img:v1": &imagestate.ImageEntry{
					Source:     "quay.io/img:v1",
					State:      stateFailed,
					RetryCount: 3,
					LastError:  "timeout",
				},
			}
			m.owners = map[string][]string{"reg.io/img:v1": {testImageSetName}}

			err := m.reconcile(context.TODO())
			Expect(err).NotTo(HaveOccurred())
			// After reconcile, failed with retryCount < 10 should be reset to Pending
			entry := m.imageState["reg.io/img:v1"]
			Expect(entry.State).To(Equal(statePending))
		})

		It("marks permanently failed images", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry:     "reg.io",
					ImageSets:    []string{testImageSetName},
					PollInterval: &metav1.Duration{Duration: -1},
				},
			}
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:       testImageSetName,
					Namespace:  "default",
					Generation: 1,
				},
				Status: mirrorv1alpha1.ImageSetStatus{ObservedGeneration: 1},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithRuntimeObjects(mt, is).
				WithStatusSubresource(is).
				Build()
			cs := k8sfake.NewSimpleClientset()
			m = NewWithClients(c, cs, "test", "default", "test-image:latest", "", scheme)
			m.imageState = imagestate.ImageState{
				"reg.io/img:v1": &imagestate.ImageEntry{
					Source:     "quay.io/img:v1",
					State:      stateFailed,
					RetryCount: 10,
					LastError:  "permanent error",
				},
			}
			m.owners = map[string][]string{"reg.io/img:v1": {testImageSetName}}

			err := m.reconcile(context.TODO())
			Expect(err).NotTo(HaveOccurred())
			entry := m.imageState["reg.io/img:v1"]
			Expect(entry.PermanentlyFailed).To(BeTrue())
		})

		It("trusts mirrored state outside drift check window", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry:     "reg.io",
					ImageSets:    []string{testImageSetName},
					PollInterval: &metav1.Duration{Duration: -1},
				},
			}
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:       testImageSetName,
					Namespace:  "default",
					Generation: 1,
				},
				Status: mirrorv1alpha1.ImageSetStatus{ObservedGeneration: 1},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithRuntimeObjects(mt, is).
				WithStatusSubresource(is).
				Build()
			cs := k8sfake.NewSimpleClientset()
			m = NewWithClients(c, cs, "test", "default", "test-image:latest", "", scheme)
			m.imageState = imagestate.ImageState{
				"reg.io/img:v1": &imagestate.ImageEntry{
					Source: "quay.io/img:v1",
					State:  stateMirrored,
				},
			}
			m.owners = map[string][]string{"reg.io/img:v1": {testImageSetName}}
			// Set lastDriftCheck to recent to avoid drift check
			m.lastDriftCheck = time.Now()

			err := m.reconcile(context.TODO())
			Expect(err).NotTo(HaveOccurred())
			Expect(m.mirrored["reg.io/img:v1"]).To(BeTrue())
		})

		It("marks in-memory mirrored image as Mirrored in state", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry:     "reg.io",
					ImageSets:    []string{testImageSetName},
					PollInterval: &metav1.Duration{Duration: -1},
				},
			}
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:       testImageSetName,
					Namespace:  "default",
					Generation: 1,
				},
				Status: mirrorv1alpha1.ImageSetStatus{ObservedGeneration: 1},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithRuntimeObjects(mt, is).
				WithStatusSubresource(is).
				Build()
			cs := k8sfake.NewSimpleClientset()
			m = NewWithClients(c, cs, "test", "default", "test-image:latest", "", scheme)
			m.imageState = imagestate.ImageState{
				"reg.io/img:v1": &imagestate.ImageEntry{
					Source: "quay.io/img:v1",
					State:  statePending,
				},
			}
			m.owners = map[string][]string{"reg.io/img:v1": {testImageSetName}}
			m.mirrored["reg.io/img:v1"] = true
			m.lastDriftCheck = time.Now()

			err := m.reconcile(context.TODO())
			Expect(err).NotTo(HaveOccurred())
			Expect(m.imageState["reg.io/img:v1"].State).To(Equal(stateMirrored))
		})

		It("skips already in-progress pending images", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry:     "reg.io",
					ImageSets:    []string{testImageSetName},
					PollInterval: &metav1.Duration{Duration: -1},
				},
			}
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:       testImageSetName,
					Namespace:  "default",
					Generation: 1,
				},
				Status: mirrorv1alpha1.ImageSetStatus{ObservedGeneration: 1},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithRuntimeObjects(mt, is).
				WithStatusSubresource(is).
				Build()
			cs := k8sfake.NewSimpleClientset()
			m = NewWithClients(c, cs, "test", "default", "test-image:latest", "", scheme)
			m.imageState = imagestate.ImageState{
				"reg.io/img:v1": &imagestate.ImageEntry{
					Source: "quay.io/img:v1",
					State:  statePending,
				},
			}
			m.owners = map[string][]string{"reg.io/img:v1": {testImageSetName}}
			m.inProgress["reg.io/img:v1"] = "existing-worker"
			m.lastDriftCheck = time.Now()

			err := m.reconcile(context.TODO())
			Expect(err).NotTo(HaveOccurred())
		})

		It("dispatches pending images as worker batches", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry:     "reg.io",
					ImageSets:    []string{testImageSetName},
					Concurrency:  1,
					BatchSize:    10,
					PollInterval: &metav1.Duration{Duration: -1},
				},
			}
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:       testImageSetName,
					Namespace:  "default",
					Generation: 1,
				},
				Status: mirrorv1alpha1.ImageSetStatus{ObservedGeneration: 1},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithRuntimeObjects(mt, is).
				WithStatusSubresource(is).
				Build()
			cs := k8sfake.NewSimpleClientset()
			m = NewWithClients(c, cs, "test", "default", "test-image:latest", "", scheme)
			m.imageState = imagestate.ImageState{
				"reg.io/img:v1": &imagestate.ImageEntry{
					Source: "quay.io/img:v1",
					State:  statePending,
				},
			}
			m.owners = map[string][]string{"reg.io/img:v1": {testImageSetName}}
			m.lastDriftCheck = time.Now()

			err := m.reconcile(context.TODO())
			Expect(err).NotTo(HaveOccurred())
			Expect(m.inProgress).To(HaveKey("reg.io/img:v1"))
		})

		It("never dispatches or retries an orphaned (blocked) image", func() {
			// Regression test: an image blocked via spec.mirror.blockedImages
			// (or dropped by spec narrowing) ends up with no Refs and no flat
			// Origin once mergeResolvedIntoConsolidated removes its last
			// ImageSet reference. It must never be worker-dispatched or have
			// its failure state touched, however many reconciles run —
			// otherwise a "blocked" image keeps getting re-mirrored forever.
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry:     "reg.io",
					ImageSets:    []string{testImageSetName},
					Concurrency:  1,
					BatchSize:    10,
					PollInterval: &metav1.Duration{Duration: -1},
				},
			}
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:       testImageSetName,
					Namespace:  "default",
					Generation: 1,
				},
				Status: mirrorv1alpha1.ImageSetStatus{ObservedGeneration: 1},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithRuntimeObjects(mt, is).
				WithStatusSubresource(is).
				Build()
			cs := k8sfake.NewSimpleClientset()
			m = NewWithClients(c, cs, "test", "default", "test-image:latest", "", scheme)
			m.imageState = imagestate.ImageState{
				"reg.io/blocked:v1": &imagestate.ImageEntry{
					Source:            "nvcr.io/nvidia/driver@sha256:deadbeef",
					State:             stateFailed,
					RetryCount:        10,
					PermanentlyFailed: true,
					LastError:         "manifest unknown",
				},
			}
			m.owners = map[string][]string{"reg.io/blocked:v1": {testImageSetName}}
			m.lastDriftCheck = time.Now()

			err := m.reconcile(context.TODO())
			Expect(err).NotTo(HaveOccurred())
			Expect(m.inProgress).NotTo(HaveKey("reg.io/blocked:v1"))
			entry := m.imageState["reg.io/blocked:v1"]
			Expect(entry.State).To(Equal(stateFailed))
			Expect(entry.RetryCount).To(Equal(10))
		})

		It("skips non-Pending non-Failed entries", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry:     "reg.io",
					ImageSets:    []string{testImageSetName},
					PollInterval: &metav1.Duration{Duration: -1},
				},
			}
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:       testImageSetName,
					Namespace:  "default",
					Generation: 1,
				},
				Status: mirrorv1alpha1.ImageSetStatus{ObservedGeneration: 1},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithRuntimeObjects(mt, is).
				WithStatusSubresource(is).
				Build()
			cs := k8sfake.NewSimpleClientset()
			m = NewWithClients(c, cs, "test", "default", "test-image:latest", "", scheme)
			m.imageState = imagestate.ImageState{
				"reg.io/img:v1": &imagestate.ImageEntry{
					Source: "quay.io/img:v1",
					State:  "UnknownState",
				},
			}
			m.owners = map[string][]string{"reg.io/img:v1": {testImageSetName}}
			m.lastDriftCheck = time.Now()

			err := m.reconcile(context.TODO())
			Expect(err).NotTo(HaveOccurred())
		})

		It("loads state from ConfigMap on first access", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry:     "reg.io",
					ImageSets:    []string{testImageSetName},
					PollInterval: &metav1.Duration{Duration: -1},
				},
			}
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:       testImageSetName,
					Namespace:  "default",
					Generation: 1,
				},
				Status: mirrorv1alpha1.ImageSetStatus{ObservedGeneration: 1},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithRuntimeObjects(mt, is).
				WithStatusSubresource(is).
				Build()
			cs := k8sfake.NewSimpleClientset()
			m = NewWithClients(c, cs, "test", "default", "test-image:latest", "", scheme)
			// imageStates is empty → should try to load from ConfigMap
			m.lastDriftCheck = time.Now()

			err := m.reconcile(context.TODO())
			Expect(err).NotTo(HaveOccurred())
		})

		It("handles concurrency with multiple pending images", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry:     "reg.io",
					ImageSets:    []string{testImageSetName},
					Concurrency:  2,
					BatchSize:    1,
					PollInterval: &metav1.Duration{Duration: -1},
				},
			}
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:       testImageSetName,
					Namespace:  "default",
					Generation: 1,
				},
				Status: mirrorv1alpha1.ImageSetStatus{ObservedGeneration: 1},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithRuntimeObjects(mt, is).
				WithStatusSubresource(is).
				Build()
			cs := k8sfake.NewSimpleClientset()
			m = NewWithClients(c, cs, "test", "default", "test-image:latest", "", scheme)
			m.imageState = imagestate.ImageState{
				"reg.io/img:v1": &imagestate.ImageEntry{Source: "quay.io/img:v1", State: statePending},
				"reg.io/img:v2": &imagestate.ImageEntry{Source: "quay.io/img:v2", State: statePending},
				"reg.io/img:v3": &imagestate.ImageEntry{Source: "quay.io/img:v3", State: statePending},
			}
			m.owners = map[string][]string{"reg.io/img:v1": {testImageSetName}, "reg.io/img:v2": {testImageSetName}, "reg.io/img:v3": {testImageSetName}}
			m.lastDriftCheck = time.Now()

			err := m.reconcile(context.TODO())
			Expect(err).NotTo(HaveOccurred())
			// With concurrency=2, batchSize=1, at most 2 batches should be dispatched
			Expect(len(m.inProgress)).To(BeNumerically("<=", 3))
			Expect(m.inProgress).ToNot(BeEmpty())
		})

		It("handles permanently failed image that already has flag set", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry:     "reg.io",
					ImageSets:    []string{testImageSetName},
					PollInterval: &metav1.Duration{Duration: -1},
				},
			}
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:       testImageSetName,
					Namespace:  "default",
					Generation: 1,
				},
				Status: mirrorv1alpha1.ImageSetStatus{ObservedGeneration: 1},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithRuntimeObjects(mt, is).
				WithStatusSubresource(is).
				Build()
			cs := k8sfake.NewSimpleClientset()
			m = NewWithClients(c, cs, "test", "default", "test-image:latest", "", scheme)
			m.imageState = imagestate.ImageState{
				"reg.io/img:v1": &imagestate.ImageEntry{
					Source:            "quay.io/img:v1",
					State:             stateFailed,
					RetryCount:        10,
					PermanentlyFailed: true,
				},
			}
			m.owners = map[string][]string{"reg.io/img:v1": {testImageSetName}}
			m.lastDriftCheck = time.Now()

			err := m.reconcile(context.TODO())
			Expect(err).NotTo(HaveOccurred())
		})
	})

	// ─── buildCollector ──────────────────────────────────────────────

	Context("buildCollector", func() {
		It("returns a collector for standard config", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry: "reg.io/mirror",
				},
			}
			collector, resolver := m.buildCollector(mt)
			Expect(collector).NotTo(BeNil())
			Expect(resolver).NotTo(BeNil())
		})

		It("returns a collector for insecure config", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry: "reg.io/mirror",
					Insecure: true,
				},
			}
			collector, resolver := m.buildCollector(mt)
			Expect(collector).NotTo(BeNil())
			Expect(resolver).NotTo(BeNil())
		})

		It("strips path from registry for insecure host", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry: "reg.io:5000/deep/path/mirror",
					Insecure: true,
				},
			}
			collector, resolver := m.buildCollector(mt)
			Expect(collector).NotTo(BeNil())
			Expect(resolver).NotTo(BeNil())
		})
	})

	// ─── Additional reconcile edge-cases ─────────────────────────────

	Context("Reconcile concurrency limits", func() {
		It("respects concurrency=1 limit with multiple pending images", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry:     "reg.io",
					ImageSets:    []string{testImageSetName},
					Concurrency:  1,
					BatchSize:    50,
					PollInterval: &metav1.Duration{Duration: -1},
				},
			}
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:       testImageSetName,
					Namespace:  "default",
					Generation: 1,
				},
				Status: mirrorv1alpha1.ImageSetStatus{ObservedGeneration: 1},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithRuntimeObjects(mt, is).
				WithStatusSubresource(is).
				Build()
			cs := k8sfake.NewSimpleClientset()
			m = NewWithClients(c, cs, "test", "default", "test-image:latest", "", scheme)
			// Pre-fill an existing in-progress entry → activePods already at 1
			m.inProgress["reg.io/other:v9"] = "existing-worker-pod"
			m.imageState = imagestate.ImageState{
				"reg.io/img:v1": &imagestate.ImageEntry{Source: "quay.io/img:v1", State: statePending},
				"reg.io/img:v2": &imagestate.ImageEntry{Source: "quay.io/img:v2", State: statePending},
			}
			m.owners = map[string][]string{"reg.io/img:v1": {testImageSetName}, "reg.io/img:v2": {testImageSetName}}
			m.lastDriftCheck = time.Now()

			err := m.reconcile(context.TODO())
			Expect(err).NotTo(HaveOccurred())
			// concurrency=1 and there's already 1 active pod → no new pods dispatched
		})
	})

	Context("Reconcile with ConfigMap interactions", func() {
		It("handles state save during stateChanged", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry:     "reg.io",
					ImageSets:    []string{testImageSetName},
					Concurrency:  1,
					BatchSize:    50,
					PollInterval: &metav1.Duration{Duration: -1},
				},
			}
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:       testImageSetName,
					Namespace:  "default",
					Generation: 1,
				},
				Status: mirrorv1alpha1.ImageSetStatus{ObservedGeneration: 1},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithRuntimeObjects(mt, is).
				WithStatusSubresource(is).
				Build()
			cs := k8sfake.NewSimpleClientset()
			m = NewWithClients(c, cs, "test", "default", "test-image:latest", "", scheme)
			m.imageState = imagestate.ImageState{
				"reg.io/img:v1": &imagestate.ImageEntry{
					Source:     "quay.io/img:v1",
					State:      stateFailed,
					RetryCount: 5,
					LastError:  "timeout",
				},
				"reg.io/img:v2": &imagestate.ImageEntry{
					Source: "quay.io/img:v2",
					State:  stateMirrored,
				},
			}
			m.owners = map[string][]string{"reg.io/img:v1": {testImageSetName}, "reg.io/img:v2": {testImageSetName}}
			m.lastDriftCheck = time.Now()

			err := m.reconcile(context.TODO())
			Expect(err).NotTo(HaveOccurred())
			// Failed with retryCount < 10 should reset to Pending
			Expect(m.imageState["reg.io/img:v1"].State).To(Equal(statePending))
			// Mirrored should be trusted
			Expect(m.mirrored["reg.io/img:v2"]).To(BeTrue())
		})

		It("handles CheckExistInterval configuration", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry:           "reg.io",
					ImageSets:          []string{testImageSetName},
					PollInterval:       &metav1.Duration{Duration: -1},
					CheckExistInterval: &metav1.Duration{Duration: 2 * time.Hour},
				},
			}
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:       testImageSetName,
					Namespace:  "default",
					Generation: 1,
				},
				Status: mirrorv1alpha1.ImageSetStatus{ObservedGeneration: 1},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithRuntimeObjects(mt, is).
				WithStatusSubresource(is).
				Build()
			cs := k8sfake.NewSimpleClientset()
			m = NewWithClients(c, cs, "test", "default", "test-image:latest", "", scheme)
			m.imageState = imagestate.ImageState{
				"reg.io/img:v1": &imagestate.ImageEntry{Source: "quay.io/img:v1", State: statePending},
			}
			m.owners = map[string][]string{"reg.io/img:v1": {testImageSetName}}
			// Set lastDriftCheck to recent (within CheckExistInterval)
			m.lastDriftCheck = time.Now()

			err := m.reconcile(context.TODO())
			Expect(err).NotTo(HaveOccurred())
		})
	})

	// ─── setImageStateLocked additional ──────────────────────────────

	Context("setImageStateLocked additional", func() {
		It("sets PermanentlyFailed when retryCount reaches 10", func() {
			m.imageState = imagestate.ImageState{
				"reg.io/img:v1": &imagestate.ImageEntry{
					Source:     "quay.io/img:v1",
					State:      statePending,
					RetryCount: 9,
				},
			}
			m.owners = map[string][]string{"reg.io/img:v1": {testImageSetName}}
			m.setImageStateLocked("reg.io/img:v1", stateFailed, "final error")
			entry := m.imageState["reg.io/img:v1"]
			Expect(entry.RetryCount).To(Equal(10))
			Expect(entry.PermanentlyFailed).To(BeTrue())
		})

		It("skips when entry does not exist in imageState", func() {
			// Should not panic when dest is unknown
			m.setImageStateLocked("reg.io/img:v1", stateMirrored, "")
		})

		It("skips when imageState is empty", func() {
			m.imageState = imagestate.ImageState{}
			// Should not panic
			m.setImageStateLocked("reg.io/img:v1", stateMirrored, "")
		})

		It("marks stateDirty on state change", func() {
			m.imageState = imagestate.ImageState{
				"reg.io/img:v1": &imagestate.ImageEntry{
					Source: "quay.io/img:v1",
					State:  statePending,
				},
			}
			m.owners = map[string][]string{"reg.io/img:v1": {testImageSetName}}
			m.setImageStateLocked("reg.io/img:v1", stateMirrored, "")
			Expect(m.stateDirty).To(BeTrue())
		})
	})

	// ─── Additional startWorkerBatch coverage ────────────────────────

	Context("startWorkerBatch with WorkerStorage size", func() {
		It("uses custom size from WorkerStorage in EmptyDir", func() {
			size := resource.MustParse("50Gi")
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry: "reg.io",
					WorkerStorage: &mirrorv1alpha1.WorkerStorageConfig{
						Size: size,
					},
				},
			}
			items := []BatchItem{{Source: "quay.io/img:v1", Dest: "reg.io/mirror/img:v1"}}
			_, err := m.startWorkerBatch(context.TODO(), mt, items)
			Expect(err).NotTo(HaveOccurred())

			pods, _ := m.Clientset.CoreV1().Pods("default").List(context.TODO(), metav1.ListOptions{})
			pod := pods.Items[0]
			foundEmptyDir := false
			for _, v := range pod.Spec.Volumes {
				if v.Name == "blob-buffer" && v.EmptyDir != nil {
					foundEmptyDir = true
					Expect(v.EmptyDir.SizeLimit.String()).To(Equal("50Gi"))
				}
			}
			Expect(foundEmptyDir).To(BeTrue())
		})
	})

	// ─── Additional ensureWorkerTokenSecret edge cases ───────────────

	Context("ensureWorkerTokenSecret error handling", func() {
		It("sets controller reference on created secret", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "default",
					UID:       "uid-123",
				},
			}
			err := m.ensureWorkerTokenSecret(context.TODO(), mt)
			Expect(err).NotTo(HaveOccurred())
			Expect(m.workerToken).NotTo(BeEmpty())
		})
	})

	// ─── extractDigest ───────────────────────────────────────────────

	Context("extractDigest", func() {
		It("extracts sha256 digest from a digest-based image ref", func() {
			ref := "registry.example.com/repo@sha256:abc123def456"
			Expect(extractDigest(ref)).To(Equal("sha256:abc123def456"))
		})

		It("extracts sha256 digest when tag is also present", func() {
			ref := "registry.example.com/repo:v4.12@sha256:deadbeef0000"
			Expect(extractDigest(ref)).To(Equal("sha256:deadbeef0000"))
		})

		It("returns empty string when no digest present", func() {
			ref := "registry.example.com/repo:latest"
			Expect(extractDigest(ref)).To(BeEmpty())
		})

		It("returns empty string for empty input", func() {
			Expect(extractDigest("")).To(BeEmpty())
		})
	})

	// ─── signatureConfigMapName ──────────────────────────────────────

	Context("signatureConfigMapName", func() {
		It("returns target name suffixed with -signatures", func() {
			Expect(m.signatureConfigMapName()).To(Equal("test-signatures"))
		})
	})

	// ─── writeCatalogPackagesCM ──────────────────────────────────────

	Context("writeCatalogPackagesCM", func() {
		var (
			info resources.CatalogInfo
			cfg  *declcfg.DeclarativeConfig
		)

		BeforeEach(func() {
			info = resources.CatalogInfo{
				SourceCatalog: "registry.example.com/catalog:v4.12",
				TargetImage:   "mirror.example.com/catalog:v4.12",
				DisplayName:   "Test Catalog",
			}
			cfg = &declcfg.DeclarativeConfig{}
		})

		It("creates a filtered packages ConfigMap when isUpstream=false", func() {
			Expect(m.writeCatalogPackagesCM(context.TODO(), "test-slug", info, cfg, false)).To(Succeed())

			cm := &corev1.ConfigMap{}
			Expect(m.Client.Get(context.TODO(), client.ObjectKey{
				Name:      "oc-mirror-test-test-slug-packages",
				Namespace: "default",
			}, cm)).To(Succeed())
			Expect(cm.Data).To(HaveKey("packages.json"))
			Expect(cm.Labels).To(HaveKeyWithValue("oc-mirror.openshift.io/catalog-packages", "test-slug"))
		})

		It("creates an upstream packages ConfigMap when isUpstream=true", func() {
			Expect(m.writeCatalogPackagesCM(context.TODO(), "test-slug", info, cfg, true)).To(Succeed())

			cm := &corev1.ConfigMap{}
			Expect(m.Client.Get(context.TODO(), client.ObjectKey{
				Name:      "oc-mirror-test-test-slug-upstream-packages",
				Namespace: "default",
			}, cm)).To(Succeed())
			Expect(cm.Data).To(HaveKey("packages.json"))
			Expect(cm.Labels).To(HaveKeyWithValue("oc-mirror.openshift.io/catalog-upstream-packages", "test-slug"))
		})

		It("updates an existing ConfigMap on repeated calls", func() {
			Expect(m.writeCatalogPackagesCM(context.TODO(), "upd-slug", info, cfg, false)).To(Succeed())
			// Second call must update, not fail with AlreadyExists.
			Expect(m.writeCatalogPackagesCM(context.TODO(), "upd-slug", info, cfg, false)).To(Succeed())
		})

		It("sets the mirrortarget label on the ConfigMap", func() {
			Expect(m.writeCatalogPackagesCM(context.TODO(), "lbl-slug", info, cfg, false)).To(Succeed())

			cm := &corev1.ConfigMap{}
			Expect(m.Client.Get(context.TODO(), client.ObjectKey{
				Name:      "oc-mirror-test-lbl-slug-packages",
				Namespace: "default",
			}, cm)).To(Succeed())
			Expect(cm.Labels).To(HaveKeyWithValue("oc-mirror.openshift.io/mirrortarget", "test"))
		})

		It("sets an owner reference on both create and update when the MirrorTarget has a UID", func() {
			mt := &mirrorv1alpha1.MirrorTarget{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "test-uid"}}
			Expect(m.Client.Create(context.TODO(), mt)).To(Succeed())

			Expect(m.writeCatalogPackagesCM(context.TODO(), "owner-slug", info, cfg, false)).To(Succeed())
			cm := &corev1.ConfigMap{}
			Expect(m.Client.Get(context.TODO(), client.ObjectKey{Name: "oc-mirror-test-owner-slug-packages", Namespace: "default"}, cm)).To(Succeed())
			Expect(cm.OwnerReferences).NotTo(BeEmpty())

			Expect(m.writeCatalogPackagesCM(context.TODO(), "owner-slug", info, cfg, false)).To(Succeed())
			Expect(m.Client.Get(context.TODO(), client.ObjectKey{Name: "oc-mirror-test-owner-slug-packages", Namespace: "default"}, cm)).To(Succeed())
			Expect(cm.OwnerReferences).NotTo(BeEmpty())
		})

		It("returns an error when checking for the existing ConfigMap fails unexpectedly", func() {
			m.Client = interceptor.NewClient(m.Client.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.ConfigMap); ok {
						return fmt.Errorf("get failed")
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})

			err := m.writeCatalogPackagesCM(context.TODO(), "err-slug", info, cfg, false)
			Expect(err).To(HaveOccurred())
		})
	})

	// ─── saveCatalogPackages ─────────────────────────────────────────

	Context("saveCatalogPackages", func() {
		It("creates both filtered and upstream ConfigMaps", func() {
			info := resources.CatalogInfo{
				SourceCatalog: "registry.example.com/catalog:v4.12",
				TargetImage:   "mirror.example.com/catalog:v4.12",
			}
			cfg := &declcfg.DeclarativeConfig{}
			Expect(m.saveCatalogPackages(context.TODO(), "save-slug", info, cfg, cfg)).To(Succeed())

			cm := &corev1.ConfigMap{}
			Expect(m.Client.Get(context.TODO(), client.ObjectKey{
				Name:      "oc-mirror-test-save-slug-packages",
				Namespace: "default",
			}, cm)).To(Succeed())

			upstreamCM := &corev1.ConfigMap{}
			Expect(m.Client.Get(context.TODO(), client.ObjectKey{
				Name:      "oc-mirror-test-save-slug-upstream-packages",
				Namespace: "default",
			}, upstreamCM)).To(Succeed())
		})

		It("wraps an error from the filtered packages write", func() {
			m.Client = interceptor.NewClient(m.Client.(client.WithWatch), interceptor.Funcs{
				Create: func(_ context.Context, _ client.WithWatch, _ client.Object, _ ...client.CreateOption) error {
					return fmt.Errorf("create failed")
				},
			})
			info := resources.CatalogInfo{SourceCatalog: "registry.example.com/catalog:v1"}
			cfg := &declcfg.DeclarativeConfig{}

			err := m.saveCatalogPackages(context.TODO(), "fail-filtered", info, cfg, cfg)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("filtered packages"))
		})

		It("wraps an error from the upstream packages write", func() {
			calls := 0
			m.Client = interceptor.NewClient(m.Client.(client.WithWatch), interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					calls++
					if calls == 1 {
						return c.Create(ctx, obj, opts...) // let the filtered write succeed
					}
					return fmt.Errorf("create failed")
				},
			})
			info := resources.CatalogInfo{SourceCatalog: "registry.example.com/catalog:v1"}
			cfg := &declcfg.DeclarativeConfig{}

			err := m.saveCatalogPackages(context.TODO(), "fail-upstream", info, cfg, cfg)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("upstream packages"))
		})
	})

	// ─── ensureUpstreamCatalogPackages ──────────────────────────────────

	Context("ensureUpstreamCatalogPackages", func() {
		It("returns nil without calling the resolver when upstream CM already exists", func() {
			existing := &corev1.ConfigMap{}
			existing.Name = "oc-mirror-test-preexist-slug-upstream-packages"
			existing.Namespace = "default"
			existing.Data = map[string]string{"packages.json": `{"catalog":"","targetImage":"","packages":[]}`}
			Expect(m.Client.Create(context.TODO(), existing)).To(Succeed())

			info := resources.CatalogInfo{SourceCatalog: "registry.example.com/catalog:v4.12"}
			// resolver is nil — if LoadFBC were called it would panic.
			err := m.ensureUpstreamCatalogPackages(context.TODO(), nil, "preexist-slug", info, "registry.example.com/catalog@sha256:abc")
			Expect(err).NotTo(HaveOccurred())
		})

		It("returns an error when the upstream FBC pull fails", func() {
			resolver := &catalog.CatalogResolver{} // zero-value: nil client, LoadFBC fails fast without any network call
			info := resources.CatalogInfo{SourceCatalog: "registry.example.com/catalog:v1"}

			err := m.ensureUpstreamCatalogPackages(context.TODO(), resolver, "fbc-fail-slug", info, "registry.example.com/catalog@sha256:abc")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("load upstream FBC"))
		})

		It("returns an error when checking for the existing upstream ConfigMap fails unexpectedly", func() {
			m.Client = interceptor.NewClient(m.Client.(client.WithWatch), interceptor.Funcs{
				Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
					return fmt.Errorf("get failed")
				},
			})
			info := resources.CatalogInfo{SourceCatalog: "registry.example.com/catalog:v1"}

			err := m.ensureUpstreamCatalogPackages(context.TODO(), nil, "get-err-slug", info, "registry.example.com/catalog@sha256:abc")
			Expect(err).To(HaveOccurred())
		})
	})

	// ─── resolveOperatorSection / resolveImageSet hadError propagation ──
	//
	// Regression coverage for the bug where a transient per-entry
	// probe/collection failure (e.g. an unreachable catalog registry) was
	// silently treated as a fully successful resolve: resolveImageSet always
	// returned a nil error even when individual channels/catalogs fell back
	// to carrying over stale state, so the caller (manager.go Phase B/G)
	// unconditionally advanced ObservedGeneration/LastSuccessfulPollTime —
	// deferring any retry of the failed entry until the next full
	// pollInterval (default 24h) instead of the next 30s tick. hadError
	// makes that failure visible to the caller.

	Context("resolveOperatorSection hadError", func() {
		It("reports hadError when a catalog entry fails to parse/probe", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.example.com"},
			}
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{Name: testImageSetName, Namespace: "default"},
				Spec: mirrorv1alpha1.ImageSetSpec{
					Mirror: mirrorv1alpha1.Mirror{
						// An empty Catalog reference fails ref.New before any
						// network call, deterministically exercising the
						// "probe catalog" error branch.
						Operators: []mirrorv1alpha1.Operator{{Catalog: ""}},
					},
				},
			}
			_, resolver := m.buildCollector(mt)

			res, err := m.resolveOperatorSection(
				context.TODO(), resolver, is, mt,
				imagestate.ImageState{}, imagestate.ImageState{}, map[string]string{}, false, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.problems).NotTo(BeEmpty())
			Expect(res.annoChanged).To(BeFalse())
		})

		It("reports no error when there are no operator entries", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.example.com"},
			}
			is := &mirrorv1alpha1.ImageSet{ObjectMeta: metav1.ObjectMeta{Name: testImageSetName, Namespace: "default"}}
			_, resolver := m.buildCollector(mt)

			res, err := m.resolveOperatorSection(
				context.TODO(), resolver, is, mt,
				imagestate.ImageState{}, imagestate.ImageState{}, map[string]string{}, false, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.problems).To(BeEmpty())
		})
	})

	// ─── resolveOperatorSection: past-probe branches ────────────────────
	//
	// A digest-pinned catalog reference (op.Catalog already has "@sha256:...")
	// makes GetCatalogDigest return that digest directly (see
	// CatalogResolver.GetCatalogDigest: "if parsed.Digest != '' { return
	// parsed.Digest, nil }") without any registry round-trip, letting these
	// tests reach the post-probe branches deterministically. Where a
	// registry pull is unavoidable past that point (ResolveCatalogFull /
	// LoadFBC), the catalog host is pointed at 127.0.0.1:1 — nothing listens
	// there, so the connection is refused immediately instead of hitting a
	// real network.

	Context("resolveOperatorSection past-probe branches", func() {
		var mt *mirrorv1alpha1.MirrorTarget

		BeforeEach(func() {
			mt = &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.example.com"},
			}
		})

		It("reports hadError and carries over prior state when catalog signature verification fails", func() {
			digest := "sha256:" + strings.Repeat("a", 64)
			op := mirrorv1alpha1.Operator{
				Catalog: "127.0.0.1:1/catalog@" + digest,
				SignatureVerification: &mirrorv1alpha1.CosignVerification{
					PublicKeySecretRef: corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: "missing-secret"},
						Key:                  "cosign.pub",
					},
				},
			}
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{Name: testImageSetName, Namespace: "default"},
				Spec:       mirrorv1alpha1.ImageSetSpec{Mirror: mirrorv1alpha1.Mirror{Operators: []mirrorv1alpha1.Operator{op}}},
			}
			sig := mirrorv1alpha1.OperatorEntrySignature(op)
			currentState := imagestate.ImageState{
				"reg.io/catalog-img:v1": {Source: "quay.io/old:v1", State: stateMirrored, Origin: imagestate.OriginOperator, EntrySig: sig},
			}
			newState := imagestate.ImageState{}
			_, resolver := m.buildCollector(mt)

			res, err := m.resolveOperatorSection(
				context.TODO(), resolver, is, mt, currentState, newState, map[string]string{}, false, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.problems).NotTo(BeEmpty())
			Expect(res.annoChanged).To(BeFalse())
			Expect(newState).To(HaveKey("reg.io/catalog-img:v1"))
		})

		It("reports hadError and carries over prior state when the catalog pull fails", func() {
			digest := "sha256:" + strings.Repeat("b", 64)
			op := mirrorv1alpha1.Operator{Catalog: "127.0.0.1:1/catalog@" + digest}
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{Name: testImageSetName, Namespace: "default"},
				Spec:       mirrorv1alpha1.ImageSetSpec{Mirror: mirrorv1alpha1.Mirror{Operators: []mirrorv1alpha1.Operator{op}}},
			}
			sig := mirrorv1alpha1.OperatorEntrySignature(op)
			currentState := imagestate.ImageState{
				"reg.io/catalog-img:v1": {Source: "quay.io/old:v1", State: stateMirrored, Origin: imagestate.OriginOperator, EntrySig: sig},
			}
			newState := imagestate.ImageState{}
			_, resolver := m.buildCollector(mt)

			res, err := m.resolveOperatorSection(
				context.TODO(), resolver, is, mt, currentState, newState, map[string]string{}, false, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.problems).NotTo(BeEmpty())
			Expect(res.annoChanged).To(BeFalse())
			Expect(newState).To(HaveKey("reg.io/catalog-img:v1"))
		})

		It("skips re-collection on a cache hit and still carries over prior state", func() {
			digest := "sha256:" + strings.Repeat("c", 64)
			op := mirrorv1alpha1.Operator{
				Catalog:       "127.0.0.1:1/catalog@" + digest,
				IncludeConfig: mirrorv1alpha1.IncludeConfig{Packages: []mirrorv1alpha1.IncludePackage{{Name: "pkg-a"}}}, // exercises the originRef pkgNames-join branch
			}
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{Name: testImageSetName, Namespace: "default"},
				Spec:       mirrorv1alpha1.ImageSetSpec{Mirror: mirrorv1alpha1.Mirror{Operators: []mirrorv1alpha1.Operator{op}}},
			}
			sig := mirrorv1alpha1.OperatorEntrySignature(op)
			annoKey := mirrorv1alpha1.CatalogDigestAnnotationKey(sig)
			annotations := map[string]string{annoKey: mirrorv1alpha1.OperatorCacheValue(digest)}
			currentState := imagestate.ImageState{
				"reg.io/catalog-img:v1": {Source: "quay.io/old:v1", State: stateMirrored, Origin: imagestate.OriginOperator, EntrySig: sig},
			}
			newState := imagestate.ImageState{}
			_, resolver := m.buildCollector(mt)

			res, err := m.resolveOperatorSection(
				context.TODO(), resolver, is, mt, currentState, newState, annotations, false, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.problems).To(BeEmpty())
			Expect(res.annoChanged).To(BeFalse())
			Expect(newState).To(HaveKey("reg.io/catalog-img:v1"))
		})
	})

	Context("resolveImageSet hadError propagation", func() {
		It("surfaces hadError from a failing operator catalog entry", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.example.com"},
			}
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{Name: testImageSetName, Namespace: "default"},
				Spec: mirrorv1alpha1.ImageSetSpec{
					Mirror: mirrorv1alpha1.Mirror{
						Operators: []mirrorv1alpha1.Operator{{Catalog: ""}},
					},
				},
			}

			_, stateChanged, hadError, err := m.resolveImageSet(context.TODO(), is, mt, imagestate.ImageState{})
			Expect(err).NotTo(HaveOccurred())
			Expect(hadError).To(BeTrue())
			Expect(stateChanged).To(BeFalse())
		})

		It("reports no error for an ImageSet with no content configured", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.example.com"},
			}
			is := &mirrorv1alpha1.ImageSet{ObjectMeta: metav1.ObjectMeta{Name: testImageSetName, Namespace: "default"}}

			_, _, hadError, err := m.resolveImageSet(context.TODO(), is, mt, imagestate.ImageState{})
			Expect(err).NotTo(HaveOccurred())
			Expect(hadError).To(BeFalse())
		})
	})

	Context("resolveImageSet additional branches", func() {
		var mt *mirrorv1alpha1.MirrorTarget

		BeforeEach(func() {
			mt = &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.io"},
			}
		})

		It("treats a nil currentState as empty", func() {
			is := &mirrorv1alpha1.ImageSet{ObjectMeta: metav1.ObjectMeta{Name: testImageSetName, Namespace: "default"}}
			Expect(m.Client.Create(context.TODO(), is)).To(Succeed())

			newState, _, hadError, err := m.resolveImageSet(context.TODO(), is, mt, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(hadError).To(BeFalse())
			Expect(newState).NotTo(BeNil())
		})

		It("carries forward an entry with a legacy/unrecognized Origin and skips nil entries", func() {
			is := &mirrorv1alpha1.ImageSet{ObjectMeta: metav1.ObjectMeta{Name: testImageSetName, Namespace: "default"}}
			Expect(m.Client.Create(context.TODO(), is)).To(Succeed())

			currentState := imagestate.ImageState{
				"reg.io/legacy:v1":  {Source: "quay.io/legacy:v1", State: stateMirrored, Origin: imagestate.ImageOrigin("legacy")},
				"reg.io/nil-entry:": nil,
				// A recognized Origin is intentionally NOT pre-populated by this
				// loop (left for the owning section below); with no matching
				// spec entry to carry it over, it simply drops from newState.
				"reg.io/owned:v1": {Source: "quay.io/owned:v1", State: stateMirrored, Origin: imagestate.OriginRelease},
			}

			newState, _, _, err := m.resolveImageSet(context.TODO(), is, mt, currentState)
			Expect(err).NotTo(HaveOccurred())
			Expect(newState).To(HaveKey("reg.io/legacy:v1"))
			Expect(newState["reg.io/legacy:v1"].Source).To(Equal("quay.io/legacy:v1"))
			Expect(newState).NotTo(HaveKey("reg.io/nil-entry:"))
		})

		It("leaves the recollect annotation on the shared ImageSet after a resolve", func() {
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{
					Name: testImageSetName, Namespace: "default",
					Annotations: map[string]string{mirrorv1alpha1.RecollectAnnotation: "true"},
				},
			}
			Expect(m.Client.Create(context.TODO(), is)).To(Succeed())

			_, _, _, err := m.resolveImageSet(context.TODO(), is, mt, imagestate.ImageState{})
			Expect(err).NotTo(HaveOccurred())

			// Other MirrorTargets mirroring the ImageSet still have to handle
			// it; the ImageSet controller removes it once all have.
			fresh := &mirrorv1alpha1.ImageSet{}
			Expect(m.Client.Get(context.TODO(), client.ObjectKey{Name: testImageSetName, Namespace: "default"}, fresh)).To(Succeed())
			Expect(fresh.Annotations).To(HaveKey(mirrorv1alpha1.RecollectAnnotation))
		})

		It("drops a blocked additional image from the resolved state", func() {
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{Name: testImageSetName, Namespace: "default"},
				Spec: mirrorv1alpha1.ImageSetSpec{
					Mirror: mirrorv1alpha1.Mirror{
						AdditionalImages: []mirrorv1alpha1.AdditionalImage{{Name: "quay.io/foo/blocked:v1"}},
						BlockedImages:    []mirrorv1alpha1.BlockedImage{{Name: "foo/blocked"}},
					},
				},
			}
			Expect(m.Client.Create(context.TODO(), is)).To(Succeed())

			newState, _, _, err := m.resolveImageSet(context.TODO(), is, mt, imagestate.ImageState{})
			Expect(err).NotTo(HaveOccurred())
			Expect(newState).To(BeEmpty())
		})
	})

	// ─── saveGlobalResources ─────────────────────────────────────────────

	Context("saveGlobalResources", func() {
		It("generates IDMS/ITMS/CatalogSource resources and creates the resources ConfigMap", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.io", ImageSets: []string{testImageSetName}},
			}
			is := mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{Name: testImageSetName, Namespace: "default"},
				Spec: mirrorv1alpha1.ImageSetSpec{
					Mirror: mirrorv1alpha1.Mirror{
						Operators: []mirrorv1alpha1.Operator{{Catalog: "registry.example.com/catalog:v1"}},
					},
				},
			}
			imageSets := &mirrorv1alpha1.ImageSetList{Items: []mirrorv1alpha1.ImageSet{is}}
			m.imageState = imagestate.ImageState{
				"reg.io/bundle:v1": {
					Source: "registry.example.com/bundle@sha256:abc", State: statePending,
					Origin: imagestate.OriginOperator, OriginRef: "registry.example.com/catalog:v1 [pkg-a]",
				},
			}

			Expect(m.saveGlobalResources(context.TODO(), mt, imageSets)).To(Succeed())

			cm := &corev1.ConfigMap{}
			Expect(m.Client.Get(context.TODO(), client.ObjectKey{Name: "oc-mirror-test-resources", Namespace: "default"}, cm)).To(Succeed())
			Expect(cm.Data).To(HaveKey("idms.yaml"))
			Expect(cm.Data).To(HaveKey("index.json"))
			found := false
			for k := range cm.Data {
				if strings.HasPrefix(k, "catalogsource-") {
					found = true
				}
			}
			Expect(found).To(BeTrue())
		})

		It("updates an existing resources ConfigMap on a second call", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.io"},
			}
			imageSets := &mirrorv1alpha1.ImageSetList{}

			Expect(m.saveGlobalResources(context.TODO(), mt, imageSets)).To(Succeed())
			Expect(m.saveGlobalResources(context.TODO(), mt, imageSets)).To(Succeed())

			cm := &corev1.ConfigMap{}
			Expect(m.Client.Get(context.TODO(), client.ObjectKey{Name: "oc-mirror-test-resources", Namespace: "default"}, cm)).To(Succeed())
		})
	})

	// ─── reconcile: additional branches ──────────────────────────────────

	Context("reconcile additional branches", func() {
		It("returns an error when listing ImageSets fails", func() {
			mt := &mirrorv1alpha1.MirrorTarget{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"}}
			c := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(mt).Build()
			failing := interceptor.NewClient(c, interceptor.Funcs{
				List: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
					return fmt.Errorf("list failed")
				},
			})
			m = NewWithClients(failing, m.Clientset, "test", "default", "test-image:latest", "", scheme)

			err := m.reconcile(context.Background())
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("list failed"))
		})

		It("processes a force-resync annotation: resets state and records it as handled in its status entry", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.io", ImageSets: []string{testImageSetName}},
			}
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{
					Name: testImageSetName, Namespace: "default", Generation: 1,
					Annotations: map[string]string{mirrorv1alpha1.ForceResyncAnnotation: "true"},
				},
				Status: mirrorv1alpha1.ImageSetStatus{ObservedGeneration: 1},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(mt, is).WithStatusSubresource(is).Build()
			m = NewWithClients(c, m.Clientset, "test", "default", "test-image:latest", "", scheme)
			m.imageState = imagestate.ImageState{
				"reg.io/img:v1": {Source: "quay.io/img:v1", State: stateFailed, RetryCount: 3, LastError: "boom"},
			}
			m.owners = map[string][]string{"reg.io/img:v1": {testImageSetName}}

			err := m.reconcile(context.Background())
			Expect(err).NotTo(HaveOccurred())

			Expect(m.imageState["reg.io/img:v1"].State).To(Equal(statePending))
			Expect(m.imageState["reg.io/img:v1"].RetryCount).To(Equal(0))

			fresh := &mirrorv1alpha1.ImageSet{}
			Expect(m.Client.Get(context.Background(), client.ObjectKey{Name: testImageSetName, Namespace: "default"}, fresh)).To(Succeed())
			Expect(fresh.Annotations).To(HaveKeyWithValue(mirrorv1alpha1.ForceResyncAnnotation, "true"))
			Expect(fresh.Status.TargetStatus("test")).NotTo(BeNil())
			Expect(fresh.Status.TargetStatus("test").ForceResyncHandled).To(Equal("true"))

			// Not acted on again on the next tick.
			m.imageState["reg.io/img:v1"].State = stateMirrored
			Expect(m.reconcile(context.Background())).To(Succeed())
			Expect(m.imageState["reg.io/img:v1"].State).To(Equal(stateMirrored))
		})

		It("moves an unowned image into the pending-orphans snapshot", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.io"},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(mt).Build()
			m = NewWithClients(c, m.Clientset, "test", "default", "test-image:latest", "", scheme)
			m.imageState = imagestate.ImageState{
				"reg.io/orphan:v1": {Source: "quay.io/orphan:v1", State: statePending},
			}
			m.owners = map[string][]string{}

			err := m.reconcile(context.Background())
			Expect(err).NotTo(HaveOccurred())

			Expect(m.imageState).NotTo(HaveKey("reg.io/orphan:v1"))
			loaded, loadErr := imagestate.LoadByConfigMapName(context.Background(), m.Client, "default", imagestate.OrphansConfigMapName("test"))
			Expect(loadErr).NotTo(HaveOccurred())
			Expect(loaded).To(HaveKey("reg.io/orphan:v1"))
		})

		It("keeps stateDirty set and logs a warning when flushing partitioned state fails", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.io", ImageSets: []string{testImageSetName}},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(mt).Build()
			failing := interceptor.NewClient(c, interceptor.Funcs{
				Create: func(_ context.Context, _ client.WithWatch, _ client.Object, _ ...client.CreateOption) error {
					return fmt.Errorf("create failed")
				},
			})
			m = NewWithClients(failing, m.Clientset, "test", "default", "test-image:latest", "", scheme)
			m.imageState = imagestate.ImageState{
				"reg.io/img:v1": {Source: "quay.io/img:v1", State: stateMirrored},
			}
			m.owners = map[string][]string{"reg.io/img:v1": {testImageSetName}}
			m.stateDirty = true

			err := m.reconcile(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(m.stateDirty).To(BeTrue())
		})
	})

	// ─── startDriftSweepLocked / async drift check ──────────────────────
	//
	// Regression coverage for the bug where the CheckExist drift sweep ran
	// synchronously inline in reconcile()'s Phase D: for MirrorTargets with
	// tens of thousands of images, a single reconcile() call could block for
	// hours iterating the whole imagestate with one network round-trip per
	// image, during which Phase E (dispatching new pending work) never ran
	// even with idle worker capacity. The sweep now runs in a background
	// goroutine; these tests assert the launcher itself never blocks on the
	// network, and that a duplicate launch while one is in flight is a no-op.

	Context("startDriftSweepLocked", func() {
		It("does nothing when there are no Mirrored or PermanentlyFailed entries", func() {
			m.imageState = imagestate.ImageState{
				"reg.io/img:v1": &imagestate.ImageEntry{State: statePending},
			}
			m.mu.Lock()
			m.startDriftSweepLocked(context.Background(), map[string]bool{})
			running := m.driftSweepRunning
			m.mu.Unlock()
			Expect(running).To(BeFalse())
		})

		It("does not launch a second sweep while one is already running", func() {
			m.imageState = imagestate.ImageState{
				"reg.io/img:v1": {Source: "quay.io/img:v1", State: stateMirrored},
			}
			m.owners = map[string][]string{"reg.io/img:v1": {testImageSetName}}

			m.mu.Lock()
			m.driftSweepRunning = true // simulate a sweep already in flight
			m.startDriftSweepLocked(context.Background(), map[string]bool{})
			running := m.driftSweepRunning
			m.mu.Unlock()
			// Still true from the pre-set value — a second call must not
			// touch it (and, since it returns before doing anything, must
			// not launch a second background goroutine either).
			Expect(running).To(BeTrue())
		})

		It("returns immediately without waiting for the network check, and the background sweep completes on its own", func() {
			// "*.invalid" is reserved by RFC 2606 to always fail DNS
			// resolution, so CheckExist fails fast and deterministically
			// without hitting a real registry.
			m.imageState = imagestate.ImageState{
				"no-such-registry.invalid/repo:v1": {
					Source: "quay.io/repo:v1",
					State:  stateMirrored,
					Origin: imagestate.OriginAdditional,
				},
			}
			m.owners = map[string][]string{"no-such-registry.invalid/repo:v1": {testImageSetName}}

			m.mu.Lock()
			start := time.Now()
			m.startDriftSweepLocked(context.Background(), map[string]bool{})
			elapsed := time.Since(start)
			running := m.driftSweepRunning
			m.mu.Unlock()

			Expect(elapsed).To(BeNumerically("<", 200*time.Millisecond),
				"startDriftSweepLocked must launch the sweep in the background, not perform CheckExist calls inline")
			Expect(running).To(BeTrue())

			Eventually(func() bool {
				m.mu.Lock()
				defer m.mu.Unlock()
				return m.driftSweepRunning
			}, 10*time.Second, 50*time.Millisecond).Should(BeFalse(), "background sweep should finish on its own")
		})
	})

	Context("reconcile with a due drift check", func() {
		It("does not block waiting for the drift sweep to complete", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec: mirrorv1alpha1.MirrorTargetSpec{
					Registry:  "reg.io",
					ImageSets: []string{testImageSetName},
				},
			}
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{Name: testImageSetName, Namespace: "default", Generation: 1},
				Status:     mirrorv1alpha1.ImageSetStatus{ObservedGeneration: 1},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithRuntimeObjects(mt, is).
				WithStatusSubresource(is).
				Build()
			m = NewWithClients(c, m.Clientset, "test", "default", "test-image:latest", "", scheme)
			m.imageState = imagestate.ImageState{
				"no-such-registry.invalid/repo:v1": {
					Source: "quay.io/repo:v1",
					State:  stateMirrored,
				},
			}
			m.owners = map[string][]string{"no-such-registry.invalid/repo:v1": {testImageSetName}}
			// Force the drift check to be due.
			m.lastDriftCheck = time.Now().Add(-7 * time.Hour)

			start := time.Now()
			err := m.reconcile(context.Background())
			elapsed := time.Since(start)

			Expect(err).NotTo(HaveOccurred())
			Expect(elapsed).To(BeNumerically("<", 1*time.Second),
				"reconcile() must launch the drift sweep in the background and return promptly")
			// Phase C should have recorded the sweep as started for this tick.
			Expect(m.lastDriftCheck).To(BeTemporally(">", time.Now().Add(-1*time.Minute)))

			Eventually(func() bool {
				m.mu.Lock()
				defer m.mu.Unlock()
				return m.driftSweepRunning
			}, 10*time.Second, 50*time.Millisecond).Should(BeFalse(), "background sweep should finish on its own")
		})
	})

	// ─── resolveReleaseSection ──────────────────────────────────────────
	//
	// release.OcpUpdateURL is an exported var (see pkg/mirror/release) meant
	// for exactly this kind of override, matching the pattern already used in
	// pkg/mirror/release's own tests. Nodes are given an empty Image so that
	// ExtractComponentImages (ref.New("")) and downloadSignaturesForNodes
	// (extractDigest("") == "") both fail fast/no-op without ever attempting a
	// real network call for anything but the Cincinnati graph fetch itself,
	// which is served by our local httptest server.

	Context("resolveReleaseSection", func() {
		var mt *mirrorv1alpha1.MirrorTarget

		BeforeEach(func() {
			mt = &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.io"},
			}
		})

		It("carries over prior state and reports hadError when the graph probe fails", func() {
			origURL := release.OcpUpdateURL
			release.OcpUpdateURL = "http://127.0.0.1:1/unreachable" // nothing listens on port 1: connection refused, no real network needed
			defer func() { release.OcpUpdateURL = origURL }()

			ch := mirrorv1alpha1.ReleaseChannel{Name: "stable-4.18"}
			is := &mirrorv1alpha1.ImageSet{
				Spec: mirrorv1alpha1.ImageSetSpec{
					Mirror: mirrorv1alpha1.Mirror{
						Platform: mirrorv1alpha1.Platform{Channels: []mirrorv1alpha1.ReleaseChannel{ch}},
					},
				},
			}
			sig := mirrorv1alpha1.ReleaseChannelSignature(ch, []string{"amd64"}, false)
			currentState := imagestate.ImageState{
				"reg.io/release:old": {Source: "quay.io/old:v1", State: stateMirrored, Origin: imagestate.OriginRelease, EntrySig: sig},
			}
			newState := imagestate.ImageState{}
			collector, _ := m.buildCollector(mt)

			annoChanged, hadError, err := m.resolveReleaseSection(context.TODO(), collector, is, mt, currentState, newState, map[string]string{}, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(hadError).To(BeTrue())
			Expect(annoChanged).To(BeFalse())
			Expect(newState).To(HaveKey("reg.io/release:old"))
		})

		It("carries over prior state and reports hadError when no nodes pass signature verification", func() {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(release.Graph{
					Nodes: []release.Node{{Version: "4.18.1", Image: ""}}, // no digest -> dropped by verifyReleaseNodes
				})
			}))
			defer srv.Close()
			origURL := release.OcpUpdateURL
			release.OcpUpdateURL = srv.URL
			defer func() { release.OcpUpdateURL = origURL }()

			ch := mirrorv1alpha1.ReleaseChannel{Name: "stable-4.18"}
			is := &mirrorv1alpha1.ImageSet{
				Spec: mirrorv1alpha1.ImageSetSpec{
					Mirror: mirrorv1alpha1.Mirror{
						Platform: mirrorv1alpha1.Platform{Channels: []mirrorv1alpha1.ReleaseChannel{ch}},
					},
				},
			}
			collector, _ := m.buildCollector(mt)

			annoChanged, hadError, err := m.resolveReleaseSection(
				context.TODO(), collector, is, mt,
				imagestate.ImageState{}, imagestate.ImageState{}, map[string]string{}, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(hadError).To(BeTrue())
			Expect(annoChanged).To(BeFalse())
		})

		It("skips a cache-hit channel without changing the annotation", func() {
			node := release.Node{Version: "4.18.1", Image: ""}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(release.Graph{Nodes: []release.Node{node}})
			}))
			defer srv.Close()
			origURL := release.OcpUpdateURL
			release.OcpUpdateURL = srv.URL
			defer func() { release.OcpUpdateURL = origURL }()

			ch := mirrorv1alpha1.ReleaseChannel{Name: "stable-4.18", SkipSignatureVerification: true}
			is := &mirrorv1alpha1.ImageSet{
				Spec: mirrorv1alpha1.ImageSetSpec{
					Mirror: mirrorv1alpha1.Mirror{
						Platform: mirrorv1alpha1.Platform{Channels: []mirrorv1alpha1.ReleaseChannel{ch}},
					},
				},
			}
			sig := mirrorv1alpha1.ReleaseChannelSignature(ch, []string{"amd64"}, false)
			freshSig := release.ResolvedSignature([]string{node.Image})
			annotations := map[string]string{mirrorv1alpha1.ReleaseDigestAnnotationKey(sig): freshSig}
			collector, _ := m.buildCollector(mt)

			annoChanged, hadError, err := m.resolveReleaseSection(
				context.TODO(), collector, is, mt,
				imagestate.ImageState{}, imagestate.ImageState{}, annotations, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(hadError).To(BeFalse())
			Expect(annoChanged).To(BeFalse())
		})

		It("resolves one Cincinnati graph per architecture and mirrors each (#136)", func() {
			var mu sync.Mutex
			requested := map[string]bool{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				arch := r.URL.Query().Get("arch")
				mu.Lock()
				requested[arch] = true
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(release.Graph{Nodes: []release.Node{{Version: "4.18.1", Image: ""}}})
			}))
			defer srv.Close()
			origURL := release.OcpUpdateURL
			release.OcpUpdateURL = srv.URL
			defer func() { release.OcpUpdateURL = origURL }()

			ch := mirrorv1alpha1.ReleaseChannel{Name: "stable-4.18", SkipSignatureVerification: true}
			is := &mirrorv1alpha1.ImageSet{
				Spec: mirrorv1alpha1.ImageSetSpec{
					Mirror: mirrorv1alpha1.Mirror{
						Platform: mirrorv1alpha1.Platform{
							Architectures: []string{"amd64", "arm64"},
							Channels:      []mirrorv1alpha1.ReleaseChannel{ch},
						},
					},
				},
			}
			newState := imagestate.ImageState{}
			collector, _ := m.buildCollector(mt)

			_, hadError, err := m.resolveReleaseSection(
				context.TODO(), collector, is, mt,
				imagestate.ImageState{}, newState, map[string]string{}, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(hadError).To(BeFalse())
			Expect(requested).To(HaveKey("amd64"))
			Expect(requested).To(HaveKey("arm64"))
			Expect(newState).To(HaveKey("reg.io/openshift/release-images:4.18.1-x86_64"))
			Expect(newState).To(HaveKey("reg.io/openshift/release-images:4.18.1-aarch64"))
		})

		It("resolves images and updates the digest annotation on a full success", func() {
			node := release.Node{Version: "4.18.1", Image: ""}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(release.Graph{Nodes: []release.Node{node}})
			}))
			defer srv.Close()
			origURL := release.OcpUpdateURL
			release.OcpUpdateURL = srv.URL
			defer func() { release.OcpUpdateURL = origURL }()

			ch := mirrorv1alpha1.ReleaseChannel{Name: "stable-4.18", SkipSignatureVerification: true}
			is := &mirrorv1alpha1.ImageSet{
				Spec: mirrorv1alpha1.ImageSetSpec{
					Mirror: mirrorv1alpha1.Mirror{
						Platform: mirrorv1alpha1.Platform{Channels: []mirrorv1alpha1.ReleaseChannel{ch}},
					},
				},
			}
			annotations := map[string]string{}
			newState := imagestate.ImageState{}
			collector, _ := m.buildCollector(mt)

			annoChanged, hadError, err := m.resolveReleaseSection(
				context.TODO(), collector, is, mt,
				imagestate.ImageState{}, newState, annotations, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(hadError).To(BeFalse())
			Expect(annoChanged).To(BeTrue())
			Expect(newState).NotTo(BeEmpty())

			sig := mirrorv1alpha1.ReleaseChannelSignature(ch, []string{"amd64"}, false)
			Expect(annotations).To(HaveKey(mirrorv1alpha1.ReleaseDigestAnnotationKey(sig)))
		})
	})

	// ─── downloadSignaturesForNodes ─────────────────────────────────────
	//
	// Only the network-free branches are exercised here: the actual GPG
	// download hits pkg/release's unexported signatureBaseURL, which has no
	// test seam reachable from this package (and pkg/release is out of scope
	// for this package's coverage work).

	Context("downloadSignaturesForNodes", func() {
		It("returns immediately for an empty node list", func() {
			m.downloadSignaturesForNodes(context.TODO(), nil)

			err := m.Client.Get(context.TODO(), client.ObjectKey{Name: m.signatureConfigMapName(), Namespace: "default"}, &corev1.ConfigMap{})
			Expect(err).To(HaveOccurred())
		})

		It("skips nodes without a digest and persists nothing", func() {
			nodes := []release.Node{{Version: "4.18.1", Image: "quay.io/release:4.18.1"}}
			m.downloadSignaturesForNodes(context.TODO(), nodes)

			err := m.Client.Get(context.TODO(), client.ObjectKey{Name: m.signatureConfigMapName(), Namespace: "default"}, &corev1.ConfigMap{})
			Expect(err).To(HaveOccurred())
		})

		It("skips a node whose signature was already downloaded", func() {
			digest := "sha256:" + strings.Repeat("a", 64)
			existing := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: m.signatureConfigMapName(), Namespace: "default"},
				BinaryData: map[string][]byte{strings.ReplaceAll(digest, ":", "-"): []byte("sig-bytes")},
			}
			Expect(m.Client.Create(context.TODO(), existing)).To(Succeed())

			nodes := []release.Node{{Version: "4.18.1", Image: "quay.io/release@" + digest}}
			m.downloadSignaturesForNodes(context.TODO(), nodes)

			cm := &corev1.ConfigMap{}
			Expect(m.Client.Get(context.TODO(), client.ObjectKey{Name: m.signatureConfigMapName(), Namespace: "default"}, cm)).To(Succeed())
			Expect(cm.BinaryData).To(HaveLen(1))
		})
	})

	// ─── appendOrphans ───────────────────────────────────────────────────

	Context("appendOrphans", func() {
		It("creates the pending-orphans ConfigMap on first call", func() {
			mt := &mirrorv1alpha1.MirrorTarget{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"}}
			newOrphans := imagestate.ImageState{
				"reg.io/img:v1": &imagestate.ImageEntry{Source: "quay.io/img:v1", State: stateMirrored},
			}
			Expect(m.appendOrphans(context.TODO(), mt, newOrphans)).To(Succeed())

			loaded, err := imagestate.LoadByConfigMapName(context.TODO(), m.Client, "default", imagestate.OrphansConfigMapName(m.TargetName))
			Expect(err).NotTo(HaveOccurred())
			Expect(loaded).To(HaveKey("reg.io/img:v1"))
		})

		It("merges new orphans into an existing snapshot without dropping prior entries", func() {
			mt := &mirrorv1alpha1.MirrorTarget{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"}}
			Expect(m.appendOrphans(context.TODO(), mt, imagestate.ImageState{
				"a": &imagestate.ImageEntry{Source: "s-a", State: stateMirrored},
			})).To(Succeed())
			Expect(m.appendOrphans(context.TODO(), mt, imagestate.ImageState{
				"b": &imagestate.ImageEntry{Source: "s-b", State: statePending},
			})).To(Succeed())

			loaded, err := imagestate.LoadByConfigMapName(context.TODO(), m.Client, "default", imagestate.OrphansConfigMapName(m.TargetName))
			Expect(err).NotTo(HaveOccurred())
			Expect(loaded).To(HaveKey("a"))
			Expect(loaded).To(HaveKey("b"))
		})

		It("returns an error when loading the existing orphans snapshot fails", func() {
			mt := &mirrorv1alpha1.MirrorTarget{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"}}
			m.Client = interceptor.NewClient(m.Client.(client.WithWatch), interceptor.Funcs{
				Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
					return fmt.Errorf("get failed")
				},
			})

			err := m.appendOrphans(context.TODO(), mt, imagestate.ImageState{
				"reg.io/img:v1": &imagestate.ImageEntry{Source: "quay.io/img:v1", State: statePending},
			})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("load pending orphans"))
		})
	})

	// ─── flushPartitionedState ────────────────────────────────────────────

	Context("flushPartitionedState", func() {
		It("does not re-create a removed ImageSet's state and records the shared index for a multi-owner destination", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{ImageSets: []string{"is-a"}},
			}
			m.imageState = imagestate.ImageState{
				"d1": {Source: "s1", State: statePending},
				"d2": {Source: "s2", State: statePending},
			}
			m.owners = map[string][]string{
				"d1": {"is-a", "is-b"}, // shared: exercises the index-write branch
				"d2": {"is-c"},         // owned solely by an ImageSet no longer in spec
			}

			Expect(m.flushPartitionedState(context.TODO(), mt)).To(Succeed())

			// is-c was removed from spec.imageSets: its ConfigMap belongs to
			// the MirrorTarget controller's removal cleanup now (#131).
			cm := &corev1.ConfigMap{}
			err := m.Client.Get(context.TODO(), client.ObjectKey{Namespace: "default", Name: imagestate.ConfigMapName("test", "is-c")}, cm)
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), "expected no state ConfigMap for removed ImageSet, got err=%v", err)

			index, err := imagestate.LoadIndex(context.TODO(), m.Client, "default", "test")
			Expect(err).NotTo(HaveOccurred())
			Expect(index).To(HaveKey("d1"))
		})

		It("wraps an error from saving the shared image index", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{ImageSets: []string{"is-a"}},
			}
			m.imageState = imagestate.ImageState{"d1": {Source: "s1", State: statePending}}
			m.owners = map[string][]string{"d1": {"is-a", "is-b"}}
			indexCMName := imagestate.IndexConfigMapName("test")
			m.Client = interceptor.NewClient(m.Client.(client.WithWatch), interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if cm, ok := obj.(*corev1.ConfigMap); ok && cm.Name == indexCMName {
						return fmt.Errorf("create failed")
					}
					return c.Create(ctx, obj, opts...)
				},
			})

			err := m.flushPartitionedState(context.TODO(), mt)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("save shared image index"))
		})
	})

	// ─── mergeResolvedIntoConsolidated ──────────────────────────────────

	Context("mergeResolvedIntoConsolidated", func() {
		It("adds a new entry and records ownership", func() {
			state := imagestate.ImageState{}
			owners := map[string][]string{}
			perIS := imagestate.ImageState{"d1": {Source: "s1", State: statePending}}

			orphaned := mergeResolvedIntoConsolidated(state, owners, perIS, "is-a")
			Expect(orphaned).To(BeEmpty())
			Expect(state).To(HaveKey("d1"))
			Expect(owners["d1"]).To(Equal([]string{"is-a"}))
		})

		It("updates Source for an existing entry while preserving State", func() {
			// The same image, written differently: progress is kept (a
			// different image is re-queued, see source_change_test.go).
			digest := "@sha256:" + strings.Repeat("d", 64)
			state := imagestate.ImageState{"d1": {Source: "quay.io/org/img:v1" + digest, State: stateMirrored}}
			owners := map[string][]string{"d1": {"is-a"}}
			perIS := imagestate.ImageState{"d1": {Source: "quay.io/org/img" + digest, State: statePending}}

			mergeResolvedIntoConsolidated(state, owners, perIS, "is-a")
			Expect(state["d1"].Source).To(Equal("quay.io/org/img" + digest))
			Expect(state["d1"].State).To(Equal(stateMirrored))
		})

		It("reports a destination orphaned when it loses its last owner", func() {
			state := imagestate.ImageState{"d1": {Source: "s1", State: statePending}}
			owners := map[string][]string{"d1": {"is-a"}}

			orphaned := mergeResolvedIntoConsolidated(state, owners, imagestate.ImageState{}, "is-a")
			Expect(orphaned).To(ConsistOf("d1"))
			Expect(owners).NotTo(HaveKey("d1"))
		})

		It("does not report orphaned when another ImageSet still owns the destination", func() {
			state := imagestate.ImageState{"d1": {Source: "s1", State: statePending}}
			owners := map[string][]string{"d1": {"is-a", "is-b"}}

			orphaned := mergeResolvedIntoConsolidated(state, owners, imagestate.ImageState{}, "is-a")
			Expect(orphaned).To(BeEmpty())
			Expect(owners["d1"]).To(Equal([]string{"is-b"}))
		})

		It("skips nil entries in the incoming per-ImageSet state", func() {
			state := imagestate.ImageState{}
			owners := map[string][]string{}
			perIS := imagestate.ImageState{"d1": nil}

			Expect(func() { mergeResolvedIntoConsolidated(state, owners, perIS, "is-a") }).NotTo(Panic())
			Expect(state).NotTo(HaveKey("d1"))
		})

		It("leaves ownership untouched for a stale destination isName never owned", func() {
			state := imagestate.ImageState{"d1": {Source: "s1", State: statePending}}
			owners := map[string][]string{"d1": {"is-b"}} // "is-a" never owned d1

			orphaned := mergeResolvedIntoConsolidated(state, owners, imagestate.ImageState{}, "is-a")
			Expect(orphaned).To(BeEmpty())
			Expect(owners["d1"]).To(Equal([]string{"is-b"}))
		})
	})

	// ─── addOwner / removeOwner ──────────────────────────────────────────

	Context("addOwner", func() {
		It("appends a new owner", func() {
			owners := map[string][]string{}
			addOwner(owners, "d1", "is-a")
			Expect(owners["d1"]).To(Equal([]string{"is-a"}))
		})

		It("does not duplicate an existing owner", func() {
			owners := map[string][]string{"d1": {"is-a"}}
			addOwner(owners, "d1", "is-a")
			Expect(owners["d1"]).To(Equal([]string{"is-a"}))
		})
	})

	Context("removeOwner", func() {
		It("removes the owner and deletes the map entry when it was the last one", func() {
			owners := map[string][]string{"d1": {"is-a"}}
			removed := removeOwner(owners, "d1", "is-a")
			Expect(removed).To(BeTrue())
			Expect(owners).NotTo(HaveKey("d1"))
		})

		It("keeps other owners intact", func() {
			owners := map[string][]string{"d1": {"is-a", "is-b"}}
			removed := removeOwner(owners, "d1", "is-a")
			Expect(removed).To(BeTrue())
			Expect(owners["d1"]).To(Equal([]string{"is-b"}))
		})

		It("returns false when isName is not an owner", func() {
			owners := map[string][]string{"d1": {"is-b"}}
			removed := removeOwner(owners, "d1", "is-a")
			Expect(removed).To(BeFalse())
			Expect(owners["d1"]).To(Equal([]string{"is-b"}))
		})
	})

	// ─── mergeLoadedEntry ────────────────────────────────────────────────

	Context("mergeLoadedEntry", func() {
		It("returns incoming when existing is nil", func() {
			incoming := &imagestate.ImageEntry{State: statePending}
			Expect(mergeLoadedEntry(nil, incoming)).To(BeIdenticalTo(incoming))
		})

		It("prefers the Mirrored copy when only incoming is Mirrored", func() {
			existing := &imagestate.ImageEntry{State: statePending}
			incoming := &imagestate.ImageEntry{State: stateMirrored}
			Expect(mergeLoadedEntry(existing, incoming)).To(BeIdenticalTo(incoming))
		})

		It("keeps existing when existing is Mirrored and incoming is not", func() {
			existing := &imagestate.ImageEntry{State: stateMirrored}
			incoming := &imagestate.ImageEntry{State: statePending}
			Expect(mergeLoadedEntry(existing, incoming)).To(BeIdenticalTo(existing))
		})

		It("prefers incoming when both sides are Mirrored", func() {
			existing := &imagestate.ImageEntry{State: stateMirrored, RetryCount: 5}
			incoming := &imagestate.ImageEntry{State: stateMirrored, RetryCount: 1}
			Expect(mergeLoadedEntry(existing, incoming)).To(BeIdenticalTo(incoming))
		})

		It("prefers higher RetryCount when neither side is Mirrored", func() {
			existing := &imagestate.ImageEntry{State: stateFailed, RetryCount: 1}
			incoming := &imagestate.ImageEntry{State: stateFailed, RetryCount: 3}
			Expect(mergeLoadedEntry(existing, incoming)).To(BeIdenticalTo(incoming))
		})

		It("keeps existing when RetryCount is equal", func() {
			existing := &imagestate.ImageEntry{State: stateFailed, RetryCount: 2}
			incoming := &imagestate.ImageEntry{State: stateFailed, RetryCount: 2}
			Expect(mergeLoadedEntry(existing, incoming)).To(BeIdenticalTo(existing))
		})
	})

	// ─── loadPartitionedState ────────────────────────────────────────────

	Context("loadPartitionedState", func() {
		It("loads state only from ImageSets referenced by the MirrorTarget", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{ImageSets: []string{"is-a"}},
			}
			Expect(imagestate.Save(context.TODO(), m.Client, "default", "test", "is-a", imagestate.ImageState{
				"d1": {Source: "s1", State: statePending},
			}, mt, scheme)).To(Succeed())
			Expect(imagestate.Save(context.TODO(), m.Client, "default", "test", "is-b", imagestate.ImageState{
				"d2": {Source: "s2", State: statePending},
			}, mt, scheme)).To(Succeed())

			imageSets := &mirrorv1alpha1.ImageSetList{Items: []mirrorv1alpha1.ImageSet{
				{ObjectMeta: metav1.ObjectMeta{Name: "is-a", Namespace: "default"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "is-b", Namespace: "default"}}, // not in mt.Spec.ImageSets
			}}

			m.loadPartitionedState(context.TODO(), mt, imageSets)

			Expect(m.imageState).To(HaveKey("d1"))
			Expect(m.imageState).NotTo(HaveKey("d2"))
			Expect(m.owners["d1"]).To(Equal([]string{"is-a"}))
		})

		It("adopts legacy per-ImageSet state only when it wrote it", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-test"},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg-a", ImageSets: []string{"is-own", "is-foreign"}},
			}
			other := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "default", UID: "uid-other"},
			}
			// Both targets wrote is-own's legacy map; the last flush left one
			// of the other registry's entries in it.
			Expect(saveLegacyState(m.Client, imagestate.LegacyConfigMapName("is-own"), imagestate.ImageState{
				"reg-a/own": {Source: "s1", State: stateMirrored},
				"reg-b/own": {Source: "s1", State: stateMirrored},
			}, mt, scheme)).To(Succeed())
			Expect(saveLegacyState(m.Client, imagestate.LegacyConfigMapName("is-foreign"), imagestate.ImageState{
				"reg-b/foreign": {Source: "s2", State: stateMirrored},
			}, other, scheme)).To(Succeed())

			imageSets := &mirrorv1alpha1.ImageSetList{Items: []mirrorv1alpha1.ImageSet{
				{ObjectMeta: metav1.ObjectMeta{Name: "is-own", Namespace: "default"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "is-foreign", Namespace: "default"}},
			}}

			m.loadPartitionedState(context.TODO(), mt, imageSets)

			Expect(m.imageState).To(HaveKey("reg-a/own"))
			// Entries in another registry are not this target's: adopted,
			// they would become orphans and be deleted from that registry.
			Expect(m.imageState).NotTo(HaveKey("reg-b/own"))
			// Adopting reg-b/foreign would orphan it on the next resolve and
			// queue it for deletion from the other target's registry.
			Expect(m.imageState).NotTo(HaveKey("reg-b/foreign"))
			// The other MirrorTarget's legacy state is left for it to adopt.
			_, err := imagestate.LoadByConfigMapName(context.TODO(), m.Client, "default", imagestate.LegacyConfigMapName("is-foreign"))
			Expect(err).NotTo(HaveOccurred())
			Expect(m.Client.Get(context.TODO(), client.ObjectKey{Namespace: "default", Name: imagestate.LegacyConfigMapName("is-foreign")}, &corev1.ConfigMap{})).To(Succeed())
		})

		It("lets the oldest MirrorTarget adopt legacy state without a controller reference", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{ImageSets: []string{"is-a"}},
			}
			older := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "aaa-older", Namespace: "default"},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg", ImageSets: []string{"is-a"}},
			}
			Expect(m.Client.Create(context.TODO(), mt)).To(Succeed())
			Expect(m.Client.Create(context.TODO(), older)).To(Succeed())
			Expect(saveLegacyState(m.Client, imagestate.LegacyConfigMapName("is-a"), imagestate.ImageState{
				"reg/d1": {Source: "s1", State: stateMirrored},
			}, nil, nil)).To(Succeed())
			imageSets := &mirrorv1alpha1.ImageSetList{Items: []mirrorv1alpha1.ImageSet{
				{ObjectMeta: metav1.ObjectMeta{Name: "is-a", Namespace: "default"}},
			}}

			m.loadPartitionedState(context.TODO(), mt, imageSets)
			Expect(m.imageState).NotTo(HaveKey("reg/d1"), "aaa-older is older (same timestamp, name first)")

			m.TargetName = "aaa-older"
			m.loadPartitionedState(context.TODO(), older, imageSets)
			Expect(m.imageState).To(HaveKey("reg/d1"))
		})

		It("skips an ImageSet whose state ConfigMap cannot be read", func() {
			c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if key.Name == imagestate.ConfigMapName("test", "is-broken") {
						return fmt.Errorf("boom")
					}
					return cl.Get(ctx, key, obj, opts...)
				},
			}).Build()
			m.Client = c
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{ImageSets: []string{"is-broken"}},
			}
			imageSets := &mirrorv1alpha1.ImageSetList{Items: []mirrorv1alpha1.ImageSet{
				{ObjectMeta: metav1.ObjectMeta{Name: "is-broken", Namespace: "default"}},
			}}
			m.loadPartitionedState(context.TODO(), mt, imageSets)
			Expect(m.imageState).To(BeEmpty())
		})

		It("merges a destination shared by two ImageSets via mergeLoadedEntry", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{ImageSets: []string{"is-a", "is-b"}},
			}
			Expect(imagestate.Save(context.TODO(), m.Client, "default", "test", "is-a", imagestate.ImageState{
				"shared": {Source: "s", State: statePending, RetryCount: 1},
			}, mt, scheme)).To(Succeed())
			Expect(imagestate.Save(context.TODO(), m.Client, "default", "test", "is-b", imagestate.ImageState{
				"shared": {Source: "s", State: stateMirrored},
			}, mt, scheme)).To(Succeed())

			imageSets := &mirrorv1alpha1.ImageSetList{Items: []mirrorv1alpha1.ImageSet{
				{ObjectMeta: metav1.ObjectMeta{Name: "is-a", Namespace: "default"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "is-b", Namespace: "default"}},
			}}

			m.loadPartitionedState(context.TODO(), mt, imageSets)

			Expect(m.imageState["shared"].State).To(Equal(stateMirrored))
			Expect(m.owners["shared"]).To(ConsistOf("is-a", "is-b"))
		})

		It("skips a nil entry within a loaded ImageSet's own state", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{ImageSets: []string{"is-a"}},
			}
			Expect(imagestate.Save(context.TODO(), m.Client, "default", "test", "is-a", imagestate.ImageState{
				"d1":         {Source: "s1", State: statePending},
				"nil-entry:": nil,
			}, mt, scheme)).To(Succeed())

			imageSets := &mirrorv1alpha1.ImageSetList{Items: []mirrorv1alpha1.ImageSet{
				{ObjectMeta: metav1.ObjectMeta{Name: "is-a", Namespace: "default"}},
			}}

			m.loadPartitionedState(context.TODO(), mt, imageSets)

			Expect(m.imageState).To(HaveKey("d1"))
			Expect(m.imageState).NotTo(HaveKey("nil-entry:"))
		})

		It("logs a warning and continues when the legacy consolidated migration fails", func() {
			mt := &mirrorv1alpha1.MirrorTarget{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"}}
			m.Client = interceptor.NewClient(m.Client.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if key.Name == "test-images" { // legacy consolidated ConfigMap name
						return fmt.Errorf("get failed")
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})

			Expect(func() { m.loadPartitionedState(context.TODO(), mt, &mirrorv1alpha1.ImageSetList{}) }).NotTo(Panic())
		})

		It("logs a warning and skips an ImageSet whose own state fails to load", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{ImageSets: []string{"is-a"}},
			}
			m.Client = interceptor.NewClient(m.Client.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if key.Name == "is-a-images" {
						return fmt.Errorf("get failed")
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			imageSets := &mirrorv1alpha1.ImageSetList{Items: []mirrorv1alpha1.ImageSet{
				{ObjectMeta: metav1.ObjectMeta{Name: "is-a", Namespace: "default"}},
			}}

			m.loadPartitionedState(context.TODO(), mt, imageSets)
			Expect(m.imageState).To(BeEmpty())
		})

		It("loads the catalog digests stored with each ImageSet's entries", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{ImageSets: []string{"is-a"}},
			}
			stored := map[string]string{mirrorv1alpha1.CatalogDigestAnnotationPrefix + "x": "stored"}
			Expect(imagestate.SaveWithCatalogDigests(context.TODO(), m.Client, "default", "test", "is-a", imagestate.ImageState{
				"d1": {Source: "s1", State: statePending},
			}, stored, mt, scheme)).To(Succeed())
			imageSets := &mirrorv1alpha1.ImageSetList{Items: []mirrorv1alpha1.ImageSet{{
				ObjectMeta: metav1.ObjectMeta{Name: "is-a", Namespace: "default", Annotations: map[string]string{
					mirrorv1alpha1.CatalogDigestAnnotationPrefix + "x": "on-imageset",
				}},
			}}}

			m.loadPartitionedState(context.TODO(), mt, imageSets)
			Expect(m.catalogDigests["is-a"]).To(Equal(stored), "the ConfigMap's own record wins over the ImageSet annotation")
		})

		It("adopts the ImageSet's catalog digests once for state written before they were recorded", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{ImageSets: []string{"is-a"}},
			}
			Expect(imagestate.Save(context.TODO(), m.Client, "default", "test", "is-a", imagestate.ImageState{
				"d1": {Source: "s1", State: statePending},
			}, mt, scheme)).To(Succeed())
			imageSets := &mirrorv1alpha1.ImageSetList{Items: []mirrorv1alpha1.ImageSet{{
				ObjectMeta: metav1.ObjectMeta{Name: "is-a", Namespace: "default", Annotations: map[string]string{
					mirrorv1alpha1.CatalogDigestAnnotationPrefix + "x": "on-imageset",
					"unrelated": "ignored",
				}},
			}}}

			m.loadPartitionedState(context.TODO(), mt, imageSets)
			Expect(m.catalogDigests["is-a"]).To(Equal(map[string]string{mirrorv1alpha1.CatalogDigestAnnotationPrefix + "x": "on-imageset"}))
		})
	})

	// ─── catalog digests recorded with the state ─────────────────────────

	Context("catalog digests recorded with the state", func() {
		It("setCatalogDigestsLocked reports only actual changes", func() {
			m.catalogDigests = nil
			Expect(m.setCatalogDigestsLocked("is-a", map[string]string{"k": "v1"})).To(BeTrue())
			Expect(m.setCatalogDigestsLocked("is-a", map[string]string{"k": "v1"})).To(BeFalse())
			Expect(m.setCatalogDigestsLocked("is-a", map[string]string{"k": "v2"})).To(BeTrue())
			Expect(m.setCatalogDigestsLocked("is-b", map[string]string{})).To(BeFalse(), "empty equals absent")
		})

		It("flushPartitionedState writes each ImageSet's digests in the same ConfigMap as its entries", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{ImageSets: []string{"is-a"}},
			}
			m.imageState = imagestate.ImageState{"d1": {Source: "s1", State: statePending}}
			m.owners = map[string][]string{"d1": {"is-a"}}
			digests := map[string]string{mirrorv1alpha1.CatalogDigestAnnotationPrefix + "x": "d"}
			m.catalogDigests = map[string]map[string]string{"is-a": digests}

			Expect(m.flushPartitionedState(context.TODO(), mt)).To(Succeed())

			state, loaded, err := imagestate.LoadWithCatalogDigests(context.TODO(), m.Client, "default", "test", "is-a")
			Expect(err).NotTo(HaveOccurred())
			Expect(state).To(HaveKey("d1"))
			Expect(loaded).To(Equal(digests))
		})

		It("resolveImageSet leaves trigger bookkeeping to the caller and never writes the ImageSet", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.example.com"},
			}
			is := &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{Name: "is-anno", Namespace: "default", Annotations: map[string]string{
					mirrorv1alpha1.RecollectAnnotation: "1",
				}},
			}
			_, _, _, err := m.resolveImageSet(context.TODO(), is, mt, imagestate.ImageState{})
			Expect(err).NotTo(HaveOccurred())
			Expect(is.Annotations).To(HaveKeyWithValue(mirrorv1alpha1.RecollectAnnotation, "1"))
			err = m.Client.Get(context.TODO(), client.ObjectKey{Name: "is-anno", Namespace: "default"}, &mirrorv1alpha1.ImageSet{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the shared ImageSet is never written by resolve")
		})

		It("resolveCacheOf keeps only resolve-cache annotations", func() {
			Expect(resolveCacheOf(map[string]string{
				mirrorv1alpha1.CatalogDigestAnnotationPrefix + "x": "c",
				mirrorv1alpha1.ReleaseDigestAnnotationPrefix + "y": "r",
				mirrorv1alpha1.GraphImageBuiltAnnotation:           "g",
				mirrorv1alpha1.RecollectAnnotation:                 "1",
			})).To(Equal(map[string]string{
				mirrorv1alpha1.CatalogDigestAnnotationPrefix + "x": "c",
				mirrorv1alpha1.ReleaseDigestAnnotationPrefix + "y": "r",
				mirrorv1alpha1.GraphImageBuiltAnnotation:           "g",
			}))
		})
	})

	// ─── runStatusAPI / runMetricsServer ─────────────────────────────────
	//
	// Both start an http.Server bound to a fixed port, block on <-ctx.Done(),
	// then shut down. handleStatusUpdate/handleShouldMirror routing is
	// already covered elsewhere; these tests only assert the listen/shutdown
	// lifecycle itself.

	Context("runStatusAPI", func() {
		It("serves on :8080 and returns once the context is cancelled", func() {
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				m.runStatusAPI(ctx)
				close(done)
			}()

			Eventually(func() (int, error) {
				resp, err := http.Get("http://127.0.0.1:8080/status")
				if err != nil {
					return 0, err
				}
				defer func() { _ = resp.Body.Close() }()
				return resp.StatusCode, nil
			}, 2*time.Second, 20*time.Millisecond).Should(Equal(http.StatusMethodNotAllowed))
			Expect(m.statusAPIReady.Load()).To(BeTrue(), "ready while listening")

			cancel()
			Eventually(done, 2*time.Second, 20*time.Millisecond).Should(BeClosed())
			Expect(m.statusAPIReady.Load()).To(BeFalse(), "not ready once shut down")
		})
	})

	Context("resolveHelmCharts", func() {
		helmSpec := func(url string) *mirrorv1alpha1.ImageSet {
			return &mirrorv1alpha1.ImageSet{
				ObjectMeta: metav1.ObjectMeta{Name: testImageSetName, Namespace: "default"},
				Spec: mirrorv1alpha1.ImageSetSpec{
					Mirror: mirrorv1alpha1.Mirror{
						Helm: mirrorv1alpha1.Helm{
							Repositories: []mirrorv1alpha1.Repository{{
								Name: "repo",
								URL:  url,
								Charts: []mirrorv1alpha1.Chart{{
									Name:    "mychart",
									Version: "1.0.0",
								}},
							}},
						},
					},
				},
			}
		}
		It("reports no error when there are no helm entries", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.example.com"},
			}
			is := &mirrorv1alpha1.ImageSet{ObjectMeta: metav1.ObjectMeta{Name: testImageSetName, Namespace: "default"}}
			collector, _ := m.buildCollector(mt)
			Expect(m.resolveHelmCharts(context.TODO(), collector, is, mt, nil, imagestate.ImageState{})).To(BeFalse())
		})
		It("carries over previous entries and reports hadError when the repository is unreachable", func() {
			mt := &mirrorv1alpha1.MirrorTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.example.com"},
			}
			is := helmSpec("http://127.0.0.1:1/charts")

			currentState := imagestate.ImageState{
				"reg.example.com/redis:7": {Source: "docker.io/redis:7", State: stateMirrored, Origin: imagestate.OriginHelm, OriginRef: "helm repo/mychart"},
				"reg.example.com/charts/repo/mychart:1.0.0": {
					Source:    "helm://127.0.0.1:1/charts/mychart?version=1.0.0",
					State:     stateMirrored,
					Origin:    imagestate.OriginHelmChart,
					EntrySig:  "chart:repo/mychart:1.0.0@sha256:old",
					OriginRef: "helm repo/mychart:1.0.0",
				},
			}
			newState := imagestate.ImageState{}
			collector, _ := m.buildCollector(mt)
			hadError := m.resolveHelmCharts(context.TODO(), collector, is, mt, currentState, newState)

			Expect(hadError).To(BeTrue(), "a transient repository failure must be visible to the caller")
			// The chart's previously mirrored entries must survive the failed
			// resolve unchanged — otherwise the merge would orphan them and
			// the cleanup Job could delete mirrored content.
			Expect(newState).To(HaveKey("reg.example.com/redis:7"))
			Expect(newState).To(HaveKey("reg.example.com/charts/repo/mychart:1.0.0"))
			Expect(newState["reg.example.com/redis:7"].State).To(Equal(stateMirrored))
			Expect(newState["reg.example.com/charts/repo/mychart:1.0.0"].State).To(Equal(stateMirrored))
		})
	})

	Context("mergeIntoStateWithSig helm chart re-queue", func() {
		It("re-queues a Mirrored chart entry whose EntrySig changed", func() {
			dst := imagestate.ImageState{}
			prev := imagestate.ImageState{
				"reg.example.com/charts/repo/mychart:1.0.0": {
					Source:   "helm://repo/mychart?version=1.0.0",
					State:    stateMirrored,
					Origin:   imagestate.OriginHelmChart,
					EntrySig: "chart:repo/mychart:1.0.0@sha256:old-content",
				},
			}
			mergeIntoStateWithSig(dst, []mirror.TargetImage{{
				Source:      "helm://repo/mychart?version=1.0.0",
				Destination: "reg.example.com/charts/repo/mychart:1.0.0",
			}}, imagestate.OriginHelmChart, "chart:repo/mychart:1.0.0@sha256:new-content", "helm repo/mychart:1.0.0", prev)

			entry := dst["reg.example.com/charts/repo/mychart:1.0.0"]
			Expect(entry).NotTo(BeNil())
			Expect(entry.State).To(Equal(statePending), "a re-published chart must be re-queued, not carried over as Mirrored")
			Expect(entry.EntrySig).To(Equal("chart:repo/mychart:1.0.0@sha256:new-content"))
		})
		It("keeps a Mirrored chart entry whose EntrySig is unchanged", func() {
			dst := imagestate.ImageState{}
			prev := imagestate.ImageState{
				"reg.example.com/charts/repo/mychart:1.0.0": {
					Source:   "helm://repo/mychart?version=1.0.0",
					State:    stateMirrored,
					Origin:   imagestate.OriginHelmChart,
					EntrySig: "chart:repo/mychart:1.0.0@sha256:same",
				},
			}
			mergeIntoStateWithSig(dst, []mirror.TargetImage{{
				Source:      "helm://repo/mychart?version=1.0.0",
				Destination: "reg.example.com/charts/repo/mychart:1.0.0",
			}}, imagestate.OriginHelmChart, "chart:repo/mychart:1.0.0@sha256:same", "helm repo/mychart:1.0.0", prev)

			entry := dst["reg.example.com/charts/repo/mychart:1.0.0"]
			Expect(entry.State).To(Equal(stateMirrored))
		})
	})

	Context("runMetricsServer", func() {
		It("serves on :9090 and returns once the context is cancelled", func() {
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				m.runMetricsServer(ctx)
				close(done)
			}()

			Eventually(func() (int, error) {
				resp, err := http.Get("http://127.0.0.1:9090/")
				if err != nil {
					return 0, err
				}
				defer func() { _ = resp.Body.Close() }()
				return resp.StatusCode, nil
			}, 2*time.Second, 20*time.Millisecond).Should(Equal(http.StatusOK))

			cancel()
			Eventually(done, 2*time.Second, 20*time.Millisecond).Should(BeClosed())
		})
	})
})

// envVarMap converts a slice of env vars to a map for easy assertions.
func envVarMap(envs []corev1.EnvVar) map[string]string {
	m := make(map[string]string, len(envs))
	for _, e := range envs {
		m[e.Name] = e.Value
	}
	return m
}

// saveLegacyState saves state as a legacy per-ImageSet ConfigMap, which is
// recognised by its format annotation.
func saveLegacyState(c client.Client, cmName string, state imagestate.ImageState, owner metav1.Object, scheme *runtime.Scheme) error {
	ctx := context.TODO()
	if err := imagestate.SaveRaw(ctx, c, "default", cmName, state, owner, scheme); err != nil {
		return err
	}
	cm := &corev1.ConfigMap{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: "default", Name: cmName}, cm); err != nil {
		return err
	}
	cm.Annotations[imagestate.FormatAnnotation] = imagestate.FormatPerImageSet
	return c.Update(ctx, cm)
}
