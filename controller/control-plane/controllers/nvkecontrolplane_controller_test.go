// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controllers_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	controlplanev1alpha1 "github.com/dsx-ai-factory/nvke/controller/control-plane/api/v1alpha1"
	"github.com/dsx-ai-factory/nvke/controller/control-plane/controllers"
)

var _ = Describe("NVKEControlPlane Controller", func() {
	Context("When reconciling a resource", func() {
		const resourceName = "test-resource"

		ctx := context.Background()

		typeNamespacedName := types.NamespacedName{
			Name:      resourceName,
			Namespace: "default",
		}
		nvkecontrolplane := &controlplanev1alpha1.NVKEControlPlane{}

		BeforeEach(func() {
			By("creating the custom resource for the Kind NVKEControlPlane")
			err := k8sClient.Get(ctx, typeNamespacedName, nvkecontrolplane)
			if err != nil && errors.IsNotFound(err) {
				resource := &controlplanev1alpha1.NVKEControlPlane{
					ObjectMeta: metav1.ObjectMeta{
						Name:      resourceName,
						Namespace: "default",
					},
					Spec: validSpec(),
				}
				Expect(k8sClient.Create(ctx, resource)).To(Succeed())
			}
		})

		AfterEach(func() {
			resource := &controlplanev1alpha1.NVKEControlPlane{}
			err := k8sClient.Get(ctx, typeNamespacedName, resource)
			Expect(err).NotTo(HaveOccurred())

			By("Cleanup the specific resource instance NVKEControlPlane")
			Expect(k8sClient.Delete(ctx, resource)).To(Succeed())
		})
		It("should successfully reconcile the resource", func() {
			By("Reconciling the created resource")
			controllerReconciler := &controllers.NVKEControlPlaneReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}

			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: typeNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())
			// Example: If you expect a certain status condition after reconciliation, verify it here.
		})

		It("should ignore an object that does not exist", func() {
			controllerReconciler := &controllers.NVKEControlPlaneReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}

			result, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: "missing", Namespace: "default"},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(reconcile.Result{}))
		})

		It("should not modify a paused object", func() {
			Expect(k8sClient.Get(ctx, typeNamespacedName, nvkecontrolplane)).To(Succeed())
			nvkecontrolplane.Annotations = map[string]string{clusterv1.PausedAnnotation: ""}
			Expect(k8sClient.Update(ctx, nvkecontrolplane)).To(Succeed())
			before := nvkecontrolplane.ResourceVersion

			controllerReconciler := &controllers.NVKEControlPlaneReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}
			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, typeNamespacedName, nvkecontrolplane)).To(Succeed())
			Expect(nvkecontrolplane.ResourceVersion).To(Equal(before))
		})
	})
})
