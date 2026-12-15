// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package server

import "github.com/dsx-ai-factory/nvke/controller/api"

func nodeAgentMetadataServiceAPI(baseURL *string) *api.NodeAgentAuthentication {
	return &api.NodeAgentAuthentication{TLSJWT: &api.NodeAgentTLSJWTAuth{
		MetadataService: &api.NodeAgentMetadataServiceAuth{BaseURL: baseURL},
	}}
}

func nodeAgentTokenExchangeAPI() *api.NodeAgentAuthentication {
	return &api.NodeAgentAuthentication{TLSJWT: &api.NodeAgentTLSJWTAuth{
		TokenExchange: &api.NodeAgentTokenExchangeAuth{},
	}}
}
