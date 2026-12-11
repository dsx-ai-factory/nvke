// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package stackinstall installs the NVKE stack from a staged Helmfile on an explicit Kubernetes cluster.
package stackinstall

import (
	"context"
	"errors"
	"fmt"
	"io"

	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/helmfile"
	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/installmanifest"
)

// Stack pairs the staged release files with the cluster that will run them.
type Stack struct {
	Bundle      installmanifest.StagedBundle
	Kubeconfig  string
	Diagnostics io.Writer
}

// Install prepares the cluster's database credentials and syncs its Helmfile.
// Repeated calls reuse the credentials already present on that cluster.
func (s Stack) Install(ctx context.Context) error {
	if s.Kubeconfig == "" || s.Diagnostics == nil {
		return errors.New("stack install requires an explicit kubeconfig and diagnostics")
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", s.Kubeconfig)
	if err != nil {
		return fmt.Errorf("load stack kubeconfig: %w", err)
	}
	client, err := coreclient.NewForConfig(cfg)
	if err != nil {
		return err
	}
	if err := prepareDatabase(ctx, client); err != nil {
		return fmt.Errorf("prepare stack database: %w", err)
	}
	return helmfile.Install(ctx, s.Bundle.Directory, s.Bundle.Entrypoint, s.Kubeconfig, s.Diagnostics)
}
