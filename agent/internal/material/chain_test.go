// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package material_test

import (
	"encoding/pem"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/agent/internal/material"
	"github.com/dsx-ai-factory/nvke/agent/internal/material/materialtest"
)

func TestCheckKeysAcceptsAChain(t *testing.T) {
	b := materialtest.NewBundle(t, "")
	materialtest.WithIntermediateCA(t, &b)

	require.NoError(t, b.CheckKeys())

	data, err := b.Marshal()
	require.NoError(t, err)
	got, err := material.Unmarshal(data, material.MaxBundleBytes)
	require.NoError(t, err)
	assert.Equal(t, b, got)
}

func TestCheckKeysMatchesTheFirstCertificateOfAChain(t *testing.T) {
	b := materialtest.NewBundle(t, "")
	materialtest.WithIntermediateCA(t, &b)
	// Reverse the chain: the root comes first, and doesn't match ca.key.
	first, rest := pem.Decode(b.CACert)
	require.NotNil(t, first)
	b.CACert = append(append([]byte{}, rest...), pem.EncodeToMemory(first)...)

	err := b.CheckKeys()

	require.ErrorIs(t, err, material.ErrMismatch)
	assert.Contains(t, err.Error(), material.CAKeyFile+" does not match "+material.CACertFile)
}
