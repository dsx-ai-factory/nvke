// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/dsx-ai-factory/nvke/agent/internal/redact"
	"github.com/dsx-ai-factory/nvke/agent/internal/relayops"
	pb "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
	nvkeutils "github.com/dsx-ai-factory/nvke/agent/pkg/utils"
)

// clusterIDFile records the cluster that owns the shared PKI. Keeping it
// separate from state.json preserves it across older agent writes. Its
// location outside /etc/kubernetes lets the agent clear it after reset succeeds.
const clusterIDFile = NVKEDir + "/pki-cluster-id"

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

// recordedClusterID returns the cluster ID recorded for this node's shared PKI.
func (s *NodeAgentServer) recordedClusterID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clusterID
}

// clusterIDPath returns clusterIDFile under RootPath.
func (s *NodeAgentServer) clusterIDPath() string {
	return filepath.Join(s.RootPath, clusterIDFile)
}

// loadClusterID reads the recorded cluster ID at startup, if present.
func (s *NodeAgentServer) loadClusterID() {
	data, err := os.ReadFile(s.clusterIDPath())
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			slog.Error("failed to read the PKI cluster ID", "err", err)
		}
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clusterID = strings.TrimSpace(string(data))
}

// setClusterIDLocked saves the cluster ID on disk before updating it in memory.
// An empty ID removes the file. The caller holds mu.
func (s *NodeAgentServer) setClusterIDLocked(clusterID string) error {
	if clusterID != "" && clusterID == s.clusterID {
		return nil
	}
	path := s.clusterIDPath()
	if clusterID == "" {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove the PKI cluster ID: %w", err)
		}
	} else {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return fmt.Errorf("save the PKI cluster ID: %w", err)
		}
		if err := atomicWriteFile(path, []byte(clusterID+"\n"), 0o644); err != nil {
			return fmt.Errorf("save the PKI cluster ID: %w", err)
		}
	}
	s.clusterID = clusterID
	return nil
}

// errClusterID indicates that the recorded cluster ID is missing or conflicts
// with the request. sharedMaterialError maps it to FailedPrecondition.
var errClusterID = errors.New("cluster ID check failed")

// checkRecordedClusterID requires a recorded ID matching the requested cluster.
func (s *NodeAgentServer) checkRecordedClusterID(clusterID uuid.UUID) error {
	recorded := s.recordedClusterID()
	if recorded == "" {
		return fmt.Errorf("%w: no cluster ID is recorded for this node", errClusterID)
	}
	return checkClusterIDConflict(recorded, clusterID)
}

// checkClusterIDConflict rejects a recorded ID that differs from the requested ID.
func checkClusterIDConflict(recorded string, clusterID uuid.UUID) error {
	if recorded != "" && recorded != clusterID.String() {
		return fmt.Errorf("%w: recorded ID %s differs from requested ID %s", errClusterID, recorded, clusterID)
	}
	return nil
}

// recordClusterIDAfterInstall rechecks the recorded ID under mu before saving
// the ID from the request. A save failure makes the relay retryable.
func (s *NodeAgentServer) recordClusterIDAfterInstall(clusterID uuid.UUID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := checkClusterIDConflict(s.clusterID, clusterID); err != nil {
		return err
	}
	return s.setClusterIDLocked(clusterID.String())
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
// recipient when the request matches the recorded cluster ID.
func (s *NodeAgentServer) ExportSharedMaterial(
	ctx context.Context,
	req *pb.ExportSharedMaterialRequest,
) (*pb.ExportSharedMaterialResponse, error) {
	defer logRPCSpan(ctx, "ExportSharedMaterial")()
	s.controlPlaneBootstrapMu.Lock()
	defer s.controlPlaneBootstrapMu.Unlock()
	clusterID, err := relayClusterID(req.GetClusterId())
	if err != nil {
		return nil, sharedMaterialError("ExportSharedMaterial", invalidRequest(err))
	}
	if err := s.checkRecordedClusterID(clusterID); err != nil {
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
// certificate or public key, writes the material to the PKI directory, and
// records the request's cluster ID. An existing ID must match the request.
func (s *NodeAgentServer) InstallSharedMaterial(
	ctx context.Context,
	req *pb.InstallSharedMaterialRequest,
) (*pb.InstallSharedMaterialResponse, error) {
	defer logRPCSpan(ctx, "InstallSharedMaterial")()
	s.controlPlaneBootstrapMu.Lock()
	defer s.controlPlaneBootstrapMu.Unlock()
	if s.controlPlaneBootstrapActive() {
		return nil, status.Error(codes.FailedPrecondition, "control-plane bootstrap is still running")
	}
	clusterID, err := relayClusterID(req.GetClusterId())
	if err != nil {
		return nil, sharedMaterialError("InstallSharedMaterial", invalidRequest(err))
	}
	if req.GetSealed() == nil {
		return nil, sharedMaterialError("InstallSharedMaterial", invalidRequest(errors.New("sealed is not set")))
	}
	if err := checkClusterIDConflict(s.recordedClusterID(), clusterID); err != nil {
		return nil, sharedMaterialError("InstallSharedMaterial", err)
	}
	_, installer := s.relayOps()
	sealed := relayops.Sealed{Payload: req.GetSealed().GetPayload()}
	if err := installer.Install(ctx, sealed, clusterID); err != nil {
		return nil, sharedMaterialError("InstallSharedMaterial", err)
	}
	if err := s.recordClusterIDAfterInstall(clusterID); err != nil {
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
	case errors.Is(err, relayops.ErrRejected), errors.Is(err, errClusterID):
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
