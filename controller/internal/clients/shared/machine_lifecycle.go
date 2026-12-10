// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package shared

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	capiexternal "sigs.k8s.io/cluster-api/controllers/external"
	capiconditions "sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/keys"
)

var ErrHardRebootUnsupported = errors.New("hard reboot is not supported by this machine provider")

type MachineWaitProgress struct {
	ProviderID     string
	PendingMessage string
}

type MachineWaitResult struct {
	Ready          bool
	ProviderID     string
	IP             string
	NodeName       string
	InstanceTypeID string
	MachineID      string
	ApplyIdentity  func(node *db.Node) error
}

type MachineWaitDeps struct {
	MachineAdvanceDeps

	Namespace string

	ProvisioningMessage string

	FinishFailureDomainMove func(ctx context.Context, node db.Node, machine *clusterv1.Machine) (db.Node, error)

	FailureDomainWaitNote func(node db.Node) string

	ReportProgress func(ctx context.Context, progress MachineWaitProgress) error

	TenantClient func(ctx context.Context) (client.Client, error)
}

type MachineDeleteDeps struct {
	K8sClient client.Client

	Namespace string

	HealthIssueFieldManager string

	WaitForDeleted func(ctx context.Context, obj client.Object) error

	WaitForDeletedIn func(ctx context.Context, k8sClient client.Client, obj client.Object) error

	TenantClient func(ctx context.Context) (client.Client, error)
}

type MachineRebootDeps struct {
	K8sClient client.Client

	Namespace string

	FieldManager string
}

type MachineAdvancer interface {
	TryAdvanceStuckMachine(ctx context.Context, deps MachineAdvanceDeps, node db.Node, nodeSet db.NodeSet, nodePool db.NodePool, machine *clusterv1.Machine) (bool, error)
	DescribeStuckMachine(ctx context.Context, deps MachineAdvanceDeps, nodePool db.NodePool, machine *clusterv1.Machine) (string, error)
	ApplyObservedNodeIdentity(node *db.Node, infraMachine *unstructured.Unstructured) error
}

func MachineInfrastructureReadyMessage(machine *clusterv1.Machine) string {
	condition := capiconditions.Get(machine, clusterv1.MachineInfrastructureReadyCondition)
	if condition == nil {
		return ""
	}
	return condition.Message
}

func FirstMachineIPAddress(addresses clusterv1.MachineAddresses) string {
	for _, address := range addresses {
		if address.Type == clusterv1.MachineInternalIP && address.Address != "" {
			return address.Address
		}
	}
	for _, address := range addresses {
		if address.Type == clusterv1.MachineExternalIP && address.Address != "" {
			return address.Address
		}
	}
	for _, address := range addresses {
		if address.Address != "" {
			return address.Address
		}
	}
	return ""
}

func FirstInfrastructureRefIPAddress(ctx context.Context, k8sClient client.Client, machine *clusterv1.Machine) (string, error) {
	infraObj, err := capiexternal.GetObjectFromContractVersionedRef(ctx, k8sClient, machine.Spec.InfrastructureRef, machine.Namespace)
	if err != nil {
		return "", err
	}

	rawAddresses, found, err := unstructured.NestedSlice(infraObj.Object, "status", "addresses")
	if err != nil || !found {
		return "", err
	}

	addresses := make(clusterv1.MachineAddresses, 0, len(rawAddresses))
	for _, rawAddress := range rawAddresses {
		addressMap, ok := rawAddress.(map[string]any)
		if !ok {
			continue
		}
		addressValue, _ := addressMap["address"].(string)
		typeValue, _ := addressMap["type"].(string)
		if addressValue == "" {
			continue
		}
		addresses = append(addresses, clusterv1.MachineAddress{
			Type:    clusterv1.MachineAddressType(typeValue),
			Address: addressValue,
		})
	}

	return FirstMachineIPAddress(addresses), nil
}

