// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	controlplanev1alpha1 "github.com/dsx-ai-factory/nvke/controller/control-plane/api/v1alpha1"
)

const (
	testNamespace   = "ns"
	infraGroup      = "infrastructure.cluster.x-k8s.io"
	infraAPIVersion = infraGroup + "/v1beta2"
)

func scaleUpScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(s))
	require.NoError(t, clusterv1.AddToScheme(s))
	require.NoError(t, controlplanev1alpha1.AddToScheme(s))
	require.NoError(t, apiextensionsv1.AddToScheme(s))
	return s
}

// infraTemplate returns the template object and the CRD metadata Cluster API reads to resolve its API version.
func infraTemplate() []client.Object {
	tmpl := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": infraAPIVersion,
		"kind":       "NicoMachineTemplate",
		"metadata":   map[string]any{"name": "cp", "namespace": testNamespace},
		"spec":       map[string]any{"template": map[string]any{"spec": map[string]any{"instanceType": "x"}}},
	}}
	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "nicomachinetemplates." + infraGroup,
			Labels: map[string]string{"cluster.x-k8s.io/v1beta2": "v1beta2"},
		},
	}
	return []client.Object{tmpl, crd}
}

func testCluster(provisioned bool, domains ...string) *clusterv1.Cluster {
	c := &clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: testNamespace, UID: "cluster-uid"}}
	if provisioned {
		c.Status.Initialization.InfrastructureProvisioned = ptr.To(true)
	}
	for _, d := range domains {
		c.Status.FailureDomains = append(c.Status.FailureDomains, clusterv1.FailureDomain{Name: d, ControlPlane: ptr.To(true)})
	}
	return c
}

func testControlPlane(replicas, maxInFlight int32, ownedByCluster bool) *controlplanev1alpha1.NVKEControlPlane {
	cp := &controlplanev1alpha1.NVKEControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "cp", Namespace: testNamespace, UID: "cp-uid"},
		Spec: controlplanev1alpha1.NVKEControlPlaneSpec{
			Replicas: ptr.To(replicas),
			Version:  "v1.36.1",
			Lifecycle: controlplanev1alpha1.NVKEControlPlaneLifecycle{
				Provisioning: controlplanev1alpha1.NVKEControlPlaneProvisioning{MaxInFlight: maxInFlight},
			},
			MachineTemplate: controlplanev1alpha1.NVKEControlPlaneMachineTemplate{
				Spec: controlplanev1alpha1.NVKEControlPlaneMachineTemplateSpec{
					InfrastructureRef: clusterv1.ContractVersionedObjectReference{APIGroup: infraGroup, Kind: "NicoMachineTemplate", Name: "cp"},
				},
			},
		},
	}
	if ownedByCluster {
		cp.OwnerReferences = []metav1.OwnerReference{{APIVersion: clusterv1.GroupVersion.String(), Kind: "Cluster", Name: "c1", UID: "cluster-uid"}}
	}
	return cp
}

func newScaleUpReconciler(t *testing.T, objs ...client.Object) (*NVKEControlPlaneReconciler, client.Client) {
	t.Helper()
	s := scaleUpScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).
		WithStatusSubresource(&clusterv1.Machine{}, &clusterv1.Cluster{}).Build()
	return &NVKEControlPlaneReconciler{Client: c, Scheme: s}, c
}

func reconcileCP(t *testing.T, r *NVKEControlPlaneReconciler) error {
	t.Helper()
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "cp", Namespace: testNamespace}})
	return err
}

func machineNames(t *testing.T, c client.Client) []string {
	t.Helper()
	list := &clusterv1.MachineList{}
	require.NoError(t, c.List(context.Background(), list))
	names := make([]string, 0, len(list.Items))
	for _, m := range list.Items {
		names = append(names, m.Name)
	}
	return names
}

