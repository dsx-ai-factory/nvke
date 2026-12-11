// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package stackinstall

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
)

const databaseSecretName = "nvke-database"

func prepareDatabase(ctx context.Context, client coreclient.CoreV1Interface) error {
	existing := make(map[string]*corev1.Secret)
	// Read the primary last. A concurrent install can only publish consumers after the primary.
	for _, namespace := range []string{"temporal", "nvke-controller", "postgres"} {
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
	}

	primary := existing["postgres"]
	if primary == nil {
		if len(existing) > 0 {
			return errors.New("missing postgres/nvke-database while consumer database Secrets exist")
		}
		var raw [24]byte
		rand.Read(raw[:])
		var err error
		primary, err = createDatabaseSecret(ctx, client, "postgres", map[string][]byte{
			"username": []byte("postgres"), "password": []byte(hex.EncodeToString(raw[:])),
		})
		if err != nil {
			return err
		}
	}
	password := string(primary.Data["password"])
	if string(primary.Data["username"]) != "postgres" || password == "" {
		return errors.New("postgres/nvke-database requires username postgres and a nonempty password")
	}
	connection := url.URL{
		Scheme: "postgres", User: url.UserPassword("postgres", password),
		Host: "postgres-postgresql.postgres.svc.cluster.local:5432", Path: "/nvke-controller", RawQuery: "sslmode=disable",
	}
	consumers := []struct{ namespace, key, value string }{
		{"temporal", "postgres-password", password},
		{"nvke-controller", "database-connection-string", connection.String()},
	}
	for _, c := range consumers {
		if s := existing[c.namespace]; s != nil && string(s.Data[c.key]) != c.value {
			return fmt.Errorf("database Secret %s/%s disagrees with postgres/%s", c.namespace, databaseSecretName, databaseSecretName)
		}
	}
	for _, c := range consumers {
		if existing[c.namespace] != nil {
			continue
		}
		s, err := createDatabaseSecret(ctx, client, c.namespace, map[string][]byte{c.key: []byte(c.value)})
		if err != nil {
			return err
		}
		if string(s.Data[c.key]) != c.value {
			return fmt.Errorf("database Secret %s/%s disagrees with postgres/%s", c.namespace, databaseSecretName, databaseSecretName)
		}
	}
	return nil
}

func createDatabaseSecret(ctx context.Context, client coreclient.CoreV1Interface, namespace string, data map[string][]byte) (*corev1.Secret, error) {
	secrets := client.Secrets(namespace)
	s, err := secrets.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: databaseSecretName}, Data: data}, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		s, err = secrets.Get(ctx, databaseSecretName, metav1.GetOptions{})
	}
	if err != nil {
		return nil, fmt.Errorf("prepare Secret %s/%s: %w", namespace, databaseSecretName, err)
	}
	return s, nil
}
