// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"io"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/reflection"
	reflectionpb "google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"

	nvkeproto "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
)

func TestSupportsRequestFieldViaReflection(t *testing.T) {
	for _, field := range []string{"files", "pre_kubeadm_commands"} {
		t.Run(field, func(t *testing.T) {
			tests := map[string]struct {
				descriptor         *descriptorpb.FileDescriptorProto
				reflectionDisabled bool
				wantSupported      bool
			}{
				"current agent exposes both fields": {
					descriptor:    currentNodeAgentDescriptor(),
					wantSupported: true,
				},
				"legacy agent exposes neither field": {
					descriptor: descriptorWithoutField(field),
				},
				"agent missing one field uses fallback": {
					descriptor: descriptorWithoutField(field, "KubeadmJoinRequest"),
				},
				"agent without reflection uses fallback": {
					reflectionDisabled: true,
				},
			}

			for name, test := range tests {
				t.Run(name, func(t *testing.T) {
					conn := newReflectionTestConnection(t, test.descriptor, test.reflectionDisabled)

					supported, err := supportsRequestField(context.Background(), conn, field)

					require.NoError(t, err)
					require.Equal(t, test.wantSupported, supported)
				})
			}
		})
	}
}

func TestSupportsKubeadmFilesRejectsNilConnection(t *testing.T) {
	_, err := supportsRequestField(context.Background(), nil, "files")

	require.EqualError(t, err, "grpc connection is nil")
}

func TestSupportsKubeadmFilesReadsStatusAfterSendEOF(t *testing.T) {
	tests := map[string]struct {
		recvErr       error
		wantSupported bool
		wantError     string
	}{
		"unimplemented reflection uses fallback": {
			recvErr: status.Error(codes.Unimplemented, "reflection is not enabled"),
		},
		"operational failure is propagated": {
			recvErr:   status.Error(codes.Unavailable, "connection lost"),
			wantError: "connection lost",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			supported, err := supportsRequestField(context.Background(), &sendEOFReflectionConn{
				recvErr: test.recvErr,
			}, "files")

			if test.wantError != "" {
				require.ErrorContains(t, err, test.wantError)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, test.wantSupported, supported)
		})
	}
}

type sendEOFReflectionConn struct {
	grpc.ClientConnInterface
	recvErr error
}

func (c *sendEOFReflectionConn) NewStream(
	context.Context,
	*grpc.StreamDesc,
	string,
	...grpc.CallOption,
) (grpc.ClientStream, error) {
	return &sendEOFReflectionStream{recvErr: c.recvErr}, nil
}

type sendEOFReflectionStream struct {
	grpc.ClientStream
	recvErr error
}

func (*sendEOFReflectionStream) SendMsg(any) error {
	return io.EOF
}

func (s *sendEOFReflectionStream) RecvMsg(any) error {
	return s.recvErr
}

func (*sendEOFReflectionStream) CloseSend() error {
	return nil
}

func currentNodeAgentDescriptor() *descriptorpb.FileDescriptorProto {
	return protodesc.ToFileDescriptorProto(
		(&nvkeproto.KubeadmInitRequest{}).ProtoReflect().Descriptor().ParentFile(),
	)
}

func descriptorWithoutField(field string, messages ...string) *descriptorpb.FileDescriptorProto {
	if len(messages) == 0 {
		messages = []string{"KubeadmInitRequest", "KubeadmJoinRequest"}
	}
	removeFrom := make(map[string]struct{}, len(messages))
	for _, message := range messages {
		removeFrom[message] = struct{}{}
	}

	descriptor := currentNodeAgentDescriptor()
	for _, message := range descriptor.GetMessageType() {
		if _, ok := removeFrom[message.GetName()]; !ok {
			continue
		}
		fields := message.GetField()[:0]
		for _, f := range message.GetField() {
			if f.GetName() != field {
				fields = append(fields, f)
			}
		}
		message.Field = fields
	}
	return descriptor
}

func newReflectionTestConnection(
	t *testing.T,
	descriptor *descriptorpb.FileDescriptorProto,
	reflectionDisabled bool,
) *grpc.ClientConn {
	t.Helper()

	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer()
	if !reflectionDisabled {
		file, err := protodesc.NewFile(descriptor, protoregistry.GlobalFiles)
		require.NoError(t, err)
		files := &protoregistry.Files{}
		require.NoError(t, files.RegisterFile(file))
		reflectionpb.RegisterServerReflectionServer(server, reflection.NewServerV1(reflection.ServerOptions{
			DescriptorResolver: files,
		}))
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		_ = listener.Close()
	})

	conn, err := grpc.NewClient(
		"passthrough:///node-agent",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return listener.Dial()
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}
