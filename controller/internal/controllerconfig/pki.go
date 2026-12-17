// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controllerconfig

import (
	"crypto/sha512"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/dsx-ai-factory/nvke/agent/pkg/vault"
)

// PKIConfig is external PKI: each cluster's kubernetes, etcd and front-proxy CAs are intermediates signed by a root
// in the operator's Vault (or OpenBao), so every cluster chains to one root the operator already runs and
// audits, and each CA's private key stays on the node that generated it. The section is read only from
// nvke-controller-config and never reaches config.Config.
type PKIConfig struct {
	// Enabled lets clusters created while it is true ask for external PKI. Each such cluster pins the rest of this
	// section at creation (db.ClusterExternalPKI), so editing it later never moves an existing cluster to another
	// root. Turning it off stops new ones only: the controller still reaches Vault through this section to delete an
	// existing cluster's login role and policy at teardown, so keep it configured until those clusters are gone.
	Enabled bool           `json:"enabled"`
	Vault   PKIVaultConfig `json:"vault"`
	// RootIssuerID is the issuer each cluster signs with: its Vault policy grants sign-intermediate on this issuer
	// alone, and its agents request their CAs from it. It is an ID rather than the name nvke-root because a name can
	// be moved to another issuer, and the policy would follow it.
	RootIssuerID string `json:"rootIssuerID"`
	// RootCertSHA384 lets the agent refuse a signed CA that does not chain to this exact root, so a misconfigured or
	// compromised Vault cannot hand a cluster a CA from another root.
	RootCertSHA384 string `json:"rootCertSHA384"`
	// AgentAudience is the audience each cluster's Vault login role is bound to. The NVKE controller never accepts
	// it (ReservedPKIAgentAudiences), so a JWT an agent sends to Vault cannot be replayed against the controller.
	// setup-vault-pki.sh lets the controller bind roles only to nvke:pki:agent; change both together.
	AgentAudience string `json:"agentAudience"`
	// CATTL bounds how long a cluster runs before its CAs expire. It is at least MinPKICATTL, because a cluster's CAs
	// are not meant to be rotated more often than monthly, and at most MaxPKICATTL, because Vault would silently
	// shorten a longer one.
	CATTL metav1.Duration `json:"caTTL"`
	// ControllerLogin is the controller's own Vault login, apart from the agents', because it writes and deletes each
	// cluster's role and policy, which an agent's token cannot.
	ControllerLogin PKIControllerLoginConfig `json:"controllerLogin"`
}

// PKIControllerLoginConfig is how the NVKE controller logs in to the JWT auth mount: with a JWT-SVID from the SPIFFE
// workload API, exchanged at DSX Identity first when ExchangeURL is set.
type PKIControllerLoginConfig struct {
	// Role defaults to nvke-controller, which setup-vault-pki.sh binds to the controller's SPIFFE ID alone. Its policy
	// lets the controller manage only nvke-cluster-* roles and policies, and only roles for nvke:pki:agent tokens.
	// Settable for a Vault prepared some other way.
	Role string `json:"role"`
	// Audience is kept apart from AgentAudience, which may not take its value, so a node agent's token can never log
	// in as the controller. setup-vault-pki.sh binds Role to nvke:pki:controller; change both together.
	Audience string `json:"audience"`
	// ExchangeURL is set exactly when the node agents use TLS-JWT: the JWT auth mount trusts one issuer, so the
	// controller's token has to come from DSX Identity whenever the agents' tokens do. Empty logs in with the
	// JWT-SVID itself.
	ExchangeURL string `json:"exchangeURL"`
}

// PKIVaultConfig is how to reach Vault and the mounts NVKE uses there.
type PKIVaultConfig struct {
	// Address and CABundle are not pinned on a cluster: they say how to reach Vault, not what to trust, so an
	// operator can move Vault without recreating clusters.
	Address string `json:"address"`
	// Namespace is dedicated to NVKE, so the policy that lets the controller write login roles and ACL policies
	// reaches nothing else in the operator's Vault. That is why the root namespace is refused.
	Namespace string `json:"namespace"`
	// CABundle is for a Vault whose HTTPS certificate comes from a private CA; empty uses the system roots. It
	// secures only the connection to Vault and is not the PKI root.
	CABundle string `json:"caBundle"`
	// JWTAuthMount and PKIMount default to the mounts setup-vault-pki.sh creates. They are settable for a Vault
	// prepared some other way.
	JWTAuthMount string `json:"jwtAuthMount"`
	PKIMount     string `json:"pkiMount"`
}

const (
	// MinPKICATTL is 30 days. A cluster's CAs are not meant to be rotated more often than monthly, so a shorter
	// caTTL is a mistake that would take clusters down when their CAs expire.
	MinPKICATTL = 720 * time.Hour
	// MaxPKICATTL is the PKI mount's max_lease_ttl, which deploy/setup-vault-pki.sh sets. Vault caps a longer CA TTL
	// at it, so a cluster CA would quietly expire sooner than configured.
	MaxPKICATTL = 87600 * time.Hour

	// schemeHTTPS is the only scheme Vault and DSX Identity are reached over.
	schemeHTTPS = "https"
)

