// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
	"fmt"
	"time"

	"google.golang.org/grpc"

	nvkeproto "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

// ErrExternalPKIUnsupported reports a node agent that does not know KubeadmInitRequest.external_pki. Such an agent
// ignores the field and kubeadm self-signs the cluster's CAs, so an external-PKI init must not be sent to it.
var ErrExternalPKIUnsupported = errors.New("runs a node agent that cannot have the cluster CAs signed by Vault; upgrade it before kubeadm init")

// externalPKICapabilityTimeout bounds the reflection query that asks the agent whether it knows external_pki.
const (
	externalPKICapabilityTimeout = 30 * time.Second
)

// SupportsKubeadmInitExternalPKI reports whether the node agent knows KubeadmInitRequest.external_pki, by asking its
// gRPC reflection. An agent without reflection does not.
func (c *NodeAgentClient) SupportsKubeadmInitExternalPKI(ctx context.Context, node db.Node) (bool, error) {
	conn, cleanup, err := c.getGRPCConnection(ctx, node)
	if err != nil {
		return false, fmt.Errorf("failed to connect to node agent for external PKI capability on node %s: %w", node.Name, err)
	}
	defer cleanup()

	supported, err := supportsKubeadmInitExternalPKI(ctx, conn)
	if err != nil {
		return false, fmt.Errorf("failed to inspect external PKI capability on node %s: %w", node.Name, err)
	}
	return supported, nil
}

func supportsKubeadmInitExternalPKI(ctx context.Context, conn grpc.ClientConnInterface) (bool, error) {
	field := (&nvkeproto.KubeadmInitRequest{}).ProtoReflect().Descriptor().Fields().ByName("external_pki")
	if field == nil {
		return false, errors.New("local protobuf descriptor proto.KubeadmInitRequest has no external_pki field")
	}
	ctx, cancel := context.WithTimeout(ctx, externalPKICapabilityTimeout)
	defer cancel()
	return supportsSymbols(ctx, conn, []string{string(field.FullName())})
}

// requireKubeadmInitExternalPKI refuses an external-PKI init request for an agent that would drop the option, so the
// transport fails closed even if a caller skipped SupportsKubeadmInitExternalPKI. A request without the option passes.
func requireKubeadmInitExternalPKI(ctx context.Context, conn grpc.ClientConnInterface, node db.Node, req *nvkeproto.KubeadmInitRequest) error {
	if req.GetExternalPki() == nil {
		return nil
	}
	supported, err := supportsKubeadmInitExternalPKI(ctx, conn)
	if err != nil {
		return fmt.Errorf("failed to inspect external PKI capability on node %s: %w", node.Name, err)
	}
	if !supported {
		return fmt.Errorf("node %s %w", node.Name, ErrExternalPKIUnsupported)
	}
	return nil
}
