// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package seedbundle

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/engine"
	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/helmfile"
)

// SeedInstall retains the checked bundles and the seed's explicit kubeconfig during WithSeed.
type SeedInstall struct {
	Seed            StagedBundle
	ManagementPlane *StagedBundle
	Kubeconfig      string
	diagnostics     io.Writer
}

// Install syncs the same seed files again using the existing kubeconfig and credentials.
func (s SeedInstall) Install(ctx context.Context) error {
	return helmfile.Install(ctx, s.Seed.Directory, s.Seed.Entrypoint, s.Kubeconfig, s.diagnostics)
}

// SeedConfig selects the staging parent and Kind runtime used for this installation.
type SeedConfig struct {
	StagingParent string
	Engine        *engine.Engine
	Kind          engine.Config
	Diagnostics   io.Writer
	// PrepareImages optionally makes workload images available before the first sync.
	PrepareImages func(context.Context, *engine.Cluster) error
}

// WithSeed verifies all selected roles, creates and installs a disposable seed, and
// calls ready with the live seed. It removes the owned cluster and staged files on return.
func WithSeed(ctx context.Context, selection Selection, source BundleSource, cfg SeedConfig, ready func(SeedInstall) error) (err error) {
	if cfg.Engine == nil || cfg.Diagnostics == nil || ready == nil {
		return errors.New("seed requires an engine, diagnostics and ready callback")
	}
	parent := cfg.StagingParent
	if parent == "" {
		parent = os.TempDir()
	}
	parent, err = filepath.Abs(parent)
	if err != nil {
		return err
	}
	root, err := os.MkdirTemp(parent, "nvke-bundles-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(root)) }()
	seedBytes, err := source.download(ctx, selection.Seed)
	if err != nil {
		return fmt.Errorf("download seed %s: %w", selection.Seed.Digest, err)
	}
	var siteBytes []byte
	if d := selection.ManagementPlane; d != nil {
		siteBytes, err = source.download(ctx, *d)
		if err != nil {
			return fmt.Errorf("download management plane %s: %w", d.Digest, err)
		}
	}
	seed, err := source.stage(ctx, root, "seed", selection.Seed, seedBytes, cfg.Diagnostics)
	if err != nil {
		return fmt.Errorf("stage seed %s: %w", selection.Seed.Digest, err)
	}
	install := SeedInstall{Seed: seed, diagnostics: cfg.Diagnostics}
	if d := selection.ManagementPlane; d != nil {
		mp, err := source.stage(ctx, root, "management-plane", *d, siteBytes, cfg.Diagnostics)
		if err != nil {
			return fmt.Errorf("stage management plane %s: %w", d.Digest, err)
		}
		install.ManagementPlane = &mp
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return cfg.Engine.WithCluster(ctx, cfg.Kind, filepath.Join(root, "kubeconfig"), func(cluster *engine.Cluster) error {
		install.Kubeconfig = cluster.KubeconfigPath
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
