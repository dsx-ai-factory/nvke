// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/server"
)

// siteDefaults are the sharedMaterial.defaultMode values a deployment can run
// with. Empty is a service built without the option, which means sealed.
var siteDefaults = []db.SharedMaterialMode{"", db.SharedMaterialModeSealed, db.SharedMaterialModeLegacy}

// CreateCluster stores the requested shared-material mode, or the site default
// when the request names none, and the response reports what was stored. A
// named mode wins over the site default.
func TestClusterService_CreateClusterSharedMaterialMode(t *testing.T) {
	sealed := api.CreateClusterRequestSharedMaterialModeSealed

	tests := []struct {
		name        string
		siteDefault db.SharedMaterialMode
		mode        *api.CreateClusterRequestSharedMaterialMode
		want        db.SharedMaterialMode
	}{
		{name: "no site default, no mode stores sealed", mode: nil, want: db.SharedMaterialModeSealed},
		{name: "no site default, sealed stores sealed", mode: &sealed, want: db.SharedMaterialModeSealed},

		{name: "sealed site, no mode stores sealed", siteDefault: db.SharedMaterialModeSealed, mode: nil, want: db.SharedMaterialModeSealed},
		{name: "sealed site, sealed stores sealed", siteDefault: db.SharedMaterialModeSealed, mode: &sealed, want: db.SharedMaterialModeSealed},

		{name: "legacy site, no mode stores legacy", siteDefault: db.SharedMaterialModeLegacy, mode: nil, want: db.SharedMaterialModeLegacy},
		{name: "legacy site, sealed stores sealed", siteDefault: db.SharedMaterialModeLegacy, mode: &sealed, want: db.SharedMaterialModeSealed},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clusterID := uuid.New()
			mockDB := &mockDB{MockTx: &mockTx{}}
			mockDB.On("RunInTx", mock.Anything, mock.Anything).Return(nil)

			// Return what the handler stored, so the response reflects it.
			var stored *db.Cluster
			call := mockDB.MockTx.On("CreateCluster", mock.Anything, mock.AnythingOfType("*db.Cluster"))
			call.Run(func(args mock.Arguments) {
				c := *args.Get(1).(*db.Cluster)
				c.ID = clusterID
				stored = &c
				call.ReturnArguments = mock.Arguments{c, nil}
			}).Return(db.Cluster{}, nil)
			mockDB.MockTx.On("CreateWorkflowOutboxEntry", mock.Anything, "ProvisionCluster", mock.Anything, mock.Anything).
				Return(db.WorkflowOutbox{}, nil)
			expectControlPlaneConfigCreate(mockDB.MockTx, clusterID)

			req := baseNicoClusterCreateRequest()
			req.CniPlugin = api.CreateClusterRequestCniPluginOvnKubernetes
			req.SharedMaterialMode = tt.mode

			resp, err := newSharedMaterialClusterService(mockDB, tt.siteDefault).CreateCluster(t.Context(), api.CreateClusterRequestObject{Body: req})
			require.NoError(t, err)

			created, ok := resp.(api.CreateCluster201JSONResponse)
			require.True(t, ok, "expected CreateCluster201JSONResponse, got %T: %+v", resp, resp)
			require.NotNil(t, stored, "the handler must store the cluster")
			assert.Equal(t, tt.want, stored.SharedMaterialMode, "stored mode")
			assert.Equal(t, api.SharedMaterialMode(tt.want), created.SharedMaterialMode, "response mode")
		})
	}
}

// The site default reaches the create handler through the server option and
// the OpenAPI request validator. A request that omits sharedMaterialMode gets
// the site default, and one that names sealed gets sealed.
func TestNewServerSharedMaterialDefaultMode(t *testing.T) {
	sealed := api.CreateClusterRequestSharedMaterialModeSealed

	tests := []struct {
		name        string
		siteDefault db.SharedMaterialMode
		mode        *api.CreateClusterRequestSharedMaterialMode
		want        db.SharedMaterialMode
	}{
		{name: "legacy site, no mode", siteDefault: db.SharedMaterialModeLegacy, want: db.SharedMaterialModeLegacy},
		{name: "legacy site, sealed", siteDefault: db.SharedMaterialModeLegacy, mode: &sealed, want: db.SharedMaterialModeSealed},
		{name: "sealed site, no mode", siteDefault: db.SharedMaterialModeSealed, want: db.SharedMaterialModeSealed},
		{name: "no option, no mode", want: db.SharedMaterialModeSealed},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			createReq := baseNicoClusterCreateRequest()
			createReq.CniPlugin = api.CreateClusterRequestCniPluginOvnKubernetes
			createReq.SharedMaterialMode = tt.mode
			body, err := json.Marshal(createReq)
			require.NoError(t, err)
			if tt.mode == nil {
				require.NotContains(t, string(body), "sharedMaterialMode", "the request must omit the field")
			}

			mockDB := &mockDB{MockTx: &mockTx{}}
			// The create fails in the database after the handler picks the mode.
			mockDB.On("RunInTx", mock.Anything, mock.Anything).Return(nil)
			mockDB.MockTx.On("CreateCluster", mock.Anything, mock.Anything).Return(db.Cluster{}, errors.New("database unavailable"))
			var opts []server.Option
			if tt.siteDefault != "" {
				opts = append(opts, server.WithSharedMaterialDefaultMode(tt.siteDefault))
			}
			srv, err := server.NewServer(config.Config{ProfilesDir: "./profiles", SupportedInfraProviders: []string{"nico"}},
				discardLogger(), mockDB, nil, nil, nil, opts...)
			require.NoError(t, err)

			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/clusters", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			srv.Handler.ServeHTTP(rr, req)

			mockDB.MockTx.AssertCalled(t, "CreateCluster", mock.Anything, mock.MatchedBy(func(c *db.Cluster) bool {
				return c.SharedMaterialMode == tt.want
			}))
		})
	}
}

