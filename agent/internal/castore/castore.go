// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package castore keeps a cluster's CA material in kubeadm's PKI directory, for CAs that an operator's Vault
// signs. Every file is written once: a retry that writes the same bytes succeeds, and one that writes different
// bytes fails, so a retried init reuses its key and Vault's answer instead of signing a second intermediate. The
// one exception is a Vault response that fails verification: DiscardVaultResponse moves it aside so the next
// attempt asks Vault again with the same key.
//
// A marker ties the directory to one cluster. Keys are written before their certificates, so a certificate on
// disk always has its key next to it.
package castore

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The CAs kubeadm reads, by their path under the PKI directory without the extension.
const (
	KubernetesCA = "ca"
	EtcdCA       = "etcd/ca"
	FrontProxyCA = "front-proxy-ca"
)

// stateDir holds the cluster marker and Vault's responses, beside kubeadm's files.
const stateDir = "nvke-external-pki"

// Store is one cluster's CA material under a PKI directory.
type Store struct {
	dir string
}

// Open returns the store in dir for the cluster clusterUUID. It marks a new directory as that cluster's, and
// refuses a directory marked for another cluster or one that holds CA files it did not create.
func Open(dir, clusterUUID string) (*Store, error) {
	if clusterUUID == "" || strings.ContainsAny(clusterUUID, "/\n") {
		return nil, fmt.Errorf("invalid cluster UUID %q", clusterUUID)
	}
	s := &Store{dir: dir}
	marker := filepath.Join(dir, stateDir, "cluster")
	got, err := os.ReadFile(marker)
	switch {
	case err == nil:
		if string(got) != clusterUUID {
			return nil, fmt.Errorf("%s belongs to cluster %q, not %q", dir, got, clusterUUID)
		}
		// Rewriting the same bytes completes any directory sync that the attempt which wrote the marker missed.
		if err := writeOnce(marker, got, 0o600); err != nil {
			return nil, fmt.Errorf("syncing the cluster marker in %s: %w", dir, err)
		}
		return s, nil
	case !errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("reading cluster marker: %w", err)
	}
	for _, name := range []string{KubernetesCA, EtcdCA, FrontProxyCA} {
		for _, ext := range []string{".key", ".crt"} {
			if _, err := os.Lstat(filepath.Join(dir, name+ext)); !errors.Is(err, fs.ErrNotExist) {
				return nil, fmt.Errorf("%s already holds %s%s, not written by this store", dir, name, ext)
			}
		}
	}
	if err := writeOnce(marker, []byte(clusterUUID), 0o600); err != nil {
		return nil, fmt.Errorf("marking %s for cluster %s: %w", dir, clusterUUID, err)
	}
	return s, nil
}

// Key returns the CA's private key PEM, or an error wrapping fs.ErrNotExist if none is stored.
func (s *Store) Key(name string) ([]byte, error) { return s.read(name, name+".key") }

// WriteKey stores the CA's private key PEM, readable only by its owner.
func (s *Store) WriteKey(name string, keyPEM []byte) error {
	return s.write(name, name+".key", keyPEM, 0o600)
}

// VaultResponse returns Vault's stored signing response for the CA, or an error wrapping fs.ErrNotExist.
func (s *Store) VaultResponse(name string) ([]byte, error) {
	return s.read(name, filepath.Join(stateDir, responseFile(name)))
}

// WriteVaultResponse stores Vault's signing response for the CA before it is checked, so a retry checks the same
// answer again instead of asking Vault for another certificate.
func (s *Store) WriteVaultResponse(name string, response []byte) error {
	return s.write(name, filepath.Join(stateDir, responseFile(name)), response, 0o600)
}

// DiscardVaultResponse moves the CA's stored Vault response aside, so the next attempt asks Vault again with the
// same key. Call it only when the response fails verification. It refuses once the CA's certificate is stored,
// because the response has then been accepted. The rejected response is kept beside the others for debugging.
func (s *Store) DiscardVaultResponse(name string) error {
	if err := checkName(name); err != nil {
		return err
	}
	if _, err := s.Cert(name); err == nil {
		return fmt.Errorf("discarding the Vault response for %s: its certificate is already stored", name)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	src, err := filepath.Abs(filepath.Join(s.dir, stateDir, responseFile(name)))
	if err != nil {
		return err
	}
	// Link then remove, so an existing rejected file is never overwritten.
	dst := fmt.Sprintf("%s.rejected-%d.json", strings.TrimSuffix(src, ".json"), time.Now().UnixNano())
	if err := os.Link(src, dst); err == nil {
		if err := os.Remove(src); err != nil {
			return fmt.Errorf("discarding the Vault response for %s: %w", name, err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("discarding the Vault response for %s: %w", name, err)
	}
	// Also reached when no response is stored, so a retry completes the sync that a failed attempt missed.
	return syncParents(src)
}

// Cert returns the CA's certificate PEM, or an error wrapping fs.ErrNotExist if none is stored.
func (s *Store) Cert(name string) ([]byte, error) { return s.read(name, name+".crt") }

// WriteCert stores the CA's certificate PEM. The CA's key must already be stored.
func (s *Store) WriteCert(name string, certPEM []byte) error {
	if _, err := s.Key(name); err != nil {
		return fmt.Errorf("writing %s.crt before its key: %w", name, err)
	}
	return s.write(name, name+".crt", certPEM, 0o644)
}

func (s *Store) read(name, rel string) ([]byte, error) {
	if err := checkName(name); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(s.dir, rel))
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", rel, err)
	}
	return data, nil
}

func (s *Store) write(name, rel string, data []byte, perm fs.FileMode) error {
	if err := checkName(name); err != nil {
		return err
	}
	if len(data) == 0 {
		return fmt.Errorf("refusing to write an empty %s", rel)
	}
	if err := writeOnce(filepath.Join(s.dir, rel), data, perm); err != nil {
		return fmt.Errorf("writing %s: %w", rel, err)
	}
	return nil
}

func checkName(name string) error {
	switch name {
	case KubernetesCA, EtcdCA, FrontProxyCA:
		return nil
	}
	return fmt.Errorf("unknown CA %q", name)
}

// responseFile names a CA's response file: etcd/ca becomes etcd-ca.json.
func responseFile(name string) string { return strings.ReplaceAll(name, "/", "-") + ".json" }

// writeOnce creates path holding data. If path exists with the same bytes it succeeds and changes nothing; with
// other bytes it fails. The data is written to a temporary file, synced and linked into place, so path never
// holds a partial file and two writers cannot both create it. Before it succeeds, even when the file already
// existed, it syncs every directory from path's up to the root, so a retry completes the syncs that a failed
// attempt missed.
func writeOnce(path string, data []byte, perm fs.FileMode) error {
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if existing, err := os.ReadFile(path); err == nil {
		if err := sameBytes(path, existing, data); err != nil {
			return err
		}
		return syncParents(path)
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
	return syncParents(path)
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

// syncParents syncs each directory from the absolute path's parent up to the root, so the path's entry and any
// directories created for it survive a power loss. The store writes a handful of files per cluster, so syncing
// the whole chain is cheaper than tracking which entries an earlier attempt left unsynced.
func syncParents(path string) error {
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
