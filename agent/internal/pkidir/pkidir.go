// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package pkidir ties kubeadm's PKI directory to one cluster, and writes files there once.
//
// kubeadm init reuses any CA or service-account key it finds in the PKI directory, so a key that another cluster
// left there would make the new cluster share it. A marker file names the cluster that owns the directory. Claim
// writes it before anything else is written there. Claim refuses a directory marked for another cluster, and an
// unmarked directory that already holds a key file. kubeadm reset removes the marker with the rest of the
// directory.
package pkidir

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// MarkerFile is the marker's path under the PKI directory. It holds the owning cluster's UUID.
const MarkerFile = "nvke-cluster"

// ErrNotOwned wraps Claim's refusals: a directory marked for another cluster, or an unmarked directory that already
// holds a key file.
var ErrNotOwned = errors.New("the PKI directory is not this cluster's")

// keyFiles are the files under the PKI directory that kubeadm init reuses: the cluster CAs and the service-account
// key pair. An unmarked directory that holds any of them came from another cluster, or from a self-signed init.
var keyFiles = []string{
	"ca.crt", "ca.key",
	"etcd/ca.crt", "etcd/ca.key",
	"front-proxy-ca.crt", "front-proxy-ca.key",
	"sa.key", "sa.pub",
}

// Claim marks dir as clusterUUID's. It succeeds on a directory already marked for clusterUUID. It refuses, with an
// error that wraps ErrNotOwned, a directory marked for another cluster, and an unmarked directory that holds any
// CA or service-account key file.
func Claim(dir, clusterUUID string) error {
	if clusterUUID == "" || strings.ContainsAny(clusterUUID, "/\n") {
		return fmt.Errorf("invalid cluster UUID %q", clusterUUID)
	}
	marker := filepath.Join(dir, MarkerFile)
	owner, err := Owner(dir)
	if err != nil {
		return err
	}
	switch owner {
	case clusterUUID:
		// WriteOnce finds the same bytes and writes nothing, but it syncs the directories, which completes any sync
		// that the attempt which wrote the marker missed, such as one a power loss cut short.
		if err := WriteOnce(marker, []byte(owner), 0o600); err != nil {
			return fmt.Errorf("syncing the cluster marker in %s: %w", dir, err)
		}
		return nil
	case "":
	default:
		return fmt.Errorf("%w: %s belongs to cluster %q, not %q", ErrNotOwned, dir, owner, clusterUUID)
	}
	for _, name := range keyFiles {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: %s already holds %s, and no cluster marker", ErrNotOwned, dir, name)
		}
	}
	if err := WriteOnce(marker, []byte(clusterUUID), 0o600); err != nil {
		// Another claim can mark the directory between the check above and this write.
		if owner, ownerErr := Owner(dir); ownerErr == nil && owner != "" && owner != clusterUUID {
			return fmt.Errorf("%w: %s belongs to cluster %q, not %q", ErrNotOwned, dir, owner, clusterUUID)
		}
		return fmt.Errorf("marking %s for cluster %s: %w", dir, clusterUUID, err)
	}
	return nil
}

// Owner returns the cluster UUID that dir is marked for, or "" when dir has no marker.
func Owner(dir string) (string, error) {
	owner, err := os.ReadFile(filepath.Join(dir, MarkerFile))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading the cluster marker in %s: %w", dir, err)
	}
	return string(owner), nil
}

// WriteOnce creates path holding data. If path exists with the same bytes it succeeds and changes nothing; with
// other bytes it fails. The data is written to a temporary file, synced and linked into place, so path never
// holds a partial file and two writers cannot both create it. Before it succeeds, even when the file already
// existed, it syncs every directory from path's up to the root, so a retry completes the syncs that a failed
// attempt missed.
func WriteOnce(path string, data []byte, perm fs.FileMode) error {
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if existing, err := os.ReadFile(path); err == nil {
		if err := sameBytes(path, existing, data); err != nil {
			return err
		}
		return SyncParents(path)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err := writeAndSync(tmp, data, perm); err != nil {
		return err
	}
	if err := os.Link(tmp.Name(), path); err != nil {
		if !errors.Is(err, fs.ErrExist) {
			return err
		}
		existing, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := sameBytes(path, existing, data); err != nil {
			return err
		}
	}
	return SyncParents(path)
}

func writeAndSync(f *os.File, data []byte, perm fs.FileMode) error {
	_, err := f.Write(data)
	if err == nil {
		err = f.Chmod(perm)
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

func sameBytes(path string, existing, data []byte) error {
	if !bytes.Equal(existing, data) {
		return fmt.Errorf("%s already exists with different content", path)
	}
	return nil
}

// SyncParents syncs each directory from the absolute path's parent up to the root, so the path's entry and any
// directories created for it survive a power loss. Callers write a handful of files per cluster, so syncing the
// whole chain is cheaper than tracking which entries an earlier attempt left unsynced.
func SyncParents(path string) error {
	for d := filepath.Dir(path); ; d = filepath.Dir(d) {
		if err := syncDirFunc(d); err != nil {
			return err
		}
		if filepath.Dir(d) == d {
			return nil
		}
	}
}

// syncDirFunc is syncDir, replaceable in tests.
var syncDirFunc = syncDir

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if closeErr := d.Close(); err == nil {
		err = closeErr
	}
	return err
}
