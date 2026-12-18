// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kubeadmconfig

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
	corev1 "k8s.io/api/core/v1"
	apiserverv1 "k8s.io/apiserver/pkg/apis/apiserver/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/controllerconfig"
)

const (
	// OIDC username identity is the SPIRE JWT-SVID subject (the bare SPIFFE ID),
	// which is what rbac.yaml binds as kind:User with no prefix.
	oidcUsernameClaim  = "sub"
	oidcUsernamePrefix = ""

	operatorUsernameValidationMessage = "username uses a reserved prefix"
	operatorGroupsValidationMessage   = "groups use a reserved prefix"
)

type OIDCAuthenticationConfig = apiserverv1.AuthenticationConfiguration

type OIDCIssuer = apiserverv1.Issuer

type OIDCProvider = apiserverv1.JWTAuthenticator

type OIDCClaimMappings = apiserverv1.ClaimMappings

type OIDCPrefixedClaimOrExpression = apiserverv1.PrefixedClaimOrExpression

type OIDCClaimOrExpression = apiserverv1.ClaimOrExpression

type OIDCExtraMapping = apiserverv1.ExtraMapping

type OIDCClaimValidationRule = apiserverv1.ClaimValidationRule

type OIDCUserValidationRule = apiserverv1.UserValidationRule

// OperatorJWTPolicy carries platform-owned identity rules that are not part of
// an operator's provider configuration. ManagementJWTTrustDomain must be a
// bare SPIFFE trust domain. ReservedSubjects contains privileged identities
// reissued by a token exchange under subjects that the trust domain cannot
// predict.
type OperatorJWTPolicy struct {
	ManagementJWTTrustDomain string
	ReservedSubjects         []string
}

// BuildOIDCAuthenticationConfig expands the site OIDC config plus a resolved CA
// bundle into a single-provider auth config model. The username claim and prefix
// are constants; the empty prefix is emitted explicitly (Prefix: ptr("")) to mean
// "no prefix". It is shared by the greenfield bootstrap path and the brownfield
// enablement rollout so both render byte-identical AuthenticationConfiguration.
func BuildOIDCAuthenticationConfig(clusterName string, oidc config.NvkeOIDCAuth, caBundle []byte) (*OIDCAuthenticationConfig, error) {
	if clusterName == "" {
		return nil, fmt.Errorf("cluster name is required when OIDC auth is enabled")
	}
	if oidc.IssuerURL == "" {
		return nil, fmt.Errorf("OIDC issuer URL is required when OIDC auth is enabled")
	}

	usernamePrefix := oidcUsernamePrefix

	var discoveryURL *string
	if oidc.DiscoveryURL != "" {
		d := oidc.DiscoveryURL
		discoveryURL = &d
	}

	authConfig := &OIDCAuthenticationConfig{
		JWT: []OIDCProvider{
			{
				Issuer: OIDCIssuer{
					URL:          oidc.IssuerURL,
					DiscoveryURL: discoveryURL,
					Audiences:    []string{clusterName},
				},
				ClaimMappings: OIDCClaimMappings{
					Username: OIDCPrefixedClaimOrExpression{
						Claim:  oidcUsernameClaim,
						Prefix: &usernamePrefix,
					},
				},
			},
		},
	}
	if len(caBundle) != 0 {
		authConfig.JWT[0].Issuer.CertificateAuthority = string(caBundle)
	}
	return authConfig, nil
}

// BuildOperatorJWTAuthenticator maps one validated operator provider to the
// kube-apiserver authentication API. Its reserved-prefix rules run against the
// final username and groups after claim mapping. Policy can reserve a complete
// SPIFFE trust domain and exact subjects used by a token exchange.
func BuildOperatorJWTAuthenticator(
	provider controllerconfig.OIDCProvider,
	policy OperatorJWTPolicy,
) (apiserverv1.JWTAuthenticator, error) {
	usernamePrefix := provider.UsernamePrefix
	authenticator := apiserverv1.JWTAuthenticator{
		Issuer: apiserverv1.Issuer{
			URL:                  provider.IssuerURL,
			Audiences:            append([]string(nil), provider.Audiences...),
			CertificateAuthority: provider.CABundle,
			AudienceMatchPolicy:  apiserverv1.AudienceMatchPolicyMatchAny,
		},
		ClaimMappings: apiserverv1.ClaimMappings{
			Username: apiserverv1.PrefixedClaimOrExpression{
				Claim:  provider.UsernameClaim,
				Prefix: &usernamePrefix,
			},
		},
	}
	if provider.DiscoveryURL != "" {
		discoveryURL := provider.DiscoveryURL
		authenticator.Issuer.DiscoveryURL = &discoveryURL
	}

	if provider.GroupsClaim != "" {
		groupsPrefix := provider.GroupsPrefix
		authenticator.ClaimMappings.Groups = apiserverv1.PrefixedClaimOrExpression{
			Claim:  provider.GroupsClaim,
			Prefix: &groupsPrefix,
		}
	}

	requiredClaimNames := make([]string, 0, len(provider.RequiredClaims))
	for claim := range provider.RequiredClaims {
		requiredClaimNames = append(requiredClaimNames, claim)
	}
	sort.Strings(requiredClaimNames)

	if len(requiredClaimNames) > 0 {
		authenticator.ClaimValidationRules = make([]apiserverv1.ClaimValidationRule, 0, len(requiredClaimNames))
		for _, claim := range requiredClaimNames {
			authenticator.ClaimValidationRules = append(authenticator.ClaimValidationRules, apiserverv1.ClaimValidationRule{
				Claim:         claim,
				RequiredValue: provider.RequiredClaims[claim],
			})
		}
	}

	if err := injectReservedNamespaceValidation(&authenticator, policy); err != nil {
		return apiserverv1.JWTAuthenticator{}, err
	}

	return authenticator, nil
}

