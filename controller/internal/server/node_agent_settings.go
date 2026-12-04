// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"errors"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/controller/internal/constants"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

// ErrNodeAgentAuthenticationNotExclusive rejects a request naming more than
// one place for a node's agent to get its token.
var ErrNodeAgentAuthenticationNotExclusive = errors.New("node-agent tlsJWT authentication takes at most one of tokenExchange or metadataService")

// validateNodeAgentAuthentication runs before the request is converted, so
// the conversion below can pick a source without rejecting anything.
func validateNodeAgentAuthentication(authentication *api.NodeAgentAuthentication) error {
	if authentication == nil || authentication.TLSJWT == nil {
		return nil
	}
	if authentication.TLSJWT.TokenExchange != nil && authentication.TLSJWT.MetadataService != nil {
		return ErrNodeAgentAuthenticationNotExclusive
	}
	return nil
}

// nodeAgentAuthenticationEquivalent compares two blocks by what they resolve
// to. An omitted block and an explicit tokenExchange are the same request, so
// resending the default must not read as a change.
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
// node is pinned to the address it was created against rather than to
// whatever the default happens to be when it next boots.
func dbNodeAgentAuthenticationFromAPI(authentication *api.NodeAgentAuthentication) *db.NodeAgentAuthentication {
	if authentication == nil || authentication.TLSJWT == nil {
		return nil
	}
	out := &db.NodeAgentTLSJWTAuth{}
	switch {
	case authentication.TLSJWT.MetadataService != nil:
		baseURL := constants.DSXMetadataServiceURL
		if url := authentication.TLSJWT.MetadataService.BaseURL; url != nil && *url != "" {
			baseURL = *url
		}
		out.MetadataService = &db.NodeAgentMetadataServiceAuth{BaseURL: baseURL}
	case authentication.TLSJWT.TokenExchange != nil:
		out.TokenExchange = &db.NodeAgentTokenExchangeAuth{}
	default:
		return nil
	}
	return &db.NodeAgentAuthentication{TLSJWT: out}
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
