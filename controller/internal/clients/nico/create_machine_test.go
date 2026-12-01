// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nico

import (
	"context"
	"errors"
	"fmt"
	"testing"

	nicov1 "github.com/dsx-ai-factory/cluster-api-provider-nico/api/v1alpha1"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	internalv1 "github.com/dsx-ai-factory/nvke/controller/k8s-apis/v1"

	"github.com/dsx-ai-factory/nvke/controller/internal/clients/shared"
	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/constants"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

func TestClient_CreateMachine_MissingRelease(t *testing.T) {
	nodeSet := db.NodeSet{KubernetesVersion: "1.32.1"}
	nodeSet.SetNico(db.NicoNodePoolProvider{Release: "test-os", DiskSelectionStrategy: db.DiskSelectionStrategySmallest})
	nodePool := db.NodePool{}
	nodePool.SetNico(db.NicoNodePoolProvider{
		InstanceTypeID: uuid.MustParse("70000000-0000-0000-0000-000000000005"),
		VpcPrefixIDs:   []uuid.UUID{uuid.MustParse("70000000-0000-0000-0000-000000000007")},
	})
	cluster := db.Cluster{Name: "cluster-a", CniPlugin: db.CNICalico}
	cluster.SetNicoProvider(db.NicoClusterProvider{VpcID: uuid.MustParse("70000000-0000-0000-0000-000000000006")})

	k8sClient := newMachineCreateClient(t)
	err := New().CreateMachine(
		context.Background(),
		testMachineCreateDeps(k8sClient),
		db.Node{Name: "worker-0", Nico: &db.NicoNodeProvider{}},
		nodeSet,
		nodePool,
		cluster,
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `NodePoolRelease "test-os" is not installed`)
}

// A control-plane node reads a ClusterRelease and a worker a NodePoolRelease,
// with no fallback between them, so a release of the right name but the wrong
// kind is not found at all.
func TestClient_CreateMachine_ResolvesByRole(t *testing.T) {
	const name = "shared-os"
	controlPlane := testClusterRelease(name, "#!ipxe\n# control-plane image {{ .DiskSelectionStrategy }}\n", "#cloud-config\n# control-plane user data for {{ .Hostname }}\n", false)
	worker := testNodePoolRelease(name, "#!ipxe\n# worker image {{ .DiskSelectionStrategy }}\n", "#cloud-config\n# worker user data for {{ .Hostname }}\n")

	tests := []struct {
		name         string
		controlPlane bool
		objects      []ctrlclient.Object
		wantIPXE     string
		wantUserData string
		wantErr      string
	}{
		{
			name:         "control-plane node uses the ClusterRelease",
			controlPlane: true,
			objects:      append(append([]ctrlclient.Object{}, controlPlane...), worker...),
			wantIPXE:     "# control-plane image smallest",
			wantUserData: "# control-plane user data for node-0",
		},
		{
			name:         "worker node uses the NodePoolRelease",
			controlPlane: false,
			objects:      append(append([]ctrlclient.Object{}, controlPlane...), worker...),
			wantIPXE:     "# worker image smallest",
			wantUserData: "# worker user data for node-0",
		},
		{
			name:         "deprecated ClusterRelease still provisions an existing control plane",
			controlPlane: true,
			objects:      testClusterRelease(name, "#!ipxe\n# deprecated image {{ .DiskSelectionStrategy }}\n", "#cloud-config\n# deprecated user data for {{ .Hostname }}\n", true),
			wantIPXE:     "# deprecated image smallest",
			wantUserData: "# deprecated user data for node-0",
		},
		{
			name:         "control-plane node does not fall back to a NodePoolRelease",
			controlPlane: true,
			objects:      worker,
			wantErr:      `ClusterRelease "shared-os" is not installed`,
		},
		{
			name:         "worker node does not fall back to a ClusterRelease",
			controlPlane: false,
			objects:      controlPlane,
			wantErr:      `NodePoolRelease "shared-os" is not installed`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			nodeSet := db.NodeSet{KubernetesVersion: "1.32.1"}
			nodeSet.SetNico(db.NicoNodePoolProvider{Release: name, DiskSelectionStrategy: db.DiskSelectionStrategySmallest})
			nodePool := db.NodePool{
				ControlPlane:       tt.controlPlane,
				MachineAnnotations: map[string]string{"example.com/setup": "gpu,network"},
				MachineLabels:      map[string]string{"example.com/pool": "gpu"},
			}
			nodePool.SetNico(db.NicoNodePoolProvider{
				InstanceTypeID: uuid.MustParse("70000000-0000-0000-0000-000000000005"),
				VpcPrefixIDs:   []uuid.UUID{uuid.MustParse("70000000-0000-0000-0000-000000000007")},
			})
			cluster := db.Cluster{Name: "cluster-a", CniPlugin: db.CNICalico}
			cluster.SetNicoProvider(db.NicoClusterProvider{VpcID: uuid.MustParse("70000000-0000-0000-0000-000000000006")})

			k8sClient := newMachineCreateClient(t, tt.objects...)
			err := New().CreateMachine(
				ctx,
				testMachineCreateDeps(k8sClient),
				db.Node{Name: "node-0", ControlPlane: tt.controlPlane, Nico: &db.NicoNodeProvider{}},
				nodeSet,
				nodePool,
				cluster,
			)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)

			machines := &clusterv1.MachineList{}
			require.NoError(t, k8sClient.List(ctx, machines))
			require.Len(t, machines.Items, 1)
			assert.Equal(t, "gpu,network", machines.Items[0].Annotations["example.com/setup"])
			assert.Equal(t, "gpu", machines.Items[0].Labels["example.com/pool"])
			nicoMachines := &nicov1.NicoMachineList{}
			require.NoError(t, k8sClient.List(ctx, nicoMachines, ctrlclient.InNamespace(constants.LegacyManagementNamespace)))
			require.Len(t, nicoMachines.Items, 1)
			assert.Contains(t, nicoMachines.Items[0].Spec.IpxeScript, tt.wantIPXE)

			secrets := &corev1.SecretList{}
			require.NoError(t, k8sClient.List(ctx, secrets, ctrlclient.InNamespace(constants.LegacyManagementNamespace)))
			require.Len(t, secrets.Items, 1)
			assert.Contains(t, string(secrets.Items[0].Data["value"]), tt.wantUserData)
		})
	}
}

