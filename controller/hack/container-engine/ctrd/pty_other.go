//go:build !linux

// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"os"
)

// openPty opens a pseudo-terminal pair. The engine drives a containerd that runs on Linux.
func openPty() (*os.File, *os.File, error) {
	return nil, nil, errors.New("pseudo-terminals are only supported on Linux")
}
