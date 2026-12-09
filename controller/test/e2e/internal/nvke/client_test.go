// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nvke

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/controller/api"
)

func TestUpdateNodePoolNicoSendsEmptyLists(t *testing.T) {
	poolID := uuid.New()
	var gotPath, gotBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotPath, gotBody = r.URL.Path, string(body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()
	apiClient, err := api.NewClientWithResponses(server.URL)
	require.NoError(t, err)
	client := &Client{api: apiClient}

	release, ipxeScript := "nvke-test", ""
	_, err = client.UpdateNodePoolNico(context.Background(), poolID, api.NicoNodePoolProviderUpdate{
		Release:               &release,
		IpxeScript:            &ipxeScript,
		PostBootstrapCommands: &[]string{},
	})
	require.NoError(t, err)
	require.Equal(t, "/nodePools/"+poolID.String(), gotPath)
	require.JSONEq(t, `{"nico":{"release":"nvke-test","ipxeScript":"","postBootstrapCommands":[]}}`, gotBody)
}

func TestUpdateControlPlaneNicoEnablesRecyclingAndSendsEmptyLists(t *testing.T) {
	clusterID := uuid.New()
	var gotPath, gotBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotPath, gotBody = r.URL.Path, string(body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()
	apiClient, err := api.NewClientWithResponses(server.URL)
	require.NoError(t, err)
	client := &Client{api: apiClient}

	release, ipxeScript := "nvke-test", ""
	_, err = client.UpdateControlPlaneNico(context.Background(), clusterID, api.NicoControlPlaneProviderUpdate{
		Release:               &release,
		IpxeScript:            &ipxeScript,
		PostBootstrapCommands: &[]string{},
	})
	require.NoError(t, err)
	require.Equal(t, "/clusters/"+clusterID.String(), gotPath)
	require.JSONEq(t, `{"enableCPNodeRecycling":true,"controlPlaneConfig":{"nico":{"release":"nvke-test","ipxeScript":"","postBootstrapCommands":[]}}}`, gotBody)
}
