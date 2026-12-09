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

	"github.com/dsx-ai-factory/nvke/agent/internal/material"
	"github.com/dsx-ai-factory/nvke/agent/internal/redact"
	"github.com/dsx-ai-factory/nvke/agent/internal/relayops"
	pb "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
	nvkeutils "github.com/dsx-ai-factory/nvke/agent/pkg/utils"
)

// clusterPinFile holds the cluster pin. It is not in state.json, which an
// agent that predates the relay rewrites without the pin, and not under
// /etc/kubernetes, which kubeadm reset clears before a join retry.
const clusterPinFile = NVKEDir + "/shared-material-cluster-id"

// The shared-material handlers read and write CA private keys. They log no
// request or response payload, and their errors name the file and the check
// that failed, never the contents: the gRPC audit interceptor logs every error
// string.

// relayOps returns the shared-material entry points. It builds them once, so
// BeginSharedMaterialReceive and InstallSharedMaterial share one
// ProtectorFactory, and the pending one-time key, for the server's lifetime.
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

// readInstalledSharedMaterial returns the shared material in the PKI
// directory, or nil when it holds none. Its logs name only the file.
func (s *NodeAgentServer) readInstalledSharedMaterial() *material.Bundle {
	store := s.sharedMaterialStore()
	exists, err := store.Exists()
	if err != nil {
		slog.Error("failed to check for the shared material to keep across the reset", "err", err)
		return nil
	}
	if !exists {
		slog.Warn("no shared material to keep across the reset")
		return nil
	}
	bundle, err := store.Read()
	if err != nil {
		slog.Error("failed to read the shared material to keep across the reset", "err", err)
		return nil
	}
	return &bundle
}

// restoreSharedMaterial writes bundle back after a reset removed it. When the
// reset left the material in place, it writes nothing.
func (s *NodeAgentServer) restoreSharedMaterial(bundle *material.Bundle) {
	store := s.sharedMaterialStore()
	if exists, err := store.Exists(); err == nil && exists {
		return
	}
	if err := store.Write(bundle); err != nil {
		slog.Error("failed to restore the shared material after the reset", "err", err)
	}
}

// contextCommandRunner returns the runner for commands that stop with their
// request's context.
func (s *NodeAgentServer) contextCommandRunner() nvkeutils.ContextCommandRunner {
	if s.contextRunner != nil {
		return s.contextRunner
	}
	return &nvkeutils.ExecRunner{}
}

// pinnedClusterID returns the cluster this node pinned when it first got the
// shared material, or "" when it pinned none.
func (s *NodeAgentServer) pinnedClusterID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clusterPin
}

// clusterPinPath returns clusterPinFile under RootPath.
func (s *NodeAgentServer) clusterPinPath() string {
	return filepath.Join(s.RootPath, clusterPinFile)
}

// loadClusterPin reads the cluster pin at startup. A missing file means no pin.
func (s *NodeAgentServer) loadClusterPin() {
	data, err := os.ReadFile(s.clusterPinPath())
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			slog.Error("failed to read the cluster pin", "err", err)
		}
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clusterPin = strings.TrimSpace(string(data))
}

// setClusterPinLocked saves pin, or removes the pin file for "", and then
// sets it in memory. The caller holds mu, so saves land in order.
func (s *NodeAgentServer) setClusterPinLocked(pin string) error {
	if pin == s.clusterPin {
		return nil
	}
	path := s.clusterPinPath()
	if pin == "" {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove the cluster pin: %w", err)
		}
	} else {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return fmt.Errorf("save the cluster pin: %w", err)
		}
		if err := atomicWriteFile(path, []byte(pin+"\n"), 0o644); err != nil {
			return fmt.Errorf("save the cluster pin: %w", err)
		}
	}
	s.clusterPin = pin
	return nil
}

// errClusterPin marks a request this node's cluster pin refuses.
// sharedMaterialError maps it to FailedPrecondition.
var errClusterPin = errors.New("cluster pin")

// checkPinnedCluster returns an errClusterPin error unless this node pinned
// clusterID. It stops this node's material from leaving for another cluster.
func (s *NodeAgentServer) checkPinnedCluster(clusterID uuid.UUID) error {
	pinned := s.pinnedClusterID()
	if pinned == "" {
		return fmt.Errorf("%w: this node has pinned no cluster", errClusterPin)
	}
	return pinnedElsewhere(pinned, clusterID)
}

// pinnedElsewhere returns an errClusterPin error when pinned names a cluster
// other than clusterID.
func pinnedElsewhere(pinned string, clusterID uuid.UUID) error {
	if pinned != "" && pinned != clusterID.String() {
		return fmt.Errorf("%w: this node is pinned to cluster %s, not %s", errClusterPin, pinned, clusterID)
	}
	return nil
}