func newSharedMaterialClusterService(mockDB *mockDB, siteDefault db.SharedMaterialMode) clusterService {
	logger := discardLogger()
	s := server.NewClusterService(logger, mockDB, server.NewNodePoolService(logger, mockDB, config.TeleportConfig{}, nil), config.TeleportConfig{}, false, nil, true, "")
	server.SetSharedMaterialDefaultMode(s, siteDefault)
	return s
}

// The handler refuses legacy too, so a direct call to CreateCluster cannot
// store it.
// A legacy site default does not let a request name legacy.
func TestClusterService_CreateClusterRejectsLegacySharedMaterialMode(t *testing.T) {
	for _, siteDefault := range siteDefaults {
		t.Run("site default "+string(siteDefault), func(t *testing.T) {
			mockDB := &mockDB{}
			legacy := api.CreateClusterRequestSharedMaterialMode(db.SharedMaterialModeLegacy)
			req := baseNicoClusterCreateRequest()
			req.CniPlugin = api.CreateClusterRequestCniPluginOvnKubernetes
			req.SharedMaterialMode = &legacy

			resp, err := newSharedMaterialClusterService(mockDB, siteDefault).CreateCluster(t.Context(), api.CreateClusterRequestObject{Body: req})
			require.NoError(t, err)

			badRequest, ok := resp.(api.CreateCluster400JSONResponse)
			require.True(t, ok, "expected CreateCluster400JSONResponse, got %T", resp)
			assert.Contains(t, badRequest.Message, `invalid sharedMaterialMode "legacy"`)
			mockDB.AssertNotCalled(t, "RunInTx", mock.Anything, mock.Anything)
		})
	}
}

// Every response reports the stored mode, legacy included.
func TestAPIClusterFromDB_SharedMaterialMode(t *testing.T) {
	for _, mode := range []db.SharedMaterialMode{db.SharedMaterialModeLegacy, db.SharedMaterialModeSealed} {
		cluster := forgeDBCluster(db.Cluster{ID: uuid.New(), SharedMaterialMode: mode})
		assert.Equal(t, api.SharedMaterialMode(mode), server.APIClusterFromDB(&cluster).SharedMaterialMode)
	}
}

// A mode other than sealed on create, and the mode on an update, are refused
// by the OpenAPI validator, before the handler or the database sees the
// request.
func TestSharedMaterialModeRequestValidation(t *testing.T) {
	createBody := func(mode string) string {
		createReq := baseNicoClusterCreateRequest()
		createReq.CniPlugin = api.CreateClusterRequestCniPluginOvnKubernetes
		named := api.CreateClusterRequestSharedMaterialMode(mode)
		createReq.SharedMaterialMode = &named
		body, err := json.Marshal(createReq)
		require.NoError(t, err)
		return string(body)
	}

	tests := []struct {
		name    string
		method  string
		path    string
		body    string
		wantMsg string
	}{
		{
			name:    "create with legacy",
			method:  http.MethodPost,
			path:    "/api/clusters",
			body:    createBody("legacy"),
			wantMsg: `Error at "/sharedMaterialMode": value is not one of the allowed values`,
		},
		{
			name:    "create with plain",
			method:  http.MethodPost,
			path:    "/api/clusters",
			body:    createBody("plain"),
			wantMsg: `Error at "/sharedMaterialMode": value is not one of the allowed values`,
		},
		{
			name:    "update with a mode",
			method:  http.MethodPatch,
			path:    "/api/clusters/" + uuid.NewString(),
			body:    `{"sharedMaterialMode":"sealed"}`,
			wantMsg: `property "sharedMaterialMode" is unsupported`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// No expectations: any database call fails the test.
			mockDB := &mockDB{MockTx: &mockTx{}}
			srv, err := server.NewServer(config.Config{ProfilesDir: "./profiles"}, discardLogger(), mockDB, nil, nil, nil)
			require.NoError(t, err)

			req := httptest.NewRequestWithContext(t.Context(), tt.method, tt.path, strings.NewReader(tt.body))
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			srv.Handler.ServeHTTP(rr, req)

			require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
			var got api.GenericError
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
			assert.Contains(t, got.Message, tt.wantMsg)
			mockDB.AssertNotCalled(t, "RunInTx", mock.Anything, mock.Anything)
		})
	}
}
