// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nico

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/dsx-ai-factory/nvke/controller/internal/clients/shared"
	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/constants"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/nodecontract"
)

type renderedCloudInit struct {
	Hostname         string          `yaml:"hostname"`
	PreserveHostname bool            `yaml:"preserve_hostname"`
	ManageEtcHosts   bool            `yaml:"manage_etc_hosts"`
	SSHPwauth        *bool           `yaml:"ssh_pwauth"`
	PackageUpdate    *bool           `yaml:"package_update"`
	PackageUpgrade   *bool           `yaml:"package_upgrade"`
	WriteFiles       []testWriteFile `yaml:"write_files"`
	RunCmd           []string        `yaml:"runcmd"`
	PhoneHome        struct {
		Post  string `yaml:"post"`
		Tries int    `yaml:"tries"`
		URL   string `yaml:"url"`
	} `yaml:"phone_home"`
}

func writeFilePaths(files []testWriteFile) []string {
	paths := make([]string, 0, len(files))
	for _, file := range files {
		paths = append(paths, file.Path)
	}
	return paths
}

func writeFileContent(t *testing.T, files []testWriteFile, path string) string {
	t.Helper()
	for _, file := range files {
		if file.Path == path {
			return file.Content
		}
	}
	require.Failf(t, "file not written", "%s", path)
	return ""
}

