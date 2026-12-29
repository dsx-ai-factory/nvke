// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controllerdeploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/etcdkey"
	"github.com/dsx-ai-factory/nvke/cli/internal/extcmd"
)

// EtcdEncryptionKey reads the etcd encryption key the controller holds for clusterID and
// returns the Secret's data, decoded.
//
// The command's output is not placed in any error, unlike the other kubectl
// reads in this package: for this Secret the output is the key.
func (e *Engine) EtcdEncryptionKey(
	ctx context.Context,
	kubeconfigPath string,
	clusterID uuid.UUID,
) (map[string][]byte, error) {
	name := etcdkey.SecretName(clusterID)
	out, err := e.kubectl(kubeconfigPath).In(cweNamespace).GetSecret(ctx, name)
	if err != nil {
		var failed *extcmd.Error
		if errors.As(err, &failed) {
			err = failed.Err
		}
		return nil, fmt.Errorf("controllerdeploy: reading %s/%s: %w", cweNamespace, name, err)
	}

	var secret struct {
		Data map[string][]byte `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &secret); err != nil {
		return nil, fmt.Errorf("controllerdeploy: %s/%s is not a Secret: %w", cweNamespace, name, err)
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