func InstanceTypeIDFromInfraRef(ctx context.Context, k8sClient client.Client, machine *clusterv1.Machine) (uuid.UUID, error) {
	infraObj, err := capiexternal.GetObjectFromContractVersionedRef(ctx, k8sClient, machine.Spec.InfrastructureRef, machine.Namespace)
	if err != nil {
		return uuid.Nil, err
	}

	raw, found, err := unstructured.NestedString(infraObj.Object, "spec", "instanceTypeID")
	if err != nil {
		return uuid.Nil, err
	}
	if !found || raw == "" {
		return uuid.Nil, nil
	}

	instanceTypeID, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil, fmt.Errorf("infra machine %s has invalid instanceTypeID %q: %w", infraObj.GetName(), raw, err)
	}
	return instanceTypeID, nil
}

func ForgeIdentityFromNode(node db.Node) (string, string) {
	if node.Nico == nil {
		return "", ""
	}
	return node.Nico.ForgeInstanceID, node.Nico.ForgeMachineID
}

func WaitForCAPIMachineReady(
	ctx context.Context,
	provider MachineAdvancer,
	deps MachineWaitDeps,
	node db.Node,
	nodeSet db.NodeSet,
	nodePool db.NodePool,
) (MachineWaitResult, error) {
	machine := &clusterv1.Machine{}
	if err := deps.K8sClient.Get(ctx, client.ObjectKey{Namespace: deps.Namespace, Name: node.Name}, machine); err != nil {
		return MachineWaitResult{}, fmt.Errorf("failed to get CAPI machine: %w", err)
	}
	var err error
	if deps.FinishFailureDomainMove != nil {
		if node, err = deps.FinishFailureDomainMove(ctx, node, machine); err != nil {
			return MachineWaitResult{}, err
		}
	}

	stuckMessage := ""
	if machine.Spec.ProviderID == "" {
		describeMessage, describeErr := provider.DescribeStuckMachine(ctx, deps.MachineAdvanceDeps, nodePool, machine)
		if describeErr != nil {
			slog.WarnContext(ctx, "Could not describe stuck CAPI machine; keeping the infrastructure message",
				"nodeID", node.ID, "machine", machine.Name, "error", describeErr)
		}
		stuckMessage = describeMessage
		if deps.FailureDomainWaitNote != nil {
			if note := deps.FailureDomainWaitNote(node); note != "" {
				stuckMessage = cmp.Or(stuckMessage, MachineInfrastructureReadyMessage(machine), deps.ProvisioningMessage) + "; " + note
			}
		}
	}
	if deps.ReportProgress != nil {
		progress := MachineWaitProgress{ProviderID: machine.Spec.ProviderID}
		if machine.Spec.ProviderID == "" {
			progress.PendingMessage = cmp.Or(stuckMessage, MachineInfrastructureReadyMessage(machine))
		}
		if err := deps.ReportProgress(ctx, progress); err != nil {
			return MachineWaitResult{}, err
		}
	}

	ipAddress := FirstMachineIPAddress(machine.Status.Addresses)
	if ipAddress == "" {
		ipAddress, err = FirstInfrastructureRefIPAddress(ctx, deps.K8sClient, machine)
		if err != nil {
			return MachineWaitResult{}, fmt.Errorf("failed to get IP address from infrastructure ref for CAPI machine %s: %w", machine.Name, err)
		}
	}
	if ipAddress == "" {
		if _, err := provider.TryAdvanceStuckMachine(ctx, deps.MachineAdvanceDeps, node, nodeSet, nodePool, machine); err != nil {
			return MachineWaitResult{}, err
		}

		return MachineWaitResult{}, fmt.Errorf("capi machine %s has no IP addresses in status or infrastructure ref", machine.Name)
	}

	result := MachineWaitResult{
		Ready:      true,
		ProviderID: machine.Spec.ProviderID,
		IP:         ipAddress,
		NodeName:   machine.Name,
	}

	if node.NicoInstanceTypeID() == uuid.Nil {
		observedInstanceTypeID, err := InstanceTypeIDFromInfraRef(ctx, deps.K8sClient, machine)
		if err != nil {
			slog.WarnContext(ctx, "Could not resolve instance type for CAPI machine; skipping instance type stamp",
				"nodeID", node.ID, "machine", machine.Name, "error", err)
		} else if observedInstanceTypeID != uuid.Nil {
			result.InstanceTypeID = observedInstanceTypeID.String()
		}
	}

	infraMachine, err := capiexternal.GetObjectFromContractVersionedRef(ctx, deps.K8sClient, machine.Spec.InfrastructureRef, machine.Namespace)
	if err != nil {
		slog.WarnContext(ctx, "Could not read infrastructure machine for CAPI machine; skipping identity stamp",
			"nodeID", node.ID, "machine", machine.Name, "error", err)
	} else {
		result.ApplyIdentity = func(n *db.Node) error {
			return provider.ApplyObservedNodeIdentity(n, infraMachine)
		}
	}

	return result, nil
}

