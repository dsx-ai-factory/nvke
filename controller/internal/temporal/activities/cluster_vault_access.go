// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package activities

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.temporal.io/sdk/temporal"

	"github.com/dsx-ai-factory/nvke/agent/pkg/dsxidentity"
	"github.com/dsx-ai-factory/nvke/agent/pkg/vault"

	"github.com/dsx-ai-factory/nvke/controller/internal/controllerconfig"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/spiffe"
)

const (
	// ClusterVaultTokenTTL is the lifetime, and the maximum lifetime, of the Vault token a cluster's role gives an
	// agent. It is the only value deploy/setup-vault-pki.sh lets the controller write.
	ClusterVaultTokenTTL = 5 * time.Minute

	// vaultRequestTimeout bounds each request to Vault.
	vaultRequestTimeout = 30 * time.Second

	// dsxIdentityExchangeTimeout bounds the exchange of the controller's JWT-SVID at DSX Identity.
	dsxIdentityExchangeTimeout = 10 * time.Second

	// errTypeClusterVaultAccess is the Temporal error type of a cluster Vault access failure a retry cannot fix.
	errTypeClusterVaultAccess = "ClusterVaultAccess"
)

// jwtSVIDFetcher returns a JWT-SVID for an audience from the SPIFFE workload API.
type jwtSVIDFetcher func(ctx context.Context, audience string) (string, error)

// dsxExchangerFactory returns a client for a DSX Identity token-exchange URL.
type dsxExchangerFactory func(exchangeURL string) (dsxidentity.Exchanger, error)

// EnsureClusterVaultAccessInput names the cluster whose Vault role and policy to write.
type EnsureClusterVaultAccessInput struct {
	ClusterID                           uuid.UUID
	ClusterProvisioningConditionMessage string
}

// EnsureClusterVaultAccess writes the Vault ACL policy and then the JWT login role that let the control-plane node
// agents of an external-PKI cluster have its CAs signed by the root. The controller cannot read either back, so
// both are written whole on every run, which makes a rerun safe. A cluster without external PKI needs neither.
func (a *Activities) EnsureClusterVaultAccess(ctx context.Context, input EnsureClusterVaultAccessInput) error {
	wrapper := ActivityStatusConditionUpdateWrapper[struct{}]{
		Message:         input.ClusterProvisioningConditionMessage,
		UpdateCondition: a.clusterProvisioningConditionMessageUpdater(input.ClusterID),
		RenderError:     messageForTemporalError,
		ActivityBody: func() (struct{}, error) {
			return struct{}{}, a.ensureClusterVaultAccess(ctx, input.ClusterID)
		},
	}
	_, err := wrapper.Run(ctx)
	return err
}

// DeleteClusterVaultAccessInput names the cluster whose Vault role and policy to delete.
type DeleteClusterVaultAccessInput struct {
	ClusterID                       uuid.UUID
	ClusterDeletingConditionMessage string
}

// DeleteClusterVaultAccess deletes an external-PKI cluster's Vault login role and then its ACL policy, so no agent
// can log in to a role whose policy is gone. What is already gone counts as deleted. A cluster without external PKI
// has neither.
func (a *Activities) DeleteClusterVaultAccess(ctx context.Context, input DeleteClusterVaultAccessInput) error {
	wrapper := ActivityStatusConditionUpdateWrapper[struct{}]{
		Message:         input.ClusterDeletingConditionMessage,
		UpdateCondition: a.clusterDeletingConditionMessageUpdater(input.ClusterID),
		RenderError:     messageForTemporalError,
		ActivityBody: func() (struct{}, error) {
			return struct{}{}, a.deleteClusterVaultAccess(ctx, input.ClusterID)
		},
	}
	_, err := wrapper.Run(ctx)
	return err
}

