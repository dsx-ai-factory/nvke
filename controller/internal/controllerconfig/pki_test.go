// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controllerconfig_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/controller/internal/controllerconfig"
)

// exampleIssuerID is the shape of the ID Vault gives an issuer.
const exampleIssuerID = "0b9d2a4e-6c1f-4e8a-9d3b-7f2c5a1e8b40"

// exampleRootSHA384 is the shape of pki.rootCertSHA384: 96 hex characters.
const exampleRootSHA384 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// enabledPKI is a pki section that validates, without a CA bundle.
const enabledPKI = `pki:
  enabled: true
  vault:
    address: https://vault.example.com:8200
    namespace: nvke
    caBundle: ""
    jwtAuthMount: nvke-jwt
    pkiMount: nvke-pki
  rootIssuerID: ` + exampleIssuerID + `
  rootCertSHA384: ` + exampleRootSHA384 + `
  agentAudience: nvke:pki:agent
  caTTL: 43800h
  controllerLogin:
    role: nvke-controller
    audience: nvke:pki:controller
    exchangeURL: ""
`

// selfSignedPEM returns a throwaway CA certificate in PEM.
func selfSignedPEM(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "vault test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// withCABundle sets enabledPKI's caBundle to bundle, JSON-quoted so its newlines survive.
func withCABundle(t *testing.T, bundle string) string {
	t.Helper()
	quoted, err := json.Marshal(bundle)
	require.NoError(t, err)
	return strings.Replace(enabledPKI, `caBundle: ""`, "caBundle: "+string(quoted), 1)
}

func TestValidatePKI(t *testing.T) {
	t.Parallel()

	caPEM := selfSignedPEM(t)
	replace := func(old, replacement string) string {
		require.Contains(t, enabledPKI, old)
		return strings.Replace(enabledPKI, old, replacement, 1)
	}

	tests := []struct {
		name    string
		pki     string
		wantErr string
	}{
		{name: "absent is off", pki: ""},
		{name: "off requires nothing", pki: "pki:\n  enabled: false\n"},
		{name: "off keeps what is set", pki: replace("enabled: true", "enabled: false")},
		{name: "off with only the address and login", pki: "pki:\n  enabled: false\n  vault:\n    address: https://vault.example.com:8200\n  controllerLogin:\n    role: nvke-controller\n    audience: nvke:pki:controller\n"},
		{
			name:    "off still checks what is set",
			pki:     strings.Replace(replace("enabled: true", "enabled: false"), "namespace: nvke", "namespace: root", 1),
			wantErr: `pki: vault: namespace "root" is the root namespace`,
		},
		{
			name:    "off still checks the address",
			pki:     "pki:\n  enabled: false\n  vault:\n    address: http://vault.example.com\n",
			wantErr: "pki: vault: address must be https://host[:port]",
		},
		{name: "fully configured", pki: enabledPKI},
		{name: "a trailing slash on the address", pki: replace("address: https://vault.example.com:8200", "address: https://vault.example.com/")},
		{name: "a nested namespace", pki: replace("namespace: nvke", "namespace: ops/nvke")},
		{name: "an uppercase fingerprint", pki: replace(exampleRootSHA384, strings.ToUpper(exampleRootSHA384))},
		{name: "a CA bundle", pki: withCABundle(t, caPEM)},
		{name: "a CA bundle with two certificates and openssl subject lines", pki: withCABundle(t, "subject=CN = a\n"+caPEM+"subject=CN = b\n"+caPEM)},
		{name: "a mount below a path", pki: replace("pkiMount: nvke-pki", "pkiMount: ops/nvke-pki")},
		{name: "the shortest caTTL", pki: replace("caTTL: 43800h", "caTTL: 720h")},
		{name: "the longest caTTL", pki: replace("caTTL: 43800h", "caTTL: 87600h")},
		{name: "a custom agent audience", pki: replace("agentAudience: nvke:pki:agent", "agentAudience: site-a:pki:agent")},

		{name: "missing address", pki: replace("address: https://vault.example.com:8200", `address: ""`), wantErr: "pki: vault: address is required when enabled is true"},
		{name: "padded address", pki: replace("address: https://vault.example.com:8200", `address: " https://vault.example.com"`), wantErr: "has leading or trailing whitespace"},
		{name: "http address", pki: replace("address: https://vault.example.com:8200", "address: http://vault.example.com:8200"), wantErr: "address must be https://host[:port]"},
		{name: "address without a host", pki: replace("address: https://vault.example.com:8200", "address: https://:8200"), wantErr: "address must be https://host[:port]"},
		{name: "address with a path", pki: replace("address: https://vault.example.com:8200", "address: https://vault.example.com/v1"), wantErr: "address must be https://host[:port]"},
		{name: "address with a user", pki: replace("address: https://vault.example.com:8200", "address: https://ops@vault.example.com"), wantErr: "address must be https://host[:port]"},
		{name: "address with a query", pki: replace("address: https://vault.example.com:8200", "address: https://vault.example.com?x=1"), wantErr: "address must be https://host[:port]"},
		{name: "address with an empty query", pki: replace("address: https://vault.example.com:8200", "address: https://vault.example.com?"), wantErr: "address must be https://host[:port]"},
		{name: "address with a fragment", pki: replace("address: https://vault.example.com:8200", "address: https://vault.example.com#x"), wantErr: "address must be https://host[:port]"},

		{name: "missing namespace", pki: replace("namespace: nvke", `namespace: ""`), wantErr: "pki: vault: namespace is required when enabled is true"},
		{name: "the root namespace", pki: replace("namespace: nvke", "namespace: root"), wantErr: `namespace "root" is the root namespace`},
		{name: "the root namespace in slashes", pki: replace("namespace: nvke", "namespace: /root/"), wantErr: `namespace "/root/" is the root namespace`},
		{name: "only a slash", pki: replace("namespace: nvke", "namespace: /"), wantErr: `namespace "/" is the root namespace`},
		{name: "padded namespace", pki: replace("namespace: nvke", `namespace: "nvke "`), wantErr: `namespace "nvke " has leading or trailing whitespace`},

		{name: "a CA bundle without a certificate", pki: withCABundle(t, "not a certificate"), wantErr: "pki: vault: caBundle: holds no PEM certificate"},
		{name: "a CA bundle holding a key", pki: withCABundle(t, caPEM+"-----BEGIN EC PRIVATE KEY-----\nAAAA\n-----END EC PRIVATE KEY-----\n"), wantErr: "holds a EC PRIVATE KEY PEM block"},
		{name: "a CA bundle with a broken certificate", pki: withCABundle(t, "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"), wantErr: "certificate 1 does not parse"},

		{name: "missing jwtAuthMount", pki: replace("jwtAuthMount: nvke-jwt", `jwtAuthMount: ""`), wantErr: "pki: vault: jwtAuthMount is required when enabled is true"},
		{name: "jwtAuthMount with a dot segment", pki: replace("jwtAuthMount: nvke-jwt", "jwtAuthMount: ../sys"), wantErr: `jwtAuthMount "../sys" is not a valid Vault name`},
		{name: "jwtAuthMount with a double slash", pki: replace("jwtAuthMount: nvke-jwt", "jwtAuthMount: a//b"), wantErr: `jwtAuthMount "a//b" is not a valid Vault name`},
		{name: "missing pkiMount", pki: replace("pkiMount: nvke-pki", `pkiMount: ""`), wantErr: "pki: vault: pkiMount is required when enabled is true"},
		{name: "pkiMount with a trailing slash", pki: replace("pkiMount: nvke-pki", "pkiMount: nvke-pki/"), wantErr: `pkiMount "nvke-pki/" is not a valid Vault name`},

		{name: "missing rootIssuerID", pki: replace("rootIssuerID: "+exampleIssuerID, `rootIssuerID: ""`), wantErr: "pki: rootIssuerID is required when enabled is true"},
		{name: "the issuer's name instead of its ID", pki: replace("rootIssuerID: "+exampleIssuerID, "rootIssuerID: nvke-root"), wantErr: `rootIssuerID "nvke-root" must be the root issuer's ID, a UUID, not its name`},

		{name: "missing rootCertSHA384", pki: replace("rootCertSHA384: "+exampleRootSHA384, `rootCertSHA384: ""`), wantErr: "pki: rootCertSHA384 is required when enabled is true"},
		{name: "a SHA-256 fingerprint", pki: replace(exampleRootSHA384, exampleRootSHA384[:64]), wantErr: "rootCertSHA384 must be 96 hex characters"},
		{name: "a fingerprint with colons", pki: replace(exampleRootSHA384, `"`+strings.Repeat("01:", 47)+`01"`), wantErr: "rootCertSHA384 must be 96 hex characters"},
		{name: "a fingerprint that is not hex", pki: replace(exampleRootSHA384, strings.Repeat("z", 96)), wantErr: "rootCertSHA384 must be 96 hex characters"},

		{name: "missing agentAudience", pki: replace("agentAudience: nvke:pki:agent", `agentAudience: ""`), wantErr: "pki: agentAudience is required when enabled is true"},
		{name: "the controller's audience", pki: replace("agentAudience: nvke:pki:agent", "agentAudience: nvke-controller"), wantErr: `agentAudience "nvke-controller" is reserved`},
		{name: "the legacy controller audience", pki: replace("agentAudience: nvke:pki:agent", "agentAudience: nke-controller"), wantErr: `agentAudience "nke-controller" is reserved`},
		{name: "the controller's Vault audience", pki: replace("agentAudience: nvke:pki:agent", "agentAudience: nvke:pki:controller"), wantErr: `agentAudience "nvke:pki:controller" is reserved`},

		{name: "missing caTTL", pki: replace("  caTTL: 43800h\n", ""), wantErr: "pki: caTTL must be at least 720h0m0s and at most 87600h0m0s"},
		{name: "a negative caTTL", pki: replace("caTTL: 43800h", "caTTL: -1h"), wantErr: "pki: caTTL must be at least 720h0m0s"},
		{name: "a caTTL under 30 days", pki: replace("caTTL: 43800h", "caTTL: 719h"), wantErr: "got 719h0m0s"},
		{name: "off still checks a caTTL that is set", pki: "pki:\n  enabled: false\n  caTTL: 1h\n", wantErr: "got 1h0m0s"},
		{name: "a caTTL past the mount's maximum", pki: replace("caTTL: 43800h", "caTTL: 87601h"), wantErr: "got 87601h0m0s"},

		{name: "a role below a path", pki: replace("role: nvke-controller", "role: ops/nvke-controller")},
		{name: "missing controllerLogin", pki: replace("  controllerLogin:\n    role: nvke-controller\n    audience: nvke:pki:controller\n    exchangeURL: \"\"\n", ""), wantErr: "pki: controllerLogin: role is required while pki is enabled or a Vault address is set"},
		{name: "missing controller role", pki: replace("role: nvke-controller", `role: ""`), wantErr: "pki: controllerLogin: role is required while pki is enabled or a Vault address is set"},
		{name: "controller role with a dot segment", pki: replace("role: nvke-controller", "role: ../nvke-controller"), wantErr: `role "../nvke-controller" is not a valid Vault name`},
		{name: "controller role with a space", pki: replace("role: nvke-controller", `role: "nvke controller"`), wantErr: `role "nvke controller" is not a valid Vault name`},
		{name: "missing controller audience", pki: replace("audience: nvke:pki:controller", `audience: ""`), wantErr: "pki: controllerLogin: audience is required while pki is enabled or a Vault address is set"},
		{
			name:    "controller audience shared with the agents",
			pki:     replace("audience: nvke:pki:controller", "audience: nvke:pki:agent"),
			wantErr: `pki: controllerLogin: audience "nvke:pki:agent" must differ from agentAudience`,
		},
		{
			name:    "controller audience the controller's API accepts",
			pki:     replace("audience: nvke:pki:controller", "audience: nvke-controller"),
			wantErr: `pki: controllerLogin: audience "nvke-controller" is one the NVKE controller accepts on its own API`,
		},
		{name: "padded controller audience", pki: replace("audience: nvke:pki:controller", `audience: " nvke:pki:controller"`), wantErr: "has leading or trailing whitespace"},
		{name: "http exchange URL", pki: replace(`exchangeURL: ""`, "exchangeURL: http://identity.example.com/exchange"), wantErr: "exchangeURL must be an absolute https URL"},
		{name: "relative exchange URL", pki: replace(`exchangeURL: ""`, "exchangeURL: /exchange"), wantErr: "exchangeURL must be an absolute https URL"},
		{name: "exchange URL with a user", pki: replace(`exchangeURL: ""`, "exchangeURL: https://ops@identity.example.com/exchange"), wantErr: "exchangeURL must be an absolute https URL"},
		{name: "padded exchange URL", pki: replace(`exchangeURL: ""`, `exchangeURL: "https://identity.example.com "`), wantErr: `exchangeURL "https://identity.example.com " has leading or trailing whitespace`},
		{
			// The controller still logs in to delete the Vault access of clusters created while pki was on.
			name:    "off with a Vault address still requires controllerLogin",
			pki:     strings.Replace(replace("enabled: true", "enabled: false"), "role: nvke-controller", `role: ""`, 1),
			wantErr: "pki: controllerLogin: role is required while pki is enabled or a Vault address is set",
		},
		{
			name:    "off still checks a controllerLogin that is set",
			pki:     strings.Replace(replace("enabled: true", "enabled: false"), "role: nvke-controller", "role: ../nvke-controller", 1),
			wantErr: `role "../nvke-controller" is not a valid Vault name`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg, err := controllerconfig.Load(writeConfig(t, withSPIFFE(minimalConfig)+tt.pki))
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Nil(t, cfg)
		})
	}
}

