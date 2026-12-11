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

package controller

import (
	"context"
	"encoding/json"
	"os"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	exportbuilder "github.com/mariusbertram/oc-mirror-operator/pkg/mirror/export/builder"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/resources"
)

func newMirrorExportReconciler() *MirrorExportReconciler {
	Expect(os.Setenv("OPERATOR_IMAGE", "test-controller:latest")).To(Succeed())
	mgr, err := exportbuilder.New()
	Expect(err).NotTo(HaveOccurred())
	return &MirrorExportReconciler{
		Client:         k8sClient,
		Scheme:         k8sClient.Scheme(),
		ExportBuildMgr: mgr,
	}
}

// deleteMirrorExportAndDerived removes a MirrorExport plus every resource the
// reconciler creates for it. envtest does not run a garbage collector
// controller, so owned objects are not cleaned up automatically when the
// owner is deleted — each test must do so explicitly to avoid leaking
// deterministically-named objects into the next test.
func deleteMirrorExportAndDerived(ctx context.Context, name string) {
	me := &mirrorv1alpha1.MirrorExport{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: "default"}, me); err == nil {
		_ = k8sClient.Delete(ctx, me)
	}

	saName := exportServiceAccountName(name)
	_ = k8sClient.Delete(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: saName, Namespace: "default"}})
	_ = k8sClient.Delete(ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: saName, Namespace: "default"}})
	_ = k8sClient.Delete(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: saName, Namespace: "default"}})
	_ = k8sClient.Delete(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: ArtifactsConfigMapName(name), Namespace: "default"}})
	_ = k8sClient.Delete(ctx, &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: exportbuilder.JobName(name), Namespace: "default"}})
}

