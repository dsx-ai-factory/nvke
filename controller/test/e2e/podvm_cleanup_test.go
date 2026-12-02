// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/mgmtns"
	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/nvke"
)

// podvmCleanup is what the cleanup spec must know after the cluster is gone,
// read while the cluster is there.
type podvmCleanup struct {
	// podNamespace has the pods, the volume claims and the Service.
	podNamespace string
	// storageClasses are the classes of the volume claims of the control
	// plane pods.
	storageClasses map[string]struct{}
	// volumes is the count of the volumes of those classes, bound or free.
	volumes int
}

// validatePodVMCleanupPostCreate reads, while the cluster is there, where the
// provider keeps the control plane and which storage classes its volumes
// have. The spec after the delete cannot ask the PodVMCluster for it.
func validatePodVMCleanupPostCreate(test *tenantTest, cleanup *podvmCleanup) {
	It("has volume claims for its control plane pods on the management cluster", func(ctx context.Context) {
		Expect(test.spec.Backend).To(Equal(nvke.BackendPodVM), "the cleanup specs are for a cluster whose control plane nodes are pods")
		cleanup.podNamespace = expectSucceed(podvmPodNamespaceOf(ctx, test))

		var claims corev1.PersistentVolumeClaimList
		Expect(test.k8sClient.List(ctx, &claims, client.InNamespace(cleanup.podNamespace), client.MatchingLabels{podvmClusterNameLabel: test.cluster.Name})).
			To(Succeed(), "list the volume claims of the cluster")
		Expect(claims.Items).NotTo(BeEmpty(), "the control plane pods should have volume claims")
		cleanup.storageClasses = map[string]struct{}{}
		for _, claim := range claims.Items {
			Expect(claim.Status.Phase).To(Equal(corev1.ClaimBound), "volume claim %s should be bound", claim.Name)
			Expect(claim.Spec.StorageClassName).NotTo(BeNil(), "volume claim %s should name a storage class", claim.Name)
			cleanup.storageClasses[*claim.Spec.StorageClassName] = struct{}{}
		}
		cleanup.volumes, _ = expectSucceed2(podvmVolumesOf(ctx, test, cleanup.storageClasses))
		Expect(cleanup.volumes).To(BeNumerically(">=", len(claims.Items)), "the management cluster should have a volume for each volume claim of the cluster")
	}, Label("post-ready"), NodeTimeout(5*time.Minute))
}

// validatePodVMCleanupPostDelete checks that the delete of the cluster left
// nothing of it on the management cluster: no pod, no volume claim and no
// Service in the pod namespace, no object of the provider, and no volume of
// the storage classes of the cluster that is not free for the next cluster.
//
// The delete spec waits until NVKE has no cluster. The provider removes its
// objects behind that, and the volumes come back after a wipe, so each check
// here waits.
func validatePodVMCleanupPostDelete(test *tenantTest, cleanup *podvmCleanup) {
	It("leaves no pod, volume claim, Service or provider object of the cluster, and frees its volumes", func(ctx context.Context) {
		Expect(cleanup.podNamespace).NotTo(BeEmpty(), "the spec that reads the place of the control plane should have passed")
		name := client.MatchingLabels{podvmClusterNameLabel: test.cluster.Name}
		namespace := client.InNamespace(cleanup.podNamespace)

		By("Waiting until the pod namespace has nothing of the cluster")
		Eventually(func(g Gomega, ctx context.Context) {
			var pods corev1.PodList
			g.Expect(test.k8sClient.List(ctx, &pods, namespace, name)).To(Succeed())
			g.Expect(pods.Items).To(BeEmpty(), "pods of the cluster are left")
			var claims corev1.PersistentVolumeClaimList
			g.Expect(test.k8sClient.List(ctx, &claims, namespace, name)).To(Succeed())
			g.Expect(claims.Items).To(BeEmpty(), "volume claims of the cluster are left")
			var services corev1.ServiceList
			g.Expect(test.k8sClient.List(ctx, &services, namespace, name)).To(Succeed())
			g.Expect(services.Items).To(BeEmpty(), "Services of the cluster are left")
		}).WithContext(ctx).WithTimeout(test.timeouts.Delete).WithPolling(5*time.Second).
			Should(Succeed(), "the delete should remove each object of the cluster in %s", cleanup.podNamespace)

		By("Waiting until the provider has no object of the cluster")
		Eventually(func(g Gomega, ctx context.Context) {
			for _, kind := range []string{"PodVMCluster", "PodVMMachine"} {
				objects := &unstructured.UnstructuredList{}
				objects.SetGroupVersionKind(podvmInfrastructureGroupVersion.WithKind(kind + "List"))
				g.Expect(test.k8sClient.List(ctx, objects, client.InNamespace(mgmtns.Namespace()), name)).To(Succeed())
				g.Expect(objects.Items).To(BeEmpty(), "%s objects of the cluster are left", kind)
			}
		}).WithContext(ctx).WithTimeout(test.timeouts.Delete).WithPolling(5*time.Second).
			Should(Succeed(), "the delete should remove each provider object of the cluster")

		// A volume that the cluster had is wiped, removed and made again, so
		// the count says that each one is back.
		By("Waiting until each volume of the storage classes of the cluster is free again")
		Eventually(func(g Gomega, ctx context.Context) {
			volumes, busy, err := podvmVolumesOf(ctx, test, cleanup.storageClasses)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(busy).To(BeEmpty(), "volumes that are not Available")
			g.Expect(volumes).To(Equal(cleanup.volumes), "the count of the volumes of the storage classes of the cluster")
		}).WithContext(ctx).WithTimeout(test.timeouts.Delete).WithPolling(5*time.Second).
			Should(Succeed(), "each volume of the cluster should be Available for the next cluster")
	}, NodeTimeout(35*time.Minute))
}

// podvmVolumesOf counts the volumes of the storage classes on the management
// cluster and names each one that is not Available, with its phase.
func podvmVolumesOf(ctx context.Context, test *tenantTest, storageClasses map[string]struct{}) (int, []string, error) {
	var volumes corev1.PersistentVolumeList
	if err := test.k8sClient.List(ctx, &volumes); err != nil {
		return 0, nil, fmt.Errorf("listing the volumes of the management cluster: %w", err)
	}
	count := 0
	var busy []string
	for _, volume := range volumes.Items {
		if _, ours := storageClasses[volume.Spec.StorageClassName]; !ours {
			continue
		}
		count++
		if volume.Status.Phase != corev1.VolumeAvailable {
			busy = append(busy, fmt.Sprintf("%s (%s)", volume.Name, volume.Status.Phase))
		}
	}
	return count, busy, nil
}
