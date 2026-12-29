// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package nvkedeploy unpacks a bundle with its deployment tool and deploys the NVKE stack from it
// on an explicit Kubernetes cluster.
package nvkedeploy

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/dsx-ai-factory/nvke/cli/internal/helmfile"
	"github.com/dsx-ai-factory/nvke/cli/internal/redact"
)

// requestTimeout bounds each Kubernetes API request.
const requestTimeout = 30 * time.Second

// helmfileTool is the name of the Helmfile deployment tool.
const helmfileTool = "helmfile"

// deploymentToolsByBundleType lists the deployment tools that each bundle type supports.
// A seed bundle supports Helmfile only.
var deploymentToolsByBundleType = map[string][]string{
	"seed":             {helmfileTool},
	"management-plane": {helmfileTool},
}

// UnpackedBundle is a bundle that UnpackBundle unpacked into Directory with its deployment tool.
// Components names what the bundle installs. A Helmfile bundle lists its release names.
type UnpackedBundle struct {
	Directory      string
	deploymentTool string
	Components     []string
}

// UnpackBundle unpacks and checks a bundle archive with the deployment tool that its install manifest names.
// It rejects a tool that bundleType does not support. It creates dir, which must not exist, and removes it when the bundle is rejected.
func UnpackBundle(ctx context.Context, bundleType, deploymentTool string, archive []byte, dir string) (UnpackedBundle, error) {
	if supported := deploymentToolsByBundleType[bundleType]; !slices.Contains(supported, deploymentTool) {
		return UnpackedBundle{}, fmt.Errorf("unsupported deployment tool %q for a %s bundle, expected one of %q", deploymentTool, bundleType, supported)
	}
	switch deploymentTool {
	case helmfileTool:
		releases, err := helmfile.Unpack(ctx, archive, dir)
		if err != nil {
			return UnpackedBundle{}, err
		}
		return UnpackedBundle{Directory: dir, deploymentTool: deploymentTool, Components: releases}, nil
	default:
		return UnpackedBundle{}, unsupportedDeploymentTool(deploymentTool)
	}
}

func unsupportedDeploymentTool(name string) error {
	return fmt.Errorf("unsupported deployment tool %q, expected %q", name, helmfileTool)
}

// sync syncs the bundle with its deployment tool to the cluster selected by kubeconfig.
func (b UnpackedBundle) sync(ctx context.Context, kubeconfig string, diagnostics io.Writer) error {
	switch b.deploymentTool {
	case helmfileTool:
		return helmfile.Sync(ctx, b.Directory, kubeconfig, diagnostics)
	default:
		return unsupportedDeploymentTool(b.deploymentTool)
	}
}

// BundleDeployer deploys Bundle with its deployment tool on the cluster selected by Kubeconfig.
type BundleDeployer struct {
	Bundle      UnpackedBundle
	Kubeconfig  string
	Diagnostics io.Writer
}

// Deploy creates the cluster's database Secrets and syncs the bundle with its deployment tool.
// A later deploy reuses existing credentials. Deploy masks them in the tool output.
func (d BundleDeployer) Deploy(ctx context.Context) error {
	if d.Bundle.deploymentTool == "" || d.Kubeconfig == "" || d.Diagnostics == nil {
		return errors.New("bundle deploy requires an unpacked bundle, an explicit kubeconfig and diagnostics")
	}
	rules := &clientcmd.ClientConfigLoadingRules{ExplicitPath: d.Kubeconfig}
	kubeconfig, err := rules.Load()
	if err != nil {
		return fmt.Errorf("load stack kubeconfig %s: %w", d.Kubeconfig, err)
	}
	// The direct client config fails on an empty kubeconfig. The deferred one falls back to the in-cluster config.
	cfg, err := clientcmd.NewNonInteractiveClientConfig(*kubeconfig, kubeconfig.CurrentContext, &clientcmd.ConfigOverrides{}, rules).ClientConfig()
	if err != nil {
		return fmt.Errorf("load stack kubeconfig %s: %w", d.Kubeconfig, err)
	}
	cfg.Timeout = requestTimeout
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return fmt.Errorf("create Kubernetes client: %w", err)
	}
	if err := ensureDatabaseSecrets(ctx, client.CoreV1()); err != nil {
		return fmt.Errorf("ensure database Secrets: %w", err)
	}
	output := &redactedLines{out: d.Diagnostics}
	err = d.Bundle.sync(ctx, d.Kubeconfig, output)
	return errors.Join(err, output.flush())
}

// redactedLines writes each complete line to out with credentials masked.
// It holds an unfinished line, so a credential split across two writes is masked too.
type redactedLines struct {
	mu         sync.Mutex
	out        io.Writer
	unfinished []byte
}

func (w *redactedLines) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.unfinished = append(w.unfinished, p...)
	end := bytes.LastIndexByte(w.unfinished, '\n') + 1
	if end == 0 {
		return len(p), nil
	}
	lines := redact.Text(string(w.unfinished[:end]))
	w.unfinished = append(w.unfinished[:0], w.unfinished[end:]...)
	_, err := io.WriteString(w.out, lines)
	return len(p), err
}

