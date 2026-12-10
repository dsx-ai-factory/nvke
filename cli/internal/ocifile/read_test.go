// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ocifile

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/content/oci"
	"oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/registry/remote"
)

func TestRead(t *testing.T) {
	const repository = "files"
	fileBytes := []byte{0x00, 0xff, 'f', '\r', '\n'}
	for _, tc := range []struct {
		name            string
		payload         []byte
		maxBytes        int64
		tag             bool
		extraLayer      bool
		largeManifest   bool
		corruptLayer    bool
		corruptManifest bool
		cancel          bool
		wantErr         error
		wantError       string
		wantLayerReads  int32
	}{
		{name: "arbitrary bytes", payload: fileBytes, maxBytes: int64(len(fileBytes)), wantLayerReads: 1},
		{name: "empty file", payload: []byte{}, maxBytes: 1, wantLayerReads: 1},
		{name: "tag", tag: true, maxBytes: 1, wantError: "requires a valid manifest digest"},
		{name: "invalid limit", wantError: "size limit must be positive"},
		{name: "manifest exceeds bound", maxBytes: 1, largeManifest: true, wantError: "manifest size"},
		{name: "payload exceeds bound", payload: fileBytes, maxBytes: 1, wantError: "layer size"},
		{name: "multiple layers", maxBytes: 1, extraLayer: true, wantError: "exactly one layer"},
		{name: "manifest digest mismatch", maxBytes: 1, corruptManifest: true, wantErr: content.ErrMismatchedDigest},
		{name: "payload digest mismatch", payload: fileBytes, maxBytes: 10, corruptLayer: true, wantErr: content.ErrMismatchedDigest, wantLayerReads: 1},
		{name: "cancel while reading payload", payload: fileBytes, maxBytes: 10, cancel: true, wantErr: context.Canceled, wantLayerReads: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			layer := content.NewDescriptorFromBytes("application/octet-stream", tc.payload)
			manifest := ocispec.Manifest{
				Versioned: specs.Versioned{SchemaVersion: 2},
				MediaType: ocispec.MediaTypeImageManifest,
				Config:    content.NewDescriptorFromBytes(ocispec.MediaTypeImageConfig, []byte("{}")),
				Layers:    []ocispec.Descriptor{layer},
			}
			if tc.extraLayer {
				manifest.Layers = append(manifest.Layers, layer)
			}
			raw, err := json.Marshal(manifest)
			require.NoError(t, err)
			desc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, raw)
			payload := tc.payload
			if tc.corruptLayer {
				payload = append([]byte(nil), payload...)
				payload[0] ^= 1
			}
			if tc.corruptManifest {
				raw[0] = '['
			}

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			layerPath := "/v2/" + repository + "/blobs/" + layer.Digest.String()
			var requests, manifests, layers atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				switch r.URL.Path {
				case "/v2/" + repository + "/manifests/" + desc.Digest.String():
					w.Header().Set("Content-Type", desc.MediaType)
					w.Header().Set("Docker-Content-Digest", desc.Digest.String())
					size := desc.Size
					if tc.largeManifest {
						size = maxManifestBytes + 1
					}
					w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
					if r.Method == http.MethodGet {
						manifests.Add(1)
						_, _ = w.Write(raw)
					}
				case layerPath:
					layers.Add(1)
					w.Header().Set("Content-Type", "application/octet-stream")
					w.Header().Set("Docker-Content-Digest", layer.Digest.String())
					w.Header().Set("Content-Length", strconv.FormatInt(layer.Size, 10))
					if tc.cancel {
						_, _ = w.Write(payload[:1])
						if err := http.NewResponseController(w).Flush(); err != nil {
							return
						}
						select {
						case <-r.Context().Done():
						case <-time.After(5 * time.Second):
						}
						return
					}
					_, _ = w.Write(payload)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			repo, err := remote.NewRepository(strings.TrimPrefix(server.URL, "http://") + "/" + repository)
			require.NoError(t, err)
			repo.PlainHTTP = true
			if tc.cancel {
				repo.Client = cancelOnLayerRead{Client: server.Client(), path: layerPath, cancel: cancel}
			}
			ref := desc.Digest.String()
			if tc.tag {
				ref = "latest"
			}
			file, err := Read(ctx, repo, ref, tc.maxBytes)
			switch {
			case tc.wantErr != nil:
				require.ErrorIs(t, err, tc.wantErr)
			case tc.wantError != "":
				require.ErrorContains(t, err, tc.wantError)
			default:
				require.NoError(t, err)
				require.Equal(t, manifest, file.Manifest)
				require.Equal(t, tc.payload, file.Bytes)
			}
			require.Equal(t, tc.wantLayerReads, layers.Load())
			if tc.tag || tc.maxBytes == 0 {
				require.Zero(t, requests.Load())
			}
			if tc.largeManifest {
				require.Zero(t, manifests.Load())
			}
		})
	}
}

