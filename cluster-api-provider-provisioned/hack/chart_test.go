// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package hack

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	yamlutil "k8s.io/apimachinery/pkg/util/yaml"
)

const embeddedProvider = "../../cli/internal/bootstrap/controllerdeploy/manifests/provisioned-provider.yaml"

func TestProviderChart(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm is required to package and render the provider chart")
	}
	pkgDir := t.TempDir()
	output, err := exec.Command(helm, "package", "../config", "--destination", pkgDir).CombinedOutput()
	require.NoError(t, err, "%s", output)
	packages, err := filepath.Glob(filepath.Join(pkgDir, "*.tgz"))
	require.NoError(t, err)
	require.Len(t, packages, 1)

	source, err := os.ReadFile(embeddedProvider)
	require.NoError(t, err)
	const (
		customNamespace = "provider-chart-test"
		repository      = "example.invalid/nvke/provisioned"
		digest          = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	)
	for _, tc := range []struct {
		name, namespace string
		customImage     bool
	}{
		{name: "default matches the embedded install", namespace: "provisioned-system"},
		{name: "inventory image and a different release namespace", namespace: customNamespace, customImage: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"template", "provisioned", packages[0], "--namespace", tc.namespace}
			if tc.customImage {
				args = append(args, "--set-string", "manager.image.repository="+repository,
					"--set-string", "manager.image.digest="+digest,
					"--set-string", "manager.image.tag=unused",
					"--set-string", "manager.imagePullSecrets[0].name=registry-pull")
			}
			actualYAML, err := exec.Command(helm, args...).CombinedOutput()
			require.NoError(t, err, "%s", actualYAML)
			want := providerObjects(t, source)
			delete(want, "Namespace/provisioned-system")
			for _, object := range want {
				if object.GetNamespace() != "" {
					object.SetNamespace(tc.namespace)
				}
				switch object.GetKind() {
				case "CustomResourceDefinition":
					annotations := object.GetAnnotations()
					if annotations == nil {
						annotations = make(map[string]string)
					}
					annotations["helm.sh/resource-policy"] = "keep"
					object.SetAnnotations(annotations)
				case "RoleBinding", "ClusterRoleBinding":
					subjects, _, err := unstructured.NestedSlice(object.Object, "subjects")
					require.NoError(t, err)
					for _, subject := range subjects {
						require.NoError(t, unstructured.SetNestedField(subject.(map[string]any), tc.namespace, "namespace"))
					}
					require.NoError(t, unstructured.SetNestedSlice(object.Object, subjects, "subjects"))
				case "Deployment":
					if tc.customImage {
						containers, _, err := unstructured.NestedSlice(object.Object, "spec", "template", "spec", "containers")
						require.NoError(t, err)
						require.Len(t, containers, 1)
						require.NoError(t, unstructured.SetNestedField(containers[0].(map[string]any), repository+"@"+digest, "image"))
						require.NoError(t, unstructured.SetNestedSlice(object.Object, containers, "spec", "template", "spec", "containers"))
						secrets := []any{map[string]any{"name": "registry-pull"}}
						require.NoError(t, unstructured.SetNestedSlice(object.Object, secrets, "spec", "template", "spec", "imagePullSecrets"))
					}
				}
			}
			require.Equal(t, want, providerObjects(t, actualYAML))
		})
	}
	t.Run("invalid digest", func(t *testing.T) {
		output, err := exec.Command(helm, "template", "provisioned", packages[0], "--set-string", "manager.image.digest=sha256:bad").CombinedOutput()
		require.Error(t, err)
		require.Regexp(t, "manager[./]image[./]digest", string(output))
	})
}

func providerObjects(t *testing.T, data []byte) map[string]*unstructured.Unstructured {
	t.Helper()
	objects := make(map[string]*unstructured.Unstructured)
	decoder := yamlutil.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	for {
		object := new(unstructured.Unstructured)
		err := decoder.Decode(object)
		if errors.Is(err, io.EOF) {
			return objects
		}
		require.NoError(t, err)
		if object.GetKind() == "" {
			continue
		}
		key := object.GetKind() + "/" + object.GetName()
		require.NotContains(t, objects, key, "duplicate resource")
		objects[key] = object
	}
}
