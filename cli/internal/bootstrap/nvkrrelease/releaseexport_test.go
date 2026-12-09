// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nvkrrelease

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/registry/remote"
)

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
		name          string
		manifest      []byte
		payload       []byte
		manifestLimit int64
		layerLimit    int64
		tag           bool
		cancel        bool
		wantErr       string
		wantDownloads int32
	}{
		{
			name: "pinned bytes", manifest: manifestBytes, payload: payloadBytes,
			wantDownloads: 1,
		},
		{
			name: "mutable tag", tag: true, wantErr: "requires a digest",
		},
		{
			name:     "manifest digest mismatch",
			manifest: bytes.Replace(manifestBytes, []byte("layers"), []byte("layerz"), 1),
			wantErr:  "mismatched digest",
		},
		{
			name: "layer digest mismatch", manifest: manifestBytes,
			payload: bytes.Replace(payloadBytes, []byte("example"), []byte("changed"), 1),
			wantErr: "mismatched digest", wantDownloads: 1,
		},
		{
			name: "manifest exceeds bound", manifest: manifestBytes,
			manifestLimit: int64(len(manifestBytes) - 1), wantErr: "manifest exceeds limit",
		},
		{
			name: "layer exceeds bound", manifest: manifestBytes,
			layerLimit: int64(len(payloadBytes) - 1), wantErr: "layer exceeds limit",
		},
		{
			name: "canceled while reading layer", manifest: manifestBytes, cancel: true,
			wantErr: "context canceled", wantDownloads: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var manifestDownloads, layerDownloads atomic.Int32
			var requests atomic.Int32

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				var body []byte
				switch r.URL.Path {
				case "/v2" + repository + "/manifests/" + manifestDigest:
					if r.Method == http.MethodGet {
						manifestDownloads.Add(1)
					}
					w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
					w.Header().Set("Docker-Content-Digest", manifestDigest)
					body = tc.manifest
				case "/v2" + repository + "/blobs/" + layer.Digest.String():
					layerDownloads.Add(1)
					if tc.cancel {
						cancel()
						<-r.Context().Done()
						return
					}
					w.Header().Set("Content-Type", "application/octet-stream")
					w.Header().Set("Docker-Content-Digest", layer.Digest.String())
					body = tc.payload
				default:
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				if r.Method == http.MethodGet {
					_, _ = w.Write(body)
				}
			}))
			defer server.Close()

			ref := strings.TrimPrefix(server.URL, "http://") + repository + "@" + manifestDigest
			if tc.tag {
				ref = strings.TrimPrefix(server.URL, "http://") + repository + ":latest"
			}
			manifestLimit, layerLimit := tc.manifestLimit, tc.layerLimit
			if manifestLimit == 0 {
				manifestLimit = int64(len(manifestBytes))
			}
			if layerLimit == 0 {
				layerLimit = layer.Size
			}
			got, err := readExportFixture(ctx, ref, manifestLimit, layerLimit)
			if tc.wantErr == "" {
				require.NoError(t, err)
				require.Equal(t, payloadBytes, got)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
				require.Nil(t, got)
			}
			require.Equal(t, tc.wantDownloads, layerDownloads.Load())
			if tc.manifestLimit != 0 {
				require.Zero(t, manifestDownloads.Load())
			}
			if tc.tag {
				require.Zero(t, requests.Load())
			}
		})
	}
}

// readExportFixture exercises the existing ORAS transport with an explicit
// bound. Fixture calls use plain HTTP to reach a test-owned loopback server.
func readExportFixture(ctx context.Context, ref string, maxManifest, maxLayer int64) ([]byte, error) {
	repo, err := remote.NewRepository(ref)
	if err != nil {
		return nil, err
	}
	repo.PlainHTTP = true
	pin, err := repo.Reference.Digest()
	if err != nil {
		return nil, fmt.Errorf("export reference requires a digest: %w", err)
	}

	desc, err := repo.Resolve(ctx, pin.String())
	if err != nil {
		return nil, err
	}
	if desc.Size > maxManifest {
		return nil, fmt.Errorf("export manifest exceeds limit of %d bytes", maxManifest)
	}
	raw, err := content.FetchAll(ctx, repo, desc)
	if err != nil {
		return nil, err
	}
	var manifest ocispec.Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return nil, err
	}
	if len(manifest.Layers) != 1 {
		return nil, fmt.Errorf("expected one export layer, got %d", len(manifest.Layers))
	}
	layer := manifest.Layers[0]
	if layer.Size > maxLayer {
		return nil, fmt.Errorf("export layer exceeds limit of %d bytes", maxLayer)
	}
	return content.FetchAll(ctx, repo, layer)
}
