// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package main

import "errors"

// clockUnsynced has no answer on this operating system. The node image runs
// on Linux only, and adjtimex, the kernel call that reads the clock status, is
// a Linux call. This file is here so that the package builds and its tests run
// on each operating system.
func clockUnsynced() (bool, error) {
	return false, errors.New("adjtimex: the clock status is read on Linux only")
}