// flushWait bounds the write of the unfinished line.
const flushWait = time.Second

// flush writes the unfinished line. It writes nothing while out still blocks a Write,
// and fails when out does not take the line within flushWait.
func (w *redactedLines) flush() error {
	if !w.mu.TryLock() {
		return nil
	}
	if len(w.unfinished) == 0 {
		w.mu.Unlock()
		return nil
	}
	line := redact.Text(string(w.unfinished))
	w.unfinished = nil
	written := make(chan error, 1)
	go func() {
		defer w.mu.Unlock()
		_, err := io.WriteString(w.out, line)
		written <- err
	}()
	select {
	case err := <-written:
		return err
	case <-time.After(flushWait):
		return fmt.Errorf("write of the last output line did not finish within %s", flushWait)
	}
}

// The stack's charts read their database credentials from these names.
const (
	databaseSecretName = "nvke-database"

	postgresNamespace       = "postgres"
	temporalNamespace       = "temporal"
	nvkeControllerNamespace = "nvke-controller"

	postgresUsername       = "postgres"
	postgresAddress        = "postgres-postgresql." + postgresNamespace + ".svc.cluster.local:5432"
	nvkeControllerDatabase = "nvke-controller"

	postgresUsernameKey               = "username"
	postgresPasswordKey               = "password"
	temporalPasswordKey               = "postgres-password"
	nvkeControllerConnectionStringKey = "database-connection-string"
)

var databaseSecretNamespaces = []string{temporalNamespace, nvkeControllerNamespace, postgresNamespace}

// ensureDatabaseSecrets creates the database namespaces and the database Secrets that are missing.
// It keeps existing Secrets and fails when one disagrees with the PostgreSQL Secret.
func ensureDatabaseSecrets(ctx context.Context, client coreclient.CoreV1Interface) error {
	existing := make(map[string]*corev1.Secret)
	var existingNames []string
	for _, namespace := range databaseSecretNamespaces {
		_, err := client.Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}, metav1.CreateOptions{})
		if err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create namespace %s: %w", namespace, err)
		}
		secret, err := client.Secrets(namespace).Get(ctx, databaseSecretName, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read Secret %s/%s: %w", namespace, databaseSecretName, err)
		}
		existing[namespace] = secret
		existingNames = append(existingNames, namespace+"/"+databaseSecretName)
	}

	postgresSecret := existing[postgresNamespace]
	if postgresSecret == nil {
		if len(existing) > 0 {
			return fmt.Errorf("missing Secret %s/%s, the source for existing %s",
				postgresNamespace, databaseSecretName, strings.Join(existingNames, " and "))
		}
		var err error
		postgresSecret, err = createDatabaseSecret(ctx, client, postgresNamespace, map[string][]byte{
			postgresUsernameKey: []byte(postgresUsername), postgresPasswordKey: []byte(rand.Text()),
		})
		if err != nil {
			return err
		}
	}
	if string(postgresSecret.Data[postgresUsernameKey]) != postgresUsername {
		return fmt.Errorf("key %s of Secret %s/%s is not %q", postgresUsernameKey, postgresNamespace, databaseSecretName, postgresUsername)
	}
	password := string(postgresSecret.Data[postgresPasswordKey])
	if password == "" {
		return fmt.Errorf("key %s of Secret %s/%s is empty", postgresPasswordKey, postgresNamespace, databaseSecretName)
	}
	redact.RegisterSecret(password)
	connection := url.URL{
		Scheme: "postgres", User: url.UserPassword(postgresUsername, password),
		Host: postgresAddress, Path: "/" + nvkeControllerDatabase, RawQuery: "sslmode=disable",
	}
	passwordCopies := []struct{ namespace, key, value string }{
		{temporalNamespace, temporalPasswordKey, password},
		{nvkeControllerNamespace, nvkeControllerConnectionStringKey, connection.String()},
	}
	for _, c := range passwordCopies {
		if s := existing[c.namespace]; s != nil && string(s.Data[c.key]) != c.value {
			return fmt.Errorf("key %s of Secret %s/%s does not match the value derived from Secret %s/%s",
				c.key, c.namespace, databaseSecretName, postgresNamespace, databaseSecretName)
		}
	}
	for _, c := range passwordCopies {
		if existing[c.namespace] != nil {
			continue
		}
		if _, err := createDatabaseSecret(ctx, client, c.namespace, map[string][]byte{c.key: []byte(c.value)}); err != nil {
			return err
		}
	}
	return nil
}

func createDatabaseSecret(ctx context.Context, client coreclient.CoreV1Interface, namespace string, data map[string][]byte) (*corev1.Secret, error) {
	secrets := client.Secrets(namespace)
	s, err := secrets.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: databaseSecretName}, Data: data}, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("create Secret %s/%s: %w", namespace, databaseSecretName, err)
	}
	return s, nil
}
