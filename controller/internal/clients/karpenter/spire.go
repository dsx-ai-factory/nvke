// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package karpenter

import (
	"context"
	"errors"
	"fmt"

	"gopkg.in/yaml.v3"

	"github.com/dsx-ai-factory/nvke/controller/internal/clients/capi"
	"github.com/dsx-ai-factory/nvke/controller/internal/clients/shared"
	"github.com/dsx-ai-factory/nvke/controller/internal/constants"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/spiffe"
)

const (
	cloudConfigHeader = "#cloud-config\n"
)

func (*Client) applySpire(ctx context.Context, deps shared.MachineCreateDeps, node db.Node, userData string) (string, error) {
	if !node.NeedsSpireAgent() {
		return userData, nil
	}
	if node.SpireAttestationMethod != db.SpireAttestationMethodJoinToken {
		return "", fmt.Errorf("%w: karpenter node pools support only joinToken SPIRE attestation, got %q",
			shared.ErrUnsupportedMachineConfig, node.SpireAttestationMethod)
	}
	joinToken, agentIDPath, err := deps.CreateSpireJoinToken(ctx, node)
	if err != nil {
		return "", err
	}
	if joinToken == "" {
		return "", errors.New("spire join token is required when SPIRE attestation method is joinToken")
	}
	trustDomain, trustBundle, err := deps.GetTrustDomainBundle(ctx, deps.Config)
	if err != nil {
		return "", fmt.Errorf("failed to get trust domain and bundle: %w", err)
	}

	agentConfig := capi.BuildSpireAgentConfig(capi.SpireAgentConfig{
		AttestationMethod: string(node.SpireAttestationMethod),
		ServerAddress:     deps.Config.SpireServerAddress,
		ServerPort:        deps.Config.SpireServerPort,
		TrustDomain:       trustDomain,
		TrustBundlePath:   constants.CAPISpireTrustBundlePath,
		SpireJoinToken:    joinToken,
	})
	rendered, err := setCloudConfigFiles(userData, map[string]string{
		constants.CAPISpireAgentConfigPath: agentConfig,
		constants.CAPISpireTrustBundlePath: trustBundle,
	})
	if err != nil {
		return "", err
	}

	tlsJWT := deps.Config.NodeAgent.TLSJWT
	workloadID := spiffe.NodeAgentID(trustDomain, tlsJWT.SubjectTenant, tlsJWT.SubjectService, node.ID, node.NodeAgentTLSJWTEnabled)
	parentID := shared.SpiffeIDFromPath(trustDomain, agentIDPath)
	if err := shared.ApplyNodeSpireEntry(ctx, deps.K8sClient, deps.Config.SpireClassName, shared.NodeSpireEntryName(node.ID.String()), workloadID, parentID); err != nil {
		return "", err
	}
	return rendered, nil
}

func setCloudConfigFiles(userData string, contents map[string]string) (string, error) {
	var config map[string]any
	if err := yaml.Unmarshal([]byte(userData), &config); err != nil {
		return "", fmt.Errorf("failed to parse rendered cloud-config: %w", err)
	}
	if config == nil {
		config = map[string]any{}
	}
	files, _ := config["write_files"].([]any)
	pending := make(map[string]string, len(contents))
	for path, content := range contents {
		pending[path] = content
	}
	for _, raw := range files {
		file, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		path, _ := file["path"].(string)
		if content, found := pending[path]; found {
			file["content"] = content
			delete(pending, path)
		}
	}
	for _, path := range []string{constants.CAPISpireAgentConfigPath, constants.CAPISpireTrustBundlePath} {
		content, found := pending[path]
		if !found {
			continue
		}
		files = append(files, map[string]any{
			"path":        path,
			"owner":       "root:root",
			"permissions": "0644",
			"content":     content,
		})
	}
	config["write_files"] = files

	out, err := yaml.Marshal(config)
	if err != nil {
		return "", fmt.Errorf("failed to marshal cloud-config: %w", err)
	}
	return cloudConfigHeader + string(out), nil
}
