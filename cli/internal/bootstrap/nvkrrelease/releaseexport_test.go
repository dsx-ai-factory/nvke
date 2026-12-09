// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nvkrrelease

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/registry/remote"
)

// The synthetic payload and exact OCI envelope came from NVKR's ADR-33
// document writer at c61ccca77d1f6005d45119071733d09087f1da13. Preserve the
// fixture bytes because the descriptors bind them by digest.
func TestReleaseExportOCITransport(t *testing.T) {
	const (
		exportMediaType = "application/vnd.nvkr.release-export.v1+yaml"
		manifestDigest  = "sha256:c5b6ee8335cca03b061bf06ab7dc410b65b2031ee191b90a0cb671d5394f3b98"
		repository      = "/exports/nvke"
	)
	fixture := func(name string) []byte {
		raw, err := os.ReadFile(filepath.Join("testdata", "release-export", name))
		require.NoError(t, err)
		return raw
	}
	manifestBytes := fixture("manifest.json")
	configBytes := fixture("config.json")
	payloadBytes := fixture("payload.yaml")
	require.Equal(t, manifestDigest, fmt.Sprintf("sha256:%x", sha256.Sum256(manifestBytes)))

	var manifest ocispec.Manifest
	require.NoError(t, json.Unmarshal(manifestBytes, &manifest))
	require.Equal(t, ocispec.MediaTypeImageManifest, manifest.MediaType)
	require.Equal(t, exportMediaType, manifest.Config.MediaType)
	require.Len(t, manifest.Layers, 1)
	layer := manifest.Layers[0]
	require.Equal(t, exportMediaType, layer.MediaType)
	_, err := content.ReadAll(bytes.NewReader(configBytes), manifest.Config)
	require.NoError(t, err)

	for _, tc := range []struct {
		name, wantErr string
		manifest      []byte
		payload       []byte
		cancel        bool
	}{
		{name: "pinned bytes", manifest: manifestBytes, payload: payloadBytes},
		{
			name: "manifest digest mismatch", wantErr: "mismatched digest",
			manifest: bytes.Replace(manifestBytes, []byte("layers"), []byte("layerz"), 1),
		},
		{
			name: "layer digest mismatch", wantErr: "mismatched digest",
			manifest: manifestBytes,
			payload:  bytes.Replace(payloadBytes, []byte("example"), []byte("changed"), 1),
		},
		{
			name: "canceled while reading layer", cancel: true,
			manifest: manifestBytes, payload: payloadBytes,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var layerDownloads atomic.Int32

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body []byte
				switch r.URL.Path {
				case "/v2" + repository + "/manifests/" + manifestDigest:
					w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
					w.Header().Set("Docker-Content-Digest", manifestDigest)
					body = tc.manifest
				case "/v2" + repository + "/blobs/" + layer.Digest.String():
					layerDownloads.Add(1)
					w.Header().Set("Content-Type", "application/octet-stream")
					w.Header().Set("Docker-Content-Digest", layer.Digest.String())
					body = tc.payload
				default:
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				if r.Method != http.MethodGet {
					return
				}
				if tc.cancel && r.URL.Path == "/v2"+repository+"/blobs/"+layer.Digest.String() {
					_, _ = w.Write(body[:len(body)/2])
					if err := http.NewResponseController(w).Flush(); err != nil {
						return
					}
					select {
					case <-r.Context().Done():
					case <-time.After(5 * time.Second):
					}
					return
				}
				_, _ = w.Write(body)
			}))
			defer server.Close()

			ref := strings.TrimPrefix(server.URL, "http://") + repository + "@" + manifestDigest
			repo, err := remote.NewRepository(ref)
			require.NoError(t, err)
			repo.PlainHTTP = true
			if tc.cancel {
				body, err := repo.Fetch(ctx, layer)
				require.NoError(t, err)
				defer func() { _ = body.Close() }()
				first := make([]byte, 1)
				_, err = io.ReadFull(body, first)
				require.NoError(t, err)
				require.Equal(t, payloadBytes[:1], first)
				cancel()
				_, err = io.ReadAll(body)
				require.ErrorIs(t, err, context.Canceled)
				require.EqualValues(t, 1, layerDownloads.Load())
				return
			}

			got, err := readExportFixture(ctx, repo, manifestDigest)
			if tc.wantErr == "" {
				require.NoError(t, err)
				require.Equal(t, payloadBytes, got)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
				require.Nil(t, got)
				if tc.payload == nil {
					require.Zero(t, layerDownloads.Load())
					return
				}
			}
			require.EqualValues(t, 1, layerDownloads.Load())
		})
	}
}

// readExportFixture replays the fixture through ORAS. The loader will enforce
// export profile, reference and size policy when it becomes a production caller.
func readExportFixture(ctx context.Context, repo *remote.Repository, pin string) ([]byte, error) {
	desc, err := repo.Resolve(ctx, pin)
	if err != nil {
		return nil, err
	}
	raw, err := content.FetchAll(ctx, repo, desc)
	if err != nil {
		return nil, err
	}
	var manifest ocispec.Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return nil, err
	}
	return content.FetchAll(ctx, repo, manifest.Layers[0])
}