func TestReadManifestBelowLayoutIndex(t *testing.T) {
	ctx := t.Context()
	layout := fstest.MapFS{
		ocispec.ImageLayoutFile: {Data: []byte(`{"imageLayoutVersion":"1.0.0"}`)},
	}
	addBlob := func(mediaType string, data []byte) ocispec.Descriptor {
		desc := content.NewDescriptorFromBytes(mediaType, data)
		layout[path.Join("blobs", desc.Digest.Algorithm().String(), desc.Digest.Encoded())] = &fstest.MapFile{Data: data}
		return desc
	}
	payload := []byte("a file in an OCI layout")
	layer := addBlob("application/octet-stream", payload)
	config := addBlob(ocispec.MediaTypeImageConfig, []byte("{}"))
	manifest := ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    config,
		Layers:    []ocispec.Descriptor{layer},
	}
	raw, err := json.Marshal(manifest)
	require.NoError(t, err)
	pin := addBlob(manifest.MediaType, raw)
	index := ocispec.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageIndex,
		Manifests: []ocispec.Descriptor{pin},
	}
	raw, err = json.Marshal(index)
	require.NoError(t, err)
	index.Manifests = []ocispec.Descriptor{addBlob(index.MediaType, raw)}
	raw, err = json.Marshal(index)
	require.NoError(t, err)
	layout[ocispec.ImageIndexFile] = &fstest.MapFile{Data: raw}

	store, err := oci.NewFromFS(ctx, layout)
	require.NoError(t, err)
	file, err := Read(ctx, store, pin.Digest.String(), int64(len(payload)))
	require.NoError(t, err)
	require.Equal(t, File{Bytes: payload, Manifest: manifest}, file)

	_, err = Read(ctx, store, content.NewDescriptorFromBytes("", []byte("absent")).Digest.String(), 1)
	require.ErrorIs(t, err, errdef.ErrNotFound)
}

func TestReadRejectsInvalidManifest(t *testing.T) {
	const invalidLayer = `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","layers":[{"digest":"invalid","size":1}]}`
	for _, tc := range []struct {
		name        string
		raw         string
		mediaType   string
		wrongDigest bool
		wantError   string
	}{
		{name: "wrong resolved digest", raw: invalidLayer, wrongDigest: true, wantError: "resolved to digest"},
		{name: "wrong descriptor media type", raw: invalidLayer, mediaType: ocispec.MediaTypeImageIndex, wantError: "descriptor has media type"},
		{name: "malformed JSON", raw: "{", mediaType: ocispec.MediaTypeImageManifest, wantError: "decoding OCI file manifest"},
		{name: "wrong manifest media type", raw: `{"mediaType":"application/vnd.docker.distribution.manifest.v2+json"}`, mediaType: ocispec.MediaTypeImageManifest, wantError: "manifest has media type"},
		{name: "invalid layer digest", raw: invalidLayer, mediaType: ocispec.MediaTypeImageManifest, wantError: "invalid OCI file layer digest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			desc := content.NewDescriptorFromBytes(tc.mediaType, []byte(tc.raw))
			pin := desc.Digest
			if tc.wrongDigest {
				pin = content.NewDescriptorFromBytes("", []byte("different")).Digest
			}
			_, err := Read(t.Context(), manifestTarget{desc: desc, raw: tc.raw}, pin.String(), 1)
			require.ErrorContains(t, err, tc.wantError)
		})
	}
}

type manifestTarget struct {
	desc ocispec.Descriptor
	raw  string
}

func (s manifestTarget) Resolve(context.Context, string) (ocispec.Descriptor, error) {
	return s.desc, nil
}

func (s manifestTarget) Fetch(_ context.Context, desc ocispec.Descriptor) (io.ReadCloser, error) {
	if desc.Digest != s.desc.Digest {
		return nil, errdef.ErrNotFound
	}
	return io.NopCloser(strings.NewReader(s.raw)), nil
}

func (s manifestTarget) Exists(_ context.Context, desc ocispec.Descriptor) (bool, error) {
	return desc.Digest == s.desc.Digest, nil
}

type cancelOnLayerRead struct {
	*http.Client
	path   string
	cancel context.CancelFunc
}

func (c cancelOnLayerRead) Do(request *http.Request) (*http.Response, error) {
	response, err := c.Client.Do(request)
	if err == nil && request.URL.Path == c.path {
		response.Body = cancelAfterRead{ReadCloser: response.Body, cancel: c.cancel}
	}
	return response, err
}

type cancelAfterRead struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (r cancelAfterRead) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if n > 0 {
		r.cancel()
	}
	return n, err
}
