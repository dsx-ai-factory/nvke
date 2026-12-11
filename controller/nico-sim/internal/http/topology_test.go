// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"encoding/json"
	nethttp "net/http"
	"testing"

	nicosdk "github.com/NVIDIA/infra-controller/rest-api/sdk/standard"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testTopologyLabelKey = "topology"

var testTopology = TopologyConfig{
	LabelKey: testTopologyLabelKey,
	Domains:  []string{"topology-1", "topology-2"},
}

func configureTopology(t *testing.T, handler nethttp.Handler, config TopologyConfig) {
	t.Helper()
	response := performJSONRequest(t, handler, nethttp.MethodPut, "/sim/topology", config)
	require.Equal(t, nethttp.StatusOK, response.Code, response.Body.String())
}

func machineLabelsOf(t *testing.T, handler nethttp.Handler, machineID string) map[string]string {
	t.Helper()
	response := performJSONRequest(t, handler, nethttp.MethodGet, "/v2/org/"+dispatchTestOrgID+"/carbide/machine/"+machineID, nil)
	require.Equal(t, nethttp.StatusOK, response.Code, response.Body.String())
	var machine nicosdk.Machine
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &machine))
	return machine.Labels
}

func TestUnit_PutTopology(t *testing.T) {
	tests := []struct {
		name       string
		config     TopologyConfig
		wantStatus int
	}{
		{name: "accepts domains", config: testTopology, wantStatus: nethttp.StatusOK},
		{name: "accepts clearing the layout", config: TopologyConfig{}, wantStatus: nethttp.StatusOK},
		{name: "rejects domains without a label key", config: TopologyConfig{Domains: []string{"topology-1"}}, wantStatus: nethttp.StatusBadRequest},
		{name: "rejects duplicate domains", config: TopologyConfig{LabelKey: "k", Domains: []string{"topology-1", "topology-1"}}, wantStatus: nethttp.StatusBadRequest},
		{name: "rejects an empty domain", config: TopologyConfig{LabelKey: "k", Domains: []string{""}}, wantStatus: nethttp.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := newDispatchHandler(t, newUnifiedTestStore(t), &fakeContainerService{instances: map[string]nicosdk.Instance{}})
			response := performJSONRequest(t, handler, nethttp.MethodPut, "/sim/topology", tt.config)
			require.Equal(t, tt.wantStatus, response.Code, response.Body.String())
		})
	}
}

func TestUnit_TopologyAndFailureDomainsCannotShareALabelKey(t *testing.T) {
	handler := newDispatchHandler(t, newUnifiedTestStore(t), &fakeContainerService{instances: map[string]nicosdk.Instance{}})
	configureTopology(t, handler, testTopology)

	response := performJSONRequest(t, handler, nethttp.MethodPut, "/sim/failure-domains",
		FailureDomainConfig{LabelKey: testTopologyLabelKey, Domains: []string{"fd-a"}})
	require.Equal(t, nethttp.StatusBadRequest, response.Code, response.Body.String())

	other := newDispatchHandler(t, newUnifiedTestStore(t), &fakeContainerService{instances: map[string]nicosdk.Instance{}})
	configureFailureDomains(t, other, FailureDomainConfig{LabelKey: testTopologyLabelKey, Domains: []string{"fd-a"}})
	response = performJSONRequest(t, other, nethttp.MethodPut, "/sim/topology", testTopology)
	require.Equal(t, nethttp.StatusBadRequest, response.Code, response.Body.String())
}

