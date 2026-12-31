// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	controlplanev1alpha1 "github.com/dsx-ai-factory/nvke/controller/control-plane/api/v1alpha1"
)

func TestReplicaName(t *testing.T) {
	assert.Equal(t, "cp-2", replicaName("cp", 2))
}

func TestPickFailureDomain(t *testing.T) {
	inDomain := func(domain string) clusterv1.Machine {
		return clusterv1.Machine{Spec: clusterv1.MachineSpec{FailureDomain: domain}}
	}
	tests := []struct {
		name    string
		domains []string
		owned   []clusterv1.Machine
		want    string
	}{
		{name: "no domains leaves it unset", want: ""},
		{name: "ties go to the lowest name", domains: []string{"b", "a"}, want: "a"},
		{name: "fewest owned wins", domains: []string{"a", "b"}, owned: []clusterv1.Machine{inDomain("a"), inDomain("a")}, want: "b"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, pickFailureDomain(tt.domains, tt.owned))
		})
	}
}

func TestBuildMachine(t *testing.T) {
	cp := &controlplanev1alpha1.NVKEControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "cp", Namespace: "ns", UID: "uid-1"},
		Spec: controlplanev1alpha1.NVKEControlPlaneSpec{
			Version: "v1.36.1",
			MachineTemplate: controlplanev1alpha1.NVKEControlPlaneMachineTemplate{
				ObjectMeta: controlplanev1alpha1.NVKEControlPlaneTemplateMetadata{
					Labels:      map[string]string{"team": "x"},
					Annotations: map[string]string{"note": "y"},
				},
			},
		},
	}
	infra := clusterv1.ContractVersionedObjectReference{APIGroup: "infrastructure.cluster.x-k8s.io", Kind: "NicoMachine", Name: "cp-0"}

	m := buildMachine(cp, "c1", "cp-0", infra, "zone-a")

	assert.Equal(t, "cp-0", m.Name)
	assert.Equal(t, "ns", m.Namespace)
	assert.Equal(t, "c1", m.Spec.ClusterName)
	assert.Equal(t, "v1.36.1", m.Spec.Version)
	assert.Equal(t, infra, m.Spec.InfrastructureRef)
	assert.Equal(t, "zone-a", m.Spec.FailureDomain)
	require.NotNil(t, m.Spec.Bootstrap.DataSecretName)
	assert.Empty(t, *m.Spec.Bootstrap.DataSecretName)
	assert.Equal(t, "c1", m.Labels[clusterv1.ClusterNameLabel])
	assert.Contains(t, m.Labels, clusterv1.MachineControlPlaneLabel)
	assert.Equal(t, "x", m.Labels["team"])
	assert.Equal(t, "y", m.Annotations["note"])
	require.Len(t, m.OwnerReferences, 1)
	ref := m.OwnerReferences[0]
	assert.Equal(t, "controlplane.cluster.x-k8s.io/v1alpha1", ref.APIVersion)
	assert.Equal(t, "NVKEControlPlane", ref.Kind)
	assert.Equal(t, "cp", ref.Name)
	require.NotNil(t, ref.Controller)
	assert.True(t, *ref.Controller)
	require.NotNil(t, ref.BlockOwnerDeletion)
	assert.True(t, *ref.BlockOwnerDeletion)
}
