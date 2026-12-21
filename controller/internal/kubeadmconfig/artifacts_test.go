// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kubeadmconfig

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestManagedFilePaths(t *testing.T) {
	initConfig := validInitConfig()
	initConfig.AuthenticationConfig = testAuthenticationConfig()
	joinConfig := validControlPlaneJoinConfig()
	joinConfig.AuthenticationConfig = testAuthenticationConfig()

	tests := map[string]interface {
		Render() (*BootstrapArtifacts, error)
	}{
		"init":               initConfig,
		"control-plane join": joinConfig,
	}
	for name, config := range tests {
		t.Run(name, func(t *testing.T) {
			artifacts, err := config.Render()
			require.NoError(t, err)
			require.Len(t, artifacts.Files, 4)
			for _, file := range artifacts.Files {
				assert.Contains(t, ManagedFilePaths(), file.Path)
			}
		})
	}
}
