// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controllerdeploy

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/etcdkey"
)

func keySecret(id uuid.UUID, data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "nvke-controller", Name: etcdkey.SecretName(id)},
		Data:       data,
	}
}

func TestEtcdEncryptionKey(t *testing.T) {
	id := uuid.New()
	kube := fake.NewClientset(keySecret(id, map[string][]byte{"active": []byte("key-bytes"), "active-since": []byte("1")}))

	data, err := EtcdEncryptionKey(context.Background(), kube, id)
	if err != nil {
		t.Fatalf("EtcdEncryptionKey: %v", err)
	}
	if string(data["active"]) != "key-bytes" {
		t.Errorf("active = %q, want the key bytes", data["active"])
	}
	if string(data["active-since"]) != "1" {
		t.Errorf("active-since = %q, want %q", data["active-since"], "1")
	}
}

// The Secret holds the key, so no error quotes its data.
func TestEtcdEncryptionKeyErrorsCarryNoSecretData(t *testing.T) {
	const leaked = "DATA-THAT-MUST-NOT-APPEAR"
	id := uuid.New()
	for name, kube := range map[string]*fake.Clientset{
		"no secret":       fake.NewClientset(),
		"no active field": fake.NewClientset(keySecret(id, map[string][]byte{"pending": []byte(leaked)})),
	} {
		_, err := EtcdEncryptionKey(context.Background(), kube, id)
		if err == nil {
			t.Errorf("%s: expected an error", name)
			continue
		}
		if strings.Contains(err.Error(), leaked) {
			t.Errorf("%s: error %q carries the data of the Secret", name, err)
		}
	}
}
