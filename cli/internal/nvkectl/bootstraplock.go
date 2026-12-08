// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nvkectl

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

func lockBootstrapCluster(name string) (*os.File, error) {
	uid := os.Geteuid()
	// Different TMPDIR or kubeconfig values can still target the same runtime.
	dir := filepath.Join("/tmp", fmt.Sprintf("nvkectl-bootstrap-%d", uid))
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("creating bootstrap lock directory: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, fmt.Errorf("checking bootstrap lock directory: %w", err)
	}
	if !info.IsDir() || int(info.Sys().(*syscall.Stat_t).Uid) != uid || info.Mode().Perm() != 0o700 {
		return nil, fmt.Errorf("bootstrap lock directory %q must be private and owned by the current user", dir)
	}

	path := filepath.Join(dir, fmt.Sprintf("%x.lock", sha256.Sum256([]byte(name))))
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening lock for bootstrap cluster %q: %w", name, err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("another site bootstrap is using the Kind cluster name %q", name)
		}
		return nil, fmt.Errorf("locking bootstrap cluster %q: %w", name, err)
	}
	// Closing releases the lock. Leave the inode in place so concurrent
	// opens always contend on the same file.
	return file, nil
}