func infraNames(t *testing.T, c client.Client) []string {
	t.Helper()
	list := &unstructured.UnstructuredList{}
	list.SetAPIVersion(infraAPIVersion)
	list.SetKind("NicoMachineList")
	require.NoError(t, c.List(context.Background(), list))
	names := make([]string, 0, len(list.Items))
	for _, o := range list.Items {
		names = append(names, o.GetName())
	}
	return names
}

func markProvisioned(t *testing.T, c client.Client, name string) {
	t.Helper()
	m := &clusterv1.Machine{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Name: name, Namespace: testNamespace}, m))
	m.Status.Initialization.InfrastructureProvisioned = ptr.To(true)
	require.NoError(t, c.Status().Update(context.Background(), m))
}

func TestReconcileCreatesOneReplicaAtATime(t *testing.T) {
	r, c := newScaleUpReconciler(t, append(infraTemplate(), testControlPlane(3, 1, true), testCluster(true))...)

	require.NoError(t, reconcileCP(t, r))
	assert.Equal(t, []string{"cp-0"}, machineNames(t, c))
	assert.Equal(t, []string{"cp-0"}, infraNames(t, c))

	m := &clusterv1.Machine{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Name: "cp-0", Namespace: testNamespace}, m))
	assert.Equal(t, "c1", m.Labels[clusterv1.ClusterNameLabel])
	assert.Equal(t, "NicoMachine", m.Spec.InfrastructureRef.Kind)
	assert.Equal(t, "cp-0", m.Spec.InfrastructureRef.Name)
	assert.Equal(t, infraGroup, m.Spec.InfrastructureRef.APIGroup)

	infra := &unstructured.Unstructured{}
	infra.SetAPIVersion(infraAPIVersion)
	infra.SetKind("NicoMachine")
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Name: "cp-0", Namespace: testNamespace}, infra))
	require.Len(t, infra.GetOwnerReferences(), 1)
	assert.Equal(t, "cp", infra.GetOwnerReferences()[0].Name)
	assert.Equal(t, "c1", infra.GetLabels()[clusterv1.ClusterNameLabel])
	instanceType, _, _ := unstructured.NestedString(infra.Object, "spec", "instanceType")
	assert.Equal(t, "x", instanceType)

	require.NoError(t, reconcileCP(t, r))
	assert.Equal(t, []string{"cp-0"}, machineNames(t, c), "the first replica is still waiting on its host")

	markProvisioned(t, c, "cp-0")
	require.NoError(t, reconcileCP(t, r))
	assert.ElementsMatch(t, []string{"cp-0", "cp-1"}, machineNames(t, c))
}

func TestReconcileMaxInFlight3CreatesThree(t *testing.T) {
	r, c := newScaleUpReconciler(t, append(infraTemplate(), testControlPlane(3, 3, true), testCluster(true))...)

	require.NoError(t, reconcileCP(t, r))
	assert.ElementsMatch(t, []string{"cp-0", "cp-1", "cp-2"}, machineNames(t, c))
	assert.ElementsMatch(t, []string{"cp-0", "cp-1", "cp-2"}, infraNames(t, c))

	require.NoError(t, reconcileCP(t, r))
	assert.Len(t, machineNames(t, c), 3)
}

func TestReconcilePaused(t *testing.T) {
	t.Run("control plane annotated", func(t *testing.T) {
		cp := testControlPlane(3, 3, true)
		cp.Annotations = map[string]string{clusterv1.PausedAnnotation: ""}
		r, c := newScaleUpReconciler(t, append(infraTemplate(), cp, testCluster(true))...)
		require.NoError(t, reconcileCP(t, r))
		assert.Empty(t, machineNames(t, c))
	})
	t.Run("cluster paused", func(t *testing.T) {
		cluster := testCluster(true)
		cluster.Spec.Paused = ptr.To(true)
		r, c := newScaleUpReconciler(t, append(infraTemplate(), testControlPlane(3, 3, true), cluster)...)
		require.NoError(t, reconcileCP(t, r))
		assert.Empty(t, machineNames(t, c))
	})
}