func injectReservedNamespaceValidation(authenticator *apiserverv1.JWTAuthenticator, policy OperatorJWTPolicy) error {
	reserved := controllerconfig.ReservedIdentityPrefixes()
	usernameChecks := make([]string, 0, len(reserved))
	groupChecks := make([]string, 0, len(reserved))
	for _, prefix := range reserved {
		quoted := strconv.Quote(prefix)
		usernameChecks = append(usernameChecks, fmt.Sprintf("!user.username.startsWith(%s)", quoted))
		groupChecks = append(groupChecks, fmt.Sprintf("!group.startsWith(%s)", quoted))
	}
	rules := []apiserverv1.UserValidationRule{
		{
			Expression: strings.Join(usernameChecks, " && "),
			Message:    operatorUsernameValidationMessage,
		},
		{
			Expression: fmt.Sprintf("user.groups.all(group, %s)", strings.Join(groupChecks, " && ")),
			Message:    operatorGroupsValidationMessage,
		},
	}

	if policy.ManagementJWTTrustDomain != "" {
		if err := validateManagementJWTTrustDomain(policy.ManagementJWTTrustDomain); err != nil {
			return err
		}

		reservedPrefix := strconv.Quote("spiffe://" + policy.ManagementJWTTrustDomain + "/")
		rules = append(rules,
			apiserverv1.UserValidationRule{
				Expression: fmt.Sprintf("!user.username.startsWith(%s)", reservedPrefix),
				Message:    operatorUsernameValidationMessage,
			},
			apiserverv1.UserValidationRule{
				Expression: fmt.Sprintf("user.groups.all(group, !group.startsWith(%s))", reservedPrefix),
				Message:    operatorGroupsValidationMessage,
			},
		)
	}

	for i, subject := range policy.ReservedSubjects {
		if strings.TrimSpace(subject) == "" {
			return fmt.Errorf("reserved subject at index %d must not be empty", i)
		}

		quoted := strconv.Quote(subject)
		rules = append(rules,
			apiserverv1.UserValidationRule{
				Expression: fmt.Sprintf("user.username != %s", quoted),
				Message:    operatorUsernameValidationMessage,
			},
			apiserverv1.UserValidationRule{
				Expression: fmt.Sprintf("user.groups.all(group, group != %s)", quoted),
				Message:    operatorGroupsValidationMessage,
			},
		)
	}

	authenticator.UserValidationRules = append(authenticator.UserValidationRules, rules...)
	return nil
}

func validateManagementJWTTrustDomain(value string) error {
	if value == "" {
		return fmt.Errorf("management JWT trust domain is required when management OIDC is enabled")
	}

	trustDomain, err := spiffeid.TrustDomainFromString(value)
	if err != nil {
		return fmt.Errorf("invalid management JWT trust domain %q: %w", value, err)
	}
	if trustDomain.Name() != value {
		return fmt.Errorf("management JWT trust domain %q must be a bare SPIFFE trust domain", value)
	}

	return nil
}

// ReadOIDCCABundle reads the issuer CA bundle (PEM) from the operator-managed
// Secret named by ref, using a controller-runtime client. It fails closed: an
// incomplete reference, a missing Secret, a missing key, or an empty value all
// return an error rather than yielding an empty bundle.
func ReadOIDCCABundle(ctx context.Context, c client.Client, ref config.OIDCCABundleSecretRef) ([]byte, error) {
	if ref.Namespace == "" || ref.Name == "" || ref.Key == "" {
		return nil, fmt.Errorf("OIDC CA bundle secret reference is incomplete (namespace=%q name=%q key=%q)", ref.Namespace, ref.Name, ref.Key)
	}
	if c == nil {
		return nil, fmt.Errorf("kubernetes client is required to read OIDC CA bundle secret")
	}

	secret := &corev1.Secret{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, secret); err != nil {
		return nil, fmt.Errorf("getting OIDC CA bundle secret %s/%s: %w", ref.Namespace, ref.Name, err)
	}
	raw, ok := secret.Data[ref.Key]
	if !ok {
		return nil, fmt.Errorf("OIDC CA bundle secret %s/%s missing key %q", ref.Namespace, ref.Name, ref.Key)
	}
	caBundle := bytes.TrimSpace(raw)
	if len(caBundle) == 0 {
		return nil, fmt.Errorf("OIDC CA bundle secret %s/%s key %q is empty", ref.Namespace, ref.Name, ref.Key)
	}
	return caBundle, nil
}
