// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/agent/internal/material"
)

// placeholderBundle fills each file with its own name. DiskPKIStore stores
// bytes and never parses them.
func placeholderBundle(t *testing.T) material.Bundle {
	t.Helper()
	var b material.Bundle
	for _, name := range material.FileNames() {
		require.NoError(t, b.Set(name, []byte("content of "+name)))
	}
	return b
}

type chownCall struct {
	path     string
	uid, gid int
}

func testPKIStore(t *testing.T) (*DiskPKIStore, *[]chownCall) {
	t.Helper()
	var calls []chownCall
	store := newDiskPKIStore(resolvedTempDir(t), fileOps{chown: func(path string, uid, gid int) error {
		calls = append(calls, chownCall{path: path, uid: uid, gid: gid})
		return nil
	}})
	return store, &calls
}

func TestDiskPKIStoreHonorsRootPath(t *testing.T) {
	root := t.TempDir()

	store := newDiskPKIStore(root, newDefaultFileOps())

	assert.Equal(t, filepath.Join(root, "etc", "kubernetes", "pki"), store.dir)
}

func TestDiskPKIStoreWriteThenRead(t *testing.T) {
	store, calls := testPKIStore(t)
	bundle := placeholderBundle(t)

	require.NoError(t, store.Write(&bundle))
	got, err := store.Read()

	require.NoError(t, err)
	assert.Equal(t, bundle, got)
	wantModes := map[string]os.FileMode{
		material.CACertFile:           0o644,
		material.CAKeyFile:            0o600,
		material.FrontProxyCACertFile: 0o644,
		material.FrontProxyCAKeyFile:  0o600,
		material.EtcdCACertFile:       0o644,
		material.EtcdCAKeyFile:        0o600,
		material.SAKeyFile:            0o600,
		material.SAPublicKeyFile:      0o600,
	}
	for name, want := range wantModes {
		info, err := os.Stat(filepath.Join(store.dir, name))
		require.NoError(t, err, name)
		assert.Equal(t, want, info.Mode().Perm(), name)
	}
	require.Len(t, *calls, len(wantModes))
	for _, c := range *calls {
		assert.Equal(t, 0, c.uid, c.path)
		assert.Equal(t, 0, c.gid, c.path)
	}
}

func TestDiskPKIStoreExists(t *testing.T) {
	store, _ := testPKIStore(t)
	bundle := placeholderBundle(t)

	exists, err := store.Exists()
	require.NoError(t, err)
	assert.False(t, exists, "empty directory")

	require.NoError(t, store.Write(&bundle))
	exists, err = store.Exists()
	require.NoError(t, err)
	assert.True(t, exists, "after Write")

	require.NoError(t, os.Remove(filepath.Join(store.dir, material.SAPublicKeyFile)))
	exists, err = store.Exists()
	require.NoError(t, err)
	assert.False(t, exists, "one file missing")
}

func TestDiskPKIStoreWriteFailsWhenFilesExist(t *testing.T) {
	t.Run("full set", func(t *testing.T) {
		store, _ := testPKIStore(t)
		first := placeholderBundle(t)
		require.NoError(t, store.Write(&first))
		second := placeholderBundle(t)
		second.CACert = []byte("different")

		err := store.Write(&second)

		require.ErrorIs(t, err, material.ErrExists)
		got, err := store.Read()
		require.NoError(t, err)
		assert.Equal(t, first, got, "the first material is unchanged")
	})

	t.Run("one file", func(t *testing.T) {
		store, _ := testPKIStore(t)
		existing := filepath.Join(store.dir, material.EtcdCAKeyFile)
		require.NoError(t, os.MkdirAll(filepath.Dir(existing), 0o755))
		require.NoError(t, os.WriteFile(existing, []byte("old"), 0o600))
		bundle := placeholderBundle(t)

		err := store.Write(&bundle)

		require.ErrorIs(t, err, material.ErrExists)
		assert.Contains(t, err.Error(), material.EtcdCAKeyFile)
		assert.Equal(t, []string{material.EtcdCAKeyFile}, filesUnder(t, store.dir), "nothing else is written")
	})
}

func TestDiskPKIStoreWriteRemovesPartialWriteOnFailure(t *testing.T) {
	store, _ := testPKIStore(t)
	etcdDir := filepath.Dir(filepath.Join(store.dir, material.EtcdCAKeyFile))
	fail := true
	store.ops.chown = func(path string, _, _ int) error {
		if fail && filepath.Dir(path) == etcdDir {
			return errors.New("chown failed")
		}
		return nil
	}
	bundle := placeholderBundle(t)

	err := store.Write(&bundle)

	require.ErrorContains(t, err, "writing etcd/")
	assert.Empty(t, filesUnder(t, store.dir), "a failed Write leaves no file behind")
	fail = false
	require.NoError(t, store.Write(&bundle), "a retry succeeds")
}