func TestReconcileClusterNotReady(t *testing.T) {
	cluster := testCluster(false)
	r, c := newScaleUpReconciler(t, append(infraTemplate(), testControlPlane(3, 1, true), cluster)...)

	require.NoError(t, reconcileCP(t, r))
	assert.Empty(t, machineNames(t, c))

	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(cluster), cluster))
	cluster.Status.Initialization.InfrastructureProvisioned = ptr.To(true)
	require.NoError(t, c.Status().Update(context.Background(), cluster))
	require.NoError(t, reconcileCP(t, r))
	assert.Equal(t, []string{"cp-0"}, machineNames(t, c))
}

func TestReconcileZeroReplicas(t *testing.T) {
	r, c := newScaleUpReconciler(t, append(infraTemplate(), testControlPlane(0, 1, true), testCluster(true))...)
	require.NoError(t, reconcileCP(t, r))
	assert.Empty(t, machineNames(t, c))
}

func TestReconcileNoOwnerCluster(t *testing.T) {
	r, c := newScaleUpReconciler(t, append(infraTemplate(), testControlPlane(3, 1, false), testCluster(true))...)
	require.NoError(t, reconcileCP(t, r))
	assert.Empty(t, machineNames(t, c))
}

func TestReconcileMissingTemplate(t *testing.T) {
	r, c := newScaleUpReconciler(t, testControlPlane(3, 1, true), testCluster(true))
	require.Error(t, reconcileCP(t, r))
	assert.Empty(t, machineNames(t, c))
}

func TestReconcileDeletingMachineCountsAsPresent(t *testing.T) {
	now := metav1.Now()
	deleting := buildMachine(testControlPlane(3, 1, true), "c1", "cp-0", clusterv1.ContractVersionedObjectReference{}, "")
	deleting.DeletionTimestamp = &now
	deleting.Finalizers = []string{"test/hold"}
	deleting.OwnerReferences[0].UID = "cp-uid"
	r, c := newScaleUpReconciler(t, append(infraTemplate(), testControlPlane(3, 1, true), testCluster(true), deleting)...)

	require.NoError(t, reconcileCP(t, r))
	assert.Equal(t, []string{"cp-0"}, machineNames(t, c), "a deleting replica is not recreated and still counts as in flight")
}

func TestReconcileResumesAfterInfraOnlyCrash(t *testing.T) {
	orphan := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": infraAPIVersion,
		"kind":       "NicoMachine",
		"metadata":   map[string]any{"name": "cp-0", "namespace": testNamespace},
	}}
	r, c := newScaleUpReconciler(t, append(infraTemplate(), testControlPlane(3, 1, true), testCluster(true), orphan)...)

	require.NoError(t, reconcileCP(t, r))
	assert.Equal(t, []string{"cp-0"}, machineNames(t, c))
	assert.Equal(t, []string{"cp-0"}, infraNames(t, c))
}

func TestReconcileSpreadsFailureDomains(t *testing.T) {
	r, c := newScaleUpReconciler(t, append(infraTemplate(), testControlPlane(2, 2, true), testCluster(true, "a", "b"))...)

	require.NoError(t, reconcileCP(t, r))
	list := &clusterv1.MachineList{}
	require.NoError(t, c.List(context.Background(), list))
	domains := make([]string, 0, len(list.Items))
	for _, m := range list.Items {
		domains = append(domains, m.Spec.FailureDomain)
	}
	assert.ElementsMatch(t, []string{"a", "b"}, domains)
}

