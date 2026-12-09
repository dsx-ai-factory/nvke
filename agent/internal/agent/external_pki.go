// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/dsx-ai-factory/nvke/agent/internal/externalpki"
	pb "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
)

const (
	// kubeadmPKIDir is kubeadm's default certificatesDir, where it looks for existing CAs.
	kubeadmPKIDir = "/etc/kubernetes/pki"
	// externalPKITimeout bounds getting all three CAs signed, retries included.
	externalPKITimeout = 5 * time.Minute
)

// checkExternalPKI refuses, as a gRPC error, an external-PKI init that cannot succeed: an invalid option, a request
// file inside kubeadm's certificates directory, where it could replace a Vault-signed CA, or an agent with no
// Vault JWT source. A request without the option is no external PKI.
func (s *NodeAgentServer) checkExternalPKI(req *pb.KubeadmInitRequest) error {
	opt := req.GetExternalPki()
	if opt == nil {
		return nil
	}
	if err := externalpki.Validate(opt); err != nil {
		return status.Errorf(codes.InvalidArgument, "invalid external PKI option: %v", err)
	}
	for _, f := range req.GetFiles() {
		if p := filepath.Clean(f.GetPath()); p == kubeadmPKIDir || strings.HasPrefix(p, kubeadmPKIDir+"/") {
			return status.Errorf(codes.InvalidArgument, "external PKI owns %s, and the request also writes %s", kubeadmPKIDir, p)
		}
	}
	if s.VaultJWT == nil {
		return status.Error(codes.FailedPrecondition, "external PKI needs a Vault JWT source, and this agent has none configured")
	}
	return nil
}

// provisionExternalPKI gets the cluster's CAs signed by Vault and stored where kubeadm finds them, before kubeadm
// init runs. A nil option is no external PKI. On failure kubeadm must not run: it would self-sign the CAs.
func (s *NodeAgentServer) provisionExternalPKI(opt *pb.ExternalPKI) error {
	if opt == nil {
		return nil
	}
	dir := filepath.Join(s.RootPath, kubeadmPKIDir)
	ctx, cancel := context.WithTimeout(context.Background(), externalPKITimeout)
	defer cancel()
	slog.Info("getting the cluster CAs signed by vault", "cluster_uuid", opt.GetClusterUuid(), "vault", opt.GetVaultAddress())
	if err := externalpki.Provision(ctx, opt, dir, s.VaultJWT); err != nil {
		slog.Error("external PKI failed", "cluster_uuid", opt.GetClusterUuid(), "err", err)
		return fmt.Errorf("external PKI failed: %w", err)
	}
	slog.Info("cluster CAs signed by vault", "cluster_uuid", opt.GetClusterUuid())
	return nil
}
