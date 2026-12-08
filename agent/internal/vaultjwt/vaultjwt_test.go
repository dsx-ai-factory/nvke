// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package vaultjwt

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/agent/internal/tlsjwt"
)

const vaultAudience = "nvke:pki:agent"

// fakeSPIRE records the audience it was asked for and returns svid or err.
type fakeSPIRE struct {
	svid     string
	err      error
	audience string
}

func (f *fakeSPIRE) fetch(_ context.Context, audience string) (string, error) {
	f.audience = audience
	return f.svid, f.err
}

type fakeExchanger struct {
	token   string
	err     error
	subject string
}

func (f *fakeExchanger) Exchange(_ context.Context, subject string) (tlsjwt.Token, error) {
	f.subject = subject
	return tlsjwt.Token{Value: f.token}, f.err
}

type fakeMetadata struct {
	token    string
	err      error
	audience string
}

func (f *fakeMetadata) Fetch(_ context.Context, audience string) (tlsjwt.Token, error) {
	f.audience = audience
	return tlsjwt.Token{Value: f.token}, f.err
}

func TestFromSPIRE(t *testing.T) {
	spire := &fakeSPIRE{svid: "svid"}

	token, err := Token(context.Background(), FromSPIRE(spire.fetch), vaultAudience)

	require.NoError(t, err)
	assert.Equal(t, "svid", token)
	assert.Equal(t, vaultAudience, spire.audience)
}

func TestThroughExchange(t *testing.T) {
	spire := &fakeSPIRE{svid: "svid"}
	exchanger := &fakeExchanger{token: "dsx-token"}

	token, err := Token(context.Background(), ThroughExchange(spire.fetch, exchanger), vaultAudience)

	require.NoError(t, err)
	assert.Equal(t, "dsx-token", token)
	assert.Equal(t, vaultAudience, spire.audience)
	assert.Equal(t, "svid", exchanger.subject)
}

func TestFromMetadata(t *testing.T) {
	metadata := &fakeMetadata{token: "dsx-token"}

	token, err := Token(context.Background(), FromMetadata(metadata), vaultAudience)

	require.NoError(t, err)
	assert.Equal(t, "dsx-token", token)
	assert.Equal(t, vaultAudience, metadata.audience)
}

func TestTokenFails(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name     string
		fetch    FetchFunc
		audience string
		wantErr  string
	}{
		{name: "empty audience", fetch: FromSPIRE((&fakeSPIRE{svid: "svid"}).fetch), wantErr: "audience is empty"},
		{name: "controller audience", fetch: FromSPIRE((&fakeSPIRE{svid: "svid"}).fetch), audience: tlsjwt.ControllerAudience, wantErr: "is the controller's"},
		{
			name:     "legacy controller audience",
			fetch:    FromSPIRE((&fakeSPIRE{svid: "svid"}).fetch),
			audience: tlsjwt.LegacyControllerAudience,
			wantErr:  "is the controller's",
		},
		{name: "SPIRE fails", fetch: FromSPIRE((&fakeSPIRE{err: boom}).fetch), audience: vaultAudience, wantErr: "boom"},
		{name: "SPIRE returns nothing", fetch: FromSPIRE((&fakeSPIRE{}).fetch), audience: vaultAudience, wantErr: "empty jwt"},
		{
			name:     "SPIRE returns nothing to exchange",
			fetch:    ThroughExchange((&fakeSPIRE{}).fetch, &fakeExchanger{token: "dsx-token"}),
			audience: vaultAudience,
			wantErr:  "empty jwt-svid",
		},
		{
			name:     "exchange fails",
			fetch:    ThroughExchange((&fakeSPIRE{svid: "svid"}).fetch, &fakeExchanger{err: boom}),
			audience: vaultAudience,
			wantErr:  "exchanging jwt-svid",
		},
		{
			name:     "exchange returns nothing",
			fetch:    ThroughExchange((&fakeSPIRE{svid: "svid"}).fetch, &fakeExchanger{}),
			audience: vaultAudience,
			wantErr:  "empty jwt",
		},
		{name: "metadata fails", fetch: FromMetadata(&fakeMetadata{err: boom}), audience: vaultAudience, wantErr: "metadata service"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			token, err := Token(context.Background(), tt.fetch, tt.audience)

			require.ErrorContains(t, err, tt.wantErr)
			assert.Empty(t, token)
		})
	}
}