var _ = Describe("MirrorExport Controller", func() {
	const (
		meTimeout  = 30 * time.Second
		meInterval = 250 * time.Millisecond
	)

	Context("Happy path", func() {
		const exportName = "me-happy"
		ctx := context.Background()
		namespacedName := types.NamespacedName{Name: exportName, Namespace: "default"}

		BeforeEach(func() {
			me := &mirrorv1alpha1.MirrorExport{
				ObjectMeta: metav1.ObjectMeta{Name: exportName, Namespace: "default"},
				Spec: mirrorv1alpha1.MirrorExportSpec{
					Mirror: mirrorv1alpha1.Mirror{
						AdditionalImages: []mirrorv1alpha1.AdditionalImage{{Name: "quay.io/foo/bar:v1"}},
					},
					Destination: mirrorv1alpha1.MirrorExportDestination{Registry: "registry.example.com/mirror"},
				},
			}
			Expect(k8sClient.Create(ctx, me)).To(Succeed())
		})

		AfterEach(func() {
			deleteMirrorExportAndDerived(ctx, exportName)
		})

		It("creates RBAC, an artifacts ConfigMap, and an export build Job", func() {
			reconciler := newMirrorExportReconciler()
			result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: namespacedName})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))

			saName := exportServiceAccountName(exportName)
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: saName, Namespace: "default"}, &corev1.ServiceAccount{})).To(Succeed())

			role := &rbacv1.Role{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: saName, Namespace: "default"}, role)).To(Succeed())
			Expect(role.Rules).To(HaveLen(1))
			Expect(role.Rules[0].ResourceNames).To(ConsistOf(ArtifactsConfigMapName(exportName)))

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: saName, Namespace: "default"}, &rbacv1.RoleBinding{})).To(Succeed())
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ArtifactsConfigMapName(exportName), Namespace: "default"}, &corev1.ConfigMap{})).To(Succeed())
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: exportbuilder.JobName(exportName), Namespace: "default"}, &batchv1.Job{})).To(Succeed())

			me := &mirrorv1alpha1.MirrorExport{}
			Eventually(func() bool {
				if err := k8sClient.Get(ctx, namespacedName, me); err != nil {
					return false
				}
				for _, c := range me.Status.Conditions {
					if c.Type == conditionTypeReady && c.Status == metav1.ConditionFalse && c.Reason == "ExportBuildRunning" {
						return true
					}
				}
				return false
			}, meTimeout, meInterval).Should(BeTrue())
		})

		It("marks Ready=True and records TotalImages once the Job succeeds", func() {
			reconciler := newMirrorExportReconciler()
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: namespacedName})
			Expect(err).NotTo(HaveOccurred())

			// Simulate export-builder having populated the artifacts ConfigMap
			// and the Job completing successfully.
			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ArtifactsConfigMapName(exportName), Namespace: "default"}, cm)).To(Succeed())
			cm.Data = map[string]string{"manifest.json": `{"images":[{"source":"a","destination":"b"}]}`}
			Expect(k8sClient.Update(ctx, cm)).To(Succeed())

			job := &batchv1.Job{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: exportbuilder.JobName(exportName), Namespace: "default"}, job)).To(Succeed())
			job.Status.Succeeded = 1
			Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())

			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: namespacedName})
			Expect(err).NotTo(HaveOccurred())

			me := &mirrorv1alpha1.MirrorExport{}
			Eventually(func() bool {
				if err := k8sClient.Get(ctx, namespacedName, me); err != nil {
					return false
				}
				if me.Status.TotalImages != 1 || me.Status.ArtifactsConfigMap != ArtifactsConfigMapName(exportName) || me.Status.ObservedGeneration != me.Generation {
					return false
				}
				for _, c := range me.Status.Conditions {
					if c.Type == conditionTypeReady && c.Status == metav1.ConditionTrue && c.Reason == "Rendered" {
						return true
					}
				}
				return false
			}, meTimeout, meInterval).Should(BeTrue())
		})

		It("surfaces manifest NoUpgradePath warnings via UpgradePathReady=False and RenderedWithWarnings", func() {
			reconciler := newMirrorExportReconciler()
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: namespacedName})
			Expect(err).NotTo(HaveOccurred())

			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ArtifactsConfigMapName(exportName), Namespace: "default"}, cm)).To(Succeed())
			cm.Data = map[string]string{
				"manifest.json": `{"images":[{"source":"a","destination":"b"}],"warnings":["NoUpgradePath: no path from 4.22.0 to 5.0.0 for amd64"]}`,
			}
			Expect(k8sClient.Update(ctx, cm)).To(Succeed())

			job := &batchv1.Job{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: exportbuilder.JobName(exportName), Namespace: "default"}, job)).To(Succeed())
			job.Status.Succeeded = 1
			Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())

			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: namespacedName})
			Expect(err).NotTo(HaveOccurred())

			me := &mirrorv1alpha1.MirrorExport{}
			Eventually(func() bool {
				if err := k8sClient.Get(ctx, namespacedName, me); err != nil {
					return false
				}
				var hasReadyWarn, hasNoPath bool
				for _, c := range me.Status.Conditions {
					if c.Type == conditionTypeReady && c.Status == metav1.ConditionTrue && c.Reason == "RenderedWithWarnings" {
						hasReadyWarn = true
					}
					if c.Type == conditionTypeUpgradePathReady && c.Status == metav1.ConditionFalse && c.Reason == "NoUpgradePath" {
						hasNoPath = true
					}
				}
				return hasReadyWarn && hasNoPath
			}, meTimeout, meInterval).Should(BeTrue())
		})

		It("surfaces UpdateService diagnostics from the artifacts ConfigMap on Ready condition", func() {
			reconciler := newMirrorExportReconciler()
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: namespacedName})
			Expect(err).NotTo(HaveOccurred())

			const diag = "cannot generate UpdateService: no resolved release payload repository found"
			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ArtifactsConfigMapName(exportName), Namespace: "default"}, cm)).To(Succeed())
			cm.Data = map[string]string{"manifest.json": `{"images":[]}`}
			cm.Annotations = map[string]string{resources.UpdateServiceDiagnosticAnnotation: diag}
			Expect(k8sClient.Update(ctx, cm)).To(Succeed())

			job := &batchv1.Job{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: exportbuilder.JobName(exportName), Namespace: "default"}, job)).To(Succeed())
			job.Status.Succeeded = 1
			Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())

			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: namespacedName})
			Expect(err).NotTo(HaveOccurred())

			me := &mirrorv1alpha1.MirrorExport{}
			Eventually(func() string {
				if err := k8sClient.Get(ctx, namespacedName, me); err != nil {
					return ""
				}
				for _, c := range me.Status.Conditions {
					if c.Type == conditionTypeReady && c.Status == metav1.ConditionTrue && c.Reason == "Rendered" {
						return c.Message
					}
				}
				return ""
			}, meTimeout, meInterval).Should(ContainSubstring(diag))
		})
	})

	Context("When the MirrorExport no longer exists", func() {
		It("returns no error", func() {
			reconciler := newMirrorExportReconciler()
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "does-not-exist", Namespace: "default"}})
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("When the Get fails with a non-NotFound error", func() {
		const exportName = "me-getcancel"
		ctx := context.Background()

		BeforeEach(func() {
			me := &mirrorv1alpha1.MirrorExport{
				ObjectMeta: metav1.ObjectMeta{Name: exportName, Namespace: "default"},
				Spec: mirrorv1alpha1.MirrorExportSpec{
					Destination: mirrorv1alpha1.MirrorExportDestination{Registry: "registry.example.com/mirror"},
				},
			}
			Expect(k8sClient.Create(ctx, me)).To(Succeed())
		})

		AfterEach(func() {
			deleteMirrorExportAndDerived(ctx, exportName)
		})

		It("returns the underlying error", func() {
			reconciler := newMirrorExportReconciler()
			cancelledCtx, cancel := context.WithCancel(ctx)
			cancel()
			_, err := reconciler.Reconcile(cancelledCtx, reconcile.Request{NamespacedName: types.NamespacedName{Name: exportName, Namespace: "default"}})
			Expect(err).To(HaveOccurred())
		})
	})

	Context("When the spec changes after a Job already exists", func() {
		const exportName = "me-sigchange"
		ctx := context.Background()
		namespacedName := types.NamespacedName{Name: exportName, Namespace: "default"}

		BeforeEach(func() {
			me := &mirrorv1alpha1.MirrorExport{
				ObjectMeta: metav1.ObjectMeta{Name: exportName, Namespace: "default"},
				Spec: mirrorv1alpha1.MirrorExportSpec{
					Mirror: mirrorv1alpha1.Mirror{
						AdditionalImages: []mirrorv1alpha1.AdditionalImage{{Name: "quay.io/foo/bar:v1"}},
					},
					Destination: mirrorv1alpha1.MirrorExportDestination{Registry: "registry.example.com/mirror"},
				},
			}
			Expect(k8sClient.Create(ctx, me)).To(Succeed())
		})

		AfterEach(func() {
			deleteMirrorExportAndDerived(ctx, exportName)
		})

		It("deletes the stale Job and recreates it under the new signature", func() {
			reconciler := newMirrorExportReconciler()
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: namespacedName})
			Expect(err).NotTo(HaveOccurred())

			jobKey := types.NamespacedName{Name: exportbuilder.JobName(exportName), Namespace: "default"}
			oldJob := &batchv1.Job{}
			Expect(k8sClient.Get(ctx, jobKey, oldJob)).To(Succeed())

			me := &mirrorv1alpha1.MirrorExport{}
			Expect(k8sClient.Get(ctx, namespacedName, me)).To(Succeed())
			me.Spec.Mirror.AdditionalImages = append(me.Spec.Mirror.AdditionalImages, mirrorv1alpha1.AdditionalImage{Name: "quay.io/foo/baz:v1"})
			Expect(k8sClient.Update(ctx, me)).To(Succeed())

			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: namespacedName})
			Expect(err).NotTo(HaveOccurred())

			// Recreated under the same deterministic name, for the new spec.
			newJob := &batchv1.Job{}
			Expect(k8sClient.Get(ctx, jobKey, newJob)).To(Succeed())
			Expect(newJob.UID).NotTo(Equal(oldJob.UID))
			mirrorSpecJSON, err := json.Marshal(me.Spec.Mirror)
			Expect(err).NotTo(HaveOccurred())
			Expect(newJob.Annotations).To(HaveKeyWithValue(exportbuilder.SignatureAnnotation, exportbuilder.Signature(me, string(mirrorSpecJSON))))
		})
	})

	Context("When the Job was TTL-cleaned but the current spec was already rendered", func() {
		const exportName = "me-ttlcleaned"
		ctx := context.Background()
		namespacedName := types.NamespacedName{Name: exportName, Namespace: "default"}

		BeforeEach(func() {
			me := &mirrorv1alpha1.MirrorExport{
				ObjectMeta: metav1.ObjectMeta{Name: exportName, Namespace: "default"},
				Spec: mirrorv1alpha1.MirrorExportSpec{
					Destination: mirrorv1alpha1.MirrorExportDestination{Registry: "registry.example.com/mirror"},
				},
			}
			Expect(k8sClient.Create(ctx, me)).To(Succeed())
		})

		AfterEach(func() {
			deleteMirrorExportAndDerived(ctx, exportName)
		})

		It("returns without recreating a Job", func() {
			reconciler := newMirrorExportReconciler()

			me := &mirrorv1alpha1.MirrorExport{}
			Expect(k8sClient.Get(ctx, namespacedName, me)).To(Succeed())
			mirrorSpecJSON, err := json.Marshal(me.Spec.Mirror)
			Expect(err).NotTo(HaveOccurred())
			sig := exportbuilder.Signature(me, string(mirrorSpecJSON))
			me.Status.LastRenderedSignature = sig
			me.Status.ArtifactsConfigMap = ArtifactsConfigMapName(exportName)
			Expect(k8sClient.Status().Update(ctx, me)).To(Succeed())

			result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: namespacedName})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(reconcile.Result{}))

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: exportbuilder.JobName(exportName), Namespace: "default"}, &batchv1.Job{})).To(HaveOccurred())
		})

		It("advances ObservedGeneration when a non-signature spec change occurs after the Job was TTL-cleaned", func() {
			reconciler := newMirrorExportReconciler()

			me := &mirrorv1alpha1.MirrorExport{}
			Expect(k8sClient.Get(ctx, namespacedName, me)).To(Succeed())
			me.Spec.Source = &mirrorv1alpha1.MirrorExportSource{Registry: "registry.local:5000"}
			Expect(k8sClient.Update(ctx, me)).To(Succeed())

			initialGen := me.Generation
			mirrorSpecJSON, err := json.Marshal(me.Spec.Mirror)
			Expect(err).NotTo(HaveOccurred())
			sig := exportbuilder.Signature(me, string(mirrorSpecJSON))
			me.Status.ObservedGeneration = initialGen
			me.Status.LastRenderedSignature = sig
			me.Status.ArtifactsConfigMap = ArtifactsConfigMapName(exportName)
			setCondition(&me.Status.Conditions, conditionTypeReady, metav1.ConditionTrue, "Rendered", "content resolved and artifacts published", initialGen)
			Expect(k8sClient.Status().Update(ctx, me)).To(Succeed())

			// Change only source.caBundle, which is not part of Signature(), bumping metadata.generation.
			Expect(k8sClient.Get(ctx, namespacedName, me)).To(Succeed())
			me.Spec.Source.CABundle = &mirrorv1alpha1.CABundleRef{ConfigMapName: "corp-ca"}
			Expect(k8sClient.Update(ctx, me)).To(Succeed())
			Expect(me.Generation).To(BeNumerically(">", initialGen))

			result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: namespacedName})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(reconcile.Result{}))

			// No new Job should be created, and ObservedGeneration must catch up to metadata.generation.
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: exportbuilder.JobName(exportName), Namespace: "default"}, &batchv1.Job{})).To(HaveOccurred())

			updated := &mirrorv1alpha1.MirrorExport{}
			Expect(k8sClient.Get(ctx, namespacedName, updated)).To(Succeed())
			Expect(updated.Status.ObservedGeneration).To(Equal(updated.Generation))
			for _, c := range updated.Status.Conditions {
				if c.Type == conditionTypeReady {
					Expect(c.ObservedGeneration).To(Equal(updated.Generation))
				}
			}
		})
	})

	Context("When the export build Job fails", func() {
		const exportName = "me-jobfailed"
		ctx := context.Background()
		namespacedName := types.NamespacedName{Name: exportName, Namespace: "default"}

		BeforeEach(func() {
			me := &mirrorv1alpha1.MirrorExport{
				ObjectMeta: metav1.ObjectMeta{Name: exportName, Namespace: "default"},
				Spec: mirrorv1alpha1.MirrorExportSpec{
					Destination: mirrorv1alpha1.MirrorExportDestination{Registry: "registry.example.com/mirror"},
				},
			}
			Expect(k8sClient.Create(ctx, me)).To(Succeed())
		})

		AfterEach(func() {
			deleteMirrorExportAndDerived(ctx, exportName)
		})

		It("marks Ready=False with ExportBuildFailed", func() {
			reconciler := newMirrorExportReconciler()
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: namespacedName})
			Expect(err).NotTo(HaveOccurred())

			job := &batchv1.Job{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: exportbuilder.JobName(exportName), Namespace: "default"}, job)).To(Succeed())
			job.Status.Failed = 1
			Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())

			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: namespacedName})
			Expect(err).NotTo(HaveOccurred())

			me := &mirrorv1alpha1.MirrorExport{}
			Eventually(func() bool {
				if err := k8sClient.Get(ctx, namespacedName, me); err != nil {
					return false
				}
				for _, c := range me.Status.Conditions {
					if c.Type == conditionTypeReady && c.Status == metav1.ConditionFalse && c.Reason == "ExportBuildFailed" {
						return true
					}
				}
				return false
			}, meTimeout, meInterval).Should(BeTrue())
		})
	})

	Context("When the spec is fixed after a first render failed (#138)", func() {
		const exportName = "me-fixafterfail"
		ctx := context.Background()
		namespacedName := types.NamespacedName{Name: exportName, Namespace: "default"}

		BeforeEach(func() {
			me := &mirrorv1alpha1.MirrorExport{
				ObjectMeta: metav1.ObjectMeta{Name: exportName, Namespace: "default"},
				Spec: mirrorv1alpha1.MirrorExportSpec{
					Mirror: mirrorv1alpha1.Mirror{
						AdditionalImages: []mirrorv1alpha1.AdditionalImage{{Name: "quay.io/foo/typo:v1"}},
					},
					Destination: mirrorv1alpha1.MirrorExportDestination{Registry: "registry.example.com/mirror"},
				},
			}
			Expect(k8sClient.Create(ctx, me)).To(Succeed())
		})

		AfterEach(func() {
			deleteMirrorExportAndDerived(ctx, exportName)
		})

		It("replaces the failed Job instead of reporting its failure for the new spec, and requeues while failed", func() {
			reconciler := newMirrorExportReconciler()
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: namespacedName})
			Expect(err).NotTo(HaveOccurred())

			jobKey := types.NamespacedName{Name: exportbuilder.JobName(exportName), Namespace: "default"}
			job := &batchv1.Job{}
			Expect(k8sClient.Get(ctx, jobKey, job)).To(Succeed())
			job.Status.Failed = 1
			Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())

			result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: namespacedName})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">", 0), "a failed build must be checked again once its Job is TTL-cleaned")

			me := &mirrorv1alpha1.MirrorExport{}
			Expect(k8sClient.Get(ctx, namespacedName, me)).To(Succeed())
			Expect(me.Status.LastRenderedSignature).To(BeEmpty())
			me.Spec.Mirror.AdditionalImages = []mirrorv1alpha1.AdditionalImage{{Name: "quay.io/foo/fixed:v1"}}
			Expect(k8sClient.Update(ctx, me)).To(Succeed())

			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: namespacedName})
			Expect(err).NotTo(HaveOccurred())

			newJob := &batchv1.Job{}
			Expect(k8sClient.Get(ctx, jobKey, newJob)).To(Succeed())
			Expect(newJob.UID).NotTo(Equal(job.UID), "the failed Job of the old spec must be replaced")
			Expect(newJob.Status.Failed).To(BeZero())

			Expect(k8sClient.Get(ctx, namespacedName, me)).To(Succeed())
			for _, c := range me.Status.Conditions {
				if c.Type == conditionTypeReady {
					Expect(c.Reason).NotTo(Equal("ExportBuildFailed"), "the old spec's failure must not be reported for the new spec")
				}
			}
		})
	})

	Context("recordSuccess", func() {
		It("returns an error when the artifacts ConfigMap cannot be read", func() {
			me := &mirrorv1alpha1.MirrorExport{
				ObjectMeta: metav1.ObjectMeta{Name: "me-recordsuccess-noconfigmap", Namespace: "default"},
			}
			reconciler := newMirrorExportReconciler()
			err := reconciler.recordSuccess(context.Background(), me, "nonexistent-artifacts-cm", "some-sig")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to read artifacts ConfigMap"))
		})
	})

	Context("When ensureExportRBAC fails during Reconcile", func() {
		const exportName = "me-reconcile-rbacerr"
		ctx := context.Background()
		namespacedName := types.NamespacedName{Name: exportName, Namespace: "default"}

		BeforeEach(func() {
			me := &mirrorv1alpha1.MirrorExport{
				ObjectMeta: metav1.ObjectMeta{Name: exportName, Namespace: "default"},
				Spec: mirrorv1alpha1.MirrorExportSpec{
					Destination: mirrorv1alpha1.MirrorExportDestination{Registry: "registry.example.com/mirror"},
				},
			}
			Expect(k8sClient.Create(ctx, me)).To(Succeed())

			saName := exportServiceAccountName(exportName)
			conflictingOwner := &mirrorv1alpha1.MirrorExport{
				ObjectMeta: metav1.ObjectMeta{Name: exportName + "-other-owner", Namespace: "default"},
				Spec: mirrorv1alpha1.MirrorExportSpec{
					Destination: mirrorv1alpha1.MirrorExportDestination{Registry: "registry.example.com/mirror"},
				},
			}
			Expect(k8sClient.Create(ctx, conflictingOwner)).To(Succeed())

			sa := &corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{
					Name:      saName,
					Namespace: "default",
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: "mirror.openshift.io/v1alpha1",
							Kind:       "MirrorExport",
							Name:       conflictingOwner.Name,
							UID:        conflictingOwner.UID,
							Controller: pointerTo(true),
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, sa)).To(Succeed())
		})

		AfterEach(func() {
			deleteMirrorExportAndDerived(ctx, exportName)
			_ = k8sClient.Delete(ctx, &mirrorv1alpha1.MirrorExport{ObjectMeta: metav1.ObjectMeta{Name: exportName + "-other-owner", Namespace: "default"}})
		})

		It("marks Ready=False with RBACFailed and returns without error (status update reports the failure)", func() {
			reconciler := newMirrorExportReconciler()
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: namespacedName})
			Expect(err).NotTo(HaveOccurred())

			me := &mirrorv1alpha1.MirrorExport{}
			Eventually(func() bool {
				if err := k8sClient.Get(ctx, namespacedName, me); err != nil {
					return false
				}
				for _, c := range me.Status.Conditions {
					if c.Type == conditionTypeReady && c.Status == metav1.ConditionFalse && c.Reason == "RBACFailed" {
						return true
					}
				}
				return false
			}, meTimeout, meInterval).Should(BeTrue())
		})
	})

	Context("ensureExportRBAC", func() {
		It("wraps the error when the ServiceAccount is already owned by a different controller", func() {
			const exportName = "me-sa-conflict"
			localCtx := context.Background()
			me := &mirrorv1alpha1.MirrorExport{
				ObjectMeta: metav1.ObjectMeta{Name: exportName, Namespace: "default"},
				Spec:       mirrorv1alpha1.MirrorExportSpec{Destination: mirrorv1alpha1.MirrorExportDestination{Registry: "reg.example.com"}},
			}
			Expect(k8sClient.Create(localCtx, me)).To(Succeed())
			DeferCleanup(func() { deleteMirrorExportAndDerived(localCtx, exportName) })

			saName := exportServiceAccountName(exportName)
			conflictingOwner := &mirrorv1alpha1.MirrorExport{
				ObjectMeta: metav1.ObjectMeta{Name: "me-sa-conflict-other", Namespace: "default"},
				Spec:       mirrorv1alpha1.MirrorExportSpec{Destination: mirrorv1alpha1.MirrorExportDestination{Registry: "reg.example.com"}},
			}
			Expect(k8sClient.Create(localCtx, conflictingOwner)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(localCtx, conflictingOwner) })

			sa := &corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{
					Name:      saName,
					Namespace: "default",
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: "mirror.openshift.io/v1alpha1",
							Kind:       "MirrorExport",
							Name:       conflictingOwner.Name,
							UID:        conflictingOwner.UID,
							Controller: pointerTo(true),
						},
					},
				},
			}
			Expect(k8sClient.Create(localCtx, sa)).To(Succeed())

			reconciler := newMirrorExportReconciler()
			err := reconciler.ensureExportRBAC(localCtx, me, saName, ArtifactsConfigMapName(exportName))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to create export ServiceAccount"))
		})
	})
})
