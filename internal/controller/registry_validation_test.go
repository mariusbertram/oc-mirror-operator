package controller

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
)

var _ = Describe("Registry validation", func() {
	DescribeTable("rejects an unusable registry",
		func(registry string) {
			meta := metav1.ObjectMeta{Name: "bad-registry", Namespace: "default"}
			err := k8sClient.Create(ctx, &mirrorv1alpha1.MirrorTarget{ObjectMeta: meta,
				Spec: mirrorv1alpha1.MirrorTargetSpec{Registry: registry}})
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "MirrorTarget: %v", err)
			err = k8sClient.Create(ctx, &mirrorv1alpha1.MirrorExport{ObjectMeta: meta,
				Spec: mirrorv1alpha1.MirrorExportSpec{Destination: mirrorv1alpha1.MirrorExportDestination{Registry: registry}}})
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "MirrorExport: %v", err)
		},
		Entry("empty", ""),
		Entry("with a scheme", "https://registry.example.com/mirror"),
	)
})