// A pool's NVLink partition can change after a node set is created. The node set's
// nodes, retries included, keep the node set's partition, so a retry never asks CAPNICo
// to change the partition of an instance that already exists.
func TestClient_CreateMachine_NVLinkPartitionFromNodeSet(t *testing.T) {
	const release = "test-os"
	partitionA := uuid.MustParse("70000000-0000-0000-0000-0000000000a1")
	partitionB := uuid.MustParse("70000000-0000-0000-0000-0000000000b1")
	k8sClient := newMachineCreateClient(t, testNodePoolRelease(release, "#!ipxe\n", "#cloud-config\n")...)

	nodeSetWithPartition := func(partitionID *uuid.UUID) db.NodeSet {
		nodeSet := db.NodeSet{KubernetesVersion: "1.32.1"}
		nodeSet.SetNico(db.NicoNodePoolProvider{Release: release, DiskSelectionStrategy: db.DiskSelectionStrategySmallest, NvLinkLogicalPartitionID: partitionID})
		return nodeSet
	}
	// The pool has since moved to partition B.
	nodePool := db.NodePool{}
	nodePool.SetNico(db.NicoNodePoolProvider{
		InstanceTypeID:           uuid.MustParse("70000000-0000-0000-0000-000000000005"),
		SubnetIDs:                []uuid.UUID{uuid.MustParse("70000000-0000-0000-0000-000000000007")},
		NvLinkLogicalPartitionID: &partitionB,
	})
	cluster := db.Cluster{Name: "cluster-a", CniPlugin: db.CNICalico}
	cluster.SetNicoProvider(db.NicoClusterProvider{VpcID: uuid.MustParse("70000000-0000-0000-0000-000000000006")})

	ctx := context.Background()
	create := func(nodeName string, nodeSet db.NodeSet) string {
		node := db.Node{Name: nodeName, Nico: &db.NicoNodeProvider{}}
		require.NoError(t, New().CreateMachine(ctx, testMachineCreateDeps(k8sClient), node, nodeSet, nodePool, cluster))
		nicoMachine := &nicov1.NicoMachine{}
		require.NoError(t, k8sClient.Get(ctx, ctrlclient.ObjectKey{Namespace: constants.LegacyManagementNamespace, Name: nodeName}, nicoMachine))
		return nicoMachine.Spec.NVLinkLogicalPartitionID
	}

	for range 2 {
		assert.Equal(t, partitionA.String(), create("node-old-set", nodeSetWithPartition(&partitionA)), "node in a node set with partition A")
		assert.Empty(t, create("node-unpartitioned-set", nodeSetWithPartition(nil)), "node in a node set without a partition")
	}
	assert.Equal(t, partitionB.String(), create("node-new-set", nodeSetWithPartition(&partitionB)), "node in the node set created after the change")
}

