// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/server"
)

// An empty body is an omitted body, whatever Content-Type the client sends. kin-openapi v0.154.0 started decoding an
// empty body that names a documented media type, so DELETE /nodes/{nodeID} with Content-Type: application/json and
// no body was refused as invalid JSON before the handler ran. The generated handler reads such a request as having
// no body, and the request validator must agree with it.
func TestEmptyOptionalBodyReachesTheHandler(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		contentType string
		body        string
		wantCode    int
	}{
		// The handler refuses to delete an adopted node, which shows the request reached it.
		"empty body with Content-Type application/json": {contentType: "application/json", wantCode: http.StatusConflict},
		"empty body without Content-Type":               {wantCode: http.StatusConflict},
		"a malformed body is still refused":             {contentType: "application/json", body: "{", wantCode: http.StatusBadRequest},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			nodeID := uuid.New()
			mockDB := &mockDB{MockTx: &mockTx{}}
			mockDB.On("RunInTx", mock.Anything, mock.Anything).Return(nil).Maybe()
			mockDB.MockTx.On("GetNode", mock.Anything, nodeID).Return(db.Node{
				ID:         nodeID,
				Conditions: db.NodeConditions{Adopted: db.Condition{Status: db.ConditionStatusTrue}},
			}, nil).Maybe()

			srv, err := server.NewServer(config.Config{ProfilesDir: "./profiles"},
				slog.New(slog.DiscardHandler), mockDB, nil, nil, nil)
			require.NoError(t, err)

			req := httptest.NewRequestWithContext(t.Context(), http.MethodDelete,
				"/api/nodes/"+nodeID.String(), strings.NewReader(tt.body))
			if tt.contentType != "" {
				req.Header.Set("Content-Type", tt.contentType)
			}
			rr := httptest.NewRecorder()
			srv.Handler.ServeHTTP(rr, req)

			require.Equal(t, tt.wantCode, rr.Code, rr.Body.String())
		})
	}
}
