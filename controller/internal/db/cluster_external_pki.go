// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package db

import (
	"errors"
	"strings"

	"github.com/google/uuid"

	"github.com/dsx-ai-factory/nvke/controller/internal/controllerconfig"
)

// ClusterVaultNamePrefix begins the name of each cluster's Vault login role and ACL policy. It is the prefix
// deploy/setup-vault-pki.sh's nvke-controller-manage policy lets the controller write.
const (
	ClusterVaultNamePrefix = "nvke-cluster-"
)

// ClusterExternalPKI is what a cluster's external PKI was created with: what decides which root its CAs chain to,
// and the Vault names that root's signatures are reached through. A cluster keeps it for life, so changing pki in
// nvke-controller-config never moves an existing cluster to another root.
//
// The Vault address and CA bundle are not pinned: they say how to reach Vault, not what to trust, and an operator
// may move them. The database owns this shape rather than storing controllerconfig.PKIConfig, so a stored value
// stays readable when the configuration file's schema changes.
type ClusterExternalPKI struct {
	VaultNamespace string `json:"vaultNamespace"`
	JWTAuthMount   string `json:"jwtAuthMount"`
	PKIMount       string `json:"pkiMount"`
	RootIssuerID   string `json:"rootIssuerID"`
	// RootCertSHA384 is lowercase hex.
	RootCertSHA384 string `json:"rootCertSHA384"`
	AgentAudience  string `json:"agentAudience"`
	CATTLSeconds   int64  `json:"caTTLSeconds"`
	// VaultRole is the cluster's login role on JWTAuthMount.
	VaultRole string `json:"vaultRole"`
	// VaultPolicy is the ACL policy VaultRole grants.
	VaultPolicy string `json:"vaultPolicy"`
}

// NewClusterExternalPKI returns the value to pin on the cluster clusterID when it is created under pki, or nil when
// pki is off. pki must already have passed controllerconfig validation, which Load applies. Nothing calls it yet:
// the API option that asks for external PKI comes in a later change of
// https://github.com/dsx-ai-factory/nvke/issues/2566.
func NewClusterExternalPKI(pki controllerconfig.PKIConfig, clusterID uuid.UUID) (*ClusterExternalPKI, error) {
	if !pki.Enabled {
		return nil, nil //nolint:nilnil // off is not an error, and there is nothing to pin.
	}
	if clusterID == uuid.Nil {
		return nil, errors.New("external PKI needs the cluster's ID, which is unset")
	}
	name := ClusterVaultNamePrefix + clusterID.String()
	return &ClusterExternalPKI{
		VaultNamespace: pki.Vault.Namespace,
		JWTAuthMount:   pki.Vault.JWTAuthMount,
		PKIMount:       pki.Vault.PKIMount,
		RootIssuerID:   pki.RootIssuerID,
		RootCertSHA384: strings.ToLower(pki.RootCertSHA384),
		AgentAudience:  pki.AgentAudience,
		CATTLSeconds:   int64(pki.CATTL.Seconds()),
		VaultRole:      name,
		VaultPolicy:    name,
	}, nil
}
