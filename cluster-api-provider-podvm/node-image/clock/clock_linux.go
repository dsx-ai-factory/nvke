// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package main

import (
	"fmt"
	"syscall"
)

// staUnsync is STA_UNSYNC of linux/timex.h: the clock is not synchronized.
const staUnsync = 0x0040

// clockUnsynced reads the clock status of the kernel. A read needs no right.
func clockUnsynced() (bool, error) {
	var timex syscall.Timex
	if _, err := syscall.Adjtimex(&timex); err != nil {
		return false, fmt.Errorf("adjtimex: %w", err)
	}
	return timex.Status&staUnsync != 0, nil
}
