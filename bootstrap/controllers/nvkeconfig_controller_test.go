// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/controller-runtime/pkg/client"

	bootstrapv1 "github.com/dsx-ai-factory/nvke/bootstrap/api/v1alpha1"
	"github.com/dsx-ai-factory/nvke/tools/pkg/test/fixture"
)

// IMPORTANT: Read docs/writing-tests.md. There is ZERO reason that you should
// have to add or update a case set.
// Represents a CR at generation 1 because reconciliation does not change spec.
var _ = fixture.DescribeCaseSet(controllerCaseSet(
	"NVKEConfig create reconciliation",
	"nvkeconfig-create-",
	func(tc *fixture.Case, _ fixture.CaseSet) {
		ginkgo.It("reconciles the initial NVKEConfig", func(ctx ginkgo.SpecContext) {
			gomega.Eventually(func(g gomega.Gomega) {
				nvkeConfig := &bootstrapv1.NVKEConfig{}
				g.Expect(tc.Client.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: testConfig}, nvkeConfig)).To(gomega.Succeed())
				g.Expect(nvkeConfig.Generation).To(gomega.Equal(int64(1)))
				ready := conditions.Get(nvkeConfig, bootstrapv1.ReadyCondition)
				g.Expect(ready).NotTo(gomega.BeNil())
				g.Expect(ready.Status).NotTo(gomega.Equal(metav1.ConditionUnknown))
				g.Expect(ready.ObservedGeneration).To(gomega.Equal(nvkeConfig.Generation))
			}).WithContext(ctx).WithTimeout(timeout).WithPolling(pollInterval).Should(gomega.Succeed())
		})
	},
))

// IMPORTANT: Read docs/writing-tests.md. There is ZERO reason that you should
// have to add or update a case set.
// Represents a CR at generation 2 after a spec update.
var _ = fixture.DescribeCaseSet(controllerCaseSet(
	"NVKEConfig update reconciliation",
	"nvkeconfig-update-",
	func(tc *fixture.Case, _ fixture.CaseSet) {
		ginkgo.It("reconciles the initial NVKEConfig", func(ctx ginkgo.SpecContext) {
			gomega.Eventually(func(g gomega.Gomega) {
				nvkeConfig := &bootstrapv1.NVKEConfig{}
				g.Expect(tc.Client.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: testConfig}, nvkeConfig)).To(gomega.Succeed())
				g.Expect(nvkeConfig.Generation).To(gomega.Equal(int64(1)))
				ready := conditions.Get(nvkeConfig, bootstrapv1.ReadyCondition)
				g.Expect(ready).NotTo(gomega.BeNil())
				g.Expect(ready.Status).NotTo(gomega.Equal(metav1.ConditionUnknown))
				g.Expect(ready.ObservedGeneration).To(gomega.Equal(nvkeConfig.Generation))
			}).WithContext(ctx).WithTimeout(timeout).WithPolling(pollInterval).Should(gomega.Succeed())
		})
		ginkgo.It("applies the NVKEConfig update", func(ctx ginkgo.SpecContext) {
			gomega.Expect(tc.PatchObjects(ctx, "input_update.yaml")).To(gomega.Succeed())
		})
		ginkgo.It("reconciles the updated NVKEConfig", func(ctx ginkgo.SpecContext) {
			gomega.Eventually(func(g gomega.Gomega) {
				nvkeConfig := &bootstrapv1.NVKEConfig{}
				g.Expect(tc.Client.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: testConfig}, nvkeConfig)).To(gomega.Succeed())
				g.Expect(nvkeConfig.Generation).To(gomega.Equal(int64(2)))
				ready := conditions.Get(nvkeConfig, bootstrapv1.ReadyCondition)
				g.Expect(ready).NotTo(gomega.BeNil())
				g.Expect(ready.Status).NotTo(gomega.Equal(metav1.ConditionUnknown))
				g.Expect(ready.ObservedGeneration).To(gomega.Equal(nvkeConfig.Generation))
			}).WithContext(ctx).WithTimeout(timeout).WithPolling(pollInterval).Should(gomega.Succeed())
		})
	},
))

// IMPORTANT: Read docs/writing-tests.md. There is ZERO reason that you should
// have to add or update a case set.
var _ = fixture.DescribeCaseSet(controllerCaseSet(
	"NVKEConfig delete reconciliation",
	"nvkeconfig-delete-",
	func(tc *fixture.Case, _ fixture.CaseSet) {
		ginkgo.It("reconciles the initial NVKEConfig", func(ctx ginkgo.SpecContext) {
			gomega.Eventually(func(g gomega.Gomega) {
				nvkeConfig := &bootstrapv1.NVKEConfig{}
				g.Expect(tc.Client.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: testConfig}, nvkeConfig)).To(gomega.Succeed())
				g.Expect(nvkeConfig.Generation).To(gomega.Equal(int64(1)))
				ready := conditions.Get(nvkeConfig, bootstrapv1.ReadyCondition)
				g.Expect(ready).NotTo(gomega.BeNil())
				g.Expect(ready.Status).NotTo(gomega.Equal(metav1.ConditionUnknown))
				g.Expect(ready.ObservedGeneration).To(gomega.Equal(nvkeConfig.Generation))
			}).WithContext(ctx).WithTimeout(timeout).WithPolling(pollInterval).Should(gomega.Succeed())
		})
		ginkgo.It("deletes the selected objects", func(ctx ginkgo.SpecContext) {
			_, err := tc.DeleteObjects(ctx, "input_delete.yaml")
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})
		ginkgo.It("reconciles the deleted NVKEConfig", func(ctx ginkgo.SpecContext) {
			gomega.Eventually(func() bool {
				err := tc.Client.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: testConfig}, &bootstrapv1.NVKEConfig{})
				return apierrors.IsNotFound(err)
			}).WithContext(ctx).WithTimeout(timeout).WithPolling(pollInterval).Should(gomega.BeTrue())
		})
	},
))