// vaultIssuerID matches the UUID Vault gives an issuer as its ID.
var vaultIssuerID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// controllerAPIAudiences are the audiences the NVKE controller accepts on its own API. No token sent to Vault may
// carry one, or anyone who can read it there could replay it against the controller.
func controllerAPIAudiences() []string {
	return []string{"nvke-controller", "nke-controller"}
}

// ReservedPKIAgentAudiences returns the audiences agentAudience must not be: the two the node agent refuses to send
// to Vault because the NVKE controller accepts them (agent/internal/vaultjwt.CheckAudience), and the audience
// setup-vault-pki.sh binds the controller's own Vault login role to.
func ReservedPKIAgentAudiences() []string {
	return append(controllerAPIAudiences(), "nvke:pki:controller")
}

// validate requires, when the section is on, everything an agent needs to reach Vault and check what it signs. When
// it is off, it still checks every setting that is set, because clusters created while it was on keep using them.
// It refuses padding rather than trimming it, so Validate stays read-only.
func (p *PKIConfig) validate() error {
	if err := p.Vault.validate(p.Enabled); err != nil {
		return fmt.Errorf("vault: %w", err)
	}
	if p.Enabled || p.RootIssuerID != "" {
		if err := requireSetting("rootIssuerID", p.RootIssuerID); err != nil {
			return err
		}
		if !vaultIssuerID.MatchString(p.RootIssuerID) {
			return fmt.Errorf("rootIssuerID %q must be the root issuer's ID, a UUID, not its name; "+
				"read it with vault read -field=issuer_id <pkiMount>/issuer/nvke-root", p.RootIssuerID)
		}
	}
	if p.Enabled || p.RootCertSHA384 != "" {
		if err := requireSetting("rootCertSHA384", p.RootCertSHA384); err != nil {
			return err
		}
		if sum, err := hex.DecodeString(p.RootCertSHA384); err != nil || len(sum) != sha512.Size384 {
			return fmt.Errorf("rootCertSHA384 must be %d hex characters, the SHA-384 of the root certificate's DER", 2*sha512.Size384)
		}
	}
	if p.Enabled || p.AgentAudience != "" {
		if err := requireSetting("agentAudience", p.AgentAudience); err != nil {
			return err
		}
		if slices.Contains(ReservedPKIAgentAudiences(), p.AgentAudience) {
			return fmt.Errorf("agentAudience %q is reserved for the NVKE controller", p.AgentAudience)
		}
	}
	if p.Enabled || p.CATTL.Duration != 0 {
		if p.CATTL.Duration < MinPKICATTL || p.CATTL.Duration > MaxPKICATTL {
			return fmt.Errorf("caTTL must be at least %s and at most %s, the PKI mount's max_lease_ttl, got %s", MinPKICATTL, MaxPKICATTL,
				p.CATTL.Duration)
		}
	}
	// The controller logs in whenever Vault is in use, including for the teardown of clusters created while pki was on.
	if err := p.ControllerLogin.validate(p.Enabled || p.Vault.Address != ""); err != nil {
		return fmt.Errorf("controllerLogin: %w", err)
	}
	if audience := p.ControllerLogin.Audience; audience != "" {
		if audience == p.AgentAudience {
			return fmt.Errorf("controllerLogin: audience %q must differ from agentAudience, so a node agent's token cannot "+
				"log in to Vault as the controller", audience)
		}
		if slices.Contains(controllerAPIAudiences(), audience) {
			return fmt.Errorf("controllerLogin: audience %q is one the NVKE controller accepts on its own API, so the token "+
				"it sends to Vault could be replayed against it", audience)
		}
	}
	return nil
}

// validateIssuer requires the controller's Vault token to come from the issuer the node agents' tokens come from,
// because the JWT auth mount trusts one issuer: DSX Identity's exchange when the node agents use TLS-JWT, and SPIRE
// otherwise. It applies while the controller may log in to Vault: pki is on, or a Vault address is still set for the
// clusters created while it was on.
func (l *PKIControllerLoginConfig) validateIssuer(vaultInUse, nodeAgentTLSJWT bool) error {
	if !vaultInUse {
		return nil
	}
	switch exchanged := l.ExchangeURL != ""; {
	case exchanged && !nodeAgentTLSJWT:
		return errors.New("exchangeURL is set, but nodeAgent.tlsJWT.enabled is false: the node agents would log in to Vault " +
			"with SPIRE JWT-SVIDs and the controller with a DSX Identity token, and the JWT auth mount trusts one issuer")
	case !exchanged && nodeAgentTLSJWT:
		return errors.New("exchangeURL is required when nodeAgent.tlsJWT.enabled is true: the node agents log in to Vault " +
			"with DSX Identity tokens, and the JWT auth mount trusts one issuer")
	}
	return nil
}

