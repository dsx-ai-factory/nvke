// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package server

import "github.com/dsx-ai-factory/nvke/controller/api"

// nodeAgentMetadataServiceAPI is the request shape for a pool whose agents
// read their token from the metadata service.
func nodeAgentMetadataServiceAPI(baseURL *string) *api.NodeAgentAuthentication {
	return &api.NodeAgentAuthentication{TLSJWT: &api.NodeAgentTLSJWTAuth{
		MetadataService: &api.NodeAgentMetadataServiceAuth{BaseURL: baseURL},
	}}
}

// nodeAgentTokenExchangeAPI is the request shape for the default, where the
// node runs a SPIRE agent and exchanges its JWT-SVID.
func nodeAgentTokenExchangeAPI() *api.NodeAgentAuthentication {
	return &api.NodeAgentAuthentication{TLSJWT: &api.NodeAgentTLSJWTAuth{
		TokenExchange: &api.NodeAgentTokenExchangeAuth{},
	}}
}
