// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tlsjwt

import "github.com/dsx-ai-factory/nvke/agent/pkg/dsxidentity"

// Token is a DSX identity token and the instant it stops being valid.
type Token = dsxidentity.Token

// Exchanger trades a SPIRE JWT-SVID for a DSX identity token.
type Exchanger = dsxidentity.Exchanger
