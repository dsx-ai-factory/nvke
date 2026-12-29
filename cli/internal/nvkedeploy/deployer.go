// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package nvkedeploy unpacks a bundle with its deployment tool and deploys the NVKE stack from it
// on an explicit Kubernetes cluster.
package nvkedeploy

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"slices"
	"strings"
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

// SetValues sets values on components of the bundle, by component and then by field path.
// A set value replaces the bundle's own value of the field. SetValues fails for a component that the bundle does not have.
func (b UnpackedBundle) SetValues(values map[string]map[string]any) error {
	switch b.deploymentTool {
	case helmfileTool:
		return helmfile.SetValues(b.Directory, values)
	default:
		return unsupportedDeploymentTool(b.deploymentTool)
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
	// UpstreamCACertFile and UpstreamCAKeyFile name the CA that SPIRE chains to. Both are empty without an upstream CA.
	UpstreamCACertFile string
	UpstreamCAKeyFile  string
}

// Deploy creates the cluster's database Secrets, the upstream CA Secret when the deployer names a CA,
// and syncs the bundle with its deployment tool.
// A later deploy reuses existing database credentials. Deploy masks them in the tool output.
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
	if d.UpstreamCACertFile != "" {
		if err := applyUpstreamCASecret(ctx, client.CoreV1(), d.UpstreamCACertFile, d.UpstreamCAKeyFile); err != nil {
			return fmt.Errorf("apply upstream CA Secret: %w", err)
		}
	}
	output := redact.NewLineWriter(d.Diagnostics)
	err = d.Bundle.sync(ctx, d.Kubeconfig, output)
	return errors.Join(err, output.Flush())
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

// The SPIRE chart reads its upstream CA from this Secret when the bundle sets
// spire-server.upstreamAuthority.disk.secret.create to false.
const (
	spireNamespace       = "spire-server"
	upstreamCASecretName = "spiffe-upstream-ca"
)

// applyUpstreamCASecret writes the CA certificate and key files to the upstream CA Secret.
// The certificate is also the trust bundle, as for a self-signed root.
func applyUpstreamCASecret(ctx context.Context, client coreclient.CoreV1Interface, certFile, keyFile string) error {
	certificate, err := os.ReadFile(certFile)
	if err != nil {
		return err
	}
	key, err := os.ReadFile(keyFile)
	if err != nil {
		return err
	}
	_, err = client.Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: spireNamespace}}, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create namespace %s: %w", spireNamespace, err)
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: upstreamCASecretName},
		Data:       map[string][]byte{"tls.crt": certificate, "tls.key": key, "bundle.crt": certificate},
	}
	secrets := client.Secrets(spireNamespace)
	if _, err = secrets.Create(ctx, secret, metav1.CreateOptions{}); apierrors.IsAlreadyExists(err) {
		_, err = secrets.Update(ctx, secret, metav1.UpdateOptions{})
	}
	if err != nil {
		return fmt.Errorf("write Secret %s/%s: %w", spireNamespace, upstreamCASecretName, err)
	}
	return nil
}