func (a *Activities) ensureClusterVaultAccess(ctx context.Context, clusterID uuid.UUID) error {
	cluster, err := a.db.GetCluster(ctx, clusterID)
	if err != nil {
		return fmt.Errorf("getting cluster %s: %w", clusterID, err)
	}
	ext := cluster.ExternalPKI
	if ext == nil {
		return nil
	}
	if err := a.checkClusterVaultAccess(cluster.ID, ext); err != nil {
		return clusterVaultPrecondition(err)
	}
	if ext.CATTLSeconds <= 0 {
		return clusterVaultPrecondition(fmt.Errorf("cluster %s has non-positive CA TTL %ds pinned", cluster.ID, ext.CATTLSeconds))
	}
	tlsJWT := a.cfg.NodeAgent.TLSJWT
	subject, err := spiffe.ClusterScopedNodeAgentSubjectGlob(a.trustDomain, tlsJWT.CPNodeAgentSubjectTrustDomain, cluster.ID, tlsJWT.Enabled)
	if err != nil {
		return clusterVaultPrecondition(fmt.Errorf("binding the Vault role of cluster %s: %w", cluster.ID, err))
	}

	client, token, err := a.loginToClusterVault(ctx, ext)
	if err != nil {
		return err
	}
	// The policy goes first, so the role never grants a policy that does not exist yet.
	if err := client.WritePolicy(ctx, token, ext.VaultPolicy, ClusterVaultPolicy(cluster.ID, ext)); err != nil {
		return classifyVaultError(err)
	}
	if err := client.WriteJWTRole(ctx, token, ext.JWTAuthMount, ext.VaultRole, ClusterVaultRole(ext, subject)); err != nil {
		return classifyVaultError(err)
	}
	return nil
}

func (a *Activities) deleteClusterVaultAccess(ctx context.Context, clusterID uuid.UUID) error {
	cluster, err := a.db.GetCluster(ctx, clusterID)
	if err != nil {
		return fmt.Errorf("getting cluster %s: %w", clusterID, err)
	}
	ext := cluster.ExternalPKI
	if ext == nil {
		return nil
	}
	if err := a.checkClusterVaultAccess(cluster.ID, ext); err != nil {
		return clusterVaultPrecondition(err)
	}

	client, token, err := a.loginToClusterVault(ctx, ext)
	if err != nil {
		return err
	}
	if err := client.DeleteJWTRole(ctx, token, ext.JWTAuthMount, ext.VaultRole); err != nil {
		return classifyVaultError(err)
	}
	if err := client.DeletePolicy(ctx, token, ext.VaultPolicy); err != nil {
		return classifyVaultError(err)
	}
	return nil
}

// ClusterVaultPolicy lets an agent sign only its cluster's three CA names, with the pinned signing parameters.
// The names have passed vault.CheckNames and clusterID is a UUID, so none can escape an HCL string.
func ClusterVaultPolicy(clusterID uuid.UUID, ext *db.ClusterExternalPKI) string {
	return fmt.Sprintf(`path "%s/issuer/%s/sign-intermediate" {
  capabilities = ["update"]
  required_parameters = ["csr", "common_name", "ttl", "format", "max_path_length", "use_csr_values"]
  allowed_parameters = {
    "csr" = []
    "common_name" = ["%s", "%s", "%s"]
    "ttl" = ["%ds"]
    "format" = ["pem"]
    "max_path_length" = ["0"]
    "use_csr_values" = [false]
  }
}
`, ext.PKIMount, ext.RootIssuerID,
		externalPKICommonName(clusterID, "kubernetes"), externalPKICommonName(clusterID, "etcd"),
		externalPKICommonName(clusterID, "front-proxy"), ext.CATTLSeconds)
}

// ClusterVaultRole is the JWT login role of an external-PKI cluster: a JWT for the agent audience whose subject
// matches subjectGlob gets a short-lived token holding the cluster's policy alone.
func ClusterVaultRole(ext *db.ClusterExternalPKI, subjectGlob string) vault.JWTRole {
	return vault.JWTRole{
		SubjectGlob: subjectGlob,
		Audience:    ext.AgentAudience,
		Policy:      ext.VaultPolicy,
		TokenTTL:    ClusterVaultTokenTTL,
	}
}

// checkClusterVaultAccess refuses what no retry can fix: no Vault address in the configuration, and pinned names that
// Vault would refuse or that are not the cluster's own. It does not look at pki.enabled, which only decides whether
// new clusters may ask for external PKI: a cluster created while it was on is served whatever it says now.
func (a *Activities) checkClusterVaultAccess(clusterID uuid.UUID, ext *db.ClusterExternalPKI) error {
	if a.pki.Vault.Address == "" {
		return fmt.Errorf("cluster %s uses external PKI, but pki.vault.address is empty in nvke-controller-config, so the "+
			"controller has no Vault to reach; set it to the Vault that holds role %s", clusterID, ext.VaultRole)
	}
	if ext.VaultNamespace == "" {
		return fmt.Errorf("cluster %s has no Vault namespace pinned", clusterID)
	}
	if err := vault.CheckNames(ext.JWTAuthMount, ext.PKIMount, ext.RootIssuerID, ext.VaultRole, ext.VaultPolicy, a.pki.ControllerLogin.Role); err != nil {
		return fmt.Errorf("cluster %s: %w", clusterID, err)
	}
	own := db.ClusterVaultNamePrefix + clusterID.String()
	if ext.VaultRole != own || ext.VaultPolicy != own {
		return fmt.Errorf("cluster %s has Vault role %q and policy %q pinned, want both %q", clusterID, ext.VaultRole, ext.VaultPolicy, own)
	}
	return nil
}