func TestDiskPKIStoreWriteNeverReplacesAFileCreatedAfterTheCheck(t *testing.T) {
	store, _ := testPKIStore(t)
	racing := filepath.Join(store.dir, material.SAKeyFile)
	store.ops.chown = func(path string, _, _ int) error {
		// Another writer creates sa.key after Write checked for it.
		if filepath.Dir(path) == store.dir && !fileExists(racing) {
			return os.WriteFile(racing, []byte("other writer"), 0o600)
		}
		return nil
	}
	bundle := placeholderBundle(t)

	err := store.Write(&bundle)

	require.ErrorIs(t, err, material.ErrExists)
	assert.Contains(t, err.Error(), material.SAKeyFile)
	assert.Equal(t, []string{material.SAKeyFile}, filesUnder(t, store.dir), "Write removes only its own files")
	got, err := os.ReadFile(racing)
	require.NoError(t, err)
	assert.Equal(t, "other writer", string(got), "the other writer's file is unchanged")
}

func fileExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func TestDiskPKIStoreReadRejectsSymlink(t *testing.T) {
	store, _ := testPKIStore(t)
	bundle := placeholderBundle(t)
	require.NoError(t, store.Write(&bundle))
	target := filepath.Join(t.TempDir(), "elsewhere")
	require.NoError(t, os.WriteFile(target, []byte("x"), 0o600))
	link := filepath.Join(store.dir, material.CAKeyFile)
	require.NoError(t, os.Remove(link))
	require.NoError(t, os.Symlink(target, link))

	_, err := store.Read()

	require.ErrorContains(t, err, "reading "+material.CAKeyFile+": destination is a symlink")
}

// filesUnder lists the regular files under dir, relative to it.
func filesUnder(t *testing.T, dir string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	require.NoError(t, err)
	sort.Strings(files)
	return files
}

// Exists fails, rather than reporting no material, when it can't check a
// file, so no caller writes over material it can't see.
func TestDiskPKIStoreExistsFailsWhenItCannotCheck(t *testing.T) {
	store, _ := testPKIStore(t)
	bundle := placeholderBundle(t)
	require.NoError(t, store.Write(&bundle))
	etcdDir := filepath.Join(store.dir, "etcd")
	require.NoError(t, os.RemoveAll(etcdDir))
	require.NoError(t, os.WriteFile(etcdDir, []byte("x"), 0o600))

	exists, err := store.Exists()

	require.ErrorContains(t, err, "checking "+material.EtcdCACertFile)
	assert.False(t, exists)
}

// Write refuses each of these before it writes anything.
func TestDiskPKIStoreWriteRefuses(t *testing.T) {
	tests := []struct {
		name string
		// setup returns a directory outside the store that must stay empty.
		setup    func(t *testing.T, store *DiskPKIStore, bundle *material.Bundle) string
		wantErr  error
		wantMsg  string
		wantLeft []string
	}{
		{
			name: "an empty file",
			setup: func(t *testing.T, _ *DiskPKIStore, bundle *material.Bundle) string {
				bundle.SAKey = nil
				return t.TempDir()
			},
			wantErr: material.ErrMalformed,
			wantMsg: material.SAKeyFile + " is empty",
		},
		{
			name: "a symlinked directory",
			setup: func(t *testing.T, store *DiskPKIStore, _ *material.Bundle) string {
				elsewhere := t.TempDir()
				require.NoError(t, os.MkdirAll(store.dir, 0o755))
				require.NoError(t, os.Symlink(elsewhere, filepath.Join(store.dir, "etcd")))
				return elsewhere
			},
			wantMsg:  "invalid destination " + material.EtcdCACertFile,
			wantLeft: []string{"etcd"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store, _ := testPKIStore(t)
			bundle := placeholderBundle(t)
			elsewhere := tc.setup(t, store, &bundle)

			err := store.Write(&bundle)

			require.ErrorContains(t, err, tc.wantMsg)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			}
			assert.Equal(t, tc.wantLeft, filesUnder(t, store.dir), "nothing is written")
			assert.Empty(t, filesUnder(t, elsewhere), "nothing is written through the link")
		})
	}
}

// Write fails, and writes nothing, when the PKI directory denies it. Root
// ignores these modes, so the test needs another user.
func TestDiskPKIStoreWriteFailsOnPermissions(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory modes")
	}
	tests := []struct {
		name string
		// lock returns the directory to make read-only, creating it first.
		lock    func(store *DiskPKIStore) string
		mode    os.FileMode
		wantMsg string
	}{
		{
			name:    "a directory it can't search",
			lock:    func(store *DiskPKIStore) string { return filepath.Join(store.dir, "etcd") },
			mode:    0o000,
			wantMsg: "checking " + material.EtcdCACertFile,
		},
		{
			name:    "a parent where it can't create the PKI directory",
			lock:    func(store *DiskPKIStore) string { return filepath.Dir(store.dir) },
			mode:    0o555,
			wantMsg: "creating parent directory for " + material.CACertFile,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store, _ := testPKIStore(t)
			bundle := placeholderBundle(t)
			locked := tc.lock(store)
			require.NoError(t, os.MkdirAll(locked, 0o755))
			require.NoError(t, os.Chmod(locked, tc.mode))
			t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

			err := store.Write(&bundle)

			require.ErrorContains(t, err, tc.wantMsg)
			require.NoError(t, os.Chmod(locked, 0o755))
			assert.Empty(t, filesUnder(t, store.dir), "nothing is written")
		})
	}
}