// A refused image creates no NicoMachine, bootstrap Secret or Machine.
func TestClient_CreateMachine_ImageVerification(t *testing.T) {
	const release = "test-os"
	rejected := fmt.Errorf("untrusted signer: %w", shared.ErrImageRejected)

	tests := []struct {
		name         string
		permissive   bool
		verifierErr  error
		wantRefused  bool
		wantRejected bool
	}{
		{name: "enforcing refuses a rejected image and creates nothing", verifierErr: rejected, wantRefused: true, wantRejected: true},
		{name: "enforcing refuses during a verifier outage and creates nothing", verifierErr: errors.New("registry unreachable"), wantRefused: true},
		{name: "permissive creates the machine for a rejected image", permissive: true, verifierErr: rejected},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			nodeSet := db.NodeSet{KubernetesVersion: "1.32.1"}
			nodeSet.SetNico(db.NicoNodePoolProvider{Release: release, DiskSelectionStrategy: db.DiskSelectionStrategySmallest})
			nodePool := db.NodePool{}
			nodePool.SetNico(db.NicoNodePoolProvider{
				InstanceTypeID: uuid.MustParse("70000000-0000-0000-0000-000000000005"),
				VpcPrefixIDs:   []uuid.UUID{uuid.MustParse("70000000-0000-0000-0000-000000000007")},
			})
			cluster := db.Cluster{Name: "cluster-a", CniPlugin: db.CNICalico}
			cluster.SetNicoProvider(db.NicoClusterProvider{VpcID: uuid.MustParse("70000000-0000-0000-0000-000000000006")})

			k8sClient := newMachineCreateClient(t, testNodePoolRelease(release, "#!ipxe\n# worker image\n", "#cloud-config\n")...)
			verifier := &stubVerifier{err: tt.verifierErr}
			deps := testMachineCreateDeps(k8sClient)
			deps.Config.ImageVerificationEnabled = true
			deps.Config.ImageVerificationPermissive = tt.permissive
			deps.ImageVerifier = verifier

			err := New().CreateMachine(ctx, deps, db.Node{Name: "node-0", Nico: &db.NicoNodeProvider{}}, nodeSet, nodePool, cluster)
			assert.Equal(t, 1, verifier.calls)

			nicoMachines := &nicov1.NicoMachineList{}
			require.NoError(t, k8sClient.List(ctx, nicoMachines))
			machines := &clusterv1.MachineList{}
			require.NoError(t, k8sClient.List(ctx, machines))
			secrets := &corev1.SecretList{}
			require.NoError(t, k8sClient.List(ctx, secrets))

			if !tt.wantRefused {
				require.NoError(t, err)
				assert.Len(t, nicoMachines.Items, 1)
				assert.Len(t, machines.Items, 1)
				return
			}
			require.ErrorIs(t, err, ErrImageVerificationFailed)
			assert.Equal(t, tt.wantRejected, errors.Is(err, shared.ErrImageRejected), "only a rejection is final")
			assert.Empty(t, nicoMachines.Items, "a refused image must not reach a NicoMachine")
			assert.Empty(t, machines.Items)
			assert.Empty(t, secrets.Items)
		})
	}
}

