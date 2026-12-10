// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"net"
	"strconv"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	nvkeproto "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"

	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/materialrelay"
)

// sharedMaterialServer answers the shared-material RPCs from fixed responses,
// or with code when it is set, and records each request.
type sharedMaterialServer struct {
	nvkeproto.UnimplementedNodeAgentServer
	code       codes.Code
	publicKey  []byte
	attest     []byte
	payload    []byte
	joinString string

	beginReq   *nvkeproto.BeginSharedMaterialReceiveRequest
	exportReq  *nvkeproto.ExportSharedMaterialRequest
	installReq *nvkeproto.InstallSharedMaterialRequest
}

func (s *sharedMaterialServer) fail() error {
	if s.code == codes.OK {
		return nil
	}
	return status.Error(s.code, "agent failure")
}

func (s *sharedMaterialServer) BeginSharedMaterialReceive(
	_ context.Context,
	req *nvkeproto.BeginSharedMaterialReceiveRequest,
) (*nvkeproto.BeginSharedMaterialReceiveResponse, error) {
	s.beginReq = req
	if err := s.fail(); err != nil {
		return nil, err
	}
	return &nvkeproto.BeginSharedMaterialReceiveResponse{Recipient: &nvkeproto.SharedMaterialRecipient{PublicKey: s.publicKey, Attestation: s.attest}}, nil
}

func (s *sharedMaterialServer) ExportSharedMaterial(_ context.Context, req *nvkeproto.ExportSharedMaterialRequest) (*nvkeproto.ExportSharedMaterialResponse, error) {
	s.exportReq = req
	if err := s.fail(); err != nil {
		return nil, err
	}
	return &nvkeproto.ExportSharedMaterialResponse{Sealed: &nvkeproto.SealedSharedMaterial{Payload: s.payload}}, nil
}

func (s *sharedMaterialServer) InstallSharedMaterial(_ context.Context, req *nvkeproto.InstallSharedMaterialRequest) (*nvkeproto.InstallSharedMaterialResponse, error) {
	s.installReq = req
	if err := s.fail(); err != nil {
		return nil, err
	}
	return &nvkeproto.InstallSharedMaterialResponse{}, nil
}

func (s *sharedMaterialServer) GetKubeadmJoinCommand(context.Context, *nvkeproto.GetKubeadmJoinCommandRequest) (*nvkeproto.GetKubeadmJoinCommandResponse, error) {
	if err := s.fail(); err != nil {
		return nil, err
	}
	return &nvkeproto.GetKubeadmJoinCommandResponse{JoinCommand: s.joinString}, nil
}

// sharedMaterialClient serves fixture on a loopback port and returns a
// NodeAgentClient and a plaintext node that reach it.
func sharedMaterialClient(t *testing.T, fixture *sharedMaterialServer) (*NodeAgentClient, db.Node) {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	nvkeproto.RegisterNodeAgentServer(server, fixture)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	tcpAddr, ok := listener.Addr().(*net.TCPAddr)
	require.True(t, ok)
	client := NewClientWithTransport(&Transport{cfg: config.Config{NodeAgent: config.NodeAgentConfig{Port: strconv.Itoa(tcpAddr.Port)}}})
	node := db.Node{ID: uuid.New(), Name: "cp-0", IP: "127.0.0.1", SpireAttestationMethod: db.SpireAttestationMethodTPM}
	return client, node
}

