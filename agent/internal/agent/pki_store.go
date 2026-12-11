// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/dsx-ai-factory/nvke/agent/internal/material"
)

// kubeadmPKIDir is kubeadm's default certificate directory.
const kubeadmPKIDir = "/etc/kubernetes/pki"

// kubeadm's modes for the shared material: certutil.WriteCert writes the
// .crt files with 0644, and keyutil.WriteKey writes every other file, private
// keys and sa.pub, with 0600. Both create missing directories with 0755.
const (
	pkiKeyMode  os.FileMode = 0o600
	pkiCertMode os.FileMode = 0o644
	pkiDirMode  os.FileMode = 0o755
)

// DiskPKIStore is the material.PKIStore for a node's PKI directory. Files are
// owned by root, as kubeadm writes them.
type DiskPKIStore struct {
	dir string
	ops fileOps
}

var _ material.PKIStore = (*DiskPKIStore)(nil)

// newDiskPKIStore returns the store for /etc/kubernetes/pki under rootPath,
// the agent's RootPath.
func newDiskPKIStore(rootPath string, ops fileOps) *DiskPKIStore {
	return &DiskPKIStore{dir: filepath.Join(rootPath, kubeadmPKIDir), ops: ops}
}

func (s *DiskPKIStore) path(name string) string {
	return filepath.Join(s.dir, filepath.FromSlash(name))
}

// Exists reports whether all eight files of the shared material are present.
func (s *DiskPKIStore) Exists() (bool, error) {
	for _, name := range material.FileNames() {
		if _, err := os.Lstat(s.path(name)); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return false, nil
			}
			return false, fmt.Errorf("checking %s: %w", name, err)
		}
	}
	return true, nil
}

// Read returns the shared material. It fails when a file is missing, is a
// symlink, or has a symlink in its parent path.
func (s *DiskPKIStore) Read() (material.Bundle, error) {
	var bundle material.Bundle
	for _, name := range material.FileNames() {
		path := s.path(name)
		if err := validateKubeadmFileDestination(path); err != nil {
			return material.Bundle{}, fmt.Errorf("reading %s: %w", name, err)
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return material.Bundle{}, fmt.Errorf("reading %s: %w", name, err)
		}
		if err := bundle.Set(name, content); err != nil {
			return material.Bundle{}, err
		}
	}
	return bundle, nil
}

// Write writes the shared material with kubeadm's modes. Each file is written
// to a temp file and hard-linked into place, and the link fails when the file
// exists, so Write never replaces a file, even one another writer created
// after the check. Write returns material.ErrExists, and leaves no file of its
// own, when any of the eight files is present. When a write fails, it removes
// the files it wrote, so a retry starts from an empty set.
func (s *DiskPKIStore) Write(bundle *material.Bundle) error {
	files := bundle.Files()
	for _, f := range files {
		if len(f.Content) == 0 {
			return fmt.Errorf("%w: %s is empty", material.ErrMalformed, f.Name)
		}
		path := s.path(f.Name)
		if err := validateNoSymlinkParents(path); err != nil {
			return fmt.Errorf("invalid destination %s: %w", f.Name, err)
		}
		if _, err := os.Lstat(path); err == nil {
			return fmt.Errorf("%w: %s", material.ErrExists, f.Name)
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("checking %s: %w", f.Name, err)
		}
	}

	var written []string
	for _, f := range files {
		path := s.path(f.Name)
		if err := os.MkdirAll(filepath.Dir(path), pkiDirMode); err != nil {
			s.remove(written)
			return fmt.Errorf("creating parent directory for %s: %w", f.Name, err)
		}
		mode := pkiKeyMode
		if strings.HasSuffix(f.Name, ".crt") {
			mode = pkiCertMode
		}
		spec := fileSpec{path: path, content: f.Content, mode: mode, uid: 0, gid: 0}
		if err := writeFileWithOwnership(spec, s.ops, os.Link); err != nil {
			s.remove(written)
			if errors.Is(err, fs.ErrExist) {
				return fmt.Errorf("%w: %s", material.ErrExists, f.Name)
			}
			return fmt.Errorf("writing %s: %w", f.Name, err)
		}
		written = append(written, path)
	}
	return nil
}

func (s *DiskPKIStore) remove(paths []string) {
	for _, path := range paths {
		_ = os.Remove(path)
	}
}
