// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"context"
	"os"
	"strings"
	"testing"

	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	crdvalidation "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	schemacel "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	structuraldefaulting "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/listtype"
	apivalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"
)

type resourceSchema struct {
	structural *structuralschema.Structural
	openAPI    apivalidation.SchemaValidator
	cel        *schemacel.Validator
}

func loadResourceSchema(t *testing.T, resource string) resourceSchema {
	t.Helper()

	data, err := os.ReadFile("../../config/crd/bases/" + GroupName + "_" + resource + ".yaml")
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.UnmarshalStrict(data, &crd); err != nil {
		t.Fatal(err)
	}
	apiextensionsv1.SetDefaults_CustomResourceDefinition(&crd)

	var internal apiextensions.CustomResourceDefinition
	if err := apiextensionsv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(&crd, &internal, nil); err != nil {
		t.Fatal(err)
	}
	if errs := crdvalidation.ValidateCustomResourceDefinition(context.Background(), &internal); len(errs) != 0 {
		t.Fatalf("invalid generated CRD %s: %v", resource, errs)
	}

	schema := storageVersionSchema(t, internal)
	structural, err := structuralschema.NewStructural(schema)
	if err != nil {
		t.Fatal(err)
	}
	openAPI, _, err := apivalidation.NewSchemaValidator(schema)
	if err != nil {
		t.Fatal(err)
	}
	return resourceSchema{
		structural: structural,
		openAPI:    openAPI,
		cel:        schemacel.NewValidator(structural, true, celconfig.PerCallLimit),
	}
}

func storageVersionSchema(t *testing.T, crd apiextensions.CustomResourceDefinition) *apiextensions.JSONSchemaProps {
	t.Helper()

	if len(crd.Spec.Versions) != 1 || !crd.Spec.Versions[0].Served || !crd.Spec.Versions[0].Storage || crd.Spec.Versions[0].Name != GroupVersion.Version {
		t.Fatalf("expected one served storage version %s", GroupVersion.Version)
	}
	validation := crd.Spec.Versions[0].Schema
	if validation == nil {
		validation = crd.Spec.Validation
	}
	if validation == nil || validation.OpenAPIV3Schema == nil {
		t.Fatal("generated CRD has no validation schema")
	}
	return validation.OpenAPIV3Schema
}

func (s resourceSchema) validate(obj map[string]any) field.ErrorList {
	structuraldefaulting.Default(obj, s.structural)
	errs := apivalidation.ValidateCustomResource(nil, obj, s.openAPI)
	if s.cel != nil {
		celErrs, _ := s.cel.Validate(context.Background(), nil, s.structural, obj, nil, celconfig.RuntimeCELCostBudget)
		errs = append(errs, celErrs...)
	}
	return append(errs, listtype.ValidateListSetsAndMaps(nil, s.structural, obj)...)
}

func parseObject(t *testing.T, manifest string) map[string]any {
	t.Helper()

	jsonBytes, err := yaml.YAMLToJSON([]byte(manifest))
	if err != nil {
		t.Fatalf("convert test manifest to JSON: %v", err)
	}
	var obj unstructured.Unstructured
	if err := obj.UnmarshalJSON(jsonBytes); err != nil {
		t.Fatalf("unmarshal test manifest: %v", err)
	}
	return obj.Object
}

func assertValidation(t *testing.T, s resourceSchema, manifest string, wantErrSubstr string) {
	t.Helper()

	errs := s.validate(parseObject(t, manifest))
	if wantErrSubstr == "" {
		if len(errs) != 0 {
			t.Fatalf("expected object to be valid, got errors: %v", errs)
		}
		return
	}
	if len(errs) == 0 {
		t.Fatalf("expected validation error containing %q, got none", wantErrSubstr)
	}
	if !strings.Contains(errs.ToAggregate().Error(), wantErrSubstr) {
		t.Fatalf("expected validation error containing %q, got: %v", wantErrSubstr, errs)
	}
}

