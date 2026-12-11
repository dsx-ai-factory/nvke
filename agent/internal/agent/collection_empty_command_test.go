// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
	nvkeutils "github.com/dsx-ai-factory/nvke/agent/pkg/utils"
)

// TestInstallCollectionWithoutInstallCmdRunsInstallScript is the operator
// path: InstallCollection fetches a collection JSON that names a bundle and
// leaves installCmd out. The documented bundle server URL has a trailing
// slash, so the archive downloads, and the install runs ./install.sh.
func TestInstallCollectionWithoutInstallCmdRunsInstallScript(t *testing.T) {
	const bundlePath = "nke_bundles/kubeadm.tgz"
	collection := []byte(`{"bundles":[{"name":"kubeadm","version":"1.2.3"}]}`)
	index := []byte(`{"kubeadm":{"entries":[{"arch":"amd64","path":"` + bundlePath + `","version":"1.2.3"}]}}`)
	archive := installScriptArchive(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/collection.json":
			_, _ = w.Write(collection)
		case "/index.json":
			_, _ = w.Write(index)
		case "/" + bundlePath:
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	// The flag example is a base with a trailing slash. Relative index paths
	// then download. A missing slash is a different bug.
	base := srv.URL + "/"
	source, err := nvkeutils.ParseBundleSourceURI(base)
	require.NoError(t, err)

	var mu sync.Mutex
	var commands []string
	server := &NodeAgentServer{
		Runner: &MockRunner{
			Runners: []runner{
				func(name string, _ []string, _ *nvkeutils.CommandOptions) (bool, []byte, error) {
					mu.Lock()
					commands = append(commands, name)
					mu.Unlock()
					return true, nil, nil
				},
			},
		},
		Persister:       &MockPersister{},
		NodeStatus:      &NodeStatus{Architecture: "amd64"},
		BundleServerURL: base,
		BundleIndexFile: srv.URL + "/index.json",
		BundleSource:    source,
	}
	t.Cleanup(func() {
		matches, _ := filepath.Glob(filepath.Join(os.TempDir(), "kubeadm_1.2.3-*"))
		for _, dir := range matches {
			_ = os.RemoveAll(dir)
		}
	})

	resp, err := server.InstallCollection(context.Background(), &pb.InstallCollectionRequest{
		CollectionURL: srv.URL + "/collection.json",
	})
	require.NoError(t, err)
	require.NotNil(t, resp)

	require.Eventually(t, func() bool {
		entries := server.GetBundleStatusByRequestID(resp.RequestId)
		return len(entries) == 1 && entries[0].Status == SuccessStatus
	}, 5*time.Second, 20*time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	assert.Contains(t, commands, "./install.sh")
}

func installScriptArchive(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	body := []byte("#!/bin/sh\nexit 0\n")
	hdr := &tar.Header{Name: "bundle/install.sh", Mode: 0o755, Size: int64(len(body))}
	require.NoError(t, tw.WriteHeader(hdr))
	_, err := tw.Write(body)
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	return buf.Bytes()
}
