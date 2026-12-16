// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

// TestAPINodeFromDBSpireAttestationMethod covers the field the response
// exposes, so an operator can see how a node attests instead of inferring it
// from the deployment. A node records its method at creation and keeps it, so the two
// can differ and the response has to carry the node's own.
func TestAPINodeFromDBSpireAttestationMethod(t *testing.T) {
	tests := []struct {
		name   string
		stored db.SpireAttestationMethod
		want   api.SpireAttestationMethod
	}{
		{name: "tpm", stored: db.SpireAttestationMethodTPM, want: "tpm"},
		{name: "joinToken", stored: db.SpireAttestationMethodJoinToken, want: "joinToken"},
		{name: "dsxImds", stored: db.SpireAttestationMethodDSXIMDS, want: "dsxImds"},
		{name: "a node with no SPIRE agent carries no method", stored: "", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := apiNodeFromDB(&db.Node{ID: uuid.New(), SpireAttestationMethod: tt.stored})

			assert.Equal(t, tt.want, got.SpireAttestationMethod)
		})
	}
}

// TestAPINodeFromDBAlwaysReportsAnAttestationMethod pins that the field is
// required: every node carries a method, so none is ever omitted.
func TestAPINodeFromDBAlwaysReportsAnAttestationMethod(t *testing.T) {
	encoded, err := json.Marshal(apiNodeFromDB(&db.Node{
		ID:                     uuid.New(),
		SpireAttestationMethod: db.SpireAttestationMethodTPM,
	}))

	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"spireAttestationMethod":"tpm"`)
}