func TestNVKEConfigSchema(t *testing.T) {
	schema := loadResourceSchema(t, "nvkeconfigs")

	tests := []struct {
		name          string
		manifest      string
		wantErrSubstr string
	}{
		{
			name: "valid external identity",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: External
    external:
      bootstrapKubeconfigPath: /etc/nvke/bootstrap/external.kubeconfig
`,
		},
		{
			name: "valid spire tpm identity",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: SPIRE
    spire:
      serverAddress: spire.example.org:8081
      trustDomain: example.org
      trustBundleRef:
        name: spire-bundle
        key: bundle.crt
      nodeAttestor:
        type: TPM
        pluginCmd: /usr/local/lib/spire-agent/tpm_attestor_agent
      jwt:
        audience: workload-cluster
        hint: kubelet-bootstrap
  nodeRegistration:
    disableAfterJoin: false
`,
		},
		{
			name: "valid spire join token identity",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: SPIRE
    spire:
      nodeAttestor:
        type: JoinToken
        joinToken:
          ttl: 1h
`,
		},
		{
			name: "valid dsx imds identity with defaults",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: DSXIMDS
`,
		},
		{
			name: "valid dsx imds identity with overrides",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: DSXIMDS
    dsxIMDS:
      endpoint: http://169.254.169.254
      execPluginPath: /opt/dsx/bin/dsx-imds-credential
      audience: workload-cluster
`,
		},
		{
			name: "rejects missing bootstrapIdentity",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec: {}
`,
			wantErrSubstr: "bootstrapIdentity",
		},
		{
			name: "rejects unknown bootstrapIdentity type",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: Unknown
`,
			wantErrSubstr: "Unsupported value",
		},
		{
			name: "rejects external type without external block",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: External
`,
			wantErrSubstr: "external is required when type is External and forbidden otherwise",
		},
		{
			name: "rejects external type with relative bootstrapKubeconfigPath",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: External
    external:
      bootstrapKubeconfigPath: etc/nvke/bootstrap/external.kubeconfig
`,
			wantErrSubstr: "bootstrapKubeconfigPath must be an absolute path",
		},
		{
			name: "rejects external type with spire block",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: External
    external:
      bootstrapKubeconfigPath: /etc/nvke/bootstrap/external.kubeconfig
    spire:
      nodeAttestor:
        type: TPM
`,
			wantErrSubstr: "spire is required when type is SPIRE and forbidden otherwise",
		},
		{
			name: "rejects external type with dsxIMDS block",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: External
    external:
      bootstrapKubeconfigPath: /etc/nvke/bootstrap/external.kubeconfig
    dsxIMDS:
      audience: workload-cluster
`,
			wantErrSubstr: "dsxIMDS is only allowed when type is DSXIMDS",
		},
		{
			name: "rejects spire type without spire block",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: SPIRE
`,
			wantErrSubstr: "spire is required when type is SPIRE and forbidden otherwise",
		},
		{
			name: "rejects spire type without nodeAttestor",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: SPIRE
    spire:
      serverAddress: spire.example.org:8081
`,
			wantErrSubstr: "nodeAttestor",
		},
		{
			name: "rejects spire type with external block",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: SPIRE
    spire:
      nodeAttestor:
        type: TPM
    external:
      bootstrapKubeconfigPath: /etc/nvke/bootstrap/external.kubeconfig
`,
			wantErrSubstr: "external is required when type is External and forbidden otherwise",
		},
		{
			name: "rejects dsx imds type with spire block",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: DSXIMDS
    spire:
      nodeAttestor:
        type: TPM
`,
			wantErrSubstr: "spire is required when type is SPIRE and forbidden otherwise",
		},
		{
			name: "rejects spire tpm attestor with joinToken block",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: SPIRE
    spire:
      nodeAttestor:
        type: TPM
        joinToken:
          ttl: 30m
`,
			wantErrSubstr: "joinToken is only allowed when type is JoinToken",
		},
		{
			name: "rejects spire join token attestor with pluginCmd",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: SPIRE
    spire:
      nodeAttestor:
        type: JoinToken
        pluginCmd: /usr/local/lib/spire-agent/tpm_attestor_agent
`,
			wantErrSubstr: "pluginCmd must be omitted when type is JoinToken",
		},
		{
			name: "rejects spire join token attestor with non-positive ttl",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: SPIRE
    spire:
      nodeAttestor:
        type: JoinToken
        joinToken:
          ttl: 0s
`,
			wantErrSubstr: "ttl must be a positive duration",
		},
		{
			name: "rejects spire join token attestor with invalid ttl",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: SPIRE
    spire:
      nodeAttestor:
        type: JoinToken
        joinToken:
          ttl: not-a-duration
`,
			wantErrSubstr: "ttl",
		},
		{
			name: "accepts valid diskSetup partition with diskLayout and GPT GUID",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: DSXIMDS
  diskSetup:
    partitions:
      - device: /dev/nvme0n1
        tableType: gpt
        diskLayout:
          - percentage: 50
            partitionType: Linux
          - percentage: 50
            partitionType: 0FC63DAF-8483-4772-8E79-3D69D8477DE4
`,
		},
		{
			name: "rejects diskSetup partition setting both layout and diskLayout",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: DSXIMDS
  diskSetup:
    partitions:
      - device: /dev/nvme0n1
        layout: true
        diskLayout:
          - percentage: 100
`,
			wantErrSubstr: "exactly one of the fields in [layout diskLayout] must be set",
		},
		{
			name: "rejects diskSetup partition setting neither layout nor diskLayout",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: DSXIMDS
  diskSetup:
    partitions:
      - device: /dev/nvme0n1
        tableType: gpt
`,
			wantErrSubstr: "exactly one of the fields in [layout diskLayout] must be set",
		},
		{
			name: "rejects invalid diskSetup partitionType",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: DSXIMDS
  diskSetup:
    partitions:
      - device: /dev/nvme0n1
        diskLayout:
          - percentage: 100
            partitionType: NotAType
`,
			wantErrSubstr: "partitionType must be one of",
		},
		{
			name: "accepts empty file with neither content nor contentFrom",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: DSXIMDS
  files:
    - path: /etc/cloud/cloud-init.disabled
      owner: root:root
      permissions: "0644"
`,
		},
		{
			name: "rejects file setting both content and contentFrom",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: DSXIMDS
  files:
    - path: /etc/example.conf
      content: inline
      contentFrom:
        secret:
          name: example-secret
          key: data
`,
			wantErrSubstr: "only one of content or contentFrom may be specified",
		},
		{
			name: "rejects user setting both passwd and passwdFrom",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: DSXIMDS
  users:
    - name: ops
      passwd: hashed-password
      passwdFrom:
        secret:
          name: ops-password
          key: passwd
`,
			wantErrSubstr: "only one of passwd or passwdFrom may be specified",
		},
		{
			name: "rejects diskSetup partition diskLayout exceeding 100 percent",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: DSXIMDS
  diskSetup:
    partitions:
      - device: /dev/nvme0n1
        diskLayout:
          - percentage: 60
          - percentage: 50
`,
			wantErrSubstr: "the sum of all partition percentages must not be greater than 100",
		},
		{
			name: "accepts valid kubeletExtraArgs including empty boolean flag value",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: DSXIMDS
  nodeRegistration:
    kubeletExtraArgs:
      - name: node-ip
        value: 10.0.0.1
      - name: fail-swap-on
        value: ""
`,
		},
		{
			name: "rejects duplicate kubeletExtraArgs name",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: DSXIMDS
  nodeRegistration:
    kubeletExtraArgs:
      - name: node-ip
        value: 10.0.0.1
      - name: node-ip
        value: 10.0.0.2
`,
			wantErrSubstr: "kubeletExtraArgs name must be unique",
		},
		{
			name: "rejects hostname-override in kubeletExtraArgs",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: DSXIMDS
  nodeRegistration:
    kubeletExtraArgs:
      - name: hostname-override
        value: custom-node
`,
			wantErrSubstr: "use nodeRegistration.name instead of hostname-override in kubeletExtraArgs",
		},
		{
			name: "rejects underscore hostname_override in kubeletExtraArgs",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: DSXIMDS
  nodeRegistration:
    kubeletExtraArgs:
      - name: hostname_override
        value: custom-node
`,
			wantErrSubstr: "use nodeRegistration.name instead of hostname-override in kubeletExtraArgs",
		},
		{
			name: "rejects bootstrap-kubeconfig in kubeletExtraArgs",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: DSXIMDS
  nodeRegistration:
    kubeletExtraArgs:
      - name: bootstrap-kubeconfig
        value: /etc/custom/bootstrap.kubeconfig
`,
			wantErrSubstr: "bootstrap-kubeconfig, kubeconfig, config, and config-dir are managed by the bootstrap provider",
		},
		{
			name: "rejects underscore bootstrap_kubeconfig in kubeletExtraArgs",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: DSXIMDS
  nodeRegistration:
    kubeletExtraArgs:
      - name: bootstrap_kubeconfig
        value: /etc/custom/bootstrap.kubeconfig
`,
			wantErrSubstr: "bootstrap-kubeconfig, kubeconfig, config, and config-dir are managed by the bootstrap provider",
		},
		{
			name: "rejects config-dir in kubeletExtraArgs",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: DSXIMDS
  nodeRegistration:
    kubeletExtraArgs:
      - name: config-dir
        value: /etc/custom/kubelet.conf.d
`,
			wantErrSubstr: "bootstrap-kubeconfig, kubeconfig, config, and config-dir are managed by the bootstrap provider",
		},
		{
			name: "rejects embedded value in kubeletExtraArgs name",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: DSXIMDS
  nodeRegistration:
    kubeletExtraArgs:
      - name: kubeconfig=/var/lib/kubelet/custom.conf
        value: ""
`,
			wantErrSubstr: "should match '^[a-zA-Z0-9][a-zA-Z0-9_-]*$'",
		},
		{
			name: "rejects whitespace in kubeletExtraArgs name",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: DSXIMDS
  nodeRegistration:
    kubeletExtraArgs:
      - name: "v 4"
        value: ""
`,
			wantErrSubstr: "should match '^[a-zA-Z0-9][a-zA-Z0-9_-]*$'",
		},
		{
			name: "rejects leading dashes in kubeletExtraArgs name",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: DSXIMDS
  nodeRegistration:
    kubeletExtraArgs:
      - name: --node-ip
        value: 10.0.0.1
`,
			wantErrSubstr: "should match '^[a-zA-Z0-9][a-zA-Z0-9_-]*$'",
		},
		{
			name: "accepts duplicate file paths when appending",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: DSXIMDS
  files:
    - path: /etc/hosts
      content: "10.0.0.1 host-a\n"
    - path: /etc/hosts
      append: true
      content: "10.0.0.2 host-b\n"
    - path: /etc/hosts
      append: true
      content: "10.0.0.3 host-c\n"
`,
		},
		{
			name: "rejects duplicate non-append file paths",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: DSXIMDS
  files:
    - path: /etc/example.conf
      content: first
    - path: /etc/example.conf
      append: false
      content: second
`,
			wantErrSubstr: "duplicate non-append file paths are not allowed",
		},
		{
			name: "rejects duplicate file paths when both omit append",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfig
metadata:
  name: worker-1
  namespace: default
spec:
  bootstrapIdentity:
    type: DSXIMDS
  files:
    - path: /etc/example.conf
      content: first
    - path: /etc/example.conf
      content: second
`,
			wantErrSubstr: "duplicate non-append file paths are not allowed",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assertValidation(t, schema, tc.manifest, tc.wantErrSubstr)
		})
	}
}

