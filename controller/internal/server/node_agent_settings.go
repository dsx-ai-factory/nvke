// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"errors"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/controller/internal/constants"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

var ErrNodeAgentAuthenticationNotExclusive = errors.New("node-agent tlsJWT authentication takes at most one of tokenExchange or metadataService")

// validateNodeAgentAuthentication runs before conversion, so the converter
// can pick a source without validating.
func validateNodeAgentAuthentication(authentication *api.NodeAgentAuthentication) error {
	if authentication == nil || authentication.TLSJWT == nil {
		return nil
	}
	if authentication.TLSJWT.TokenExchange != nil && authentication.TLSJWT.MetadataService != nil {
		return ErrNodeAgentAuthenticationNotExclusive
	}
	return nil
}

// nodeAgentAuthenticationEquivalent compares blocks by what they resolve to,
// so resending the default does not read as a change.
func nodeAgentAuthenticationEquivalent(a, b *db.NodeAgentAuthentication) bool {
	left, right := &db.NodeAgentSettings{Authentication: a}, &db.NodeAgentSettings{Authentication: b}
	return left.TokenSource().Effective() == right.TokenSource().Effective() &&
		left.MetadataServiceBaseURL() == right.MetadataServiceBaseURL()
}

func dbNodeAgentSettingsFromAPI(settings *api.NodeAgentSettings) *db.NodeAgentSettings {
	if settings == nil {
		return nil
	}
	authentication := dbNodeAgentAuthenticationFromAPI(settings.Authentication)
	if authentication == nil {
		return nil
	}
	return &db.NodeAgentSettings{Authentication: authentication}
}

func apiNodeAgentSettingsFromDB(settings *db.NodeAgentSettings) *api.NodeAgentSettings {
	if settings == nil {
		return nil
	}
	authentication := apiNodeAgentAuthenticationFromDB(settings.Authentication)
	if authentication == nil {
		return nil
	}
	return &api.NodeAgentSettings{Authentication: authentication}
}

// dbNodeAgentAuthenticationFromAPI resolves what the caller left out, so the
// node is pinned to the address it was created against.
func dbNodeAgentAuthenticationFromAPI(authentication *api.NodeAgentAuthentication) *db.NodeAgentAuthentication {
	if authentication == nil || authentication.TLSJWT == nil {
		return nil
	}
	switch {
	case authentication.TLSJWT.MetadataService != nil:
		baseURL := constants.DSXMetadataServiceURL
		if url := authentication.TLSJWT.MetadataService.BaseURL; url != nil && *url != "" {
			baseURL = *url
		}
		return db.NewNodeAgentSettings(db.NodeAgentTokenSourceMetadataService, baseURL).Authentication
	case authentication.TLSJWT.TokenExchange != nil:
		return db.NewNodeAgentSettings(db.NodeAgentTokenSourceTokenExchange, "").Authentication
	default:
		return nil
	}
}

func apiNodeAgentAuthenticationFromDB(authentication *db.NodeAgentAuthentication) *api.NodeAgentAuthentication {
	if authentication == nil || authentication.TLSJWT == nil {
		return nil
	}
	out := &api.NodeAgentTLSJWTAuth{}
	switch {
	case authentication.TLSJWT.MetadataService != nil:
		baseURL := authentication.TLSJWT.MetadataService.BaseURL
		out.MetadataService = &api.NodeAgentMetadataServiceAuth{BaseURL: &baseURL}
	case authentication.TLSJWT.TokenExchange != nil:
		out.TokenExchange = &api.NodeAgentTokenExchangeAuth{}
	default:
		return nil
	}
	return &api.NodeAgentAuthentication{TLSJWT: out}
}
