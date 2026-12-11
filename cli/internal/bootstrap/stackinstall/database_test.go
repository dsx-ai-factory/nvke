// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package stackinstall

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

func TestDatabaseRetry(t *testing.T) {
	ctx := t.Context()
	password := "operator#secret:@/with+reserved"
	primary := databaseTestSecret("postgres", map[string][]byte{"username": []byte("postgres"), "password": []byte(password)})
	client := fake.NewSimpleClientset(primary, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "postgres"}})
	interrupted := true
	client.PrependReactor("create", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if interrupted && action.GetNamespace() == "nvke-controller" {
			interrupted = false
			return true, nil, context.Canceled
		}
		return false, nil, nil
	})
	if err := prepareDatabase(ctx, client.CoreV1()); !errors.Is(err, context.Canceled) {
		t.Fatalf("first prepare returned %v", err)
	}

	if err := prepareDatabase(ctx, client.CoreV1()); err != nil {
		t.Fatal(err)
	}
	client.ClearActions()
	if err := prepareDatabase(ctx, client.CoreV1()); err != nil {
		t.Fatal(err)
	}
	for _, action := range client.Actions() {
		if action.GetResource().Resource == "secrets" && action.GetVerb() != "get" {
			t.Fatalf("retry attempted to %s a Secret", action.GetVerb())
		}
	}
	for _, c := range []struct{ namespace, key, want string }{
		{"postgres", "password", password},
		{"temporal", "postgres-password", password},
		{"nvke-controller", "database-connection-string", "postgres://postgres:operator%23secret%3A%40%2Fwith+reserved@postgres-postgresql.postgres.svc.cluster.local:5432/nvke-controller?sslmode=disable"},
	} {
		s, err := client.CoreV1().Secrets(c.namespace).Get(ctx, "nvke-database", metav1.GetOptions{})
		if err != nil || string(s.Data[c.key]) != c.want {
			t.Fatalf("%s Secret does not contain the expected credential", c.namespace)
		}
	}
}

func TestDatabaseRejectsConflictingSecrets(t *testing.T) {
	const password = "private-existing-password"
	const foreign = "private-other-password"
	primary := databaseTestSecret("postgres", map[string][]byte{"username": []byte("postgres"), "password": []byte(password)})
	for _, tc := range []struct {
		name      string
		objects   []runtime.Object
		namespace string
	}{
		{"primary username", []runtime.Object{databaseTestSecret("postgres", map[string][]byte{"username": []byte(foreign), "password": []byte(password)})}, "postgres"},
		{"primary password", []runtime.Object{databaseTestSecret("postgres", map[string][]byte{"username": []byte("postgres")})}, "postgres"},
		{"temporal", []runtime.Object{primary, databaseTestSecret("temporal", map[string][]byte{"postgres-password": []byte(foreign)})}, "temporal"},
		{"controller", []runtime.Object{primary, databaseTestSecret("nvke-controller", map[string][]byte{"database-connection-string": []byte(foreign)})}, "nvke-controller"},
		{"missing primary", []runtime.Object{databaseTestSecret("temporal", map[string][]byte{"postgres-password": []byte(foreign)})}, "postgres"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewSimpleClientset(tc.objects...)
			err := prepareDatabase(t.Context(), client.CoreV1())
			if err == nil || !strings.Contains(err.Error(), tc.namespace) || strings.Contains(err.Error(), password) || strings.Contains(err.Error(), foreign) {
				t.Fatal("expected a redacted error identifying the conflicting Secret")
			}
			for _, action := range client.Actions() {
				if action.GetResource().Resource == "secrets" && action.GetVerb() != "get" {
					t.Fatalf("attempted to %s a Secret despite a conflict", action.GetVerb())
				}
			}
		})
	}
}

func TestDatabaseConcurrentCreate(t *testing.T) {
	const winnerPassword = "winner-password"
	for _, tc := range []struct {
		name             string
		consumerConflict bool
	}{
		{"reuse winning credentials", false}, {"reject racing consumer conflict", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewSimpleClientset()
			// Another request wins after each Get returns NotFound and before Create.
			client.PrependReactor("create", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
				secret := action.(clienttesting.CreateAction).GetObject().(*corev1.Secret).DeepCopy()
				secret.Namespace = action.GetNamespace()
				switch secret.Namespace {
				case "postgres":
					secret.Data["password"] = []byte(winnerPassword)
				case "temporal":
					if tc.consumerConflict {
						secret.Data["postgres-password"] = []byte("different")
					}
				}
				if err := client.Tracker().Create(action.GetResource(), secret, secret.Namespace); err != nil {
					t.Fatal(err)
				}
				return true, nil, apierrors.NewAlreadyExists(schema.GroupResource{Resource: "secrets"}, secret.Name)
			})
			err := prepareDatabase(t.Context(), client.CoreV1())
			if tc.consumerConflict {
				if err == nil || !strings.Contains(err.Error(), "temporal") || strings.Contains(err.Error(), winnerPassword) {
					t.Fatal("expected a redacted conflict on the racing consumer")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			temporal, err := client.CoreV1().Secrets("temporal").Get(t.Context(), "nvke-database", metav1.GetOptions{})
			if err != nil || string(temporal.Data["postgres-password"]) != winnerPassword {
				t.Fatal("expected consumers to use the winning primary password")
			}
		})
	}
}

func databaseTestSecret(namespace string, data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "nvke-database", Namespace: namespace}, Data: data}
}
