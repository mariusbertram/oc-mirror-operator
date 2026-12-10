package controller

import (
	"context"
	"crypto/rand"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/imagestate"
)

// imagestate.MaxConfigMapDataBytes must match what the real API server
// accepts: the manager rejects larger states itself (#296), so a limit that
// is too high would only surface as an opaque API error, and one that is too
// low would refuse states the cluster could hold.
var _ = Describe("ConfigMap size limit", func() {
	const key = "images.json.gz"

	configMapWith := func(name string, size int) *corev1.ConfigMap {
		data := make([]byte, size) // the API server counts values only
		_, err := rand.Read(data)
		Expect(err).NotTo(HaveOccurred())
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			BinaryData: map[string][]byte{key: data},
		}
	}

	It("accepts state up to imagestate.MaxConfigMapDataBytes and rejects more", func() {
		ctx := context.Background()
		atLimit := configMapWith("imagestate-limit-at", imagestate.MaxConfigMapDataBytes)
		Expect(k8sClient.Create(ctx, atLimit)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, atLimit) })

		Expect(k8sClient.Create(ctx, configMapWith("imagestate-limit-over", imagestate.MaxConfigMapDataBytes+1))).NotTo(Succeed())
	})
})
