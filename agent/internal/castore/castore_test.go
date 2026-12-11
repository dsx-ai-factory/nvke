// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package castore

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const cluster = "4f6c1c1e-0000-4000-8000-000000000001"

func open(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := Open(dir, cluster)
	require.NoError(t, err)
	return s
}

func TestOpenMarksNewDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pki")

	open(t, dir)

	marker, err := os.ReadFile(filepath.Join(dir, stateDir, "cluster"))
	require.NoError(t, err)
	assert.Equal(t, cluster, string(marker))
	open(t, dir) // reopening for the same cluster succeeds
}

func TestOpenRefuses(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(t *testing.T, dir string)
		uuid    string
		wantErr string
	}{
		{name: "empty cluster UUID", uuid: "", wantErr: "invalid cluster UUID"},
		{name: "cluster UUID with a slash", uuid: "a/b", wantErr: "invalid cluster UUID"},
		{
			name:    "directory of another cluster",
			setup:   func(t *testing.T, dir string) { open(t, dir) },
			uuid:    "another-cluster",
			wantErr: "belongs to cluster",
		},
		{
			name: "kubeadm's self-signed CA already there",
			setup: func(t *testing.T, dir string) {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "ca.crt"), []byte("x"), 0o644))
			},
			uuid:    cluster,
			wantErr: "already holds ca.crt",
		},
		{
			name: "etcd CA key already there",
			setup: func(t *testing.T, dir string) {
				require.NoError(t, os.MkdirAll(filepath.Join(dir, "etcd"), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "etcd", "ca.key"), []byte("x"), 0o600))
			},
			uuid:    cluster,
			wantErr: "already holds etcd/ca.key",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if tt.setup != nil {
				tt.setup(t, dir)
			}

			_, err := Open(dir, tt.uuid)

			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestWritesAreCreateOnce(t *testing.T) {
	writes := []struct {
		name  string
		write func(*Store, string, []byte) error
		read  func(*Store, string) ([]byte, error)
		path  string
		perm  fs.FileMode
	}{
		{name: "key", write: (*Store).WriteKey, read: (*Store).Key, path: "etcd/ca.key", perm: 0o600},
		{name: "response", write: (*Store).WriteVaultResponse, read: (*Store).VaultResponse, path: stateDir + "/etcd-ca.json", perm: 0o600},
		{name: "cert", write: (*Store).WriteCert, read: (*Store).Cert, path: "etcd/ca.crt", perm: 0o644},
	}
	for _, w := range writes {
		t.Run(w.name, func(t *testing.T) {
			dir := t.TempDir()
			s := open(t, dir)
			require.NoError(t, s.WriteKey(EtcdCA, []byte("key")), "a cert needs its key first")

			data := []byte(w.name + " content")
			if w.name == "key" {
				data = []byte("key")
			}
			require.NoError(t, w.write(s, EtcdCA, data))
			require.NoError(t, w.write(s, EtcdCA, data), "rewriting the same bytes is a retry and succeeds")
			assert.ErrorContains(t, w.write(s, EtcdCA, []byte("other")), "already exists with different content")

			got, err := w.read(s, EtcdCA)
			require.NoError(t, err)
			assert.Equal(t, data, got)
			info, err := os.Stat(filepath.Join(dir, w.path))
			require.NoError(t, err)
			assert.Equal(t, w.perm, info.Mode().Perm())
		})
	}
}

func TestWriteCertNeedsKey(t *testing.T) {
	s := open(t, t.TempDir())

	err := s.WriteCert(KubernetesCA, []byte("cert"))

	require.ErrorIs(t, err, fs.ErrNotExist)
	assert.ErrorContains(t, err, "before its key")
}

func TestReadMissingIsNotExist(t *testing.T) {
	s := open(t, t.TempDir())

	for _, read := range []func(*Store, string) ([]byte, error){(*Store).Key, (*Store).VaultResponse, (*Store).Cert} {
		_, err := read(s, FrontProxyCA)
		assert.ErrorIs(t, err, fs.ErrNotExist)
	}
}

