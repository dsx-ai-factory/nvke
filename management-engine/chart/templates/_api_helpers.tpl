{{- /*
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
*/ -}}

{{- define "management-engine.apiServiceAccount" -}}
{{- default (include "management-engine.resourceName" (dict "suffix" (printf "%s-api" .surface) "context" .root)) .api.serviceAccount.name -}}
{{- end -}}

{{- define "management-engine.apiAuthName" -}}
{{- include "management-engine.resourceName" (dict "suffix" (printf "%s-api-auth" .surface) "context" .root) -}}
{{- end -}}

{{- define "management-engine.apiAuthData" -}}
authentication.yaml: |
  apiVersion: auth.nvke.nvidia.com/v1alpha1
  kind: AuthenticationConfiguration
  {{- toYaml .api.auth.authentication | nindent 2 }}
authorization.yaml: |
  apiVersion: auth.nvke.nvidia.com/v1alpha1
  kind: AuthorizationConfiguration
  {{- toYaml .api.auth.authorization | nindent 2 }}
roles.json: |
  {{- .root.Files.Get (printf "files/auth/%s/roles.json" .surface) | nindent 2 }}
policies.cedar: |
  {{- .root.Files.Get (printf "files/auth/%s/policies.cedar" .surface) | nindent 2 }}
{{- end -}}

{{- define "management-engine.apiPodAnnotations" -}}
{{- $annotations := deepCopy (default dict (get (default dict .api.pod) "annotations")) -}}
{{- $_ := set $annotations "checksum/api-auth" (include "management-engine.apiAuthData" . | sha256sum) -}}
{{- toYaml $annotations -}}
{{- end -}}

{{- define "management-engine.apiArgs" -}}
- --listen=:8080
- --auth-dir=/etc/cluster-service-auth
{{ if eq .api.stateAccess.mode "remote" -}}
- --kubeconfig=/etc/cluster-service/kubeconfig
{{ with .api.stateAccess.context -}}
- {{ printf "--context=%s" . | quote }}
{{ end -}}
{{ end -}}
{{ range .api.args -}}
- {{ . | quote }}
{{ end -}}
{{- end -}}

{{- define "management-engine.apiMount" -}}
- name: api-auth
  mountPath: /etc/cluster-service-auth
  readOnly: true
{{- if eq .api.stateAccess.mode "remote" }}
- name: api-datastore
  mountPath: /etc/cluster-service
  readOnly: true
{{- end }}
{{- end -}}

{{- define "management-engine.apiVolume" -}}
- name: api-auth
  configMap:
    name: {{ include "management-engine.apiAuthName" . | quote }}
    defaultMode: 292
{{- if eq .api.stateAccess.mode "remote" }}
- name: api-datastore
  secret:
    secretName: {{ .api.stateAccess.kubeconfigSecret.name | quote }}
    defaultMode: 292
    items:
    - key: {{ .api.stateAccess.kubeconfigSecret.key | quote }}
      path: kubeconfig
{{- end }}
{{- end -}}