// loginToClusterVault logs the controller in to the Vault namespace the cluster was pinned to and returns a client
// for that namespace with the token.
func (a *Activities) loginToClusterVault(ctx context.Context, ext *db.ClusterExternalPKI) (*vault.Client, string, error) {
	client, err := vault.New(vault.Config{
		Address:   a.pki.Vault.Address,
		Namespace: ext.VaultNamespace,
		CAPEM:     []byte(a.pki.Vault.CABundle),
		Timeout:   vaultRequestTimeout,
	})
	if err != nil {
		return nil, "", clusterVaultPrecondition(fmt.Errorf("creating the vault client: %w", err))
	}
	jwt, err := a.controllerVaultJWT(ctx)
	if err != nil {
		// The workload API and DSX Identity can both recover, so this is retried.
		return nil, "", err
	}
	token, err := client.Login(ctx, ext.JWTAuthMount, a.pki.ControllerLogin.Role, jwt)
	if err != nil {
		return nil, "", classifyVaultError(err)
	}
	return client, token, nil
}

// controllerVaultJWT returns the JWT the controller logs in to Vault with: a JWT-SVID for the configured audience,
// exchanged at DSX Identity first when an exchange URL is configured.
func (a *Activities) controllerVaultJWT(ctx context.Context) (string, error) {
	login := a.pki.ControllerLogin
	svid, err := a.fetchJWTSVID(ctx, login.Audience)
	if err != nil {
		return "", fmt.Errorf("fetching the controller's vault login jwt-svid: %w", err)
	}
	if login.ExchangeURL == "" {
		return svid, nil
	}
	exchanger, err := a.newDSXExchanger(login.ExchangeURL)
	if err != nil {
		return "", clusterVaultPrecondition(fmt.Errorf("creating the dsx identity exchange client: %w", err))
	}
	token, err := exchanger.Exchange(ctx, svid)
	if err != nil {
		return "", fmt.Errorf("exchanging the controller's vault login jwt-svid at dsx identity: %w", err)
	}
	if token.Value == "" {
		return "", errors.New("dsx identity exchange returned an empty token")
	}
	return token.Value, nil
}

// classifyVaultError makes a Vault refusal that a retry cannot change, such as a denied write, non-retryable, and
// leaves the rest, such as a sealed Vault or a lost connection, to the activity's retry policy.
func classifyVaultError(err error) error {
	var vaultErr *vault.Error
	if errors.As(err, &vaultErr) && !vaultErr.Retryable() {
		return temporal.NewNonRetryableApplicationError(err.Error(), errTypeClusterVaultAccess, err)
	}
	return err
}

// clusterVaultPrecondition makes err non-retryable: it says what must be reconfigured first.
func clusterVaultPrecondition(err error) error {
	return temporal.NewNonRetryableApplicationError(err.Error(), errTypeClusterVaultAccess, err)
}

// defaultJWTSVIDFetcher fetches JWT-SVIDs from the workload API at socket.
func defaultJWTSVIDFetcher(socket string) jwtSVIDFetcher {
	return func(ctx context.Context, audience string) (string, error) {
		return spiffe.FetchJWTSVID(ctx, socket, audience)
	}
}

// defaultDSXExchanger returns a DSX Identity exchange client that trusts the system roots.
func defaultDSXExchanger(exchangeURL string) (dsxidentity.Exchanger, error) {
	return dsxidentity.NewExchangeClient(exchangeURL, "", dsxIdentityExchangeTimeout)
}

// Option configures Activities beyond what NewActivities takes. It is a function, not a method, because the worker
// registers every exported method of Activities as an activity.
type Option func(*Activities)

// WithPKI gives the activities the external-PKI configuration, which says how to reach Vault and log in to it.
func WithPKI(pki controllerconfig.PKIConfig) Option {
	return func(a *Activities) {
		a.pki = pki
	}
}

// WithJWTSVIDFetcher replaces the SPIFFE workload API as the source of the JWT-SVID the controller logs in to Vault
// with, for a caller that has no workload API, such as a test.
func WithJWTSVIDFetcher(fetch func(ctx context.Context, audience string) (string, error)) Option {
	return func(a *Activities) {
		a.fetchJWTSVID = fetch
	}
}
