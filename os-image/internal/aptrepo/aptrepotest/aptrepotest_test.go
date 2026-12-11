// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package aptrepotest_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/os-image/internal/aptrepo"
	"github.com/dsx-ai-factory/nvke/os-image/internal/aptrepo/aptrepotest"
)

var (
	suite = aptrepo.Suite{Codename: "nvke-test", Architectures: []string{"amd64", "arm64"}, Components: []string{"main", "kubernetes"}}
	agent = aptrepo.Deb{Path: "placeholder/nvke-test-agent.deb", Package: "nvke-test-agent", Version: "1.0", Architecture: "amd64"}
	tools = aptrepo.Deb{Path: "placeholder/nvke-test-tools.deb", Package: "nvke-test-tools", Version: "1.0", Architecture: "arm64"}
)

func TestNewEngine(t *testing.T) {
	e := aptrepotest.NewEngine(suite)

	assert.Equal(t, suite, e.Suite)
	assert.Equal(t, map[string][]aptrepo.Deb{}, e.Added)
	assert.False(t, e.Published)
}

func TestEngineAddErr(t *testing.T) {
	addErr := errors.New("nvke-test add refused")

	tests := []struct {
		name         string
		publishFirst bool
		component    string
		debs         []aptrepo.Deb
	}{
		{name: "valid add", component: "main", debs: []aptrepo.Deb{agent}},
		{name: "unknown component", component: "nvke-test-unknown", debs: []aptrepo.Deb{agent}},
		{name: "wrong architecture", component: "main", debs: []aptrepo.Deb{{Path: "p", Package: "nvke-test-p", Architecture: "riscv64"}}},
		{name: "duplicate", component: "main", debs: []aptrepo.Deb{agent, agent}},
		{name: "after publish", publishFirst: true, component: "main", debs: []aptrepo.Deb{agent}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			e := aptrepotest.NewEngine(suite)
			if tc.publishFirst {
				require.NoError(t, e.Publish(ctx, &aptrepotest.Signer{}))
			}
			e.AddErr = addErr

			err := e.Add(ctx, tc.component, tc.debs...)

			assert.Same(t, addErr, err)
			assert.Equal(t, map[string][]aptrepo.Deb{}, e.Added, "a refused Add records nothing")
		})
	}
}

func TestEnginePublishErr(t *testing.T) {
	publishErr := errors.New("nvke-test publish refused")

	tests := []struct {
		name    string
		added   []aptrepo.Deb
		signErr error
		// publishedBefore publishes successfully before PublishErr is set.
		publishedBefore bool
	}{
		{name: "nothing added"},
		{name: "after an add", added: []aptrepo.Deb{agent}},
		{name: "with a failing signer", added: []aptrepo.Deb{agent}, signErr: errors.New("nvke-test sign refused")},
		{name: "after a successful publish", added: []aptrepo.Deb{agent}, publishedBefore: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			e := aptrepotest.NewEngine(suite)
			require.NoError(t, e.Add(ctx, "main", tc.added...))
			signer := &aptrepotest.Signer{}
			if tc.publishedBefore {
				require.NoError(t, e.Publish(ctx, signer))
			}
			signedBefore := len(signer.Signed)
			signer.SignErr = tc.signErr
			e.PublishErr = publishErr

			err := e.Publish(ctx, signer)

			assert.Same(t, publishErr, err)
			assert.Equal(t, tc.publishedBefore, e.Published, "PublishErr leaves Published as it was")
			assert.Len(t, signer.Signed, signedBefore, "a refused Publish signs nothing")
			if tc.publishedBefore {
				return
			}

			// PublishErr used up nothing: Add and Publish still work.
			e.PublishErr = nil
			signer.SignErr = nil
			require.NoError(t, e.Add(ctx, "kubernetes", tools))
			require.NoError(t, e.Publish(ctx, signer))
			assert.True(t, e.Published)
			assert.Equal(t, [][]byte{[]byte("Codename: nvke-test\n")}, signer.Signed)
		})
	}
}

func TestSignerSign(t *testing.T) {
	signErr := errors.New("nvke-test sign refused")

	tests := []struct {
		name     string
		signErr  error
		releases []string
	}{
		{name: "signs", releases: []string{"Codename: nvke-test\n"}},
		{name: "records every call in order", releases: []string{"first\n", "", "third"}},
		{name: "sign error", signErr: signErr, releases: []string{"Codename: nvke-test\n"}},
		{name: "sign error on every call", signErr: signErr, releases: []string{"first\n", "second\n"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := &aptrepotest.Signer{SignErr: tc.signErr}
			var want [][]byte
			for _, release := range tc.releases {
				in := []byte(release)

				inRelease, releaseGPG, err := s.Sign(context.Background(), in)

				if tc.signErr != nil {
					assert.Same(t, tc.signErr, err)
					assert.Nil(t, inRelease)
					assert.Nil(t, releaseGPG)
				} else {
					require.NoError(t, err)
					assert.Equal(t, "aptrepotest InRelease\n"+release, string(inRelease))
					assert.Equal(t, "aptrepotest Release.gpg\n"+release, string(releaseGPG))
				}
				// Signed holds a copy: the caller reusing its buffer changes nothing.
				for i := range in {
					in[i] = 'X'
				}
				want = append(want, []byte(release))
			}
			require.Len(t, s.Signed, len(want))
			for i := range want {
				assert.Equal(t, string(want[i]), string(s.Signed[i]))
			}
		})
	}
}

func TestSignerPublicKey(t *testing.T) {
	keyErr := errors.New("nvke-test key unavailable")

	tests := []struct {
		name    string
		key     []byte
		keyErr  error
		wantKey []byte
	}{
		{name: "returns Key", key: []byte("nvke-test-key-marker"), wantKey: []byte("nvke-test-key-marker")},
		{name: "returns KeyErr", key: []byte("nvke-test-key-marker"), keyErr: keyErr},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := &aptrepotest.Signer{Key: tc.key, KeyErr: tc.keyErr}

			key, err := s.PublicKey(context.Background())

			if tc.keyErr != nil {
				assert.Same(t, tc.keyErr, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantKey, key)
			assert.Empty(t, s.Signed, "PublicKey signs nothing")
		})
	}
}