func DeleteCAPIMachine(ctx context.Context, deps MachineDeleteDeps, node db.Node, healthIssue *string, wait bool) error {
	machine := &clusterv1.Machine{
		TypeMeta: metav1.TypeMeta{
			APIVersion: clusterv1.GroupVersion.String(),
			Kind:       "Machine",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      node.Name,
			Namespace: deps.Namespace,
		},
	}

	if healthIssue != nil {
		slog.InfoContext(ctx, "Applying machine health issue annotation", "nodeID", node.ID, "machine", machine.Name, "machineHealthIssue", healthIssue)
		machine.Annotations = map[string]string{keys.MachineHealthIssue.String(): *healthIssue}

		if err := deps.K8sClient.Patch(ctx, machine, client.Apply, client.FieldOwner(deps.HealthIssueFieldManager), client.ForceOwnership); err != nil {
			return fmt.Errorf("failed to apply machine health issue annotation: %w", err)
		}
	}

	forgeInstanceID, forgeMachineID := ForgeIdentityFromNode(node)
	slog.InfoContext(ctx, "Deleting CAPI machine",
		"nodeID", node.ID,
		"machine", machine.Name,
		"forgeInstanceID", forgeInstanceID,
		"forgeMachineID", forgeMachineID,
	)
	if err := deps.K8sClient.Delete(ctx, machine); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete machine %s: %w", machine.Name, err)
	}
	if wait {
		if err := deps.WaitForDeleted(ctx, machine); err != nil {
			return fmt.Errorf("failed waiting for machine %s deletion: %w", machine.Name, err)
		}
	}

	bootstrapSecret := &corev1.Secret{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "Secret",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-bootstrap-data", node.Name),
			Namespace: deps.Namespace,
		},
	}
	if err := deps.K8sClient.Delete(ctx, bootstrapSecret); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete bootstrap secret %s: %w", bootstrapSecret.Name, err)
	}
	if wait {
		if err := deps.WaitForDeleted(ctx, bootstrapSecret); err != nil {
			return fmt.Errorf("failed waiting for bootstrap secret %s deletion: %w", bootstrapSecret.Name, err)
		}
	}

	return nil
}

func ApplyCAPIMachineRebootAnnotation(ctx context.Context, deps MachineRebootDeps, node db.Node, annotationKeys []string, annotation *string) error {
	annotations := map[string]string{}
	if annotation != nil {
		for _, key := range annotationKeys {
			annotations[key] = *annotation
		}
	}

	machine := &clusterv1.Machine{
		TypeMeta: metav1.TypeMeta{
			APIVersion: clusterv1.GroupVersion.String(),
			Kind:       "Machine",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:        node.Name,
			Namespace:   deps.Namespace,
			Annotations: annotations,
		},
	}

	if err := deps.K8sClient.Patch(ctx, machine, client.Apply, client.FieldOwner(deps.FieldManager), client.ForceOwnership); err != nil {
		return fmt.Errorf("failed to apply machine reboot annotation: %w", err)
	}
	return nil
}
