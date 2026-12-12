// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// Status updates race a teardown in a healthy run. Preserve the quotes around
// each ETag and keep polling through a temporary outage after DELETE is accepted.
func TestUnit_ClusterServiceCleanupRefreshesStaleETag(t *testing.T) {
	var deletes []string
	var readsAfterDelete int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			if len(deletes) == 2 {
				readsAfterDelete++
				switch readsAfterDelete {
				case 1:
					w.WriteHeader(http.StatusServiceUnavailable)
				case 2:
					w.Header().Set("ETag", `"3"`)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
				return
			}
			w.Header().Set("ETag", fmt.Sprintf("%q", fmt.Sprint(len(deletes)+1)))
		case http.MethodDelete:
			deletes = append(deletes, r.Header.Get("If-Match"))
			if len(deletes) == 1 {
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	client := clusterServiceClient{baseURL: server.URL, client: server.Client()}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	err := client.deleteAndWait(ctx, "/v1/clusters/test", time.Millisecond)
	server.Close()
	require.NoError(t, err)
	require.Equal(t, []string{`"1"`, `"2"`}, deletes)
	require.Equal(t, 3, readsAfterDelete, "cleanup must observe the final 404")
}

type serviceRoundTripFunc func(*http.Request) (*http.Response, error)

func (f serviceRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestUnit_ClusterServiceListedResourcePagination(t *testing.T) {
	type page struct{ key, body string }
	for _, tc := range []struct {
		name    string
		pages   []page
		wantErr string
	}{
		{
			name: "finds UID on the next page",
			pages: []page{
				{"", `{"has_more":true,"page_key":"next+page"}`},
				{"next+page", `{"has_more":false,"items":[{"metadata":{"uid":"wanted"}}]}`},
			},
		},
		{
			name:    "missing from the final page",
			pages:   []page{{"", `{"has_more":false,"items":[]}`}},
			wantErr: "resource wanted missing from tenant list /v1/clusters",
		},
		{
			name:    "empty continuation key",
			pages:   []page{{"", `{"has_more":true,"page_key":"","items":[]}`}},
			wantErr: "empty page_key",
		},
		{
			name:    "empty continuation key even when the UID is present",
			pages:   []page{{"", `{"has_more":true,"page_key":"","items":[{"metadata":{"uid":"wanted"}}]}`}},
			wantErr: "empty page_key",
		},
		{
			name: "continuation key cycles back to an earlier page",
			pages: []page{
				{"", `{"has_more":true,"page_key":"a"}`},
				{"a", `{"has_more":true,"page_key":"b"}`},
				{"b", `{"has_more":true,"page_key":"a"}`},
			},
			wantErr: "repeated page_key",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			transport := serviceRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				require.Less(t, requests, len(tc.pages), "unexpected extra list request")
				page := tc.pages[requests]
				requests++
				require.Equal(t, page.key, r.URL.Query().Get("page_key"))
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(page.body))}, nil
			})
			client := clusterServiceClient{baseURL: "http://cluster-service.test", client: &http.Client{Transport: transport}}
			item, err := client.listedResource(t.Context(), "/v1/clusters", "wanted")
			require.Equal(t, len(tc.pages), requests)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "wanted", item.Metadata.UID)
		})
	}
}

func TestUnit_ClusterServiceCleanupRetriesStalledRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var methods []string
		transport := serviceRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			methods = append(methods, r.Method)
			response := &http.Response{Header: make(http.Header), Body: http.NoBody}
			switch len(methods) {
			case 1:
				<-r.Context().Done()
				return nil, r.Context().Err()
			case 2:
				response.StatusCode = http.StatusOK
				response.Header.Set("ETag", `"1"`)
			case 3:
				response.StatusCode = http.StatusAccepted
			default:
				response.StatusCode = http.StatusNotFound
			}
			return response, nil
		})
		client := clusterServiceClient{baseURL: "http://cluster-service.test", client: &http.Client{Transport: transport}}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		require.NoError(t, client.deleteAndWait(ctx, "/v1/clusters/test", time.Second))
		require.Equal(t, []string{"GET", "GET", "DELETE", "GET"}, methods)
	})
}
