// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package v1

// ClusterAuthentication models the JWT configuration.
// It is a deliberate subset of Kubernetes AuthenticationConfiguration, not an
// arbitrary configuration passthrough. Issuer trust and reachability are checked
// when configuring the workload cluster.
type ClusterAuthentication struct {
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=60
	// +kubebuilder:validation:XValidation:rule="self.all(x, self.filter(y, y.issuer.url == x.issuer.url).size() == 1)",message="issuer URLs must be unique"
	JWT []JWTAuthenticator `json:"jwt,omitempty"`
}

// JWTAuthenticator maps a trusted issuer's claims to Kubernetes identities.
type JWTAuthenticator struct {
	// Issuer identifies the trusted token issuer.
	Issuer JWTIssuer `json:"issuer"`
	// Claim mappings select the token claims used as the user name and groups.
	ClaimMappings JWTClaimMappings `json:"claimMappings"`
	// Claim validation rules require token claims to equal configured values.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	ClaimValidationRules []ClaimValidationRule `json:"claimValidationRules,omitempty"`
}

// JWTIssuer identifies an HTTPS issuer and the audiences accepted from it.
type JWTIssuer struct {
	// URL is the issuer's HTTPS URL, matching the token's iss claim.
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^https://[^/?#]+[^#]*$`
	URL string `json:"url"`
	// Audiences are the token audiences accepted from this issuer.
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	Audiences []Audience `json:"audiences"`
}

// Audience is a nonempty JWT audience identifier.
// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=256
type Audience string

// JWTClaimMappings maps the token's username and optional groups claims.
type JWTClaimMappings struct {
	// Username selects the claim used as the user name.
	Username ClaimMapping `json:"username"`
	// Groups selects the claim used for group membership.
	// +optional
	Groups *ClaimMapping `json:"groups,omitempty"`
}

// ClaimMapping selects a claim and optionally specifies its identity prefix.
// An empty prefix is meaningful and must remain distinct from an omitted prefix.
type ClaimMapping struct {
	// Claim is the name of the token claim.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Claim string `json:"claim"`
	// Prefix is prepended to the claim value to form the identity.
	// An empty prefix is allowed and is different from an omitted one.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	Prefix *string `json:"prefix,omitempty"`
}

// ClaimValidationRule requires a claim to equal a configured string.
type ClaimValidationRule struct {
	// Claim is the name of the token claim to check.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Claim string `json:"claim"`
	// Required value is the exact value the claim must have.
	// +kubebuilder:validation:MaxLength=256
	RequiredValue string `json:"requiredValue"`
}
