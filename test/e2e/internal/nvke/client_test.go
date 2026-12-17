// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nvke

import (
	"context"
	"encoding/json"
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

func TestListExpectedNodesLeavesOutSkippedNodes(t *testing.T) {
	clusterID, poolID := uuid.New(), uuid.New()
	healthy := api.Node{ID: uuid.New(), Name: "w-7199", NodePoolID: poolID}
	removedEarly := api.Node{ID: uuid.New(), Name: "w-7200", NodePoolID: poolID, Conditions: api.NodeConditions{Deleting: api.Condition{Status: api.ConditionStatusTrue}}}
	recycled := api.Node{ID: uuid.New(), Name: "w-7201", NodePoolID: poolID, Conditions: api.NodeConditions{Deleting: api.Condition{Status: api.ConditionStatusTrue}}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body any
		switch r.URL.Path {
		case "/nodePools":
			body = api.ListNodePoolsResponse{NodePools: []api.NodePool{{ID: poolID, Name: "workers", DesiredNodeCount: 2}}}
		case "/nodes":
			body = api.ListNodesResponse{Nodes: []api.Node{healthy, removedEarly, recycled}}
		default:
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
	defer server.Close()
	apiClient, err := api.NewClientWithResponses(server.URL)
	require.NoError(t, err)
	client := &Client{api: apiClient}

	t.Log("Doing: listing a pool of desired 2 whose worker the suite removed early is still being deleted beside one the controller recycles")
	nodes, err := client.ListExpectedNodes(t.Context(), clusterID, map[string]int{"workers": 2}, map[uuid.UUID]bool{removedEarly.ID: true})

	t.Log("Testing: only the node removed early is left out, so a node the controller recycles still counts")
	require.NoError(t, err)
	require.Equal(t, []api.Node{healthy, recycled}, nodes)

	t.Log("Doing: listing the same pool with nothing to skip")
	_, err = client.ListExpectedNodes(t.Context(), clusterID, map[string]int{"workers": 2}, nil)

	t.Log("Testing: every row counts, as before any early replacement")
	require.ErrorContains(t, err, `controller node pool "workers" reports 3 nodes; want 2`)
}