func TestUnit_RenderExplicitBootstrapUserData(t *testing.T) {
	t.Parallel()

	const checksum = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	baseConfig := config.Config{
		SpireServerAddress: "spire.example.org",
		SpireServerPort:    "9091",
		NodeAgent:          config.NodeAgentConfig{Port: "15005"},
	}
	dsxIMDSConfig := baseConfig
	dsxIMDSConfig.NodeAgent.DSXImds.Endpoint = "http://192.0.2.10"
	dsxIMDSChecksumConfig := dsxIMDSConfig
	dsxIMDSChecksumConfig.NodeAgent.DSXImds.PluginChecksum = checksum

	inputs := NodeConfig{
		IpxeScript:            "#!ipxe\nchain http://boot.example.com/{{ .DiskSelectionStrategy }}\n",
		BootstrapFiles:        []db.CloudInitFile{{Path: "/etc/custom.conf", Owner: "root:root", Permissions: "0600", Content: "hello\n"}},
		PreBootstrapCommands:  []string{"set -eu", "apt-get install -y example"},
		PostBootstrapCommands: []string{"echo done"},
	}
	node := db.Node{Name: "node-0", AgentVersion: nodecontract.NewFormMinAgentVersion, SpireAttestationMethod: db.SpireAttestationMethodTPM}
	spiffeNode := node
	spiffeNode.SpiffeEnabled = true
	dsxIMDSNode := spiffeNode
	dsxIMDSNode.SpireAttestationMethod = db.SpireAttestationMethodDSXIMDS

	type parameters struct {
		config             config.Config
		node               db.Node
		nodeConfig         NodeConfig
		trustBundleErr     error
		expectBundleLookup bool
		wantErr            string
		verify             func(*testing.T, renderedCloudInit)
	}
	tests := map[string]parameters{
		"without SPIFFE writes the pool's files before the agent's and runs its commands around the agent restart": {
			config:     baseConfig,
			node:       node,
			nodeConfig: inputs,
			verify: func(t *testing.T, got renderedCloudInit) {
				t.Helper()
				assert.Equal(t, []string{"/etc/custom.conf", config.NodeAgentConfigPath}, writeFilePaths(got.WriteFiles))
				assert.Equal(t, testWriteFile{Path: "/etc/custom.conf", Owner: "root:root", Permissions: "0600", Content: "hello\n"}, got.WriteFiles[0])
				assert.Equal(t, []string{
					"set -eu",
					"apt-get install -y example",
					"systemctl restart nvke-agent.service",
					"echo done",
					"touch /run/cloud-init.done",
				}, got.RunCmd)
			},
		},
		"with SPIFFE writes the SPIRE files and restarts the SPIRE agent before the node agent": {
			config:             baseConfig,
			node:               spiffeNode,
			nodeConfig:         inputs,
			expectBundleLookup: true,
			verify: func(t *testing.T, got renderedCloudInit) {
				t.Helper()
				assert.Equal(t, []string{
					"/etc/custom.conf",
					constants.CAPISpireTrustBundlePath,
					constants.CAPISpireAgentConfigPath,
					config.NodeAgentConfigPath,
				}, writeFilePaths(got.WriteFiles))
				assert.Equal(t, "trust-bundle\n", writeFileContent(t, got.WriteFiles, constants.CAPISpireTrustBundlePath))
				agentConfig := writeFileContent(t, got.WriteFiles, constants.CAPISpireAgentConfigPath)
				assert.Contains(t, agentConfig, `server_address = "spire.example.org"`)
				assert.Contains(t, agentConfig, `server_port = "9091"`)
				assert.Contains(t, agentConfig, `trust_domain = "example.org"`)
				assert.Contains(t, agentConfig, `trust_bundle_path = "`+constants.CAPISpireTrustBundlePath+`"`)
				assert.Contains(t, agentConfig, `NodeAttestor "tpm"`)
				assert.Contains(t, agentConfig, `plugin_checksum = "${TPM_PLUGIN_CHECKSUM}"`)
				assert.NotContains(t, agentConfig, "dsx_imds")
				assert.NotContains(t, agentConfig, "join_token")
				assert.Equal(t, []string{
					"set -eu",
					"apt-get install -y example",
					"systemctl restart spire-agent.service",
					"systemctl restart nvke-agent.service",
					"echo done",
					"touch /run/cloud-init.done",
				}, got.RunCmd)
			},
		},
		"a node without a SPIRE agent gets no SPIRE files or restart": {
			config:     baseConfig,
			node:       db.Node{Name: "node-0", AgentVersion: nodecontract.NewFormMinAgentVersion, SpiffeEnabled: true, NodeAgent: db.NewNodeAgentSettings(db.NodeAgentTokenSourceMetadataService, constants.DSXMetadataServiceURL)},
			nodeConfig: inputs,
			verify: func(t *testing.T, got renderedCloudInit) {
				t.Helper()
				assert.Equal(t, []string{"/etc/custom.conf", config.NodeAgentConfigPath}, writeFilePaths(got.WriteFiles))
				assert.NotContains(t, got.RunCmd, "systemctl restart spire-agent.service")
			},
		},
		"DSX IMDS attestation leaves the plugin checksum to the node image": {
			config:             dsxIMDSConfig,
			node:               dsxIMDSNode,
			expectBundleLookup: true,
			verify: func(t *testing.T, got renderedCloudInit) {
				t.Helper()
				agentConfig := writeFileContent(t, got.WriteFiles, constants.CAPISpireAgentConfigPath)
				assert.Contains(t, agentConfig, `NodeAttestor "dsx_imds"`)
				assert.Contains(t, agentConfig, `plugin_checksum = "${DSX_IMDS_PLUGIN_CHECKSUM}"`)
				assert.Contains(t, agentConfig, `endpoint = "http://192.0.2.10"`)
				assert.Contains(t, agentConfig, `audience = "spiffe://example.org/spire/server"`)
				assert.NotContains(t, agentConfig, `NodeAttestor "tpm"`)
			},
		},
		"DSX IMDS attestation pins a configured plugin checksum": {
			config:             dsxIMDSChecksumConfig,
			node:               dsxIMDSNode,
			expectBundleLookup: true,
			verify: func(t *testing.T, got renderedCloudInit) {
				t.Helper()
				agentConfig := writeFileContent(t, got.WriteFiles, constants.CAPISpireAgentConfigPath)
				assert.Contains(t, agentConfig, `plugin_checksum = "`+checksum+`"`)
			},
		},
		"no bootstrap inputs leaves only the controller's files and commands": {
			config: baseConfig,
			node:   node,
			verify: func(t *testing.T, got renderedCloudInit) {
				t.Helper()
				assert.Equal(t, []string{config.NodeAgentConfigPath}, writeFilePaths(got.WriteFiles))
				assert.Equal(t, []string{"systemctl restart nvke-agent.service", "touch /run/cloud-init.done"}, got.RunCmd)
			},
		},
		"an agent below the cutover restarts the old unit": {
			config: baseConfig,
			node:   db.Node{Name: "node-0", AgentVersion: "v0.2.0", SpireAttestationMethod: db.SpireAttestationMethodTPM},
			verify: func(t *testing.T, got renderedCloudInit) {
				t.Helper()
				assert.Equal(t, []string{"systemctl restart nke-agent.service", "touch /run/cloud-init.done"}, got.RunCmd)
			},
		},
		"join token attestation is refused": {
			config:  baseConfig,
			node:    db.Node{Name: "node-0", SpiffeEnabled: true, SpireAttestationMethod: db.SpireAttestationMethodJoinToken},
			wantErr: "SPIRE attestation method joinToken is not supported",
		},
		"a trust bundle lookup failure fails the render": {
			config:             baseConfig,
			node:               spiffeNode,
			trustBundleErr:     errors.New("workload API unavailable"),
			expectBundleLookup: true,
			wantErr:            "failed to get trust domain and bundle: workload API unavailable",
		},
		"external mTLS without a controller CA fails the render": {
			config:  baseConfig,
			node:    db.Node{Name: "node-0", SpireAttestationMethod: db.SpireAttestationMethodTPM, NodeAgentExternalMTLSEnabled: true},
			wantErr: "controller client CA bundle is required",
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			bundleLookupCalled := false
			deps := shared.MachineCreateDeps{
				Config:                  params.config,
				NodeAgentBootstrapFiles: testNodeAgentBootstrapFiles(params.config, ""),
				GetTrustDomainBundle: func(context.Context, config.Config) (string, string, error) {
					bundleLookupCalled = true
					return "example.org", "trust-bundle\n", params.trustBundleErr
				},
			}

			userData, err := renderBootstrapUserData(context.Background(), deps, params.node, params.nodeConfig)
			assert.Equal(t, params.expectBundleLookup, bundleLookupCalled)
			if params.wantErr != "" {
				require.ErrorContains(t, err, params.wantErr)
				return
			}
			require.NoError(t, err)
			require.True(t, strings.HasPrefix(userData, "#cloud-config\n"), "user data starts with #cloud-config")

			var got renderedCloudInit
			require.NoError(t, yaml.Unmarshal([]byte(userData), &got))
			assert.Equal(t, params.node.Name, got.Hostname)
			assert.False(t, got.PreserveHostname)
			assert.True(t, got.ManageEtcHosts)
			assert.Nil(t, got.SSHPwauth, "ssh_pwauth is left to the node image")
			assert.Nil(t, got.PackageUpdate, "package_update is left to the bootstrap commands")
			assert.Nil(t, got.PackageUpgrade, "package_upgrade is left to the bootstrap commands")
			assert.Equal(t, "all", got.PhoneHome.Post)
			assert.Equal(t, 10, got.PhoneHome.Tries)
			assert.Equal(t, "http://169.254.169.254:7777/latest/meta-data/phone_home", got.PhoneHome.URL)
			params.verify(t, got)
		})
	}
}

