// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"

	"github.com/google/uuid"

	nvkeproto "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/materialrelay"
)

var _ materialrelay.Agent = (*MaterialRelayAgent)(nil)

// MaterialRelayAgent is the materialrelay.Agent for a Client. It maps the
// relay's types to and from proto and returns the Client's errors, which keep
// the agent's gRPC status code.
type MaterialRelayAgent struct {
	client Client
}

// NewMaterialRelayAgent returns the materialrelay.Agent for client.
func NewMaterialRelayAgent(client Client) *MaterialRelayAgent {
	return &MaterialRelayAgent{client: client}
}

// BeginReceive calls BeginSharedMaterialReceive.
func (a *MaterialRelayAgent) BeginReceive(
	ctx context.Context,
	node db.Node,
	clusterID uuid.UUID,
	protection materialrelay.Protection,
) (materialrelay.Recipient, error) {
	resp, err := a.client.BeginSharedMaterialReceive(ctx, node, &nvkeproto.BeginSharedMaterialReceiveRequest{
		ClusterId:  clusterID.String(),
		Protection: protectionToProto(protection),
	})
	if err != nil {
		return materialrelay.Recipient{}, err
	}
	return materialrelay.Recipient{
		PublicKey:   resp.GetRecipient().GetPublicKey(),
		Attestation: resp.GetRecipient().GetAttestation(),
	}, nil
}

// Export calls ExportSharedMaterial.
func (a *MaterialRelayAgent) Export(
	ctx context.Context,
	node db.Node,
	recipient materialrelay.Recipient,
	clusterID uuid.UUID,
	protection materialrelay.Protection,
) (materialrelay.Sealed, error) {
	resp, err := a.client.ExportSharedMaterial(ctx, node, &nvkeproto.ExportSharedMaterialRequest{
		Recipient: &nvkeproto.SharedMaterialRecipient{
			PublicKey:   recipient.PublicKey,
			Attestation: recipient.Attestation,
		},
		ClusterId:  clusterID.String(),
		Protection: protectionToProto(protection),
	})
	if err != nil {
		return materialrelay.Sealed{}, err
	}
	return materialrelay.Sealed{Payload: resp.GetSealed().GetPayload()}, nil
}

// Install calls InstallSharedMaterial.
func (a *MaterialRelayAgent) Install(
	ctx context.Context,
	node db.Node,
	sealed materialrelay.Sealed,
	clusterID uuid.UUID,
	protection materialrelay.Protection,
) error {
	_, err := a.client.InstallSharedMaterial(ctx, node, &nvkeproto.InstallSharedMaterialRequest{
		Sealed:     &nvkeproto.SealedSharedMaterial{Payload: sealed.Payload},
		ClusterId:  clusterID.String(),
		Protection: protectionToProto(protection),
	})
	return err
}

func protectionToProto(protection materialrelay.Protection) nvkeproto.SharedMaterialProtection {
	switch protection {
	case materialrelay.ProtectionSealed:
		return nvkeproto.SharedMaterialProtection_SHARED_MATERIAL_PROTECTION_SEALED
	case materialrelay.ProtectionUnspecified:
		return nvkeproto.SharedMaterialProtection_SHARED_MATERIAL_PROTECTION_UNSPECIFIED
	default:
		return nvkeproto.SharedMaterialProtection_SHARED_MATERIAL_PROTECTION_UNSPECIFIED
	}
}
