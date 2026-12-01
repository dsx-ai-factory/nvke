// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package shared

import (
	"context"
	"errors"

	internalv1 "github.com/dsx-ai-factory/nvke/controller/k8s-apis/v1"
)

// ErrImageRejected marks a verifier's definitive refusal of an image. The
// activity that creates the machine does not retry it; it retries any other
// verifier error.
var ErrImageRejected = errors.New("node image rejected")

// ImageVerifier reports whether a machine may boot the resolved image. It
// honors ctx's deadline and wraps a definitive refusal in ErrImageRejected.
type ImageVerifier interface {
	VerifyImage(ctx context.Context, image *internalv1.MachineImage) error
}
