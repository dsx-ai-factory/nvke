// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
	"fmt"
	"io"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	reflectionpb "google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/reflect/protoreflect"

	nvkeproto "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

// SupportsKubeadmFiles reports whether the node agent accepts staged files on
// both kubeadm init and kubeadm join requests.
func (c *NodeAgentClient) SupportsKubeadmFiles(ctx context.Context, node db.Node) (bool, error) {
	return c.supportsRequestField(ctx, node, "files", "kubeadm file")
}

// SupportsHostCustomization reports whether the node agent accepts pre-kubeadm
// commands on both kubeadm init and kubeadm join requests. Host customization
// files travel in the requests' files, which every agent that has this field accepts.
func (c *NodeAgentClient) SupportsHostCustomization(ctx context.Context, node db.Node) (bool, error) {
	return c.supportsRequestField(ctx, node, "pre_kubeadm_commands", "host customization")
}

func (c *NodeAgentClient) supportsRequestField(ctx context.Context, node db.Node, field, capability string) (bool, error) {
	conn, cleanup, err := c.getGRPCConnection(ctx, node)
	if err != nil {
		return false, fmt.Errorf("failed to connect to node agent for %s capability on node %s: %w", capability,
			node.Name, err)
	}
	defer cleanup()

	supported, err := supportsRequestField(ctx, conn, field)
	if err != nil {
		return false, fmt.Errorf("failed to inspect %s capability on node %s: %w", capability, node.Name, err)
	}
	return supported, nil
}

func supportsRequestField(ctx context.Context, conn grpc.ClientConnInterface, field string) (bool, error) {
	symbols, err := requestFieldSymbols(field)
	if err != nil {
		return false, err
	}
	return supportsSymbols(ctx, conn, symbols)
}

// supportsSymbols reports whether the agent's gRPC reflection knows every symbol. An agent without reflection, or
// one that does not know a symbol, does not support it; any other failure is an error.
func supportsSymbols(ctx context.Context, conn grpc.ClientConnInterface, symbols []string) (bool, error) {
	if conn == nil {
		return false, fmt.Errorf("grpc connection is nil")
	}

	stream, err := reflectionpb.NewServerReflectionClient(conn).ServerReflectionInfo(ctx)
	if err != nil {
		return false, fmt.Errorf("open grpc reflection stream: %w", err)
	}
	defer func() { _ = stream.CloseSend() }()

	for _, symbol := range symbols {
		if err := stream.Send(&reflectionpb.ServerReflectionRequest{
			MessageRequest: &reflectionpb.ServerReflectionRequest_FileContainingSymbol{
				FileContainingSymbol: symbol,
			},
		}); err != nil && !errors.Is(err, io.EOF) {
			return false, fmt.Errorf("query grpc reflection for %s: %w", symbol, err)
		}

		// A server-side stream failure is reported by Send as io.EOF; Recv
		// carries the actual gRPC status, including Unimplemented from agents
		// that do not expose reflection.
		resp, err := stream.Recv()
		if status.Code(err) == codes.Unimplemented {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("receive grpc reflection response for %s: %w", symbol, err)
		}
		if reflectionErr := resp.GetErrorResponse(); reflectionErr != nil {
			if reflectionErr.GetErrorCode() == int32(codes.NotFound) {
				return false, nil
			}
			return false, fmt.Errorf(
				"grpc reflection failed for %s: code=%d message=%s",
				symbol,
				reflectionErr.GetErrorCode(),
				reflectionErr.GetErrorMessage(),
			)
		}
		if resp.GetFileDescriptorResponse() == nil {
			return false, fmt.Errorf("grpc reflection returned no descriptor for %s", symbol)
		}
	}

	return true, nil
}

func requestFieldSymbols(fieldName string) ([]string, error) {
	messages := []protoreflect.MessageDescriptor{
		(&nvkeproto.KubeadmInitRequest{}).ProtoReflect().Descriptor(),
		(&nvkeproto.KubeadmJoinRequest{}).ProtoReflect().Descriptor(),
	}
	symbols := make([]string, 0, len(messages))
	for _, message := range messages {
		field := message.Fields().ByName(protoreflect.Name(fieldName))
		if field == nil {
			return nil, fmt.Errorf("local protobuf descriptor %s has no %s field", message.FullName(), fieldName)
		}
		symbols = append(symbols, string(field.FullName()))
	}
	return symbols, nil
}