func newMachineCreateClient(t *testing.T, objects ...ctrlclient.Object) ctrlclient.Client {
	t.Helper()

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, clusterv1.AddToScheme(scheme))
	require.NoError(t, nicov1.AddToScheme(scheme))
	require.NoError(t, internalv1.AddToScheme(scheme))
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

// testMachineCreateDeps is the least Activities has to supply for the NICo
// path: it never mints a SPIRE join token, and the instance type a
// control-plane node already carries needs no seeding.
func testMachineCreateDeps(k8sClient ctrlclient.Client) shared.MachineCreateDeps {
	cfg := config.Config{
		DgxcTenantUser:     "nvidia",
		DgxcTenantPassword: "password",
		NodeAgent:          config.NodeAgentConfig{Port: "15005"},
	}

	return shared.MachineCreateDeps{
		K8sClient:        k8sClient,
		FieldManagerName: "cloud-workflow-engine",
		Namespace:        constants.LegacyManagementNamespace,
		Config:           cfg,
		NodeAgentBootstrapFiles: func(db.Node) ([]db.CloudInitFile, error) {
			return nil, nil
		},
		GetTrustDomainBundle: func(context.Context, config.Config) (string, string, error) {
			return "example.com", "trust-bundle", nil
		},
		SeedControlPlaneInstanceType: func(_ context.Context, _ db.Node, nodePool db.NodePool) (db.NodePool, error) {
			return nodePool, nil
		},
	}
}

func testNodePoolRelease(name, ipxe, userData string) []ctrlclient.Object {
	return []ctrlclient.Object{
		testMachineImage(name+"-image", ipxe),
		&internalv1.NodePoolRelease{
			ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: injectedVersionAnnotations()},
			Spec: internalv1.NodePoolReleaseSpec{
				MachineImageRef: internalv1.MachineImageReference{Name: internalv1.ResourceName(name + "-image")},
				MachineInit:     internalv1.MachineInit{UserDataTemplate: userData},
			},
		},
	}
}

// testClusterRelease gives its image its own name, so a NodePoolRelease of the
// same release name does not share it and the two cannot be confused.
func testClusterRelease(name, ipxe, userData string, deprecated bool) []ctrlclient.Object {
	return []ctrlclient.Object{
		testMachineImage(name+"-control-plane-image", ipxe),
		&internalv1.ClusterRelease{
			ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: injectedVersionAnnotations()},
			Spec: internalv1.ClusterReleaseSpec{
				MachineImageRef: internalv1.MachineImageReference{Name: internalv1.ResourceName(name + "-control-plane-image")},
				MachineInit:     internalv1.MachineInit{UserDataTemplate: userData},
				Lifecycle:       internalv1.ReleaseLifecycle{Deprecated: deprecated},
			},
		},
	}
}

func testMachineImage(name, ipxe string) *internalv1.MachineImage {
	return &internalv1.MachineImage{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: internalv1.MachineImageSpec{
			OperatingSystem: internalv1.OperatingSystem{Family: "ubuntu", Version: "24.04"},
			Architecture:    "amd64",
			BuildDate:       "2026-01-01",
			NICo:            internalv1.NICoBoot{IPXEScript: ipxe},
		},
	}
}

func injectedVersionAnnotations() map[string]string {
	return map[string]string{
		internalv1.MachineInitKubernetesVersionAnnotation:         "",
		internalv1.MachineInitKubernetesVersionInjectedAnnotation: "true",
	}
}
