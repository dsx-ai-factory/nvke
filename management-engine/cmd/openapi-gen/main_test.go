// SPDX-License-Identifier: Apache-2.0

// These tests check generated files and detect changes to their source schemas.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/management-engine/pkg/resource"
)

func TestGeneration(t *testing.T) {
	for _, naming := range []resource.Naming{resource.SnakeCase, resource.CamelCase} {
		for _, state := range []string{"current", "stale", "missing", "source changed", "wrong format"} {
			t.Run(naming.String()+"/"+state, func(t *testing.T) {
				root := t.TempDir()
				crds := filepath.Join(root, "config/crd/bases")
				require.NoError(t, os.CopyFS(crds, os.DirFS("../../config/crd/bases")))
				require.NoError(t, generate(root, naming, false))
				files, err := os.ReadDir(filepath.Join(root, "openapi"))
				require.NoError(t, err)
				require.Len(t, files, 2)
				contract := filepath.Join(root, "openapi/operator.openapi.yaml")
				selected := naming
				switch state {
				case "stale":
					require.NoError(t, os.WriteFile(contract, []byte("stale"), 0o644))
				case "missing":
					require.NoError(t, os.Remove(contract))
				case "source changed":
					source := filepath.Join(crds, "service.nvke.nvidia.com_controlplaneclasses.yaml")
					data, err := os.ReadFile(source)
					require.NoError(t, err)
					require.Contains(t, string(data), "minimum: 1")
					changed := strings.ReplaceAll(string(data), "minimum: 1", "minimum: 2")
					require.NoError(t, os.WriteFile(source, []byte(changed), 0o644))
				case "wrong format":
					selected = resource.CamelCase
					if naming == resource.CamelCase {
						selected = resource.SnakeCase
					}
				}
				err = generate(root, selected, true)
				if state == "current" {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, "is stale for "+selected.String())
				}
			})
		}
	}
}
