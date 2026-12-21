// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controllerconfig_test

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/controllerconfig"
)

// baseConfigWithoutAPIAuth is every required key except nodeAgent and apiAuth,
// for tests that supply their own of either.
const baseConfigWithoutAPIAuth = `
agentReadiness:
  workers: 8
  timeout: 30s
  interval: 2m
  jitter: 0.1
metricsListenAddress: 127.0.0.1:9090
supportedInfraProviders: [nico]
spire:
  joinTokenTTL: 1h
`

// offAPIAuth is the apiAuth section that switches authentication off. Load
// requires the section, so every document that must load carries one.
const offAPIAuth = "apiAuth:\n  enabled: false\n  audiences: []\n  issuers: []\n"

// baseConfig is every required key except nodeAgent, for tests that supply
// their own nodeAgent block.
const baseConfig = baseConfigWithoutAPIAuth + offAPIAuth

// minimalConfigWithoutAPIAuth is minimalConfig less its apiAuth section, for
// tests that supply their own.
const minimalConfigWithoutAPIAuth = baseConfigWithoutAPIAuth + `nodeAgent:
  spireAttestationMethod: tpm
`

// minimalConfig satisfies every Validate constraint with the smallest possible
// document: everything optional left out, everything required present.
const minimalConfig = minimalConfigWithoutAPIAuth + offAPIAuth

// A 64-character hex digest, the shape nodeAgent.dsxImds.pluginChecksum takes.
const exampleChecksum = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func writeConfig(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
	return path
}

func TestLoadMinimalConfig(t *testing.T) {
	t.Parallel()

	cfg, err := controllerconfig.Load(writeConfig(t, minimalConfig))
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1:9090", cfg.MetricsListenAddress)
	assert.Equal(t, "tpm", cfg.NodeAgent.SpireAttestationMethod)
	assert.Equal(t, time.Hour, cfg.Spire.JoinTokenTTL.Duration)
}

func TestLoadFullConfig(t *testing.T) {
	t.Parallel()

	full := `
agentReadiness:
  workers: 8
  timeout: 30s
  interval: 2m
  jitter: 0.1
fieldManager:
  name: cloud-workflow-engine
  rebootMachineName: cloud-workflow-engine-reboot-machine
  machineHealthIssueName: cloud-workflow-engine-machine-health-issue
managedByLabelValue: cloud-workflow-engine
metricsListenAddress: 127.0.0.1:9090
supportedInfraProviders: ["nico"]
tracing:
  enabled: true
  endpoint: localhost:4317
  insecure: true
  serviceName: cloud-workflow-engine
certRenewal:
  controllerEnabled: true
  interval: 12h
  thresholdDays: 30
credentialMonitoring:
  enabled: true
  inspectionInterval: 1h
  observationMaxAge: 3h
  warningDays: 45
controlPlaneFailureDomainFallback:
  gracePeriod: 15m
kubeadmImageRepository: registry.k8s.io
cniImageRegistry: ""
installCNIAfterInit: false
allowLegacyCalicoClusterCreation: true
nicoControllersEnabled: true
profilesDir: ./profiles
runbooksDir: ""
tenantAccessEnabled: false
nodeAgent:
  spireAttestationMethod: dsxImds
  dsxImds:
    endpoint: http://169.254.169.254
    pluginChecksum: ` + exampleChecksum + `
    operatorTenant: acme
  tlsJWT:
    enabled: true
    issuer: https://issuer.example.com
    jwksURI: https://issuer.example.com/keys
    algorithms: [RS256]
    subjectTrustDomain: example.org
    dsxIdentityExchangeURL: https://exchange.example.com
    subjectTenant: acme
    subjectService: nke-node-agent
    cpNodeAgentSubjectTrustDomain: acme.region-1.cp-node-agent.p1
  externalMTLSEnabled: true
oidc:
  managementOIDCAuth:
    enabled: true
    issuerURL: https://spire.example.com
    discoveryURL: https://spire.example.com/.well-known/openid-configuration
    caBundleSecretRef:
      namespace: nke-system
      name: nke-oidc-ca-bundle
      key: ca.pem
  providers:
    - name: corporate
      issuerURL: https://login.example.com/tenant
      audiences: ["nvke-tenant-cluster"]
      usernameClaim: sub
      usernamePrefix: "corporate:"
      groupsClaim: groups
      groupsPrefix: "corporate:"
      requiredClaims:
        tenant_id: acme
      caBundle: |
        -----BEGIN CERTIFICATE-----
        ...
        -----END CERTIFICATE-----
temporal:
  hostPort: localhost:7233
  namespace: cloud-workflow-engine
  taskQueue: cloud-workflow-engine-tasks
  tls:
    caCert: /etc/temporal/ca.crt
    clientCert: /etc/temporal/client.crt
    clientKey: /etc/temporal/client.key
    serverName: temporal.example.com
spire:
  spiffeEnabled: true
  spiffeEndpointSocket: unix:///tmp/spire-agent/agent.sock
  spiffeJWTExchangeEndpoint: https://exchange.example.com
  serverNamespace: spire-server
  className: spire-mgmt-spire
  tpmPubhashesConfigMapName: tpm-pubhashes
  serverPort: "9091"
  joinTokenTTL: 1h
teleport:
  enabled: true
  identityFile: /etc/teleport/identity
  proxyAddress: teleport.example.com:443
  environment: prod
  managedByLabelValue: nke-cloud-workflow-engine
  tokenNamePrefix: nke-cwe-
  resourceGroupLabelValue: nke
apiAuth:
  enabled: false
  audiences: []
  issuers: []
  permissive: false
` + strings.Replace(enabledPKI, `exchangeURL: ""`, "exchangeURL: https://identity.example.com/v1/token/exchange", 1)

	cfg, err := controllerconfig.Load(writeConfig(t, full))
	require.NoError(t, err)

	assert.Equal(t, "cloud-workflow-engine", cfg.FieldManager.Name)
	assert.Equal(t, "cloud-workflow-engine-reboot-machine", cfg.FieldManager.RebootMachineName)
	assert.Equal(t, []string{"nico"}, cfg.SupportedInfraProviders)
	assert.Equal(t, 12*time.Hour, cfg.CertRenewal.Interval.Duration)
	assert.Equal(t, 30, cfg.CertRenewal.ThresholdDays)
	assert.True(t, cfg.AllowLegacyCalicoClusterCreation)
	assert.True(t, cfg.CredentialMonitoring.Enabled)
	assert.Equal(t, time.Hour, cfg.CredentialMonitoring.InspectionInterval.Duration)
	assert.Equal(t, 3*time.Hour, cfg.CredentialMonitoring.ObservationMaxAge.Duration)
	assert.Equal(t, 45, cfg.CredentialMonitoring.WarningDays)
	assert.Equal(t, 15*time.Minute, cfg.ControlPlaneFailureDomainFallback.GracePeriod.Duration)
	assert.Equal(t, "dsxImds", cfg.NodeAgent.SpireAttestationMethod)
	assert.Equal(t, "acme", cfg.NodeAgent.DSXImds.OperatorTenant)
	assert.Equal(t, exampleChecksum, cfg.NodeAgent.DSXImds.PluginChecksum)
	assert.True(t, cfg.NodeAgent.TLSJWT.Enabled)
	assert.Equal(t, []string{"RS256"}, cfg.NodeAgent.TLSJWT.Algorithms)
	assert.True(t, cfg.NodeAgent.ExternalMTLSEnabled)

	assert.True(t, cfg.OIDC.ManagementOIDCAuth.Enabled)
	assert.Equal(t, "https://spire.example.com", cfg.OIDC.ManagementOIDCAuth.IssuerURL)
	require.Len(t, cfg.OIDC.Providers, 1)
	assert.Equal(t, "corporate", cfg.OIDC.Providers[0].Name)
	assert.Equal(t, map[string]string{"tenant_id": "acme"}, cfg.OIDC.Providers[0].RequiredClaims)

	assert.Equal(t, "nke", cfg.Teleport.ResourceGroupLabelValue)
	assert.Equal(t, "localhost:7233", cfg.Temporal.HostPort)
	assert.Equal(t, "/etc/temporal/ca.crt", cfg.Temporal.TLS.CACert)

	assert.True(t, cfg.Spire.SpiffeEnabled)
	assert.Equal(t, time.Hour, cfg.Spire.JoinTokenTTL.Duration)

	assert.True(t, cfg.Teleport.Enabled)
	assert.Equal(t, "prod", cfg.Teleport.Environment)

	assert.Equal(t, controllerconfig.PKIConfig{
		Enabled: true,
		Vault: controllerconfig.PKIVaultConfig{
			Address: "https://vault.example.com:8200", Namespace: "nvke", JWTAuthMount: "nvke-jwt", PKIMount: "nvke-pki",
		},
		RootIssuerID:   exampleIssuerID,
		RootCertSHA384: exampleRootSHA384,
		AgentAudience:  "nvke:pki:agent",
		CATTL:          metav1.Duration{Duration: 43800 * time.Hour},
		ControllerLogin: controllerconfig.PKIControllerLoginConfig{
			Role: "nvke-controller", Audience: "nvke:pki:controller", ExchangeURL: "https://identity.example.com/v1/token/exchange",
		},
	}, cfg.PKI)
}

