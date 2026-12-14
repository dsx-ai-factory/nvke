// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package pkidir

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const cluster = "4f6c1c1e-0000-4000-8000-000000000001"

func TestClaimMarksNewDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pki")

	require.NoError(t, Claim(dir, cluster))

	owner, err := Owner(dir)
	require.NoError(t, err)
	assert.Equal(t, cluster, owner)
	info, err := os.Stat(filepath.Join(dir, MarkerFile))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	require.NoError(t, Claim(dir, cluster), "claiming again for the same cluster succeeds")
}

func TestOwnerOfAnUnmarkedDirectory(t *testing.T) {
	owner, err := Owner(t.TempDir())

	require.NoError(t, err)
	assert.Empty(t, owner)
}

func TestClaimRefusesInvalidClusterUUIDs(t *testing.T) {
	for _, uuid := range []string{"", "a/b", "a\nb"} {
		assert.ErrorContains(t, Claim(t.TempDir(), uuid), "invalid cluster UUID", "%q", uuid)
	}
}

func TestClaimRefusesADirectoryOfAnotherCluster(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, Claim(dir, cluster))

	err := Claim(dir, "another-cluster")

	require.ErrorIs(t, err, ErrNotOwned)
	assert.ErrorContains(t, err, "belongs to cluster")
}

// Each CA and service-account file that kubeadm init reuses blocks a claim on an unmarked directory.
func TestClaimRefusesAnUnmarkedDirectoryWithKeyFiles(t *testing.T) {
	for _, name := range keyFiles {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, name)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, []byte("x"), 0o600))

			err := Claim(dir, cluster)

			require.ErrorIs(t, err, ErrNotOwned)
			assert.ErrorContains(t, err, "already holds "+name)
			_, err = os.Stat(filepath.Join(dir, MarkerFile))
			assert.ErrorIs(t, err, os.ErrNotExist, "a refused claim writes no marker")
		})
	}
}

// Of two claims for different clusters on an unmarked directory, one wins and the other is refused with
// ErrNotOwned, whichever order they run in.
func TestConcurrentClaims(t *testing.T) {
	for range 50 {
		dir := t.TempDir()
		errs := make(chan error, 2)
		for _, id := range []string{cluster, "another-cluster"} {
			go func() { errs <- Claim(dir, id) }()
		}
		first, second := <-errs, <-errs
		failed := first
		if first == nil {
			failed = second
		} else {
			require.NoError(t, second, "one claim wins")
		}
		require.ErrorIs(t, failed, ErrNotOwned)
	}
}

func TestWriteOnce(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "etcd", "ca.key")

	require.NoError(t, WriteOnce(path, []byte("key"), 0o600))
	require.NoError(t, WriteOnce(path, []byte("key"), 0o600), "rewriting the same bytes is a retry and succeeds")
	assert.ErrorContains(t, WriteOnce(path, []byte("other"), 0o600), "already exists with different content")

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "key", string(got))
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	leftovers, err := filepath.Glob(filepath.Join(dir, "etcd", ".tmp-*"))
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
	path := filepath.Join(pki, "etcd", "ca.key")
	synced := failFirstSync(t)

	require.Error(t, WriteOnce(path, []byte("key"), 0o600), "the first directory sync fails")
	require.NoError(t, WriteOnce(path, []byte("key"), 0o600), "a retry with the same bytes succeeds")
	for _, dir := range []string{filepath.Join(pki, "etcd"), pki, base, "/"} {
		assert.Contains(t, *synced, dir, "the retry syncs every directory up to the root")
	}
	assert.Error(t, WriteOnce(path, []byte("other"), 0o600), "different bytes still fail")
}

func TestClaimRetrySyncsTheMarker(t *testing.T) {
	base := t.TempDir()
	pki := filepath.Join(base, "pki")
	synced := failFirstSync(t)

	require.Error(t, Claim(pki, cluster), "the first directory sync fails")
	require.NoError(t, Claim(pki, cluster))
	assert.Contains(t, *synced, pki, "the retry syncs the PKI directory")
	assert.Contains(t, *synced, base, "the retry syncs the PKI directory's parent")
	assert.ErrorIs(t, Claim(pki, "another-cluster"), ErrNotOwned, "another cluster is still refused")
}
