// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/descriptorpb"

	nvkeproto "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

// descriptorWithoutExternalPKI is the current node-agent descriptor as an agent that predates external PKI serves it.
func descriptorWithoutExternalPKI() *descriptorpb.FileDescriptorProto {
	descriptor := currentNodeAgentDescriptor()
	for _, message := range descriptor.GetMessageType() {
		if message.GetName() != "KubeadmInitRequest" {
			continue
		}
		fields := message.GetField()[:0]
		for _, field := range message.GetField() {
			if field.GetName() != "external_pki" {
				fields = append(fields, field)
			}
		}
		message.Field = fields
	}
	return descriptor
}

func TestSupportsKubeadmInitExternalPKIViaReflection(t *testing.T) {
	tests := map[string]struct {
		descriptor         *descriptorpb.FileDescriptorProto
		reflectionDisabled bool
		wantSupported      bool
	}{
		"current agent knows external_pki": {
			descriptor:    currentNodeAgentDescriptor(),
			wantSupported: true,
		},
		"agent that predates external PKI": {
			descriptor: descriptorWithoutExternalPKI(),
		},
		"agent without reflection": {
			reflectionDisabled: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			conn := newReflectionTestConnection(t, test.descriptor, test.reflectionDisabled)

			supported, err := supportsKubeadmInitExternalPKI(context.Background(), conn)

			require.NoError(t, err)
			require.Equal(t, test.wantSupported, supported)
		})
	}
}

func TestRequireKubeadmInitExternalPKI(t *testing.T) {
	node := db.Node{Name: "cp-0"}
	withPKI := &nvkeproto.KubeadmInitRequest{ExternalPki: &nvkeproto.ExternalPKI{ClusterUuid: "example"}}

	tests := map[string]struct {
		descriptor *descriptorpb.FileDescriptorProto
		req        *nvkeproto.KubeadmInitRequest
		wantErr    error
	}{
		"a request without the option is sent to any agent": {
			descriptor: descriptorWithoutExternalPKI(),
			req:        &nvkeproto.KubeadmInitRequest{},
		},
		"a current agent gets the option": {
			descriptor: currentNodeAgentDescriptor(),
			req:        withPKI,
		},
		"an agent that would drop the option is refused": {
			descriptor: descriptorWithoutExternalPKI(),
			req:        withPKI,
			wantErr:    ErrExternalPKIUnsupported,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			conn := newReflectionTestConnection(t, test.descriptor, false)

			err := requireKubeadmInitExternalPKI(context.Background(), conn, node, test.req)

			if test.wantErr == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, test.wantErr)
			require.ErrorContains(t, err, "node cp-0")
		})
	}
}
