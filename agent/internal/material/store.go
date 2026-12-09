// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package material

import "errors"

// ErrExists is returned by PKIStore.Write when any file of the shared
// material is already in the PKI directory.
var ErrExists = errors.New("shared material already exists")

// PKIStore is the PKI directory seam: /etc/kubernetes/pki on a node.
type PKIStore interface {
	// Exists reports whether all eight files of the shared material are present.
	Exists() (bool, error)
	// Read returns the shared material. It fails when a file is missing.
	Read() (Bundle, error)
	// Write writes the shared material. It returns ErrExists, and writes
	// nothing, when any of the eight files is already present.
	Write(bundle *Bundle) error
}
