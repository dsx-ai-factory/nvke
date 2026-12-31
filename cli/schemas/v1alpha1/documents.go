// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package v1alpha1 holds the v1alpha1 install manifest and management plane documents and their schemas.
package v1alpha1

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
	yamlv3 "go.yaml.in/yaml/v3"
	"sigs.k8s.io/yaml"
)

const (
	ManagementPlaneKind = "ManagementPlane"

	installManifestSchema = "install-manifest.schema.yaml"
	managementPlaneSchema = "management-plane.schema.yaml"
	// schemaBase identifies the embedded schemas, so that an error names a schema and not a path on the host.
	schemaBase = "nvke://schemas/v1alpha1/"
	// bootstrapAnchor selects the install manifest schema that requires a value for every literal setting.
	bootstrapAnchor = "#bootstrap"
)

//go:embed install-manifest.schema.yaml management-plane.schema.yaml
var schemaFiles embed.FS

// InstallManifest names the bundles that bootstrap installs and the infrastructure provider of the management plane cluster.
type InstallManifest struct {
	APIVersion string              `json:"apiVersion"`
	Kind       string              `json:"kind"`
	Metadata   Metadata            `json:"metadata"`
	Spec       InstallManifestSpec `json:"spec"`
}

type Metadata struct {
	Name string `json:"name"`
}

// InstallManifestSpec holds the bundles of an install manifest. ManagementPlaneBundle is nil when the manifest omits it.
type InstallManifestSpec struct {
	BootstrapInfraProvider string  `json:"bootstrapInfraProvider"`
	SeedBundle             Bundle  `json:"seedBundle"`
	ManagementPlaneBundle  *Bundle `json:"managementPlaneBundle,omitempty"`
}

// Bundle is the set of deployment artifacts installed together on one cluster.
type Bundle struct {
	DeploymentTool      string               `json:"deploymentTool"`
	Location            string               `json:"location"`
	Digest              string               `json:"digest"`
	InstallTimeSettings []InstallTimeSetting `json:"installTimeSettings,omitempty"`
}

// InstallTimeSetting sends a value to one field of one component of a bundle.
// From is "literal", with the value in Value, or the name of a source that nvkectl resolves.
type InstallTimeSetting struct {
	From  string             `json:"from"`
	Type  string             `json:"type,omitempty"`
	Value any                `json:"value,omitempty"`
	To    SettingDestination `json:"to"`
}

// SettingDestination names the component and the field that receive an install-time setting.
type SettingDestination struct {
	Component string `json:"component"`
	Path      string `json:"path"`
}

// ManagementPlane describes the cluster that hosts the NVKE management plane and pins its install manifest.
type ManagementPlane struct {
	APIVersion string              `json:"apiVersion"`
	Kind       string              `json:"kind"`
	Metadata   Metadata            `json:"metadata"`
	Spec       ManagementPlaneSpec `json:"spec"`
}

// ManagementPlaneSpec holds the reference to the install manifest.
// Cluster, Infra and Spire hold their blocks as the document writes them.
type ManagementPlaneSpec struct {
	Cluster            map[string]any `json:"cluster"`
	Infra              map[string]any `json:"infra,omitempty"`
	Spire              map[string]any `json:"spire,omitempty"`
	InstallManifestRef string         `json:"installManifestRef"`
}

// DecodeInstallManifest reads an install manifest that bootstrap can use.
// It rejects a document that the schema does not accept and a literal setting without a value.
func DecodeInstallManifest(data []byte) (InstallManifest, error) {
	var manifest InstallManifest
	if err := decode(data, installManifestSchema+bootstrapAnchor, &manifest); err != nil {
		return InstallManifest{}, fmt.Errorf("install manifest: %w", err)
	}
	return manifest, nil
}

// DecodeManagementPlane reads a management plane document. It rejects a document that the schema does not accept.
func DecodeManagementPlane(data []byte) (ManagementPlane, error) {
	var plane ManagementPlane
	if err := decode(data, managementPlaneSchema, &plane); err != nil {
		return ManagementPlane{}, fmt.Errorf("management plane: %w", err)
	}
	return plane, nil
}

// compiledSchemas compiles the embedded schemas once. Format assertions are on, as the schemas require.
var compiledSchemas = sync.OnceValues(func() (map[string]*jsonschema.Schema, error) {
	compiler := jsonschema.NewCompiler()
	compiler.AssertFormat()
	for _, name := range []string{installManifestSchema, managementPlaneSchema} {
		raw, err := schemaFiles.ReadFile(name)
		if err != nil {
			return nil, err
		}
		var schema any
		if err := yaml.Unmarshal(raw, &schema); err != nil {
			return nil, fmt.Errorf("decode %s: %w", name, err)
		}
		if err := compiler.AddResource(schemaBase+name, schema); err != nil {
			return nil, err
		}
	}
	compiled := make(map[string]*jsonschema.Schema)
	for _, name := range []string{installManifestSchema + bootstrapAnchor, managementPlaneSchema} {
		schema, err := compiler.Compile(schemaBase + name)
		if err != nil {
			return nil, err
		}
		compiled[name] = schema
	}
	return compiled, nil
})

func decode(data []byte, schema string, document any) error {
	// The decoders below read the first YAML document only. A trailing separator starts an empty document.
	documents := yamlv3.NewDecoder(bytes.NewReader(data))
	var first, second yamlv3.Node
	if err := documents.Decode(&first); err == nil {
		switch err := documents.Decode(&second); {
		case err == nil && !emptyDocument(&second):
			return errors.New("the file holds more than one YAML document")
		case err != nil && !errors.Is(err, io.EOF):
			return err
		}
	}
	var untyped any
	if err := yaml.UnmarshalStrict(data, &untyped); err != nil {
		return err
	}
	schemas, err := compiledSchemas()
	if err != nil {
		return fmt.Errorf("compile schemas: %w", err)
	}
	if err := schemas[schema].Validate(untyped); err != nil {
		return err
	}
	return yaml.UnmarshalStrict(data, document)
}

func emptyDocument(node *yamlv3.Node) bool {
	return len(node.Content) == 0 || node.Content[0].Tag == "!!null"
}
