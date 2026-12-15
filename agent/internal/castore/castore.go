// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package castore keeps a cluster's CA material in kubeadm's PKI directory, for CAs that an operator's Vault
// signs. Every file is written once: a retry that writes the same bytes succeeds, and one that writes different
// bytes fails, so a retried init reuses its key and Vault's answer instead of signing a second intermediate. The
// one exception is a Vault response that fails verification: DiscardVaultResponse moves it aside so the next
// attempt asks Vault again with the same key.
//
// pkidir ties the directory to one cluster, and writes each file. Keys are written before their certificates, so
// a certificate on disk always has its key next to it.
package castore

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dsx-ai-factory/nvke/agent/internal/pkidir"
)

// The CAs kubeadm reads, by their path under the PKI directory without the extension.
const (
	KubernetesCA = "ca"
	EtcdCA       = "etcd/ca"
	FrontProxyCA = "front-proxy-ca"
)

// stateDir holds Vault's responses, beside kubeadm's files.
const stateDir = "nvke-external-pki"

// Store is one cluster's CA material under a PKI directory.
type Store struct {
	dir string
}

// Open returns the store in dir for the cluster clusterUUID. It claims dir for that cluster with pkidir.Claim,
// which refuses a directory marked for another cluster or one that already holds CA files.
func Open(dir, clusterUUID string) (*Store, error) {
	if err := pkidir.Claim(dir, clusterUUID); err != nil {
		return nil, err
	}
	return &Store{dir: dir}, nil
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
	// Also reached when no response is stored, so a retry completes the sync that a failed attempt missed. With no
	// response directory, no response was ever stored and there is nothing to sync.
	if _, err := os.Stat(filepath.Dir(src)); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return pkidir.SyncParents(src)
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
	if err := pkidir.WriteOnce(filepath.Join(s.dir, rel), data, perm); err != nil {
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