func TestValidatePKIControllerLoginIssuer(t *testing.T) {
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
    cpNodeAgentSubjectTrustDomain: acme.region-1.cp-node-agent.p1
`
	exchanged := strings.Replace(enabledPKI, `exchangeURL: ""`, "exchangeURL: https://identity.example.com/v1/token/exchange", 1)

	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{name: "SPIRE tokens for the node agents and the controller", yaml: attestationConfig(true, "tpm") + enabledPKI},
		{name: "DSX Identity tokens for the node agents and the controller", yaml: attestationConfig(true, "tpm") + tlsJWT + exchanged},
		{name: "off without a Vault address ignores the controller's issuer", yaml: attestationConfig(true, "tpm") + tlsJWT + "pki:\n  enabled: false\n"},
		{
			// The controller still logs in to delete the Vault access of clusters created while pki was on.
			name:    "off with a Vault address still checks the controller's issuer",
			yaml:    attestationConfig(true, "tpm") + tlsJWT + strings.Replace(enabledPKI, "enabled: true", "enabled: false", 1),
			wantErr: "pki: controllerLogin: exchangeURL is required when nodeAgent.tlsJWT.enabled is true",
		},
		{
			name:    "TLS-JWT without the control-plane agents' trust domain",
			yaml:    attestationConfig(true, "tpm") + strings.Replace(tlsJWT, "    cpNodeAgentSubjectTrustDomain: acme.region-1.cp-node-agent.p1\n", "", 1) + exchanged,
			wantErr: "nodeAgent.tlsJWT.cpNodeAgentSubjectTrustDomain is required when pki is in use",
		},
		{
			name:    "an exchanged controller token and SPIRE node agent tokens",
			yaml:    attestationConfig(true, "tpm") + exchanged,
			wantErr: "pki: controllerLogin: exchangeURL is set, but nodeAgent.tlsJWT.enabled is false",
		},
		{
			name:    "a SPIRE controller token and DSX Identity node agent tokens",
			yaml:    attestationConfig(true, "tpm") + tlsJWT + enabledPKI,
			wantErr: "pki: controllerLogin: exchangeURL is required when nodeAgent.tlsJWT.enabled is true",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg, err := controllerconfig.Load(writeConfig(t, tt.yaml))
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Nil(t, cfg)
		})
	}
}

func TestReservedPKIAgentAudiences(t *testing.T) {
	t.Parallel()

	// The first two are the node agent's tlsjwt.ControllerAudience and LegacyControllerAudience, which it refuses to
	// send to Vault; the third is the controller's own Vault login audience.
	assert.Equal(t, []string{"nvke-controller", "nke-controller", "nvke:pki:controller"}, controllerconfig.ReservedPKIAgentAudiences())
}

// A token sent to Vault must not carry an audience the controller's API accepts, or it could be replayed there.
func TestValidatePKIAudiencesOutsideAPIAuth(t *testing.T) {
	t.Parallel()

	apiAuth := func(audiences, issuerAudiences string) string {
		return "apiAuth:\n  enabled: true\n  audiences: " + audiences + "\n  issuers:" + apiAuthIssuer + issuerAudiences
	}
	tests := []struct {
		name    string
		apiAuth string
		pki     string
		wantErr string
	}{
		{name: "distinct audiences", apiAuth: apiAuth(`["https://nke.example.internal"]`, ""), pki: enabledPKI},
		{
			name:    "controller audience the API accepts",
			apiAuth: apiAuth(`["https://nke.example.internal", "nvke:pki:controller"]`, ""),
			pki:     enabledPKI,
			wantErr: `pki: controllerLogin.audience "nvke:pki:controller" is an audience the controller's API accepts`,
		},
		{
			name:    "agent audience an issuer overrides the API to accept",
			apiAuth: apiAuth(`["https://nke.example.internal"]`, "      audiences: [\"nvke:pki:agent\"]\n"),
			pki:     enabledPKI,
			wantErr: `pki: agentAudience "nvke:pki:agent" is an audience the controller's API accepts`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := controllerconfig.Load(writeConfig(t, withSPIFFE(minimalConfigWithoutAPIAuth)+tt.apiAuth+tt.pki))
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

// withSPIFFE turns SPIFFE on in a document built from baseConfigWithoutAPIAuth; pki requires it.
func withSPIFFE(doc string) string {
	return strings.Replace(doc, "spire:\n  joinTokenTTL: 1h\n", "spire:\n  spiffeEnabled: true\n  joinTokenTTL: 1h\n", 1)
}

func TestValidatePKIRequiresSPIFFE(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		pki     string
		wantErr string
	}{
		{name: "pki on without SPIFFE", pki: enabledPKI, wantErr: "pki requires spire.spiffeEnabled"},
		{name: "pki off with a Vault address, without SPIFFE", pki: "pki:\n  enabled: false\n  vault:\n    address: https://vault.example.com:8200\n  controllerLogin:\n    role: nvke-controller\n    audience: nvke:pki:controller\n", wantErr: "pki requires spire.spiffeEnabled"},
		{name: "pki off and unset, without SPIFFE", pki: "pki:\n  enabled: false\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := controllerconfig.Load(writeConfig(t, minimalConfig+tt.pki))
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}
