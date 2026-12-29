// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controllers_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	autoscalingv1 "k8s.io/api/autoscaling/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	controlplanev1alpha1 "github.com/dsx-ai-factory/nvke/controller/control-plane/api/v1alpha1"
)

// validSpec returns the smallest spec the CRD accepts.
func validSpec() controlplanev1alpha1.NVKEControlPlaneSpec {
	return controlplanev1alpha1.NVKEControlPlaneSpec{
		Version: "v1.36.1",
		MachineTemplate: controlplanev1alpha1.NVKEControlPlaneMachineTemplate{
			Spec: controlplanev1alpha1.NVKEControlPlaneMachineTemplateSpec{
				InfrastructureRef: clusterv1.ContractVersionedObjectReference{
					APIGroup: "infrastructure.cluster.x-k8s.io",
					Kind:     "NicoMachineTemplate",
					Name:     "cp",
				},
			},
		},
	}
}

var _ = Describe("NVKEControlPlane CRD", func() {
	var (
		ctx = context.Background()
		cp  *controlplanev1alpha1.NVKEControlPlane
	)

	BeforeEach(func() {
		cp = &controlplanev1alpha1.NVKEControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: "crd-test", Namespace: "default"},
			Spec:       validSpec(),
		}
	})

	AfterEach(func() {
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, cp))).To(Succeed())
	})

	It("keeps the template reference and defaults replicas and lifecycle", func() {
		Expect(k8sClient.Create(ctx, cp)).To(Succeed())

		got := &controlplanev1alpha1.NVKEControlPlane{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: cp.Name, Namespace: cp.Namespace}, got)).To(Succeed())
		Expect(got.Spec.MachineTemplate.Spec.InfrastructureRef).To(Equal(cp.Spec.MachineTemplate.Spec.InfrastructureRef))
		Expect(got.Spec.Replicas).To(HaveValue(BeEquivalentTo(3)))
		Expect(got.Spec.Lifecycle.Provisioning.MaxInFlight).To(BeEquivalentTo(1))
	})

	It("serves /scale when replicas was omitted", func() {
		Expect(k8sClient.Create(ctx, cp)).To(Succeed())

		scale := &autoscalingv1.Scale{}
		Expect(k8sClient.SubResource("scale").Get(ctx, cp, scale)).To(Succeed())
		Expect(scale.Spec.Replicas).To(BeEquivalentTo(3))
	})

	It("scales through /scale", func() {
		Expect(k8sClient.Create(ctx, cp)).To(Succeed())

		scale := &autoscalingv1.Scale{Spec: autoscalingv1.ScaleSpec{Replicas: 5}}
		Expect(k8sClient.SubResource("scale").Update(ctx, cp, client.WithSubResourceBody(scale))).To(Succeed())

		got := &controlplanev1alpha1.NVKEControlPlane{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: cp.Name, Namespace: cp.Namespace}, got)).To(Succeed())
		Expect(got.Spec.Replicas).To(HaveValue(BeEquivalentTo(5)))
	})

	It("rejects a spec without version or machineTemplate", func() {
		cp.Spec = controlplanev1alpha1.NVKEControlPlaneSpec{}
		Expect(k8sClient.Create(ctx, cp)).NotTo(Succeed())
	})
})
