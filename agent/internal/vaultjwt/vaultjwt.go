// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package vaultjwt obtains the JWT the agent presents to Vault's JWT auth mount, for the Vault audience, from the
// same identity sources the agent's controller authentication uses (internal/tlsjwt): a JWT-SVID straight from
// SPIRE, a JWT-SVID exchanged through DSX Identity, or a token from the DSX metadata service.
//
// Tokens are not cached: the agent fetches one each time it logs in to Vault, which is once per run of external
// PKI provisioning, or again when Vault's token has expired.
package vaultjwt

import (
	"context"
	"errors"
	"fmt"

	"github.com/dsx-ai-factory/nvke/agent/internal/tlsjwt"
)

// FetchFunc returns a JWT for audience.
type FetchFunc func(ctx context.Context, audience string) (string, error)

// MetadataFetcher is the part of tlsjwt.MetadataClient this package uses.
type MetadataFetcher interface {
	Fetch(ctx context.Context, audience string) (tlsjwt.Token, error)
}

// FromSPIRE returns the JWT-SVID SPIRE issues for the audience, as Vault's JWT auth would verify against SPIRE's
// JWKS.
func FromSPIRE(fetchSVID tlsjwt.FetchSVIDFunc) FetchFunc {
	return FetchFunc(fetchSVID)
}

// ThroughExchange returns the DSX identity token that exchanger issues for SPIRE's JWT-SVID. The exchange keeps
// the JWT-SVID's audience, so the token carries the Vault audience.
func ThroughExchange(fetchSVID tlsjwt.FetchSVIDFunc, exchanger tlsjwt.Exchanger) FetchFunc {
	return func(ctx context.Context, audience string) (string, error) {
		svid, err := fetchSVID(ctx, audience)
		if err != nil {
			return "", err
		}
		if svid == "" {
			return "", errors.New("workload api returned an empty jwt-svid")
		}
		token, err := exchanger.Exchange(ctx, svid)
		if err != nil {
			return "", fmt.Errorf("exchanging jwt-svid for a dsx identity token: %w", err)
		}
		return token.Value, nil
	}
}

// FromMetadata returns the DSX identity token the metadata service issues for the audience.
func FromMetadata(metadata MetadataFetcher) FetchFunc {
	return func(ctx context.Context, audience string) (string, error) {
		token, err := metadata.Fetch(ctx, audience)
		if err != nil {
			return "", fmt.Errorf("fetching dsx identity token from the metadata service: %w", err)
		}
		return token.Value, nil
	}
}

// CheckAudience refuses an audience Token would refuse: an empty one, or one of the controller's.
func CheckAudience(audience string) error {
	switch audience {
	case "":
		return errors.New("vault jwt audience is empty")
	case tlsjwt.ControllerAudience, tlsjwt.LegacyControllerAudience:
		return fmt.Errorf("vault jwt audience %q is the controller's", audience)
	}
	return nil
}

// Token returns fetch's JWT for audience, the Vault audience the agent's login role is bound to. It refuses the
// controller's audiences, so a token the controller would accept is never handed to Vault.
func Token(ctx context.Context, fetch FetchFunc, audience string) (string, error) {
	if err := CheckAudience(audience); err != nil {
		return "", err
	}
	token, err := fetch(ctx, audience)
	if err != nil {
		return "", fmt.Errorf("fetching jwt for vault audience %s: %w", audience, err)
	}
	if token == "" {
		return "", fmt.Errorf("empty jwt for vault audience %s", audience)
	}
	return token, nil
}