func TestUnit_RenderExplicitBootstrapUserData_QuotesPermissions(t *testing.T) {
	t.Parallel()

	deps := shared.MachineCreateDeps{NodeAgentBootstrapFiles: func(db.Node) ([]db.CloudInitFile, error) { return nil, nil }}
	nodeConfig := NodeConfig{BootstrapFiles: []db.CloudInitFile{{Path: "/etc/custom.conf", Permissions: "0600", Content: "hello\n"}}}

	userData, err := renderBootstrapUserData(context.Background(), deps, db.Node{Name: "node-0"}, nodeConfig)
	require.NoError(t, err)
	assert.Contains(t, userData, `permissions: "0600"`)
}

func TestUnit_RenderExplicitBootstrapUserData_QuotesOwner(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"a user and group name":          "root:root",
		"a numeric uid and gid below 60": "1000:20",
		"a value YAML 1.2 reads as bool": "true",
		"a value YAML 1.1 reads as bool": "yes",
		"a bare numeric uid":             "1000",
	}
	for name, owner := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			deps := shared.MachineCreateDeps{NodeAgentBootstrapFiles: func(db.Node) ([]db.CloudInitFile, error) { return nil, nil }}
			nodeConfig := NodeConfig{BootstrapFiles: []db.CloudInitFile{{Path: "/etc/custom.conf", Owner: owner, Content: "hello\n"}}}

			userData, err := renderBootstrapUserData(context.Background(), deps, db.Node{Name: "node-0"}, nodeConfig)
			require.NoError(t, err)
			assert.Contains(t, userData, `owner: "`+owner+`"`)
		})
	}
}