// pinAfterInstall saves the pin for clusterID and marks the installed
// material to keep across the next join's reset. It refuses a pin to another
// cluster set since InstallSharedMaterial checked. When the pin can't be
// saved, it fails, so the controller retries the relay.
func (s *NodeAgentServer) pinAfterInstall(clusterID uuid.UUID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := pinnedElsewhere(s.clusterPin, clusterID); err != nil {
		return err
	}
	if err := s.setClusterPinLocked(clusterID.String()); err != nil {
		return err
	}
	s.sharedMaterialInstalledFor = clusterID.String()
	return nil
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
	recipient, err := installer.BeginReceive(ctx, clusterID, protectionFromProto(req.GetProtection()))
	if err != nil {
		return nil, sharedMaterialError("BeginSharedMaterialReceive", err)
	}
	return &pb.BeginSharedMaterialReceiveResponse{Recipient: &pb.SharedMaterialRecipient{
		PublicKey:   recipient.PublicKey,
		Attestation: recipient.Attestation,
	}}, nil
}

// ExportSharedMaterial seals this node's shared material to the request's
// recipient for its cluster. It refuses any cluster but the one this node
// pinned.
func (s *NodeAgentServer) ExportSharedMaterial(
	ctx context.Context,
	req *pb.ExportSharedMaterialRequest,
) (*pb.ExportSharedMaterialResponse, error) {
	defer logRPCSpan(ctx, "ExportSharedMaterial")()
	clusterID, err := relayClusterID(req.GetClusterId())
	if err != nil {
		return nil, sharedMaterialError("ExportSharedMaterial", invalidRequest(err))
	}
	if err := s.checkPinnedCluster(clusterID); err != nil {
		return nil, sharedMaterialError("ExportSharedMaterial", err)
	}
	recipient := relayops.Recipient{
		PublicKey:   req.GetRecipient().GetPublicKey(),
		Attestation: req.GetRecipient().GetAttestation(),
	}
	exporter, _ := s.relayOps()
	sealed, err := exporter.Export(ctx, recipient, clusterID, protectionFromProto(req.GetProtection()))
	if err != nil {
		return nil, sharedMaterialError("ExportSharedMaterial", err)
	}
	return &pb.ExportSharedMaterialResponse{Sealed: &pb.SealedSharedMaterial{Payload: sealed.Payload}}, nil
}

// InstallSharedMaterial opens the sealed copy, checks each key against its
// certificate or public key, writes the material to the PKI directory, and
// pins the request's cluster. It refuses on a node pinned to another cluster.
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
	if err := pinnedElsewhere(s.pinnedClusterID(), clusterID); err != nil {
		return nil, sharedMaterialError("InstallSharedMaterial", err)
	}
	_, installer := s.relayOps()
	sealed := relayops.Sealed{Payload: req.GetSealed().GetPayload()}
	if err := installer.Install(ctx, sealed, clusterID, protectionFromProto(req.GetProtection())); err != nil {
		return nil, sharedMaterialError("InstallSharedMaterial", err)
	}
	if err := s.pinAfterInstall(clusterID); err != nil {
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
// kind. err never carries material.
func sharedMaterialError(rpc string, err error) error {
	code := codes.Internal
	switch {
	case errors.Is(err, relayops.ErrInvalidRequest):
		code = codes.InvalidArgument
	case errors.Is(err, relayops.ErrNoPendingKey):
		code = codes.Aborted
	case errors.Is(err, relayops.ErrRejected), errors.Is(err, errClusterPin):
		code = codes.FailedPrecondition
	}
	slog.Error(rpc+" failed", "code", code.String(), "err", err)
	return status.Error(code, err.Error())
}

// invalidRequest marks err, from mapping a request, as an invalid request.
func invalidRequest(err error) error {
	return fmt.Errorf("%w: %w", relayops.ErrInvalidRequest, err)
}

// protectionFromProto maps an unspecified or unknown protection to
// ProtectionUnspecified, which relayops rejects.
func protectionFromProto(p pb.SharedMaterialProtection) relayops.Protection {
	switch p {
	case pb.SharedMaterialProtection_SHARED_MATERIAL_PROTECTION_SEALED:
		return relayops.ProtectionSealed
	case pb.SharedMaterialProtection_SHARED_MATERIAL_PROTECTION_UNSPECIFIED:
		return relayops.ProtectionUnspecified
	}
	return relayops.ProtectionUnspecified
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
