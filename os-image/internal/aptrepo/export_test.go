// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package aptrepo

// GPGHome returns g's GNUPGHOME, for the tests to check what Close removes.
func GPGHome(g *GPG) string { return g.home }