func TestUnit_ListMachinesPublishesTopology(t *testing.T) {
	handler := newDispatchHandler(t, newUnifiedTestStore(t), &fakeContainerService{instances: map[string]nicosdk.Instance{}})
	configureTopology(t, handler, testTopology)
	configureFailureDomains(t, handler, FailureDomainConfig{LabelKey: testFailureDomainLabelKey, Domains: []string{"fd-a"}})

	path := "/v2/org/" + dispatchTestOrgID + "/carbide/machine?siteId=site-1&hasInstanceType=true&pageSize=100&pageNumber=1"
	response := performJSONRequest(t, handler, nethttp.MethodGet, path, nil)
	require.Equal(t, nethttp.StatusOK, response.Code, response.Body.String())
	var machines []nicosdk.Machine
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &machines))

	var got []map[string]string
	for _, machine := range machines {
		assert.Equal(t, "site-1", machine.GetSiteId())
		got = append(got, machine.GetLabels())
	}
	assert.ElementsMatch(t, []map[string]string{
		{testFailureDomainLabelKey: "fd-a"},
		{testTopologyLabelKey: "topology-1"},
		{testTopologyLabelKey: "topology-2"},
	}, got)
}

func TestUnit_PlaceAssignsRandomTopologyToUnpinnedCreates(t *testing.T) {
	var layout topology
	require.NoError(t, layout.set(testTopology))

	seen := map[string]bool{}
	for range 200 {
		labels, rest, ok := layout.place(nil)
		require.True(t, ok)
		require.Empty(t, rest)
		require.Len(t, labels, 1)
		seen[labels[testTopologyLabelKey]] = true
	}
	assert.Equal(t, map[string]bool{"topology-1": true, "topology-2": true}, seen)
}

func TestUnit_PlaceLeavesCreatesAloneWithoutTopology(t *testing.T) {
	var layout topology
	selector := map[string]string{"rack": "r1"}

	labels, rest, ok := layout.place(selector)

	require.True(t, ok)
	assert.Nil(t, labels)
	assert.Equal(t, selector, rest)
}

func TestUnit_CreateInstanceWithTopology(t *testing.T) {
	tests := []struct {
		name       string
		selector   map[string]string
		wantStatus int
		wantLabels map[string]string
		wantAnyOf  []string
	}{
		{
			name:       "pins the instance to the requested topology",
			selector:   map[string]string{testTopologyLabelKey: "topology-2"},
			wantStatus: nethttp.StatusOK, wantLabels: map[string]string{testTopologyLabelKey: "topology-2"},
		},
		{
			name:       "rejects an unknown topology",
			selector:   map[string]string{testTopologyLabelKey: "topology-9"},
			wantStatus: nethttp.StatusBadRequest,
		},
		{
			name:       "places an unpinned instance in some topology",
			wantStatus: nethttp.StatusOK, wantAnyOf: []string{"topology-1", "topology-2"},
		},
		{
			name:       "honors a topology and a failure domain together",
			selector:   map[string]string{testTopologyLabelKey: "topology-1", testFailureDomainLabelKey: "fd-b"},
			wantStatus: nethttp.StatusOK,
			wantLabels: map[string]string{testTopologyLabelKey: "topology-1", testFailureDomainLabelKey: "fd-b"},
		},
		{
			name:       "still rejects an unavailable failure domain next to a valid topology",
			selector:   map[string]string{testTopologyLabelKey: "topology-1", testFailureDomainLabelKey: "fd-a"},
			wantStatus: nethttp.StatusBadRequest,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			containers := &fakeContainerService{instances: map[string]nicosdk.Instance{}}
			handler := newDispatchHandler(t, newUnifiedTestStore(t), containers)
			configureTopology(t, handler, testTopology)
			configureFailureDomains(t, handler, testFailureDomains)

			request := containerCreateRequest(testContainerInstanceType)
			if tt.selector != nil {
				request.SetMachineLabelSelector(tt.selector)
			}
			response := performJSONRequest(t, handler, nethttp.MethodPost, "/v2/org/"+dispatchTestOrgID+"/forge/instance", request)
			require.Equal(t, tt.wantStatus, response.Code, response.Body.String())
			if tt.wantStatus != nethttp.StatusOK {
				assert.Empty(t, containers.instances, "a rejected create must not provision")
				return
			}

			labels := machineLabelsOf(t, handler, "machine-"+containers.lastID[:8])
			if tt.wantAnyOf != nil {
				assert.Contains(t, tt.wantAnyOf, labels[testTopologyLabelKey])
				return
			}
			assert.Equal(t, tt.wantLabels, labels)
		})
	}
}
