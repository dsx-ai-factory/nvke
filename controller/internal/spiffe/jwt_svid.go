// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package spiffe

import (
	"context"
	"errors"
	"fmt"

	"github.com/spiffe/go-spiffe/v2/svid/jwtsvid"
	"github.com/spiffe/go-spiffe/v2/workloadapi"
)

// FetchJWTSVID returns a JWT-SVID for audience from the SPIFFE workload API at socket, as a compact JWT.
func FetchJWTSVID(ctx context.Context, socket, audience string) (string, error) {
	if audience == "" {
		return "", errors.New("jwt-svid audience is empty")
	}
	svid, err := workloadapi.FetchJWTSVID(ctx, jwtsvid.Params{Audience: audience}, workloadapi.WithAddr(socket))
	if err != nil {
		return "", fmt.Errorf("fetching jwt-svid for audience %s: %w", audience, err)
	}
	token := svid.Marshal()
	if token == "" {
		return "", fmt.Errorf("workload api returned an empty jwt-svid for audience %s", audience)
	}
	return token, nil
}
