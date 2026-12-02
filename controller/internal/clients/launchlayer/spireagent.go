// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package launchlayer

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/dsx-ai-factory/nvke/controller/internal/clients/shared"
	"github.com/dsx-ai-factory/nvke/controller/internal/constants"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

// ValidateNodeAgentProfile rejects a SPIFFE-enabled node that would attest
// any way but dsxImds. dsxImds is the one identity a LaunchLayer node has:
// the Compute API reports no TPM endorsement key, and join-token
// attestation is not offered for the production-target provider. A vmProfile
// pool also requires external mTLS for the node-agent connection.
func (*Client) ValidateNodeAgentProfile(profile db.Node, nodePool db.NodePool) error {
	if !profile.SpiffeEnabled {
		return nil
	}
	if profile.SpireAttestationMethod != db.SpireAttestationMethodDSXIMDS {
		return fmt.Errorf("SPIFFE-enabled LaunchLayer nodes require %s SPIRE attestation, got %s",
			db.SpireAttestationMethodDSXIMDS, profile.SpireAttestationMethod)
	}
	if nodePool.LaunchLayer != nil && nodePool.LaunchLayer.VMProfile != "" && !profile.NodeAgentExternalMTLSEnabled {
		return fmt.Errorf("SPIFFE-enabled LaunchLayer nodes without external mTLS require hostOSProfile: "+
			"%s attestation is not available to vmProfile %q instances", db.SpireAttestationMethodDSXIMDS, nodePool.LaunchLayer.VMProfile)
	}
	return nil
}

// SpireAgentPath returns DSXImdsAgentPath for a SPIFFE-enabled node that
// attests with dsxImds. A node without SPIFFE, or attesting any other way, has
// no path from here.
func (*Client) SpireAgentPath(ctx context.Context, k8sClient client.Client, node db.Node, machine *clusterv1.Machine) (string, error) {
	if !node.SpiffeEnabled || node.SpireAttestationMethod != db.SpireAttestationMethodDSXIMDS {
		return "", nil
	}
	return DSXImdsAgentPath(ctx, k8sClient, machine)
}

// DSXImdsAgentPath resolves the dsx_imds parent from the CAPLL machine's
// provisioning profile and instance ID, and the cluster's VPC organization.
func DSXImdsAgentPath(ctx context.Context, k8sClient client.Client, machine *clusterv1.Machine) (string, error) {
	infraMachine, err := getCAPLLObject(ctx, k8sClient, machine.Namespace, machine.Spec.InfrastructureRef.Name, "LaunchLayerMachine")
	if err != nil {
		return "", err
	}
	instanceID, _, err := unstructured.NestedString(infraMachine.Object, "status", "instanceID")
	if err != nil {
		return "", fmt.Errorf("read LaunchLayerMachine status.instanceID: %w", err)
	}
	if instanceID == "" {
		return "", fmt.Errorf("%w: LaunchLayerMachine %s/%s has no status.instanceID yet",
			shared.ErrSpireAgentPathPending, machine.Namespace, machine.Spec.InfrastructureRef.Name)
	}
	substrate, err := agentSubstrate(infraMachine)
	if err != nil {
		return "", err
	}

	cluster, err := util.GetClusterByName(ctx, k8sClient, machine.Namespace, machine.Spec.ClusterName)
	if err != nil {
		return "", fmt.Errorf("get cluster for Machine %s/%s: %w", machine.Namespace, machine.Name, err)
	}
	infraCluster, err := getCAPLLObject(ctx, k8sClient, cluster.Namespace, cluster.Spec.InfrastructureRef.Name, "LaunchLayerCluster")
	if err != nil {
		return "", err
	}
	orgID, _, err := unstructured.NestedString(infraCluster.Object, "status", "vpc", "orgID")
	if err != nil {
		return "", fmt.Errorf("read LaunchLayerCluster status.vpc.orgID: %w", err)
	}
	if orgID == "" {
		return "", fmt.Errorf("%w: LaunchLayerCluster %s/%s has no status.vpc.orgID yet",
			shared.ErrSpireAgentPathPending, cluster.Namespace, cluster.Spec.InfrastructureRef.Name)
	}

	return constants.DSXIMDSSpireAgentPath + orgID + "/" + substrate + "/" + instanceID, nil
}

func agentSubstrate(machine *unstructured.Unstructured) (string, error) {
	// Use the LaunchLayer InstanceType's spec.machineType once it is available here.
	vmProfile, _, err := unstructured.NestedString(machine.Object, "spec", "vmProfile")
	if err != nil {
		return "", fmt.Errorf("read LaunchLayerMachine spec.vmProfile: %w", err)
	}
	hostProfile, _, err := unstructured.NestedString(machine.Object, "spec", "hostOSProfile")
	if err != nil {
		return "", fmt.Errorf("read LaunchLayerMachine spec.hostOSProfile: %w", err)
	}
	switch {
	case vmProfile != "" && hostProfile != "":
		return "", fmt.Errorf("LaunchLayerMachine %s/%s sets both vmProfile and hostOSProfile", machine.GetNamespace(), machine.GetName())
	case vmProfile != "":
		return "vm", nil
	default:
		// With neither profile, Compute chooses the instance type's default.
		// CAPLL does not expose its substrate, so retain the historical parent.
		return "bm", nil
	}
}

// NVKE writes the infrastructure references it follows, so they need no check.
func getCAPLLObject(ctx context.Context, k8sClient client.Client, namespace, name, kind string) (*unstructured.Unstructured, error) {
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion(infrastructureAPIVersion)
	obj.SetKind(kind)
	if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, obj); err != nil {
		return nil, fmt.Errorf("get %s %s/%s: %w", kind, namespace, name, err)
	}
	return obj, nil
}
