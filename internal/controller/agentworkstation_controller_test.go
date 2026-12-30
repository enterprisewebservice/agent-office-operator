/*
Copyright 2026.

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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentofficev1alpha1 "github.com/enterprisewebservice/agent-office-operator/api/v1alpha1"
)

// The reconciler is called by hand against the local test API server: no
// manager runs, and there is no gateway pod to exec into. So these specs
// cover what a workstation goes through while its gateway does not exist.
var _ = Describe("AgentWorkstation Controller", func() {
	Context("When the AgentGateway it names does not exist", func() {
		const (
			resourceName      = "test-resource"
			resourceNamespace = "default"
			gatewayName       = "missing-gateway"
		)

		ctx := context.Background()

		typeNamespacedName := types.NamespacedName{
			Name:      resourceName,
			Namespace: resourceNamespace,
		}

		var controllerReconciler *AgentWorkstationReconciler

		reconcileOnce := func() (reconcile.Result, error) {
			return controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: typeNamespacedName,
			})
		}

		BeforeEach(func() {
			controllerReconciler = &AgentWorkstationReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
				// cmd/main.go sets this from the manager. Without it the
				// reconciler returns an error before it looks for the gateway.
				RestConfig: cfg,
			}

			By("creating the custom resource for the Kind AgentWorkstation")
			resource := &agentofficev1alpha1.AgentWorkstation{
				ObjectMeta: metav1.ObjectMeta{
					Name:      resourceName,
					Namespace: resourceNamespace,
				},
				// The fields the CRD requires, and the gateway every
				// workstation has to name (runtime.shared.gatewayRef).
				Spec: agentofficev1alpha1.AgentWorkstationSpec{
					DisplayName:  "Test Agent",
					SystemPrompt: "You are a test agent.",
					Model: agentofficev1alpha1.ModelSpec{
						Provider: agentofficev1alpha1.ModelProviderOpenAI,
					},
					Runtime: &agentofficev1alpha1.RuntimeSpec{
						Shared: &agentofficev1alpha1.SharedRuntime{GatewayRef: gatewayName},
					},
				},
			}
			Expect(k8sClient.Create(ctx, resource)).To(Succeed())
		})

		AfterEach(func() {
			resource := &agentofficev1alpha1.AgentWorkstation{}
			err := k8sClient.Get(ctx, typeNamespacedName, resource)
			if apierrors.IsNotFound(err) {
				return // the spec saw it deleted
			}
			Expect(err).NotTo(HaveOccurred())

			By("Cleanup the specific resource instance AgentWorkstation")
			// No controller runs here to release the finalizer, so it is
			// taken off by hand: the object would otherwise stay behind,
			// half deleted, for the next spec to trip over.
			if controllerutil.RemoveFinalizer(resource, awSharedGatewayFinalizer) {
				Expect(k8sClient.Update(ctx, resource)).To(Succeed())
			}
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, resource))).To(Succeed())
		})

		It("should report the missing gateway and ask to be reconciled again", func() {
			By("Reconciling the created resource")
			result, err := reconcileOnce()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">", 0),
				"this controller does not watch AgentGateways: only another pass finds one that appears later")

			resource := &agentofficev1alpha1.AgentWorkstation{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, resource)).To(Succeed())
			Expect(resource.Finalizers).To(ContainElement(awSharedGatewayFinalizer))
			Expect(resource.Status.Phase).To(Equal(agentofficev1alpha1.AgentWorkstationPhasePending))
			Expect(resource.Status.Message).To(ContainSubstring(gatewayName))
		})

		It("should release a deleted workstation, with nothing to de-register", func() {
			By("Reconciling the created resource, which puts the de-register finalizer on it")
			_, err := reconcileOnce()
			Expect(err).NotTo(HaveOccurred())

			By("Deleting the resource: the finalizer holds it back")
			resource := &agentofficev1alpha1.AgentWorkstation{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, resource)).To(Succeed())
			Expect(k8sClient.Delete(ctx, resource)).To(Succeed())
			Expect(k8sClient.Get(ctx, typeNamespacedName, resource)).To(Succeed())
			Expect(resource.DeletionTimestamp).NotTo(BeNil())

			By("Reconciling the deletion")
			_, err = reconcileOnce()
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, typeNamespacedName, resource)).To(Satisfy(apierrors.IsNotFound),
				"a gateway that is gone must not keep its workstation from being deleted")
		})
	})
})
