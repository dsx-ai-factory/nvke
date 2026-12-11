// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package seedinstall installs a staged seed bundle on an owned Kind cluster.
package seedinstall

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/engine"
	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/helmfile"
	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/installmanifest"
)

// Seed holds the live seed kubeconfig and chart bundle for repeated syncs.
type Seed struct {
	bundle      installmanifest.StagedBundle
	Kubeconfig  string
	diagnostics io.Writer
}

// Install syncs the same seed files again using the existing kubeconfig and credentials.
func (s Seed) Install(ctx context.Context) error {
	return helmfile.Install(ctx, s.bundle.Directory, s.bundle.Entrypoint, s.Kubeconfig, s.diagnostics)
}

// Config selects the Kind runtime and image preparation for the seed.
type Config struct {
	Engine      *engine.Engine
	Kind        engine.Config
	Diagnostics io.Writer
	// PrepareImages optionally makes workload images available before the first sync.
	PrepareImages func(context.Context, *engine.Cluster) error
}

// WithSeed creates an owned Kind cluster using the supplied private kubeconfig path,
// prepares its database credentials, installs the staged seed and calls ready before teardown.
func WithSeed(ctx context.Context, bundle installmanifest.StagedBundle, kubeconfig string, cfg Config, ready func(Seed) error) error {
	if cfg.Engine == nil || cfg.Diagnostics == nil || ready == nil {
		return errors.New("seed requires an engine, diagnostics and ready callback")
	}
	return cfg.Engine.WithCluster(ctx, cfg.Kind, kubeconfig, func(cluster *engine.Cluster) error {
		install := Seed{bundle: bundle, Kubeconfig: cluster.KubeconfigPath, diagnostics: cfg.Diagnostics}
		rest, err := clientcmd.BuildConfigFromFlags("", install.Kubeconfig)
		if err != nil {
			return err
		}
		client, err := coreclient.NewForConfig(rest)
		if err != nil {
			return err
		}
		if err := prepareDatabase(ctx, client); err != nil {
			return fmt.Errorf("prepare seed database: %w", err)
		}
		if cfg.PrepareImages != nil {
			if err := cfg.PrepareImages(ctx, cluster); err != nil {
				return err
			}
		}
		if err := install.Install(ctx); err != nil {
			return err
		}
		return ready(install)
	})
}

func prepareDatabase(ctx context.Context, client coreclient.CoreV1Interface) error {
	var raw [24]byte
	rand.Read(raw[:])
	password := hex.EncodeToString(raw[:])
	for _, credential := range []struct {
		namespace string
		data      map[string]string
	}{
		{"postgres", map[string]string{"username": "postgres", "password": password}},
		{"temporal", map[string]string{"postgres-password": password}},
		{"nvke-controller", map[string]string{"database-connection-string": "postgres://postgres:" + password + "@postgres-postgresql.postgres.svc.cluster.local:5432/nvke-controller?sslmode=disable"}},
	} {
		_, err := client.Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: credential.namespace}}, metav1.CreateOptions{})
		if err != nil {
			return err
		}
		_, err = client.Secrets(credential.namespace).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "nvke-database"}, StringData: credential.data}, metav1.CreateOptions{})
		if err != nil {
			return err
		}
	}
	return nil
}
