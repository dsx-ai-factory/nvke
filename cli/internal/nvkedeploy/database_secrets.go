// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nvkedeploy

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
)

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

// databaseSecretNamespaces lists every namespace that holds a database Secret.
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
		var raw [24]byte
		rand.Read(raw[:])
		var err error
		postgresSecret, err = createDatabaseSecret(ctx, client, postgresNamespace, map[string][]byte{
			postgresUsernameKey: []byte(postgresUsername), postgresPasswordKey: []byte(hex.EncodeToString(raw[:])),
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
