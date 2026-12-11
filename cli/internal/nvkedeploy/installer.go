// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package nvkedeploy installs the NVKE stack from a staged Helmfile on an explicit Kubernetes cluster.
package nvkedeploy

import (
	"context"
	"errors"
	"fmt"
	"io"

	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/dsx-ai-factory/nvke/cli/internal/helmfile"
	"github.com/dsx-ai-factory/nvke/cli/internal/installmanifest"
)

// Installer installs a staged NVKE bundle on the cluster selected by Kubeconfig.
type Installer struct {
	Bundle      installmanifest.StagedBundle
	Kubeconfig  string
	Diagnostics io.Writer
}

// Install prepares the cluster's database credentials and syncs its Helmfile.
// Repeated calls reuse the credentials already present on that cluster.
func (i Installer) Install(ctx context.Context) error {
	if i.Kubeconfig == "" || i.Diagnostics == nil {
		return errors.New("stack install requires an explicit kubeconfig and diagnostics")
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", i.Kubeconfig)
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
	return helmfile.Install(ctx, i.Bundle.Directory, i.Bundle.Entrypoint, i.Kubeconfig, i.Diagnostics)
}
