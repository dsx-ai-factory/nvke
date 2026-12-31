// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package testgridpath names TestGrid paths shared by publication and notifications.
package testgridpath

import "strings"

// SuiteSlug lowercases s and replaces every run of characters that are not
// lowercase letters, digits, or hyphens with a single hyphen, so a Ginkgo
// SuiteDescription like "NVKE E2E Suite" becomes a valid GCS path segment:
// "nvke-e2e-suite".
func SuiteSlug(s string) string {
	var b strings.Builder
	lastHyphen := false
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
			lastHyphen = false
		case !lastHyphen:
			b.WriteByte('-')
			lastHyphen = true
		}
	}
	return strings.Trim(b.String(), "-")
}