func TestNVKEConfigTemplateSchema(t *testing.T) {
	schema := loadResourceSchema(t, "nvkeconfigtemplates")

	tests := []struct {
		name          string
		manifest      string
		wantErrSubstr string
	}{
		{
			name: "valid template with spire tpm",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfigTemplate
metadata:
  name: worker-template
  namespace: default
spec:
  template:
    spec:
      bootstrapIdentity:
        type: SPIRE
        spire:
          nodeAttestor:
            type: TPM
`,
		},
		{
			name: "rejects missing template spec",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfigTemplate
metadata:
  name: worker-template
  namespace: default
spec:
  template: {}
`,
			wantErrSubstr: "spec",
		},
		{
			name: "rejects template with spire missing nodeAttestor",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfigTemplate
metadata:
  name: worker-template
  namespace: default
spec:
  template:
    spec:
      bootstrapIdentity:
        type: SPIRE
        spire: {}
`,
			wantErrSubstr: "nodeAttestor",
		},
		{
			name: "rejects template with relative external kubeconfig path",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfigTemplate
metadata:
  name: worker-template
  namespace: default
spec:
  template:
    spec:
      bootstrapIdentity:
        type: External
        external:
          bootstrapKubeconfigPath: relative/path.kubeconfig
`,
			wantErrSubstr: "bootstrapKubeconfigPath must be an absolute path",
		},
		{
			name: "rejects template with mismatched union branch",
			manifest: `
apiVersion: bootstrap.cluster.x-k8s.io/v1alpha1
kind: NVKEConfigTemplate
metadata:
  name: worker-template
  namespace: default
spec:
  template:
    spec:
      bootstrapIdentity:
        type: DSXIMDS
        spire:
          nodeAttestor:
            type: TPM
`,
			wantErrSubstr: "spire is required when type is SPIRE and forbidden otherwise",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assertValidation(t, schema, tc.manifest, tc.wantErrSubstr)
		})
	}
}