func TestUnit_MaterialRelayAgentRoundTrips(t *testing.T) {
	ctx := t.Context()
	fixture := &sharedMaterialServer{
		publicKey:  []byte("one-time-public-key"),
		attest:     []byte("attestation"),
		payload:    []byte("sealed-payload"),
		joinString: "kubeadm join 10.0.0.1:6443 --token abc --discovery-token-ca-cert-hash sha256:def",
	}
	client, node := sharedMaterialClient(t, fixture)
	relayAgent := NewMaterialRelayAgent(client)
	clusterID := uuid.New()
	recipient, err := relayAgent.BeginReceive(ctx, node, clusterID)
	require.NoError(t, err)
	require.Equal(t, materialrelay.Recipient{PublicKey: fixture.publicKey, Attestation: fixture.attest}, recipient)
	require.True(t, proto.Equal(&nvkeproto.BeginSharedMaterialReceiveRequest{
		ClusterId: clusterID.String(),
	}, fixture.beginReq), "begin request: %v", fixture.beginReq)

	sealed, err := relayAgent.Export(ctx, node, recipient, clusterID)
	require.NoError(t, err)
	require.Equal(t, materialrelay.Sealed{Payload: fixture.payload}, sealed)
	require.True(t, proto.Equal(&nvkeproto.ExportSharedMaterialRequest{
		Recipient: &nvkeproto.SharedMaterialRecipient{PublicKey: fixture.publicKey, Attestation: fixture.attest},
		ClusterId: clusterID.String(),
	}, fixture.exportReq), "export request: %v", fixture.exportReq)

	require.NoError(t, relayAgent.Install(ctx, node, sealed, clusterID))
	require.True(t, proto.Equal(&nvkeproto.InstallSharedMaterialRequest{
		Sealed:    &nvkeproto.SealedSharedMaterial{Payload: fixture.payload},
		ClusterId: clusterID.String(),
	}, fixture.installReq), "install request: %v", fixture.installReq)

	joinCommand, err := client.GetKubeadmJoinCommand(ctx, node)
	require.NoError(t, err)
	require.Equal(t, fixture.joinString, joinCommand.GetJoinCommand())
}

func TestUnit_MaterialRelayAgentKeepsStatusCodes(t *testing.T) {
	for _, code := range []codes.Code{
		codes.Unavailable, codes.DeadlineExceeded, codes.Aborted,
		codes.InvalidArgument, codes.PermissionDenied, codes.Unimplemented, codes.FailedPrecondition,
	} {
		t.Run(code.String(), func(t *testing.T) {
			ctx := t.Context()
			client, node := sharedMaterialClient(t, &sharedMaterialServer{code: code})
			relayAgent := NewMaterialRelayAgent(client)
			clusterID := uuid.New()

			_, beginErr := relayAgent.BeginReceive(ctx, node, clusterID)
			_, exportErr := relayAgent.Export(ctx, node, materialrelay.Recipient{}, clusterID)
			installErr := relayAgent.Install(ctx, node, materialrelay.Sealed{}, clusterID)
			_, joinCommandErr := client.GetKubeadmJoinCommand(ctx, node)

			for _, err := range []error{beginErr, exportErr, installErr, joinCommandErr} {
				require.Error(t, err)
				require.Equal(t, code, status.Code(err), err.Error())
				if code == codes.Unimplemented {
					require.ErrorContains(t, err, "upgrade the node agent")
				}
			}
		})
	}
}

// A node the client can't reach yet fails each relay call with an error that
// names the node.
func TestUnit_MaterialRelayAgentConnectionFailureNamesTheNode(t *testing.T) {
	ctx := t.Context()
	client := NewClientWithTransport(&Transport{cfg: config.Config{NodeAgent: config.NodeAgentConfig{Port: "15005"}}})
	node := db.Node{ID: uuid.New(), Name: "cp-unaddressed", SpireAttestationMethod: db.SpireAttestationMethodTPM}
	relayAgent := NewMaterialRelayAgent(client)
	clusterID := uuid.New()

	_, beginErr := relayAgent.BeginReceive(ctx, node, clusterID)
	_, exportErr := relayAgent.Export(ctx, node, materialrelay.Recipient{}, clusterID)
	installErr := relayAgent.Install(ctx, node, materialrelay.Sealed{}, clusterID)
	_, joinCommandErr := client.GetKubeadmJoinCommand(ctx, node)

	for _, err := range []error{beginErr, exportErr, installErr, joinCommandErr} {
		require.ErrorIs(t, err, ErrNoAddress)
		require.ErrorContains(t, err, "failed to connect to node agent on node "+node.Name)
	}
}
