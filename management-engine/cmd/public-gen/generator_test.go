// SPDX-License-Identifier: Apache-2.0

// These tests verify public projection generation and detect stale output.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGenerate(t *testing.T) {
	const baseSource = "package v1\ntype WidgetSpec struct {\n// +nvke:catalog:include\n" +
		"Enabled bool `json:\"enabled,omitempty\"` }\n" +
		"type Widget struct {\n// +nvke:catalog:include\nSpec WidgetSpec `json:\"spec\"` }\n"
	const catalogMarker = "// +nvke:catalog:view\n"
	for _, tt := range []struct {
		name, change, metadata, validation, module, extraMarkers, wantError string
		stale, deepcopy                                                     bool
	}{
		{name: "missing output and default validation"},
		{name: "changed spec with stale public output", change: "rename", stale: true},
		{
			name: "stale deepcopy needs normal generation first", change: "rename", stale: true, deepcopy: true,
			wantError: "undefined: WidgetSpec",
		},
		{
			name: "handwritten validation references generated type", stale: true,
			validation: "func (w PublicWidget) Validate() error { _ = w.Spec.Enabled; return nil }",
		},
		{
			name: "internal validation has wrong result", validation: "func (Widget) Validate() string { return \"bad\" }",
			wantError: "wrong type for method Validate",
		},
		{
			name: "public validation has wrong result", validation: "func (PublicWidget) Validate() string { return \"bad\" }",
			wantError: "wrong type for method Validate",
		},
		{
			name:       "pointer validation cannot satisfy value contract",
			validation: "func (*Widget) Validate() error { return nil }",
			wantError:  "Validate must have a value receiver",
		},
		{name: "another provider module", module: "example.test/widget-provider"},
		{name: "genuine source error", change: "invalid", wantError: "undefined: Missing"},
		{
			name: "stale deepcopy cannot hide handwritten errors", change: "rename-invalid", stale: true, deepcopy: true,
			wantError: "undefined: Missing",
		},
		{
			name: "stale deepcopy cannot hide unresolved selected spec", change: "invalid-spec", deepcopy: true,
			wantError: "undefined: Missing",
		},
		{name: "annotated type must be a struct", change: "non-struct", wantError: "source Widget must be a declared struct"},
		{name: "private metadata rejected", metadata: "namespace", wantError: "unsupported or duplicate metadata"},
		{
			name: "unknown marker rejected", extraMarkers: "// +nvke:public:unsupported=true\n",
			wantError: `unknown public marker "unsupported"`,
		},
		{
			name: "duplicate marker rejected", extraMarkers: "// +nvke:public:name=Other\n",
			wantError: `duplicate public marker "name"`,
		},
		{
			name: "catalog and public coexist with stale output", extraMarkers: catalogMarker,
			stale: true,
		},
		{
			name: "catalog marker rejects custom names", extraMarkers: "// +nvke:catalog:view=CustomWidget\n",
			wantError: "invalid or duplicate catalog marker",
		},
		{
			name: "catalog marker duplicate", extraMarkers: catalogMarker + catalogMarker,
			wantError: "invalid or duplicate catalog marker",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "management-engine")
			require.NoError(t, os.MkdirAll(root, 0o755))
			write := func(path, body string) {
				t.Helper()
				filename := filepath.Join(root, path)
				require.NoError(t, os.MkdirAll(filepath.Dir(filename), 0o755))
				require.NoError(t, os.WriteFile(filename, []byte(body), 0o644))
			}
			module := "github.com/dsx-ai-factory/nvke/management-engine"
			write("go.mod", "module "+module+"\n\ngo 1.27.3\n")
			helper, err := os.ReadFile("../../pkg/projection/json.go")
			require.NoError(t, err)
			write("pkg/projection/json.go", string(helper))
			if tt.module != "" {
				write("library/go.mod", "module "+module+"\n\ngo 1.27.3\n")
				write("library/pkg/projection/json.go", string(helper))
				write("go.mod", "module "+tt.module+"\n\ngo 1.27.3\nrequire "+module+" v0.0.0\nreplace "+module+" => ./library\n")
				module = tt.module
			}
			metadata := tt.metadata
			if metadata == "" {
				metadata = "name"
			}
			markers := "// +nvke:public:name=PublicWidget\n// +nvke:public:path=/widgets\n" +
				"// +nvke:public:metadata=" + metadata + "\n" + tt.extraMarkers
			source := strings.Replace(baseSource, "type Widget struct", markers+"type Widget struct", 1)
			write("config/crd/bases/widgets.yaml", `spec:
  group: example.test
  names: {kind: Widget, plural: widgets}
  scope: Namespaced
  versions:
  - {name: v1, served: true, storage: true}
`)
			write("apis/v1/widget.go", source)
			if tt.deepcopy {
				data, err := os.ReadFile("testdata/zz_generated.deepcopy.go")
				require.NoError(t, err)
				write("apis/v1/zz_generated.deepcopy.go", string(data))
			}
			if tt.stale {
				require.NoError(t, generate(root, false))
				if strings.HasPrefix(tt.change, "rename") {
					write("apis/v1/widget.go", strings.ReplaceAll(source, "WidgetSpec", "ChangedSpec"))
				} else {
					write(publicOutput, "package v1\nvar broken =\n")
				}
				write(catalogOutput, "package v1\nvar obsolete = MissingCatalog{}\n")
			}
			if tt.validation != "" {
				write("apis/v1/validation.go", "package v1\n"+tt.validation+"\n")
			}
			switch tt.change {
			case "invalid":
				write("apis/v1/widget.go", source+"var broken Missing\n")
			case "rename-invalid":
				write("apis/v1/widget.go", strings.ReplaceAll(source, "WidgetSpec", "ChangedSpec")+"var broken Missing\n")
			case "invalid-spec":
				write("apis/v1/widget.go", strings.Replace(source, "Spec WidgetSpec", "Spec Missing", 1))
			case "non-struct":
				write("apis/v1/widget.go", strings.ReplaceAll(source,
					"type Widget struct {\n// +nvke:catalog:include\nSpec WidgetSpec `json:\"spec\"` }", "type Widget string"))
			}
			previous := map[string][]byte{}
			for _, path := range []string{publicOutput, registryOutput, catalogOutput} {
				previous[path], _ = os.ReadFile(filepath.Join(root, path))
			}
			err = generate(root, false)
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				for path, before := range previous {
					after, _ := os.ReadFile(filepath.Join(root, path))
					require.Equal(t, before, after, "invalid input must not change %s", path)
				}
				return
			}
			require.NoError(t, err)
			require.NoError(t, generate(root, true))
			output, err := os.ReadFile(filepath.Join(root, publicOutput))
			require.NoError(t, err)
			require.Contains(t, string(output), "+kubebuilder:object:generate=false")
			require.NotContains(t, string(output), "UID")
			require.Equal(t, tt.validation == "", strings.Contains(string(output), "func (PublicWidget) Validate() error"))
			if tt.change == "rename" {
				require.Contains(t, string(output), "ChangedSpec")
			}
			registry, err := os.ReadFile(filepath.Join(root, registryOutput))
			require.NoError(t, err)
			require.Contains(t, string(registry), `v1 "`+module+`/apis/v1"`)
			require.Contains(t, string(registry),
				`NewRegistration[v1.PublicWidget, v1.Widget]("/widgets", "Widget", resource.ResourceInfo{`)
			require.Contains(t, string(registry), `Group: "example.test", Version: "v1", Kind: "Widget"`)
			require.Contains(t, string(registry), `Scope: resource.Scope("Namespaced")`)
			catalog, err := os.ReadFile(filepath.Join(root, catalogOutput))
			require.NoError(t, err)
			if strings.Contains(tt.extraMarkers, catalogMarker) {
				require.Contains(t, string(catalog), "type CatalogWidget struct")
				require.Contains(t, string(catalog), "type CatalogWidgetSpec struct")
				require.NotContains(t, string(catalog), "CatalogView()")
				write("apis/v1/widget.go", strings.Replace(source, catalogMarker, "", 1))
				require.NoError(t, generate(root, false))
				for path, want := range map[string][]byte{
					publicOutput: output, registryOutput: registry,
					catalogOutput: []byte(emptyCatalogOutput),
				} {
					got, err := os.ReadFile(filepath.Join(root, path))
					require.NoError(t, err)
					require.Equal(t, want, got, "catalog opt-in must only affect %s", catalogOutput)
				}
			} else {
				require.Equal(t, emptyCatalogOutput, string(catalog))
			}
			write(publicOutput, string(output)+"\n// drift\n")
			require.ErrorContains(t, generate(root, true), "is stale")
		})
	}
}

const emptyCatalogOutput = generatedHeader + `
package v1

import (
	"reflect"
)

// CatalogSchemaSources maps projections to their source types for OpenAPI generation.
func CatalogSchemaSources() map[reflect.Type]reflect.Type {
	return map[reflect.Type]reflect.Type{}
}
`
