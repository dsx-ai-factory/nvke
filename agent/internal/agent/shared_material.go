// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/dsx-ai-factory/nvke/agent/internal/pkidir"
	"github.com/dsx-ai-factory/nvke/agent/internal/redact"
	"github.com/dsx-ai-factory/nvke/agent/internal/relayops"
	pb "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
	nvkeutils "github.com/dsx-ai-factory/nvke/agent/pkg/utils"
)

// The shared-material handlers read and write CA private keys. They log no
// request or response payload, and their errors name the file and the check
// that failed, never the contents: the gRPC audit interceptor logs every error
// string.

// relayOps returns the shared-material entry points. It builds them once, so
// BeginSharedMaterialReceive and InstallSharedMaterial share one sealing.HPKE,
// and with it the pending one-time key, for the server's lifetime.
func (s *NodeAgentServer) relayOps() (*relayops.Exporter, *relayops.Installer) {
	s.relayOpsOnce.Do(func() {
		s.relayExporter, s.relayInstaller = relayops.New(s.sharedMaterialStore())
		s.relayInstaller.Claim = s.claimPKIDir
	})
	return s.relayExporter, s.relayInstaller
}

// sharedMaterialStore returns the PKIStore for this node's PKI directory.
func (s *NodeAgentServer) sharedMaterialStore() *DiskPKIStore {
	return newDiskPKIStore(s.RootPath, s.kubeadmFileOps)
}

// contextCommandRunner returns the runner for commands that stop with their
// request's context.
func (s *NodeAgentServer) contextCommandRunner() nvkeutils.ContextCommandRunner {
	if s.contextRunner != nil {
		return s.contextRunner
	}
	return &nvkeutils.ExecRunner{}
}

// pkiDir returns kubeadm's PKI directory under RootPath. Its pkidir marker
// names the cluster that owns this node's shared material: a relay init or
// an install claims it, and kubeadm reset removes it with the material.
func (s *NodeAgentServer) pkiDir() string {
	return filepath.Join(s.RootPath, kubeadmPKIDir)
}

// claimPKIDir claims this node's PKI directory for clusterID. It refuses, with
// an error that wraps pkidir.ErrNotOwned, a directory that another cluster
// claimed, and an unclaimed one that holds a key file, as a legacy node's
// does.
func (s *NodeAgentServer) claimPKIDir(clusterID uuid.UUID) error {
	dir, err := s.controlPlanePKIDirectory()
	if err != nil {
		return fmt.Errorf("checking PKI paths: %w", err)
	}
	return pkidir.Claim(dir, clusterID.String())
}

// checkPKIOwner returns an error that wraps pkidir.ErrNotOwned unless
// clusterID claimed this node's PKI directory. It stops this node's material
// from leaving for another cluster.
func (s *NodeAgentServer) checkPKIOwner(clusterID uuid.UUID) error {
	dir, err := s.controlPlanePKIDirectory()
	if err != nil {
		return fmt.Errorf("checking PKI paths: %w", err)
	}
	owner, err := pkidir.Owner(dir)
	if err != nil {
		return err
	}
	switch owner {
	case clusterID.String():
		return nil
	case "":
		return fmt.Errorf("%w: no cluster claimed this node's PKI directory", pkidir.ErrNotOwned)
	default:
		return fmt.Errorf("%w: cluster %s claimed this node's PKI directory, not %s", pkidir.ErrNotOwned, owner, clusterID)
	}
}

// BeginSharedMaterialReceive makes a one-time key on a joining node for the
// request's cluster and returns its public half.
func (s *NodeAgentServer) BeginSharedMaterialReceive(
	ctx context.Context,
	req *pb.BeginSharedMaterialReceiveRequest,
) (*pb.BeginSharedMaterialReceiveResponse, error) {
	defer logRPCSpan(ctx, "BeginSharedMaterialReceive")()
	clusterID, err := relayClusterID(req.GetClusterId())
	if err != nil {
		return nil, sharedMaterialError("BeginSharedMaterialReceive", invalidRequest(err))
	}
	_, installer := s.relayOps()
	recipient, err := installer.BeginReceive(ctx, clusterID)
	if err != nil {
		return nil, sharedMaterialError("BeginSharedMaterialReceive", err)
	}
	return &pb.BeginSharedMaterialReceiveResponse{Recipient: &pb.SharedMaterialRecipient{
		PublicKey:   recipient.PublicKey,
		Attestation: recipient.Attestation,
	}}, nil
}

// ExportSharedMaterial seals this node's shared material to the request's
// recipient for its cluster. It refuses any cluster but the one that claimed
// this node's PKI directory.
func (s *NodeAgentServer) ExportSharedMaterial(
	ctx context.Context,
	req *pb.ExportSharedMaterialRequest,
) (*pb.ExportSharedMaterialResponse, error) {
	defer logRPCSpan(ctx, "ExportSharedMaterial")()
	clusterID, err := relayClusterID(req.GetClusterId())
	if err != nil {
		return nil, sharedMaterialError("ExportSharedMaterial", invalidRequest(err))
	}
	s.controlPlaneBootstrapMu.Lock()
	defer s.controlPlaneBootstrapMu.Unlock()
	if s.controlPlaneBootstrapInProgress() {
		return nil, status.Error(codes.FailedPrecondition, "control-plane bootstrap is running")
	}
	if err := s.checkPKIOwner(clusterID); err != nil {
		return nil, sharedMaterialError("ExportSharedMaterial", err)
	}
	recipient := relayops.Recipient{
		PublicKey:   req.GetRecipient().GetPublicKey(),
		Attestation: req.GetRecipient().GetAttestation(),
	}
	exporter, _ := s.relayOps()
	sealed, err := exporter.Export(ctx, recipient, clusterID)
	if err != nil {
		return nil, sharedMaterialError("ExportSharedMaterial", err)
	}
	return &pb.ExportSharedMaterialResponse{Sealed: &pb.SealedSharedMaterial{Payload: sealed.Payload}}, nil
}

