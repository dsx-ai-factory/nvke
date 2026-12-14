// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	yaml "gopkg.in/yaml.v2"

	"github.com/dsx-ai-factory/nvke/agent/internal/externalpki"
	"github.com/dsx-ai-factory/nvke/agent/internal/vaultjwt"
	pb "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
)

const (
	// kubeadmPKIDir is kubeadm's default certificatesDir, where it looks for existing CAs.
	kubeadmPKIDir = "/etc/kubernetes/pki"
	// externalPKITimeout bounds getting all three CAs signed, retries included.
	externalPKITimeout = 5 * time.Minute
)

// checkExternalPKI refuses, as a gRPC error, an external-PKI init that cannot succeed: an invalid option, a request
// file inside kubeadm's certificates directory, where it could replace a Vault-signed CA, a request that moves that
// directory, or an agent with no Vault JWT source. A request without the option is no external PKI.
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
	if err := checkCertificatesDir(req); err != nil {
		return status.Errorf(codes.InvalidArgument, "external PKI: %v", err)
	}
	// Provisioning builds the fetcher again in the background: building it reads configuration only, so the answer
	// is the same, and checking here refuses the init with the reason instead of failing it later.
	if _, err := s.vaultJWT(); err != nil {
		return status.Errorf(codes.FailedPrecondition, "external PKI needs a Vault JWT source: %v", err)
	}
	return nil
}

// vaultJWT builds the fetcher of the JWT this agent presents to Vault.
func (s *NodeAgentServer) vaultJWT() (vaultjwt.FetchFunc, error) {
	if s.VaultJWTSource == nil {
		return nil, errors.New("this agent has none configured")
	}
	return s.VaultJWTSource()
}

// checkCertificatesDir refuses a request that moves kubeadm away from the certificates directory the CAs are stored
// in, where it would find none and self-sign its own. With an init config, only its ClusterConfiguration can: the agent
// drops the extra arguments then. Without one, --cert-dir can, and so can --rootfs, which chroots kubeadm.
func checkCertificatesDir(req *pb.KubeadmInitRequest) error {
	if req.GetInitConfig() == "" {
		return checkPKIFlags(req.GetExtraArgs())
	}
	decoder := yaml.NewDecoder(strings.NewReader(req.GetInitConfig()))
	for {
		var doc struct {
			Kind            string `yaml:"kind"`
			CertificatesDir string `yaml:"certificatesDir"`
		}
		err := decoder.Decode(&doc)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("reading the init config: %w", err)
		}
		if doc.Kind == "ClusterConfiguration" && doc.CertificatesDir != "" && filepath.Clean(doc.CertificatesDir) != kubeadmPKIDir {
			return fmt.Errorf("certificatesDir %q moves kubeadm away from %s, where the CAs are stored", doc.CertificatesDir, kubeadmPKIDir)
		}
	}
}

// checkPKIFlags refuses a --cert-dir or --rootfs, in either argument form, that is set to anything but its default.
func checkPKIFlags(args []string) error {
	flags := []struct{ name, unchanged string }{{"--cert-dir", kubeadmPKIDir}, {"--rootfs", "/"}}
	for i, arg := range args {
		for _, flag := range flags {
			value, set := strings.CutPrefix(arg, flag.name+"=")
			if arg == flag.name && i+1 < len(args) {
				value, set = args[i+1], true
			}
			if set && value != "" && filepath.Clean(value) != flag.unchanged {
				return fmt.Errorf("%s %q moves kubeadm away from %s, where the CAs are stored", flag.name, value, kubeadmPKIDir)
			}
		}
	}
	return nil
}

// provisionExternalPKI gets the cluster's CAs signed by Vault and stored where kubeadm finds them, before kubeadm
// init runs. A nil option is no external PKI. On failure kubeadm must not run: it would self-sign the CAs.
func (s *NodeAgentServer) provisionExternalPKI(opt *pb.ExternalPKI) error {
	if opt == nil {
		return nil
	}
	fetch, err := s.vaultJWT()
	if err != nil {
		return fmt.Errorf("external PKI failed: no Vault JWT source: %w", err)
	}
	dir := filepath.Join(s.RootPath, kubeadmPKIDir)
	ctx, cancel := context.WithTimeout(context.Background(), externalPKITimeout)
	defer cancel()
	slog.Info("getting the cluster CAs signed by vault", "cluster_uuid", opt.GetClusterUuid(), "vault", opt.GetVaultAddress())
	if err := externalpki.Provision(ctx, opt, dir, fetch); err != nil {
		slog.Error("external PKI failed", "cluster_uuid", opt.GetClusterUuid(), "err", err)
		return fmt.Errorf("external PKI failed: %w", err)
	}
	slog.Info("cluster CAs signed by vault", "cluster_uuid", opt.GetClusterUuid())
	return nil
}