func TestLoadPathContract(t *testing.T) {
	t.Parallel()

	t.Run("empty path errors", func(t *testing.T) {
		t.Parallel()

		_, err := controllerconfig.Load("")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "path is empty")
	})

	t.Run("whitespace-only path errors", func(t *testing.T) {
		t.Parallel()

		_, err := controllerconfig.Load("   ")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "path is empty")
	})

	t.Run("missing file errors", func(t *testing.T) {
		t.Parallel()

		path := filepath.Join(t.TempDir(), "does-not-exist.yaml")
		_, err := controllerconfig.Load(path)
		require.Error(t, err)
		require.ErrorIs(t, err, fs.ErrNotExist)
	})

	t.Run("unreadable file errors", func(t *testing.T) {
		t.Parallel()

		if os.Getuid() == 0 {
			t.Skip("running as root: file mode does not deny reads")
		}
		path := writeConfig(t, minimalConfig)
		require.NoError(t, os.Chmod(path, 0o000))
		_, err := controllerconfig.Load(path)
		require.Error(t, err)
		require.ErrorIs(t, err, fs.ErrPermission)
	})

	t.Run("empty file errors", func(t *testing.T) {
		t.Parallel()

		_, err := controllerconfig.Load(writeConfig(t, ""))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "is empty")
	})

	t.Run("malformed YAML errors", func(t *testing.T) {
		t.Parallel()

		_, err := controllerconfig.Load(writeConfig(t, "metricsListenAddress: \"unterminated\nspire: [\n"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "parse controller config")
	})

	t.Run("second YAML document errors", func(t *testing.T) {
		t.Parallel()

		_, err := controllerconfig.Load(writeConfig(t, minimalConfig+"\n---\nmetricsListenAddress: \"127.0.0.1:9999\"\n"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "more than one YAML document")
	})
}

func TestLoadRejectsUnknownFields(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name:    "unknown top-level field",
			yaml:    minimalConfig + "\nmetricsListenAdress: \"typo\"\n",
			wantErr: `unknown field "metricsListenAdress"`,
		},
		{
			name: "unknown field inside a grouped key",
			yaml: `
metricsListenAddress: 127.0.0.1:9090
spire:
  joinTokenTTL: 1h
  serverAdress: spire.example.com
nodeAgent:
  spireAttestationMethod: tpm
`,
			wantErr: `unknown field "spire.serverAdress"`,
		},
		{
			name: "unknown field two levels down",
			yaml: baseConfig + `nodeAgent:
  spireAttestationMethod: tpm
  tlsJWT:
    enabeld: true
`,
			wantErr: `unknown field "nodeAgent.tlsJWT.enabeld"`,
		},
		{
			// The attestation method lives under nodeAgent, as it does in
			// config.Config; under spire it is a typo, not an alias.
			name: "attestation method under spire",
			yaml: `
metricsListenAddress: 127.0.0.1:9090
spire:
  joinTokenTTL: 1h
  nodeAgentAttestationMethod: tpm
nodeAgent:
  spireAttestationMethod: tpm
`,
			wantErr: `unknown field "spire.nodeAgentAttestationMethod"`,
		},
		{
			// SPIRE_SERVER_ADDRESS stays an environment variable: the chart's
			// default sources it from the downward API.
			name: "SPIRE server address",
			yaml: `
metricsListenAddress: 127.0.0.1:9090
spire:
  joinTokenTTL: 1h
  serverAddress: spire.example.com
nodeAgent:
  spireAttestationMethod: tpm
`,
			wantErr: `unknown field "spire.serverAddress"`,
		},
		{
			name: "unknown field inside an oidc provider",
			yaml: minimalConfig + `oidc:
  providers:
    - name: corporate
      issuerUrl: https://login.example.com
      usernameClaim: sub
      caBundle: pem
`,
			wantErr: `unknown field "oidc.providers[0].issuerUrl"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := controllerconfig.Load(writeConfig(t, tt.yaml))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestValidateMetricsListenAddress(t *testing.T) {
	t.Parallel()

	_, err := controllerconfig.Load(writeConfig(t, `
spire:
  joinTokenTTL: 1h
nodeAgent:
  spireAttestationMethod: tpm
`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "metricsListenAddress must not be empty")
}

func TestValidateManagementNamespace(t *testing.T) {
	t.Parallel()

	// An invalid namespace has to be rejected at load rather than at the first
	// API call: every read and write of the Secret plane addresses it, and the
	// apiserver rejection names only the request, not the setting behind it.
	_, err := controllerconfig.Load(writeConfig(t, `
metricsListenAddress: 127.0.0.1:9090
managementNamespace: Not A Namespace
spire:
  joinTokenTTL: 1h
nodeAgent:
  spireAttestationMethod: tpm
`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "managementNamespace")
}

func TestValidateSpireJoinTokenTTL(t *testing.T) {
	t.Parallel()

	// The chart's values.yaml owns the default, so an omitted key only reaches
	// Load from a document the chart did not render. That fails closed rather
	// than picking a value the operator never saw.
	t.Run("omitted is rejected", func(t *testing.T) {
		t.Parallel()

		_, err := controllerconfig.Load(writeConfig(t, `
metricsListenAddress: 127.0.0.1:9090
nodeAgent:
  spireAttestationMethod: tpm
`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "spire.joinTokenTTL must be greater than 0")
	})

	t.Run("explicit zero is rejected", func(t *testing.T) {
		t.Parallel()

		_, err := controllerconfig.Load(writeConfig(t, `
metricsListenAddress: 127.0.0.1:9090
spire:
  joinTokenTTL: 0s
nodeAgent:
  spireAttestationMethod: tpm
`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "spire.joinTokenTTL must be greater than 0")
	})

	t.Run("explicit negative is rejected", func(t *testing.T) {
		t.Parallel()

		_, err := controllerconfig.Load(writeConfig(t, `
metricsListenAddress: 127.0.0.1:9090
spire:
  joinTokenTTL: -1h
nodeAgent:
  spireAttestationMethod: tpm
`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "spire.joinTokenTTL must be greater than 0")
	})
}

// attestationConfig is a valid document apart from the attestation settings
// under test. It ends inside the nodeAgent block, so callers can append more
// nodeAgent keys indented by two spaces.
func attestationConfig(spiffeEnabled bool, method string) string {
	return fmt.Sprintf(`
agentReadiness:
  workers: 8
  timeout: 30s
  interval: 2m
  jitter: 0.1
metricsListenAddress: 127.0.0.1:9090
supportedInfraProviders: [nico]
spire:
  spiffeEnabled: %t
  joinTokenTTL: 1h
apiAuth:
  enabled: false
  audiences: []
  issuers: []
nodeAgent:
  spireAttestationMethod: %s
`, spiffeEnabled, method)
}

func TestValidateNodeAgentAttestationMethod(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		spiffeEnabled bool
		method        string
		providers     string // replaces attestationConfig's [nico] when set
		wantErr       string
	}{
		{name: "tpm needs nothing else", method: "tpm"},
		{name: "launchLayer without SPIFFE", method: "tpm", providers: "[nico, launchLayer]"},
		{
			name:          "launchLayer with SPIFFE and tpm",
			spiffeEnabled: true,
			method:        "tpm",
			providers:     "[nico, launchLayer]",
			wantErr:       `spireAttestationMethod must be "dsxImds" when supportedInfraProviders includes "launchLayer" and spire.spiffeEnabled is true, got "tpm"`,
		},
		{name: "joinToken with SPIFFE", spiffeEnabled: true, method: "joinToken"},
		{
			name:    "joinToken without SPIFFE",
			method:  "joinToken",
			wantErr: `spire.spiffeEnabled must be true when spireAttestationMethod is "joinToken"`,
		},
		{
			name:    "dsxImds without SPIFFE",
			method:  "dsxImds",
			wantErr: `spire.spiffeEnabled must be true when spireAttestationMethod is "dsxImds"`,
		},
		{
			name:          "unknown method",
			spiffeEnabled: true,
			method:        "bogus",
			wantErr:       `spireAttestationMethod must be one of "tpm", "joinToken", or "dsxImds", got "bogus"`,
		},
		{
			name:    "empty method",
			method:  `""`,
			wantErr: `spireAttestationMethod must be one of "tpm", "joinToken", or "dsxImds", got ""`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			yaml := attestationConfig(tt.spiffeEnabled, tt.method)
			if tt.providers != "" {
				yaml = strings.Replace(yaml, "supportedInfraProviders: [nico]", "supportedInfraProviders: "+tt.providers, 1)
			}
			_, err := controllerconfig.Load(writeConfig(t, yaml))
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestValidateDSXImds(t *testing.T) {
	t.Parallel()

	const endpoint = "http://169.254.169.254"
	const invalidChecksum = "pluginChecksum must be empty or a 64-character SHA-256 hex digest"
	const invalidEndpoint = "endpoint must be an absolute HTTP(S) URL with a host"

	tests := []struct {
		name           string
		operatorTenant string
		endpoint       string
		pluginChecksum string
		wantErr        string
	}{
		{name: "checksum left to the node image", operatorTenant: "acme", endpoint: endpoint},
		{name: "pinned checksum over HTTPS", operatorTenant: "acme", endpoint: "https://imds.example.com", pluginChecksum: exampleChecksum},
		{name: "missing operatorTenant", endpoint: endpoint, wantErr: "dsxImds: operatorTenant is required"},
		{
			// config.Config trims this; the file refuses it rather than
			// changing what the operator wrote.
			name:           "padded operatorTenant",
			operatorTenant: " acme",
			endpoint:       endpoint,
			wantErr:        `operatorTenant " acme" has leading or trailing whitespace`,
		},
		{
			name:           "operatorTenant that is not a SPIFFE path segment",
			operatorTenant: "acme/prod",
			endpoint:       endpoint,
			wantErr:        "operatorTenant must be a valid SPIFFE path segment",
		},
		{name: "missing endpoint", operatorTenant: "acme", wantErr: "dsxImds: endpoint is required"},
		{
			name:           "padded endpoint",
			operatorTenant: "acme",
			endpoint:       endpoint + " ",
			wantErr:        `endpoint "http://169.254.169.254 " has leading or trailing whitespace`,
		},
		{name: "endpoint without a scheme", operatorTenant: "acme", endpoint: "169.254.169.254", wantErr: invalidEndpoint},
		{name: "endpoint with a non-HTTP scheme", operatorTenant: "acme", endpoint: "ftp://169.254.169.254", wantErr: invalidEndpoint},
		{name: "short checksum", operatorTenant: "acme", endpoint: endpoint, pluginChecksum: "abc123", wantErr: invalidChecksum},
		{
			name:           "checksum of the right length that is not hex",
			operatorTenant: "acme",
			endpoint:       endpoint,
			pluginChecksum: strings.Repeat("z", 64),
			wantErr:        invalidChecksum,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			yaml := attestationConfig(true, "dsxImds") + fmt.Sprintf(`  dsxImds:
    operatorTenant: %q
    endpoint: %q
    pluginChecksum: %q
`, tt.operatorTenant, tt.endpoint, tt.pluginChecksum)

			_, err := controllerconfig.Load(writeConfig(t, yaml))
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestValidateNodeAgentTLSJWT(t *testing.T) {
	t.Parallel()

	const tlsJWT = `  tlsJWT:
    enabled: true
    issuer: https://issuer.example.com
    jwksURI: https://issuer.example.com/keys
    algorithms: [RS256]
    subjectTrustDomain: example.org
    dsxIdentityExchangeURL: https://exchange.example.com
    subjectTenant: acme
    subjectService: nke-node-agent
`
	const externalMTLS = "  externalMTLSEnabled: true\n"

	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name:    "enabled without SPIFFE or external mTLS",
			yaml:    attestationConfig(false, "tpm") + tlsJWT,
			wantErr: "spire.spiffeEnabled or externalMTLSEnabled must be true when tlsJWT.enabled is true",
		},
		{
			name:    "missing issuer",
			yaml:    attestationConfig(false, "tpm") + externalMTLS + strings.Replace(tlsJWT, "    issuer: https://issuer.example.com\n", "", 1),
			wantErr: "nodeAgent: tlsJWT: issuer is required when enabled is true",
		},
		{name: "fully configured over external mTLS", yaml: attestationConfig(false, "tpm") + externalMTLS + tlsJWT},
		{name: "fully configured over SPIFFE", yaml: attestationConfig(true, "tpm") + tlsJWT},
		{
			name:    "missing subjectTenant",
			yaml:    attestationConfig(true, "tpm") + strings.Replace(tlsJWT, "    subjectTenant: acme\n", "", 1),
			wantErr: "nodeAgent: tlsJWT: subjectTenant is required when enabled is true",
		},
		{
			// config.Config trims these; the file refuses padding rather than
			// changing what the operator wrote.
			name:    "padded subjectTenant",
			yaml:    attestationConfig(true, "tpm") + strings.Replace(tlsJWT, "subjectTenant: acme", `subjectTenant: " acme"`, 1),
			wantErr: `subjectTenant " acme" has leading or trailing whitespace`,
		},
		{
			name:    "subjectService that is not a DNS label",
			yaml:    attestationConfig(true, "tpm") + strings.Replace(tlsJWT, "subjectService: nke-node-agent", "subjectService: NVKE_Node_Agent", 1),
			wantErr: `subjectService "NVKE_Node_Agent" must be a lowercase DNS label`,
		},
		{
			name: "cpNodeAgentSubjectTrustDomain of its own",
			yaml: attestationConfig(true, "tpm") + tlsJWT + "    cpNodeAgentSubjectTrustDomain: acme.region-1.cp-node-agent.p1\n",
		},
		{
			name:    "cpNodeAgentSubjectTrustDomain that is the agents' own",
			yaml:    attestationConfig(true, "tpm") + tlsJWT + "    cpNodeAgentSubjectTrustDomain: example.org\n",
			wantErr: "cpNodeAgentSubjectTrustDomain must differ from subjectTrustDomain",
		},
		{
			name: "cpNodeAgentSubjectTrustDomain that is the agents' own, written as a URI there",
			yaml: attestationConfig(true, "tpm") +
				strings.Replace(tlsJWT, "subjectTrustDomain: example.org", "subjectTrustDomain: spiffe://example.org", 1) +
				"    cpNodeAgentSubjectTrustDomain: example.org\n",
			wantErr: "cpNodeAgentSubjectTrustDomain must differ from subjectTrustDomain",
		},
		{
			name:    "cpNodeAgentSubjectTrustDomain written as a URI",
			yaml:    attestationConfig(true, "tpm") + tlsJWT + "    cpNodeAgentSubjectTrustDomain: spiffe://example.org/ignored\n",
			wantErr: `must be a bare trust domain name, such as "example.org"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := controllerconfig.Load(writeConfig(t, tt.yaml))
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

// The reserved namespaces are a security boundary: removing one should fail a
// test rather than quietly widen what an operator provider can claim.
func TestReservedIdentityPrefixes(t *testing.T) {
	t.Parallel()
	assert.Equal(t, []string{"system:", "kubeadm:", "nke:", "nvke:", "nvidia:"}, controllerconfig.ReservedIdentityPrefixes())
}

func TestValidateOIDCReservedPrefixes(t *testing.T) {
	t.Parallel()

	provider := func(field, prefix string) string {
		return minimalConfig + fmt.Sprintf(`
oidc:
  providers:
    - name: corp
      issuerURL: https://login.example.com
      audiences: ["nke"]
      usernameClaim: sub
      groupsClaim: groups
      caBundle: pem
      %s: %q
`, field, prefix)
	}

	type testCase struct {
		name    string
		field   string
		prefix  string
		wantErr string
	}
	fields := []string{"usernamePrefix", "groupsPrefix"}
	reservedPrefixes := controllerconfig.ReservedIdentityPrefixes()
	allowedPrefixes := []string{"", "corp:", "sys", "System:", "nvke-team:", "nvidia"}
	tests := make([]testCase, 0, len(fields)*(2*len(reservedPrefixes)+len(allowedPrefixes)))
	for _, reserved := range reservedPrefixes {
		for _, field := range fields {
			tests = append(tests,
				testCase{
					name:    field + " is " + reserved,
					field:   field,
					prefix:  reserved,
					wantErr: fmt.Sprintf(`providers[0] (corp): %s %q is inside the reserved %q namespace`, field, reserved, reserved),
				},
				testCase{
					name:    field + " is inside " + reserved,
					field:   field,
					prefix:  reserved + "team:",
					wantErr: fmt.Sprintf(`%s %q is inside the reserved %q namespace`, field, reserved+"team:", reserved),
				},
			)
		}
	}
	for _, allowed := range allowedPrefixes {
		for _, field := range fields {
			tests = append(tests, testCase{name: fmt.Sprintf("%s %q is allowed", field, allowed), field: field, prefix: allowed})
		}
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := controllerconfig.Load(writeConfig(t, provider(tt.field, tt.prefix)))
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestValidateOIDC(t *testing.T) {
	t.Parallel()

	t.Run("managementOIDCAuth enabled without issuerURL fails", func(t *testing.T) {
		t.Parallel()

		_, err := controllerconfig.Load(writeConfig(t, minimalConfig+`
oidc:
  managementOIDCAuth:
    enabled: true
`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "managementOIDCAuth.issuerURL is required")
	})

	t.Run("more than the cap fails", func(t *testing.T) {
		t.Parallel()

		yaml := minimalConfig + "oidc:\n  providers:\n"
		for i := range controllerconfig.MaxOIDCProviders + 1 {
			yaml += `    - name: provider` + string(rune('a'+i)) + `
      issuerURL: https://login` + string(rune('a'+i)) + `.example.com
      usernameClaim: sub
      caBundle: pem
`
		}
		_, err := controllerconfig.Load(writeConfig(t, yaml))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "more than the 5-entry cap")
	})

	t.Run("duplicate name fails", func(t *testing.T) {
		t.Parallel()

		_, err := controllerconfig.Load(writeConfig(t, minimalConfig+`
oidc:
  providers:
    - name: corporate
      issuerURL: https://a.example.com
      usernameClaim: sub
      audiences: ["tenant"]
      caBundle: pem
    - name: corporate
      issuerURL: https://b.example.com
      usernameClaim: sub
      audiences: ["tenant"]
      caBundle: pem
`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "duplicate name")
	})

	t.Run("duplicate issuerURL fails", func(t *testing.T) {
		t.Parallel()

		_, err := controllerconfig.Load(writeConfig(t, minimalConfig+`
oidc:
  providers:
    - name: corporate
      issuerURL: https://a.example.com
      usernameClaim: sub
      audiences: ["tenant"]
      caBundle: pem
    - name: other
      issuerURL: https://a.example.com
      usernameClaim: sub
      audiences: ["tenant"]
      caBundle: pem
`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "duplicate issuerURL")
	})

	t.Run("issuerURL of the enabled managementOIDCAuth fails", func(t *testing.T) {
		t.Parallel()

		_, err := controllerconfig.Load(writeConfig(t, minimalConfig+`
oidc:
  managementOIDCAuth:
    enabled: true
    issuerURL: https://a.example.com
  providers:
    - name: corporate
      issuerURL: https://a.example.com
      usernameClaim: sub
      audiences: ["tenant"]
      caBundle: pem
`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "already used by managementOIDCAuth")
	})

	t.Run("issuerURL of a disabled managementOIDCAuth passes", func(t *testing.T) {
		t.Parallel()

		_, err := controllerconfig.Load(writeConfig(t, minimalConfig+`
oidc:
  managementOIDCAuth:
    issuerURL: https://a.example.com
  providers:
    - name: corporate
      issuerURL: https://a.example.com
      usernameClaim: sub
      audiences: ["tenant"]
      caBundle: pem
`))
		require.NoError(t, err)
	})

	t.Run("missing caBundle fails", func(t *testing.T) {
		t.Parallel()

		_, err := controllerconfig.Load(writeConfig(t, minimalConfig+`
oidc:
  providers:
    - name: corporate
      issuerURL: https://a.example.com
      usernameClaim: sub
      audiences: ["tenant"]
`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "caBundle is required")
	})

	t.Run("missing audiences fails", func(t *testing.T) {
		t.Parallel()

		_, err := controllerconfig.Load(writeConfig(t, minimalConfig+`
oidc:
  providers:
    - name: corporate
      issuerURL: https://a.example.com
      usernameClaim: sub
      caBundle: pem
`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "audiences is required")
	})

	t.Run("empty audiences entry fails", func(t *testing.T) {
		t.Parallel()

		_, err := controllerconfig.Load(writeConfig(t, minimalConfig+`
oidc:
  providers:
    - name: corporate
      issuerURL: https://a.example.com
      usernameClaim: sub
      audiences: ["tenant", "  "]
      caBundle: pem
`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "audiences[1] must not be empty")
	})

	t.Run("empty ManagementOIDCAuth CA bundle ref reports empty", func(t *testing.T) {
		t.Parallel()

		var ref controllerconfig.OIDCCABundleSecretRef
		assert.True(t, ref.Empty())
	})
}

// A provider's discoveryURL gets the checks kube-apiserver applies to it, so a
// value it would reject stops the controller at startup instead of failing
// every new cluster's control plane.
func TestValidateOIDCProviderDiscoveryURL(t *testing.T) {
	t.Parallel()

	provider := func(name, issuerURL, discoveryURL string) string {
		return fmt.Sprintf(`    - name: %s
      issuerURL: %s
      discoveryURL: %q
      usernameClaim: sub
      audiences: ["tenant"]
      caBundle: pem
`, name, issuerURL, discoveryURL)
	}
	const (
		issuer   = "https://login.example.com"
		internal = "https://login.internal.example/.well-known/openid-configuration"
	)
	shared := func(enabled bool) string {
		return fmt.Sprintf(`  managementOIDCAuth:
    enabled: %t
    issuerURL: https://management.example.com
    discoveryURL: %s
`, enabled, internal)
	}

	tests := []struct {
		name    string
		oidc    string
		wantErr string
	}{
		{name: "an https URL other than the issuer loads", oidc: "  providers:\n" + provider("corporate", issuer, internal)},
		{name: "http fails", oidc: "  providers:\n" + provider("corporate", issuer, "http://login.internal.example/discovery"), wantErr: "must be an absolute https URL"},
		{name: "a relative URL fails", oidc: "  providers:\n" + provider("corporate", issuer, "/.well-known/openid-configuration"), wantErr: "must be an absolute https URL"},
		{name: "a port with no hostname fails", oidc: "  providers:\n" + provider("corporate", issuer, "https://:443/.well-known/openid-configuration"), wantErr: "must be an absolute https URL"},
		{name: "credentials fail", oidc: "  providers:\n" + provider("corporate", issuer, "https://user:secret@login.internal.example/discovery"), wantErr: "must not contain a username or password"},
		{name: "a query fails", oidc: "  providers:\n" + provider("corporate", issuer, "https://login.internal.example/discovery?tenant=a"), wantErr: "must not contain a query or fragment"},
		{name: "the issuerURL itself fails", oidc: "  providers:\n" + provider("corporate", issuer, issuer+"/"), wantErr: "must differ from issuerURL"},
		{name: "padding fails", oidc: "  providers:\n" + provider("corporate", issuer, " "+internal), wantErr: "leading or trailing whitespace"},
		{
			name:    "the same URL on two providers fails",
			oidc:    "  providers:\n" + provider("corporate", issuer, internal) + provider("other", "https://other.example.com", internal),
			wantErr: "duplicate discoveryURL",
		},
		{
			name:    "the discoveryURL of the enabled managementOIDCAuth fails",
			oidc:    shared(true) + "  providers:\n" + provider("corporate", issuer, internal),
			wantErr: "already used by managementOIDCAuth",
		},
		{name: "the discoveryURL of a disabled managementOIDCAuth loads", oidc: shared(false) + "  providers:\n" + provider("corporate", issuer, internal)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg, err := controllerconfig.Load(writeConfig(t, minimalConfig+"oidc:\n"+tt.oidc))
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Len(t, cfg.OIDC.Providers, 1)
			assert.Equal(t, internal, cfg.OIDC.Providers[0].DiscoveryURL)
		})
	}
}

func TestValidateSupportedInfraProviders(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		line    string // replaces minimalConfig's supportedInfraProviders line
		wantErr string
	}{
		{name: "both providers", line: "supportedInfraProviders: [nico, infra]\n"},
		{
			// config.Config defaults an unset list to ["nico"]; the chart
			// renders that default, so an omitted key here fails closed.
			name:    "omitted",
			wantErr: "supportedInfraProviders: must contain at least one provider",
		},
		{name: "empty list", line: "supportedInfraProviders: []\n", wantErr: "must contain at least one provider"},
		{name: "empty name", line: `supportedInfraProviders: [nico, ""]` + "\n", wantErr: "[1] must not be empty"},
		{name: "padded name", line: `supportedInfraProviders: [" nico"]` + "\n", wantErr: `[0] " nico" has leading or trailing whitespace`},
		{name: "unknown provider", line: "supportedInfraProviders: [aws]\n", wantErr: `[0] "aws" is not a supported provider`},
		{name: "duplicate provider", line: "supportedInfraProviders: [nico, nico]\n", wantErr: `[1] "nico" duplicates [0]`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			yaml := strings.Replace(minimalConfig, "supportedInfraProviders: [nico]\n", tt.line, 1)
			_, err := controllerconfig.Load(writeConfig(t, yaml))
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestValidateNodeMetadataAllowlistedLabelKeys(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		line    string // appended after minimalConfig's supportedInfraProviders line
		want    []string
		wantErr string
	}{
		{name: "omitted allows none"},
		{name: "empty list allows none", line: "nodeMetadataAllowlistedLabelKeys: []\n", want: []string{}},
		{
			name: "accepts k8s.io and a kubernetes.io subdomain",
			line: "nodeMetadataAllowlistedLabelKeys: [k8s.io/custom, node-role.kubernetes.io/worker]\n",
			want: []string{"k8s.io/custom", "node-role.kubernetes.io/worker"},
		},
		{
			name: "accepts the worker and monitoring node-role keys",
			line: "nodeMetadataAllowlistedLabelKeys: [node-role.kubernetes.io/worker, node-role.kubernetes.io/monitoring]\n",
			want: []string{"node-role.kubernetes.io/worker", "node-role.kubernetes.io/monitoring"},
		},
		{
			name: "accepts a key outside the reserved domains",
			line: "nodeMetadataAllowlistedLabelKeys: [nvidia.com/gpu, nodegroup]\n",
			want: []string{"nvidia.com/gpu", "nodegroup"},
		},
		{
			name: "accepts a lookalike internal domain",
			line: "nodeMetadataAllowlistedLabelKeys: [mynke.io/rack]\n",
			want: []string{"mynke.io/rack"},
		},
		{
			name:    "rejects an empty key",
			line:    `nodeMetadataAllowlistedLabelKeys: [node.kubernetes.io/custom, ""]` + "\n",
			wantErr: "nodeMetadataAllowlistedLabelKeys: [1] must not be empty",
		},
		{
			name:    "rejects a padded key",
			line:    `nodeMetadataAllowlistedLabelKeys: [" node.kubernetes.io/custom"]` + "\n",
			wantErr: `[0] " node.kubernetes.io/custom" has leading or trailing whitespace`,
		},
		{
			name:    "rejects an invalid key",
			line:    `nodeMetadataAllowlistedLabelKeys: ["bad key"]` + "\n",
			wantErr: `[0] "bad key" is not a valid label key`,
		},
		{
			name:    "rejects the control-plane role",
			line:    "nodeMetadataAllowlistedLabelKeys: [node-role.kubernetes.io/control-plane]\n",
			wantErr: `[0] "node-role.kubernetes.io/control-plane" is managed by core bootstrap components and cannot be allowlisted`,
		},
		{
			name:    "rejects an nke.nvidia.com key",
			line:    "nodeMetadataAllowlistedLabelKeys: [nke.nvidia.com/terminate]\n",
			wantErr: `[0] "nke.nvidia.com/terminate" is under reserved domain "nke.nvidia.com" and cannot be allowlisted`,
		},
		{
			name:    "rejects an nke.io key",
			line:    "nodeMetadataAllowlistedLabelKeys: [nke.io/k8s-api-encryption-configured]\n",
			wantErr: `[0] "nke.io/k8s-api-encryption-configured" is under reserved domain "nke.io" and cannot be allowlisted`,
		},
		{
			name:    "rejects an internal subdomain key",
			line:    "nodeMetadataAllowlistedLabelKeys: [agent.nvke.nvidia.com/state]\n",
			wantErr: `[0] "agent.nvke.nvidia.com/state" is under reserved domain "nvke.nvidia.com" and cannot be allowlisted`,
		},
		{
			name:    "rejects a duplicate",
			line:    "nodeMetadataAllowlistedLabelKeys: [node.kubernetes.io/custom, node.kubernetes.io/custom]\n",
			wantErr: `[1] "node.kubernetes.io/custom" duplicates [0]`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			yaml := strings.Replace(minimalConfig, "supportedInfraProviders: [nico]\n", "supportedInfraProviders: [nico]\n"+tt.line, 1)
			file, err := controllerconfig.Load(writeConfig(t, yaml))
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)

			var cfg config.Config
			file.ApplyTo(&cfg)
			assert.Equal(t, tt.want, cfg.NodeMetadataAllowlistedLabelKeys)
		})
	}
}

func TestValidateTeleport(t *testing.T) {
	t.Parallel()

	t.Run("disabled skips validation", func(t *testing.T) {
		t.Parallel()

		_, err := controllerconfig.Load(writeConfig(t, minimalConfig))
		require.NoError(t, err)
	})

	t.Run("enabled requires identityFile and proxyAddress", func(t *testing.T) {
		t.Parallel()

		_, err := controllerconfig.Load(writeConfig(t, minimalConfig+`
teleport:
  enabled: true
  environment: prod
`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "identityFile is required")
	})

	t.Run("invalid environment rejected", func(t *testing.T) {
		t.Parallel()

		_, err := controllerconfig.Load(writeConfig(t, minimalConfig+`
teleport:
  enabled: true
  identityFile: /etc/teleport/identity
  proxyAddress: teleport.example.com:443
  environment: staging
`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), `environment must be "prod" or "non-prod"`)
	})
}

func TestValidateControlPlaneFailureDomainFallbackGracePeriod(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		section string
		want    time.Duration
		wantErr bool
	}{
		{name: "absent section leaves the controller default", section: ""},
		{name: "positive grace period", section: "controlPlaneFailureDomainFallback:\n  gracePeriod: 3m\n", want: 3 * time.Minute},
		{name: "zero grace period", section: "controlPlaneFailureDomainFallback:\n  gracePeriod: 0s\n", wantErr: true},
		{name: "negative grace period", section: "controlPlaneFailureDomainFallback:\n  gracePeriod: -1m\n", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			file, err := controllerconfig.Load(writeConfig(t, minimalConfig+tc.section))
			if tc.wantErr {
				require.ErrorContains(t, err, "controlPlaneFailureDomainFallback: gracePeriod must be greater than 0")
				return
			}
			require.NoError(t, err)
			var cfg config.Config
			file.ApplyTo(&cfg)
			assert.Equal(t, tc.want, cfg.ControlPlaneFailureDomainFallbackGracePeriod)
		})
	}
}

// sharedMaterial.defaultMode accepts sealed or legacy, and empty means sealed.
func TestValidateSharedMaterialDefaultMode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		section string
		want    string
		wantErr string
	}{
		{name: "absent section is sealed", section: "", want: "sealed"},
		{name: "empty is sealed", section: "sharedMaterial:\n  defaultMode: \"\"\n", want: "sealed"},
		{name: "sealed", section: "sharedMaterial:\n  defaultMode: sealed\n", want: "sealed"},
		{name: "legacy", section: "sharedMaterial:\n  defaultMode: legacy\n", want: "legacy"},
		{
			name: "unknown mode is refused", section: "sharedMaterial:\n  defaultMode: Sealed\n",
			wantErr: `sharedMaterial: defaultMode "Sealed" is invalid: must be "sealed" or "legacy"`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := controllerconfig.Load(writeConfig(t, minimalConfig+tc.section))
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, cfg.SharedMaterial.EffectiveDefaultMode())
		})
	}
}

// Both cases exercise metav1.Duration's own UnmarshalJSON, not custom code in
// this package: a bare number is not the JSON string it requires, and an
// unparsable string fails time.ParseDuration. Asserting on them here is a
// contract check, so a metav1.Duration upgrade that loosens either one shows up
// here rather than surfacing as a silently-accepted config value.
func TestDurationRejectsBareNumber(t *testing.T) {
	t.Parallel()

	_, err := controllerconfig.Load(writeConfig(t, `
metricsListenAddress: 127.0.0.1:9090
spire:
  joinTokenTTL: 3600
nodeAgent:
  spireAttestationMethod: tpm
`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot unmarshal number into Go struct field SpireConfig.spire.joinTokenTTL of type string")
}

func TestDurationRejectsInvalidString(t *testing.T) {
	t.Parallel()

	_, err := controllerconfig.Load(writeConfig(t, `
metricsListenAddress: 127.0.0.1:9090
spire:
  joinTokenTTL: "not-a-duration"
nodeAgent:
  spireAttestationMethod: tpm
`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid duration")
}

func TestMachineMetadataAllowlists_Config(t *testing.T) {
	t.Parallel()
	type parameters struct {
		value   string
		wantErr string
	}
	tests := map[string]parameters{
		"empty":                     {value: "[]"},
		"internal domain exception": {value: "[nke.nvidia.com/profile, cluster.x-k8s.io/custom]"},
		"empty key":                 {value: `[""]`, wantErr: "must not be empty"},
		"padded key":                {value: `[" nvke.nvidia.com/profile"]`, wantErr: "whitespace"},
		"invalid key":               {value: `["bad key"]`, wantErr: "not a valid label key"},
		"wildcard":                  {value: `["nke.io/*"]`, wantErr: "not a valid label key"},
		"duplicate":                 {value: "[nvke.nvidia.com/profile, nvke.nvidia.com/profile]", wantErr: "duplicates"},
	}
	for _, field := range []string{"machineMetadataAllowlistedLabelKeys", "machineMetadataAllowlistedAnnotationKeys"} {
		for name, params := range tests {
			t.Run(field+"/"+name, func(t *testing.T) {
				t.Parallel()
				yaml := strings.Replace(minimalConfig, "supportedInfraProviders: [nico]\n", "supportedInfraProviders: [nico]\n"+field+": "+params.value+"\n", 1)
				file, err := controllerconfig.Load(writeConfig(t, yaml))
				if params.wantErr != "" {
					require.ErrorContains(t, err, field)
					require.ErrorContains(t, err, params.wantErr)
					return
				}
				require.NoError(t, err)
				var cfg config.Config
				file.ApplyTo(&cfg)
				if params.value == "[]" {
					require.Empty(t, cfg.MachineMetadataAllowlistedLabelKeys)
					require.Empty(t, cfg.MachineMetadataAllowlistedAnnotationKeys)
					return
				}
				want := []string{"nke.nvidia.com/profile", "cluster.x-k8s.io/custom"}
				if field == "machineMetadataAllowlistedLabelKeys" {
					require.Equal(t, want, cfg.MachineMetadataAllowlistedLabelKeys)
					cfg.MachineMetadataAllowlistedLabelKeys[0] = "mutated"
					require.Equal(t, want, file.MachineMetadataAllowlistedLabelKeys)
				} else {
					require.Equal(t, want, cfg.MachineMetadataAllowlistedAnnotationKeys)
					cfg.MachineMetadataAllowlistedAnnotationKeys[0] = "mutated"
					require.Equal(t, want, file.MachineMetadataAllowlistedAnnotationKeys)
				}
			})
		}
	}
}

func TestControlPlaneVIPOverrideConfiguration(t *testing.T) {
	t.Parallel()
	for _, value := range []string{"", "allowControlPlaneWithoutVIP: false\n", "allowControlPlaneWithoutVIP: true\n"} {
		t.Run(value, func(t *testing.T) {
			t.Parallel()
			file, err := controllerconfig.Load(writeConfig(t, minimalConfig+"\n"+value))
			require.NoError(t, err)
			var runtime config.Config
			file.ApplyTo(&runtime)
			require.Equal(t, strings.Contains(value, "true"), runtime.AllowControlPlaneWithoutVIP)
		})
	}
}

// apiAuthIssuer is one valid issuer, indented to sit under apiAuth.issuers.
const apiAuthIssuer = `
    - name: local-kubernetes
      issuer: "https://kubernetes.default.svc.cluster.local"
      jwks:
        uri: "https://kubernetes.default.svc/openid/v1/jwks"
      algorithms: [RS256]
      admit:
        serviceAccounts:
          - namespace: nke-clients
`

// apiAuth reuses auth/authn's issuer schema and rules, and adds an explicit
// switch: a section filled in but switched off is an error, never a silent off.
func TestValidateAPIAuth(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		apiAuth string
		wantOn  bool
		wantErr string
	}{
		{name: "absent is refused", wantErr: "apiAuth is required"},
		{name: "apiAuth: null is refused", apiAuth: "apiAuth: null\n", wantErr: "apiAuth is required"},
		{name: "off and empty is off", apiAuth: offAPIAuth},
		{
			name:    "on with a valid issuer",
			apiAuth: "apiAuth:\n  enabled: true\n  audiences: [\"https://nke.example.internal\"]\n  issuers:" + apiAuthIssuer,
			wantOn:  true,
		},
		{
			name:    "issuers while off are refused rather than ignored",
			apiAuth: "apiAuth:\n  enabled: false\n  audiences: []\n  issuers:" + apiAuthIssuer,
			wantErr: "apiAuth: audiences or issuers are set but enabled is false",
		},
		{
			name:    "audiences while off are refused too",
			apiAuth: "apiAuth:\n  enabled: false\n  audiences: [\"https://nke.example.internal\"]\n  issuers: []\n",
			wantErr: "apiAuth: audiences or issuers are set but enabled is false",
		},
		{
			name:    "on with no issuers is refused",
			apiAuth: "apiAuth:\n  enabled: true\n  audiences: [\"https://nke.example.internal\"]\n  issuers: []\n",
			wantErr: "apiAuth: issuers is required",
		},
		{
			name: "an issuer without admit is refused",
			apiAuth: "apiAuth:\n  enabled: true\n  audiences: [\"https://nke.example.internal\"]\n  issuers:\n" +
				"    - name: local-kubernetes\n" +
				"      issuer: \"https://kubernetes.default.svc.cluster.local\"\n" +
				"      jwks: {uri: \"https://kubernetes.default.svc/openid/v1/jwks\"}\n" +
				"      algorithms: [RS256]\n",
			wantErr: "apiAuth: issuers[0] (local-kubernetes): admit is required",
		},
		{
			name:    "apiVersion belonged to the retired auth.yaml, not this section",
			apiAuth: "apiAuth:\n  apiVersion: auth.nvke.nvidia.com/v1alpha1\n  enabled: true\n  audiences: [\"https://nke.example.internal\"]\n  issuers:" + apiAuthIssuer,
			wantErr: `unknown field "apiAuth.apiVersion"`,
		},
		{
			name: "a misspelled issuer key is refused, not dropped",
			apiAuth: "apiAuth:\n  enabled: true\n  audiences: [\"https://nke.example.internal\"]\n  issuers:\n" +
				"    - name: local-kubernetes\n" +
				"      issuer: \"https://kubernetes.default.svc.cluster.local\"\n" +
				"      jwks: {urii: \"https://kubernetes.default.svc/openid/v1/jwks\"}\n" +
				"      algorithms: [RS256]\n" +
				"      admit: {serviceAccounts: [{namespace: nke-clients}]}\n",
			wantErr: "urii",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg, err := controllerconfig.Load(writeConfig(t, minimalConfigWithoutAPIAuth+tt.apiAuth))
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			if !tt.wantOn {
				assert.Nil(t, cfg.APIAuth.AuthConfig(), "an off section yields no authn.Config")
				return
			}
			authCfg := cfg.APIAuth.AuthConfig()
			require.NotNil(t, authCfg)
			assert.Equal(t, []string{"https://nke.example.internal"}, authCfg.Audiences)
			require.Len(t, authCfg.Issuers, 1)
			assert.Equal(t, "local-kubernetes", authCfg.Issuers[0].Name)
		})
	}
}

// apiAuth refuses a null service account name.
func TestAPIAuthRefusesNullServiceAccountName(t *testing.T) {
	t.Parallel()

	const wantErr = `apiAuth: issuers[0] (local-kubernetes): admit: serviceAccounts[0]: name is null; ` +
		`remove the key to match any service account in namespace "nke-clients", or set a name`
	apiAuth := "apiAuth:\n  enabled: true\n  audiences: [\"https://nke.example.internal\"]\n  issuers:" +
		apiAuthIssuer + "            name:\n"
	_, err := controllerconfig.Load(writeConfig(t, minimalConfigWithoutAPIAuth+apiAuth))
	require.ErrorContains(t, err, wantErr)
}

// permissive lives under apiAuth and requires the section to be on. The old
// top-level key is refused with a pointer to the new one.
func TestAPIAuthPermissive(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		config         string
		wantPermissive bool
		wantErr        string
	}{
		{name: "absent is enforcing", config: offAPIAuth},
		{name: "set while off is refused", config: offAPIAuth + "  permissive: true\n", wantErr: "permissive is true but enabled is false"},
		{
			name:           "set while on",
			config:         "apiAuth:\n  enabled: true\n  permissive: true\n  audiences: [\"https://nke.example.internal\"]\n  issuers:" + apiAuthIssuer,
			wantPermissive: true,
		},
		{
			name:    "the top-level key names where it moved",
			config:  offAPIAuth + "permissiveMode: true\n",
			wantErr: "permissiveMode moved to apiAuth.permissive",
		},
		{
			name:    "even when false",
			config:  offAPIAuth + "permissiveMode: false\n",
			wantErr: "permissiveMode moved to apiAuth.permissive",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			file, err := controllerconfig.Load(writeConfig(t, minimalConfigWithoutAPIAuth+tt.config))
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			var cfg config.Config
			file.ApplyTo(&cfg)
			assert.Equal(t, tt.wantPermissive, cfg.PermissiveMode)
		})
	}
}

func TestLoadKubeVipASNs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		settings      string
		localASN      uint32
		staticPeerASN uint32
	}{
		{name: "omitted", localASN: 65100, staticPeerASN: 4294967000},
		{name: "empty", settings: "kubeVip: {}\n", localASN: 65100, staticPeerASN: 4294967000},
		{name: "null", settings: "kubeVip: null\n", localASN: 65100, staticPeerASN: 4294967000},
		{name: "local override", settings: "kubeVip:\n  localASN: 64512\n", localASN: 64512, staticPeerASN: 4294967000},
		{name: "peer override", settings: "kubeVip:\n  staticPeerASN: 4200000000\n", localASN: 65100, staticPeerASN: 4200000000},
		{
			name:          "both overrides",
			settings:      "kubeVip:\n  localASN: 64512\n  staticPeerASN: 4200000000\n",
			localASN:      64512,
			staticPeerASN: 4200000000,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			file, err := controllerconfig.Load(writeConfig(t, minimalConfig+tt.settings))
			require.NoError(t, err)
			var cfg config.Config
			file.ApplyTo(&cfg)
			require.Equal(t, tt.localASN, cfg.KubeVip.LocalASN)
			require.Equal(t, tt.staticPeerASN, cfg.KubeVip.StaticPeerASN)
		})
	}
}

func TestValidateKubeVipASNs(t *testing.T) {
	t.Parallel()

	for _, key := range []string{"localASN", "staticPeerASN"} {
		for _, value := range []string{"0", "-1", "4294967296", "1.5", "invalid", "true"} {
			t.Run(key+"/"+value, func(t *testing.T) {
				t.Parallel()
				_, err := controllerconfig.Load(writeConfig(t, minimalConfig+"kubeVip:\n  "+key+": "+value+"\n"))
				require.Error(t, err)
			})
		}
	}
}
