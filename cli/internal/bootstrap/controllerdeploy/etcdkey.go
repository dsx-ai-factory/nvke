// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controllerdeploy

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/etcdkey"
)

// EtcdEncryptionKey reads the etcd encryption key the controller holds for clusterID and
// returns the data of its Secret. kube is a client of the cluster the controller runs in.
func EtcdEncryptionKey(ctx context.Context, kube kubernetes.Interface, clusterID uuid.UUID) (map[string][]byte, error) {
	name := etcdkey.SecretName(clusterID)
	secret, err := kube.CoreV1().Secrets(cweNamespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("controllerdeploy: reading %s/%s: %w", cweNamespace, name, err)
	}
	if len(secret.Data[etcdkey.FieldActive]) == 0 {
		return nil, fmt.Errorf("controllerdeploy: %s/%s has no %q key", cweNamespace, name, etcdkey.FieldActive)
	}
	return secret.Data, nil
}

// EtcdEncryptionKeyCommand is a shell command that saves the key Secret of
// clusterID to outPath, as the bootstrap cluster holds it. It names the same
// Secret EtcdEncryptionKey reads, so what is printed cannot drift from what
// the command does; umask keeps the file readable by its owner only.
func EtcdEncryptionKeyCommand(kubeconfigPath string, clusterID uuid.UUID, outPath string) string {
	return fmt.Sprintf("umask 077 && kubectl --kubeconfig %s -n %s get secret %s -o json > %s",
		kubeconfigPath, cweNamespace, etcdkey.SecretName(clusterID), outPath)
}