func TestRefusesUnknownCAAndEmptyData(t *testing.T) {
	s := open(t, t.TempDir())

	assert.ErrorContains(t, s.WriteKey("../ca", []byte("key")), `unknown CA "../ca"`)
	_, err := s.Key("sa")
	assert.ErrorContains(t, err, `unknown CA "sa"`)
	assert.ErrorContains(t, s.WriteKey(KubernetesCA, nil), "refusing to write an empty ca.key")
}

func TestNoTemporaryFilesLeft(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	require.NoError(t, s.WriteKey(KubernetesCA, []byte("key")))
	require.Error(t, s.WriteKey(KubernetesCA, []byte("other")))

	leftovers, err := filepath.Glob(filepath.Join(dir, ".tmp-*"))
	require.NoError(t, err)
	assert.Empty(t, leftovers)
}

// failFirstSync makes the next directory sync fail and records the directories synced after it.
func failFirstSync(t *testing.T) *[]string {
	t.Helper()
	var synced []string
	failOnce := true
	syncDirFunc = func(dir string) error {
		if failOnce {
			failOnce = false
			return errors.New("injected sync failure")
		}
		synced = append(synced, dir)
		return syncDir(dir)
	}
	t.Cleanup(func() { syncDirFunc = syncDir })
	return &synced
}

func TestRetrySyncsWhatAFailedWriteMissed(t *testing.T) {
	base := t.TempDir()
	pki := filepath.Join(base, "pki")
	s := open(t, pki)
	synced := failFirstSync(t)

	require.Error(t, s.WriteKey(EtcdCA, []byte("key")), "the first directory sync fails")
	require.NoError(t, s.WriteKey(EtcdCA, []byte("key")), "a retry with the same bytes succeeds")
	for _, dir := range []string{filepath.Join(pki, "etcd"), pki, base, "/"} {
		assert.Contains(t, *synced, dir, "the retry syncs every directory up to the root")
	}
	assert.Error(t, s.WriteKey(EtcdCA, []byte("other")), "different bytes still fail")
}

func TestOpenRetrySyncsTheMarker(t *testing.T) {
	pki := filepath.Join(t.TempDir(), "pki")
	synced := failFirstSync(t)

	_, err := Open(pki, cluster)
	require.Error(t, err, "the first directory sync fails")
	open(t, pki)
	assert.Contains(t, *synced, filepath.Join(pki, stateDir), "the retry syncs the marker's directory")
	assert.Contains(t, *synced, pki, "the retry syncs the PKI directory")
	_, err = Open(pki, "another-cluster")
	assert.ErrorContains(t, err, "belongs to cluster", "another cluster is still refused")
}

func TestDiscardVaultResponse(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	require.NoError(t, s.WriteVaultResponse(EtcdCA, []byte("bad")))

	require.NoError(t, s.DiscardVaultResponse(EtcdCA))

	_, err := s.VaultResponse(EtcdCA)
	require.ErrorIs(t, err, fs.ErrNotExist)
	rejected, err := filepath.Glob(filepath.Join(dir, stateDir, "etcd-ca.rejected-*.json"))
	require.NoError(t, err)
	require.Len(t, rejected, 1)
	got, err := os.ReadFile(rejected[0])
	require.NoError(t, err)
	assert.Equal(t, "bad", string(got), "the rejected response is kept")
	require.NoError(t, s.WriteVaultResponse(EtcdCA, []byte("good")), "a new response can be stored")
	require.NoError(t, s.DiscardVaultResponse(FrontProxyCA), "discarding a missing response succeeds")
}

func TestDiscardVaultResponseRefusesAfterCert(t *testing.T) {
	s := open(t, t.TempDir())
	require.NoError(t, s.WriteKey(KubernetesCA, []byte("key")))
	require.NoError(t, s.WriteVaultResponse(KubernetesCA, []byte("response")))
	require.NoError(t, s.WriteCert(KubernetesCA, []byte("cert")))

	assert.ErrorContains(t, s.DiscardVaultResponse(KubernetesCA), "certificate is already stored")
	_, err := s.VaultResponse(KubernetesCA)
	assert.NoError(t, err, "an accepted response stays")
}