// InstallSharedMaterial opens the sealed copy, checks each key against its
// certificate or public key, claims the PKI directory for the request's
// cluster, and writes the material there. It refuses on a node that another
// cluster claimed. The claim comes before the write, because pkidir.Claim
// refuses an unclaimed directory that already holds key files, and after the
// checks, so a failed install claims nothing.
func (s *NodeAgentServer) InstallSharedMaterial(
	ctx context.Context,
	req *pb.InstallSharedMaterialRequest,
) (*pb.InstallSharedMaterialResponse, error) {
	defer logRPCSpan(ctx, "InstallSharedMaterial")()
	clusterID, err := relayClusterID(req.GetClusterId())
	if err != nil {
		return nil, sharedMaterialError("InstallSharedMaterial", invalidRequest(err))
	}
	if req.GetSealed() == nil {
		return nil, sharedMaterialError("InstallSharedMaterial", invalidRequest(errors.New("sealed is not set")))
	}
	s.controlPlaneBootstrapMu.Lock()
	defer s.controlPlaneBootstrapMu.Unlock()
	if s.controlPlaneBootstrapInProgress() {
		// A retried join may redeliver identical material while its agent
		// operation is still running. The installer only accepts the same bytes.
		complete, err := s.sharedMaterialStore().Exists()
		if err != nil {
			return nil, sharedMaterialError("InstallSharedMaterial", err)
		}
		if !complete {
			return nil, status.Error(codes.FailedPrecondition, "control-plane bootstrap is running")
		}
	}
	_, installer := s.relayOps()
	sealed := relayops.Sealed{Payload: req.GetSealed().GetPayload()}
	if err := installer.Install(ctx, sealed, clusterID); err != nil {
		return nil, sharedMaterialError("InstallSharedMaterial", err)
	}
	return &pb.InstallSharedMaterialResponse{}, nil
}

// GetKubeadmJoinCommand runs "kubeadm token create --print-join-command"
// and returns the worker join command. It uploads no certificates.
func (s *NodeAgentServer) GetKubeadmJoinCommand(
	ctx context.Context,
	_ *pb.GetKubeadmJoinCommandRequest,
) (*pb.GetKubeadmJoinCommandResponse, error) {
	defer logRPCSpan(ctx, "GetKubeadmJoinCommand")()
	s.mu.Lock()
	role := s.NodeStatus.Role
	s.mu.Unlock()
	if !strings.EqualFold(role, ControlPlaneRole) {
		slog.Info("unable to fulfill GetKubeadmJoinCommand from non-controlplane node", "NodeRole", role)
		return nil, status.Error(codes.FailedPrecondition,
			"join command not available, invalid node role, must be controlplane node")
	}

	out, err := s.contextCommandRunner().RunContext(ctx, "kubeadm", []string{"token", "create", "--print-join-command"}, nil)
	if err != nil {
		stderr := strings.TrimSpace(redact.New().String(string(out.Stderr)))
		slog.Error("kubeadm token create failed", "err", err, "stderr", stderr)
		return nil, status.Errorf(codes.Internal, "kubeadm token create: %v: %s", err, stderr)
	}
	joinCommand := strings.TrimSpace(string(out.Stdout))
	if joinCommand == "" {
		slog.Error("kubeadm token create printed no join command")
		return nil, status.Error(codes.Internal, "kubeadm token create printed no join command")
	}
	return &pb.GetKubeadmJoinCommandResponse{JoinCommand: joinCommand}, nil
}

// sharedMaterialError logs err and returns it with the status code of its
// kind. err never carries material. It logs InvalidArgument at info level:
// the controller checks that this agent serves the relay by sending an empty
// BeginSharedMaterialReceive, which fails with it on every relay init.
func sharedMaterialError(rpc string, err error) error {
	code, level := codes.Internal, slog.LevelError
	switch {
	case errors.Is(err, relayops.ErrInvalidRequest):
		code, level = codes.InvalidArgument, slog.LevelInfo
	case errors.Is(err, relayops.ErrNoPendingKey):
		code, level = codes.Aborted, slog.LevelWarn
	case errors.Is(err, relayops.ErrRejected), errors.Is(err, pkidir.ErrNotOwned):
		code, level = codes.FailedPrecondition, slog.LevelWarn
	}
	slog.Log(context.Background(), level, rpc+" failed", "code", code.String(), "err", err)
	return status.Error(code, err.Error())
}

// invalidRequest marks err, from mapping a request, as an invalid request.
func invalidRequest(err error) error {
	return fmt.Errorf("%w: %w", relayops.ErrInvalidRequest, err)
}

// relayClusterID requires a relay request's cluster_id to be a UUID other
// than the nil UUID.
func relayClusterID(value string) (uuid.UUID, error) {
	id, err := uuid.Parse(value)
	if err != nil || id == uuid.Nil {
		return uuid.Nil, errors.New("cluster_id is not a UUID")
	}
	return id, nil
}