func TestClusterToControlPlane(t *testing.T) {
	cluster := testCluster(true)
	cluster.Spec.ControlPlaneRef = clusterv1.ContractVersionedObjectReference{
		APIGroup: controlplanev1alpha1.GroupName,
		Kind:     "NVKEControlPlane",
		Name:     "cp",
	}
	got := clusterToControlPlane(context.Background(), cluster)
	assert.Equal(t, []reconcile.Request{{NamespacedName: types.NamespacedName{Name: "cp", Namespace: testNamespace}}}, got)

	other := testCluster(true)
	other.Spec.ControlPlaneRef = clusterv1.ContractVersionedObjectReference{
		APIGroup: "controlplane.cluster.x-k8s.io",
		Kind:     "KubeadmControlPlane",
		Name:     "kcp",
	}
	assert.Empty(t, clusterToControlPlane(context.Background(), other))
	assert.Empty(t, clusterToControlPlane(context.Background(), testCluster(true)), "a Cluster with no control plane reference")
}

func TestReconcileReadsTemplateThroughAPIReader(t *testing.T) {
	r, c := newScaleUpReconciler(t, testControlPlane(1, 1, true), testCluster(true))
	_, reader := newScaleUpReconciler(t, infraTemplate()...)
	r.APIReader = reader

	require.NoError(t, reconcileCP(t, r))
	assert.Equal(t, []string{"cp-0"}, machineNames(t, c), "the template exists only behind the API reader")
}

func TestReconcileIgnoresWorkerOnlyFailureDomains(t *testing.T) {
	cluster := testCluster(true, "a")
	cluster.Status.FailureDomains = append(cluster.Status.FailureDomains, clusterv1.FailureDomain{Name: "gpu-rack", ControlPlane: ptr.To(false)})
	r, c := newScaleUpReconciler(t, append(infraTemplate(), testControlPlane(2, 2, true), cluster)...)

	require.NoError(t, reconcileCP(t, r))
	list := &clusterv1.MachineList{}
	require.NoError(t, c.List(context.Background(), list))
	require.Len(t, list.Items, 2)
	for _, m := range list.Items {
		assert.Equal(t, "a", m.Spec.FailureDomain)
	}
}

func orphanInfraMachine(mutate func(*unstructured.Unstructured)) *unstructured.Unstructured {
	o := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": infraAPIVersion,
		"kind":       "NicoMachine",
		"metadata":   map[string]any{"name": "cp-0", "namespace": testNamespace},
	}}
	mutate(o)
	return o
}

func TestReconcileDoesNotReuseDeletingInfraMachine(t *testing.T) {
	now := metav1.Now()
	deleting := orphanInfraMachine(func(o *unstructured.Unstructured) {
		o.SetDeletionTimestamp(&now)
		o.SetFinalizers([]string{"test/hold"})
	})
	r, c := newScaleUpReconciler(t, append(infraTemplate(), testControlPlane(1, 1, true), testCluster(true), deleting)...)

	require.Error(t, reconcileCP(t, r))
	assert.Empty(t, machineNames(t, c))
}

func TestReconcileDoesNotAdoptForeignInfraMachine(t *testing.T) {
	foreign := orphanInfraMachine(func(o *unstructured.Unstructured) {
		o.SetOwnerReferences([]metav1.OwnerReference{{
			APIVersion: clusterv1.GroupVersion.String(), Kind: "Machine", Name: "other", UID: "other-uid", Controller: ptr.To(true),
		}})
	})
	r, c := newScaleUpReconciler(t, append(infraTemplate(), testControlPlane(1, 1, true), testCluster(true), foreign)...)

	require.Error(t, reconcileCP(t, r))
	assert.Empty(t, machineNames(t, c))
}

func TestReconcileClusterDeleting(t *testing.T) {
	now := metav1.Now()
	cluster := testCluster(true)
	cluster.DeletionTimestamp = &now
	cluster.Finalizers = []string{"test/hold"}
	r, c := newScaleUpReconciler(t, append(infraTemplate(), testControlPlane(3, 3, true), cluster)...)

	require.NoError(t, reconcileCP(t, r))
	assert.Empty(t, machineNames(t, c))
}
