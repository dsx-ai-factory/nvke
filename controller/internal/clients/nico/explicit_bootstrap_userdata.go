// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nico

import (
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"text/template"

	"go.yaml.in/yaml/v3"

	"github.com/dsx-ai-factory/nvke/controller/internal/clients/shared"
	"github.com/dsx-ai-factory/nvke/controller/internal/constants"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/nodecontract"
)

//go:embed spire_agent.conf.tmpl
var spireAgentConfigTemplateText string

const (
	phoneHomeURL         = "http://169.254.169.254:7777/latest/meta-data/phone_home"
	cloudInitDoneCommand = "touch /run/cloud-init.done"
	spireAgentUnitName   = "spire-agent.service"
)

type cloudInitConfig struct {
	Hostname         string          `yaml:"hostname"`
	PreserveHostname bool            `yaml:"preserve_hostname"`
	ManageEtcHosts   bool            `yaml:"manage_etc_hosts"`
	WriteFiles       []cloudInitFile `yaml:"write_files,omitempty"`
	RunCmd           []string        `yaml:"runcmd"`
	PhoneHome        phoneHome       `yaml:"phone_home"`
}

type phoneHome struct {
	Post  string `yaml:"post"`
	Tries int    `yaml:"tries"`
	URL   string `yaml:"url"`
}

type cloudInitFile struct {
	Path        string
	Owner       string
	Permissions string
	Encoding    string
	Content     string
}

func (f cloudInitFile) MarshalYAML() (interface{}, error) {
	node := &yaml.Node{Kind: yaml.MappingNode}
	appendMappingNode(node, "path", 0, f.Path, "")
	if f.Owner != "" {
		appendMappingNode(node, "owner", yaml.DoubleQuotedStyle, f.Owner, "!!str")
	}
	if f.Permissions != "" {
		appendMappingNode(node, "permissions", yaml.DoubleQuotedStyle, f.Permissions, "!!str")
	}
	if f.Encoding != "" {
		appendMappingNode(node, "encoding", 0, f.Encoding, "")
	}
	contentStyle := yaml.LiteralStyle
	if f.Encoding != "" {
		contentStyle = 0
	}
	appendMappingNode(node, "content", contentStyle, f.Content, "")
	return node, nil
}

func appendMappingNode(node *yaml.Node, key string, style yaml.Style, value, tag string) {
	valueNode := &yaml.Node{Kind: yaml.ScalarNode, Style: style, Value: value}
	if tag != "" {
		valueNode.Tag = tag
	}
	node.Content = append(node.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Value: key},
		valueNode,
	)
}

func cloudInitFilesFromDB(files []db.CloudInitFile) []cloudInitFile {
	out := make([]cloudInitFile, 0, len(files))
	for _, file := range files {
		out = append(out, cloudInitFile{
			Path:        file.Path,
			Owner:       file.Owner,
			Permissions: file.Permissions,
			Encoding:    file.Encoding,
			Content:     file.Content,
		})
	}
	return out
}

// renderBootstrapUserData renders the cloud-init user data of a node whose
// node set has bootstrap inputs.
func renderBootstrapUserData(ctx context.Context, deps shared.MachineCreateDeps, node db.Node, nodeConfig NodeConfig) (string, error) {
	if node.SpireAttestationMethod == db.SpireAttestationMethodJoinToken {
		return "", fmt.Errorf("SPIRE attestation method %s is not supported for nico nodes that boot from an iPXE script", node.SpireAttestationMethod)
	}
	controllerFiles, err := deps.NodeAgentBootstrapFiles(node)
	if err != nil {
		return "", err
	}

	files := cloudInitFilesFromDB(nodeConfig.BootstrapFiles)
	runCommands := append([]string(nil), nodeConfig.PreBootstrapCommands...)
	if node.NeedsSpireAgent() {
		spireFiles, err := spireAgentFiles(ctx, deps, node)
		if err != nil {
			return "", err
		}
		files = append(files, spireFiles...)
		runCommands = append(runCommands, "systemctl restart "+spireAgentUnitName)
	}
	files = append(files, cloudInitFilesFromDB(controllerFiles)...)
	runCommands = append(runCommands, "systemctl restart "+nodecontract.ForAgentVersion(node.AgentVersion).UnitName)
	runCommands = append(runCommands, nodeConfig.PostBootstrapCommands...)
	runCommands = append(runCommands, cloudInitDoneCommand)

	userData := cloudInitConfig{
		Hostname:         node.Name,
		PreserveHostname: false,
		ManageEtcHosts:   true,
		WriteFiles:       files,
		RunCmd:           runCommands,
		PhoneHome:        phoneHome{Post: "all", Tries: 10, URL: phoneHomeURL},
	}
	yamlBytes, err := yaml.Marshal(userData)
	if err != nil {
		return "", fmt.Errorf("failed to marshal nico bootstrap cloud-init: %w", err)
	}

	return "#cloud-config\n" + string(yamlBytes), nil
}

// spireAgentFiles returns the SPIRE trust bundle and agent config of a node.
func spireAgentFiles(ctx context.Context, deps shared.MachineCreateDeps, node db.Node) ([]cloudInitFile, error) {
	trustDomain, trustBundle, err := deps.GetTrustDomainBundle(ctx, deps.Config)
	if err != nil {
		return nil, fmt.Errorf("failed to get trust domain and bundle: %w", err)
	}
	dsxIMDSPluginChecksum := deps.Config.NodeAgent.DSXImds.PluginChecksum
	if dsxIMDSPluginChecksum == "" {
		dsxIMDSPluginChecksum = "${DSX_IMDS_PLUGIN_CHECKSUM}"
	}

	tmpl, err := template.New("nico-spire-agent-config").Parse(spireAgentConfigTemplateText)
	if err != nil {
		return nil, fmt.Errorf("failed to parse SPIRE agent config template: %w", err)
	}
	var agentConfig bytes.Buffer
	if err := tmpl.Execute(&agentConfig, spireAgentConfig{
		AttestationMethod:     string(node.SpireAttestationMethod),
		ServerAddress:         deps.Config.SpireServerAddress,
		ServerPort:            deps.Config.SpireServerPort,
		TrustDomain:           trustDomain,
		TrustBundlePath:       constants.CAPISpireTrustBundlePath,
		DSXIMDSEndpoint:       deps.Config.NodeAgent.DSXImds.Endpoint,
		DSXIMDSPluginChecksum: dsxIMDSPluginChecksum,
	}); err != nil {
		return nil, fmt.Errorf("failed to render SPIRE agent config: %w", err)
	}

	return []cloudInitFile{
		{
			Path:        constants.CAPISpireTrustBundlePath,
			Owner:       "root:root",
			Permissions: "0644",
			Content:     trustBundle,
		},
		{
			Path:        constants.CAPISpireAgentConfigPath,
			Owner:       "root:root",
			Permissions: "0644",
			Content:     agentConfig.String(),
		},
	}, nil
}

type spireAgentConfig struct {
	ServerAddress         string
	ServerPort            string
	TrustDomain           string
	TrustBundlePath       string
	AttestationMethod     string
	DSXIMDSEndpoint       string
	DSXIMDSPluginChecksum string
}