// validate requires, when required, a role Vault can name and an audience; otherwise it checks them only when set. An
// exchange URL is checked whenever it is set, and must be https.
func (l *PKIControllerLoginConfig) validate(required bool) error {
	for _, setting := range []struct{ field, value string }{{"role", l.Role}, {"audience", l.Audience}} {
		if required && strings.TrimSpace(setting.value) == "" {
			return fmt.Errorf("%s is required while pki is enabled or a Vault address is set", setting.field)
		}
	}
	if required || l.Role != "" {
		if err := requireVaultName("role", l.Role); err != nil {
			return err
		}
	}
	if required || l.Audience != "" {
		if err := requireSetting("audience", l.Audience); err != nil {
			return err
		}
	}
	if l.ExchangeURL == "" {
		return nil
	}
	if err := requireUnpadded("exchangeURL", l.ExchangeURL); err != nil {
		return err
	}
	u, err := url.Parse(l.ExchangeURL)
	if err != nil {
		return fmt.Errorf("exchangeURL %q is not a URL: %w", l.ExchangeURL, err)
	}
	if u.Scheme != schemeHTTPS || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return fmt.Errorf("exchangeURL must be an absolute https URL with no user or fragment, got %q", l.ExchangeURL)
	}
	return nil
}

// validate applies the node agent's rules for reaching Vault, and refuses the root namespace. Unless required, it
// checks only the settings that are set.
func (v *PKIVaultConfig) validate(required bool) error {
	if required || v.Address != "" {
		if err := requireSetting("address", v.Address); err != nil {
			return err
		}
		if err := validateVaultAddress(v.Address); err != nil {
			return err
		}
	}
	if required || v.Namespace != "" {
		if err := requireSetting("namespace", v.Namespace); err != nil {
			return err
		}
		// Vault drops slashes and spaces around a namespace path and reads "root" as the root namespace, which
		// setup-vault-pki.sh refuses for the same reason.
		if ns := strings.Map(dropSlashAndSpace, v.Namespace); ns == "" || ns == "root" {
			return fmt.Errorf("namespace %q is the root namespace; name the namespace dedicated to NVKE", v.Namespace)
		}
	}
	if v.CABundle != "" {
		if err := validateCABundle(v.CABundle); err != nil {
			return fmt.Errorf("caBundle: %w", err)
		}
	}
	if required || v.JWTAuthMount != "" {
		if err := requireVaultName("jwtAuthMount", v.JWTAuthMount); err != nil {
			return err
		}
	}
	if required || v.PKIMount != "" {
		return requireVaultName("pkiMount", v.PKIMount)
	}
	return nil
}

// dropSlashAndSpace is a strings.Map function that removes slashes and whitespace.
func dropSlashAndSpace(r rune) rune {
	if r == '/' || unicode.IsSpace(r) {
		return -1
	}
	return r
}

// validateVaultAddress requires https://host[:port], as the node agent's Vault client does: no user, path, query or
// fragment.
func validateVaultAddress(address string) error {
	u, err := url.Parse(address)
	if err != nil {
		return fmt.Errorf("address %q is not a URL: %w", address, err)
	}
	if u.Scheme != schemeHTTPS || u.Hostname() == "" || u.Opaque != "" || u.User != nil || (u.Path != "" && u.Path != "/") ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return fmt.Errorf("address must be https://host[:port], with no user, path, query or fragment, got %q", address)
	}
	return nil
}

// validateCABundle requires at least one PEM certificate, and every PEM block to be a certificate that parses. Text
// around the blocks, such as the subject lines openssl writes, is ignored.
func validateCABundle(bundle string) error {
	rest := []byte(bundle)
	certs := 0
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			return fmt.Errorf("holds a %s PEM block; only CERTIFICATE blocks belong in a CA bundle", block.Type)
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return fmt.Errorf("certificate %d does not parse: %w", certs+1, err)
		}
		certs++
	}
	if certs == 0 {
		return errors.New("holds no PEM certificate")
	}
	return nil
}

// requireVaultName requires a name the Vault client accepts, the same client the node agents use.
func requireVaultName(field, value string) error {
	if err := requireSetting(field, value); err != nil {
		return err
	}
	if vault.CheckNames(value) != nil {
		return fmt.Errorf("%s %q is not a valid Vault name: letters, digits, '.', '_' and '-' in segments separated by single slashes", field, value)
	}
	return nil
}

// requireSetting requires a value that is set and has no leading or trailing whitespace. It is called only for a
// setting that is required or set, so a value of only whitespace reads as missing.
func requireSetting(field, value string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("%s is required when enabled is true", field)
	}
	return requireUnpadded(field, value)
}
