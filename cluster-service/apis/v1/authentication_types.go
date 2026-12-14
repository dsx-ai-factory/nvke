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

// JWT authenticator maps a trusted issuer's claims to Kubernetes identities.
type JWTAuthenticator struct {
	// Issuer provides the configuration for the external provider whose tokens are trusted.
	Issuer JWTIssuer `json:"issuer"`
	// Claim mappings configure how claims in the token map to the user's username and groups attributes.
	ClaimMappings JWTClaimMappings `json:"claimMappings"`
	// Claim validation rules validate the claims in the presented JWT. Each rule requires a claim to have a given value.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	ClaimValidationRules []ClaimValidationRule `json:"claimValidationRules,omitempty"`
}

// JWTIssuer identifies an HTTPS issuer and the audiences accepted from it.
type JWTIssuer struct {
	// URL points to the issuer URL in a format https://url or https://url/path.
	// It must match the "iss" claim in the presented JWT.
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^https://[^/?#]+[^#]*$`
	URL string `json:"url"`
	// Audiences is the set of acceptable audiences the JWT must be issued to.
	// At least one of the entries must match the "aud" claim in presented JWTs.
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
	// Username configures the username attribute. The claim's value must be a singular string.
	Username ClaimMapping `json:"username"`
	// Groups selects the token claim whose value lists the groups the user belongs to in the cluster.
	// The claim's value must be a string or string array claim.
	// +optional
	Groups *ClaimMapping `json:"groups,omitempty"`
}

// ClaimMapping selects a claim and optionally specifies its identity prefix.
// An empty prefix is meaningful and must remain distinct from an omitted prefix.
type ClaimMapping struct {
	// Claim is the JWT claim to use.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Claim string `json:"claim"`
	// Prefix is prepended to the claim's value to prevent clashes with existing names.
	// An empty prefix is allowed and is different from an omitted one.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	Prefix *string `json:"prefix,omitempty"`
}

// Claim validation rule requires a claim to equal a configured string.
type ClaimValidationRule struct {
	// Claim is the name of a required claim.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Claim string `json:"claim"`
	// Required value is the value of a required claim. Only string claim values are supported.
	// +kubebuilder:validation:MaxLength=256
	RequiredValue string `json:"requiredValue"`
}
