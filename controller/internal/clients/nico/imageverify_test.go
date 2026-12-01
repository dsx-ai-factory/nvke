// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nico

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	internalv1 "github.com/dsx-ai-factory/nvke/controller/k8s-apis/v1"

	"github.com/dsx-ai-factory/nvke/controller/internal/clients/shared"
	"github.com/dsx-ai-factory/nvke/controller/internal/config"
)

// stubVerifier counts calls and returns a fixed error.
type stubVerifier struct {
	calls int
	err   error
}

func (s *stubVerifier) VerifyImage(context.Context, *internalv1.MachineImage) error {
	s.calls++
	return s.err
}

var (
	disabled   = config.Config{}
	enforcing  = config.Config{ImageVerificationEnabled: true}
	permissive = config.Config{ImageVerificationEnabled: true, ImageVerificationPermissive: true}
)

// TestVerifyImage pins what each setting does with each verifier answer.
func TestVerifyImage(t *testing.T) {
	image := &internalv1.MachineImage{ObjectMeta: metav1.ObjectMeta{Name: "nvke-node-fde-ubuntu-24.04.5-amd64"}}
	rejection := fmt.Errorf("untrusted signer: %w", shared.ErrImageRejected)
	outage := errors.New("registry: connection refused")

	tests := []struct {
		name         string
		cfg          config.Config
		verifier     *stubVerifier
		wantRefused  bool
		wantRejected bool
		wantCalls    int
	}{
		{name: "disabled never consults the verifier", cfg: disabled, verifier: &stubVerifier{err: rejection}},
		{name: "enforcing accepts a verified image", cfg: enforcing, verifier: &stubVerifier{}, wantCalls: 1},
		{name: "enforcing refuses a rejected image for good", cfg: enforcing, verifier: &stubVerifier{err: rejection}, wantRefused: true, wantRejected: true, wantCalls: 1},
		{name: "enforcing refuses during an outage, retryably", cfg: enforcing, verifier: &stubVerifier{err: outage}, wantRefused: true, wantCalls: 1},
		{name: "enforcing with no verifier refuses for good", cfg: enforcing, wantRefused: true, wantRejected: true},
		{name: "permissive proceeds with a rejected image", cfg: permissive, verifier: &stubVerifier{err: rejection}, wantCalls: 1},
		{name: "permissive proceeds during an outage", cfg: permissive, verifier: &stubVerifier{err: outage}, wantCalls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var verifier shared.ImageVerifier
			if tt.verifier != nil {
				verifier = tt.verifier
			}
			err := verifyImage(context.Background(), tt.cfg, verifier, image, "node-test-id", "cluster-test-id")
			if !tt.wantRefused {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, ErrImageVerificationFailed)
				require.ErrorContains(t, err, image.Name, "a refusal names the image it refused")
				assert.Equal(t, tt.wantRejected, errors.Is(err, shared.ErrImageRejected), "only a rejection is final")
			}
			if tt.verifier != nil {
				assert.Equal(t, tt.wantCalls, tt.verifier.calls)
				if tt.wantRefused {
					require.ErrorIs(t, err, tt.verifier.err, "a refusal keeps the verifier's error")
				}
			}
		})
	}
}

func TestRequireImageVerifier(t *testing.T) {
	tests := []struct {
		name     string
		enabled  bool
		verifier shared.ImageVerifier
		wantErr  bool
	}{
		{name: "enabled with no verifier is refused", enabled: true, wantErr: true},
		{name: "enabled with a verifier starts", enabled: true, verifier: &stubVerifier{}},
		{name: "disabled with no verifier starts"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := RequireImageVerifier(tt.enabled, tt.verifier)
			if tt.wantErr {
				require.ErrorContains(t, err, "no image verifier is configured")
				return
			}
			require.NoError(t, err)
		})
	}
}

type slowVerifier struct{}

func (slowVerifier) VerifyImage(ctx context.Context, _ *internalv1.MachineImage) error {
	<-ctx.Done()
	return ctx.Err()
}

// lateVerifier returns its own error once its deadline has passed.
type lateVerifier struct{}

func (lateVerifier) VerifyImage(ctx context.Context, _ *internalv1.MachineImage) error {
	<-ctx.Done()
	return errors.New("registry read failed")
}

type recordingVerifier struct {
	deadline    time.Time
	hasDeadline bool
}

func (r *recordingVerifier) VerifyImage(ctx context.Context, _ *internalv1.MachineImage) error {
	r.deadline, r.hasDeadline = ctx.Deadline()
	return nil
}

func TestVerifyImageBoundsTheVerifier(t *testing.T) {
	image := &internalv1.MachineImage{ObjectMeta: metav1.ObjectMeta{Name: "img"}}

	t.Run("each call gets the pre-flight deadline", func(t *testing.T) {
		verifier := &recordingVerifier{}
		start := time.Now()
		require.NoError(t, verifyImage(context.Background(), enforcing, verifier, image, "node-test-id", "cluster-test-id"))
		require.True(t, verifier.hasDeadline, "the verifier must be called with a deadline")
		assert.WithinDuration(t, start.Add(imageVerificationTimeout), verifier.deadline, time.Second)
	})

	t.Run("running out of time names the deadline and stays retryable", func(t *testing.T) {
		err := runVerifier(context.Background(), slowVerifier{}, image, 10*time.Millisecond)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "did not finish within 10ms")
		require.NotErrorIs(t, err, shared.ErrImageRejected, "a timeout is not a rejection")
		assert.Equal(t, 1, strings.Count(err.Error(), context.DeadlineExceeded.Error()), "the deadline is named once")
	})

	t.Run("running out of time keeps the deadline when the verifier returns its own error", func(t *testing.T) {
		err := runVerifier(context.Background(), lateVerifier{}, image, 10*time.Millisecond)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "did not finish within 10ms")
		require.ErrorContains(t, err, "registry read failed")
	})

	t.Run("a caller deadline is reported as the caller's", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()
		err := runVerifier(ctx, slowVerifier{}, image, time.Minute)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NotContains(t, err.Error(), "did not finish within", "the pre-flight's own deadline did not end this call")
	})
}
