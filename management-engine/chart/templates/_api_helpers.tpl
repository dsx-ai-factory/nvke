{{- /*
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
*/ -}}

{{- define "management-engine.apiServiceAccount" -}}
{{- default (include "management-engine.resourceName" (dict "suffix" (printf "%s-api" .surface) "context" .root)) .api.serviceAccount.name -}}
{{- end -}}

{{- define "management-engine.apiArgs" -}}
- --listen=:8080
{{ if eq .api.stateAccess.mode "remote" -}}
- --kubeconfig=/etc/cluster-service/kubeconfig
{{ with .api.stateAccess.context -}}
- {{ printf "--context=%s" . | quote }}
{{ end -}}
{{ end -}}
{{ if or .api.authentication.config .api.authentication.existingConfigMap -}}
- --auth-config=/etc/cluster-service-authentication/authentication.yaml
{{ end -}}
{{ if or .api.authorization.config .api.authorization.existingConfigMap -}}
- --authz-dir=/etc/cluster-service-authorization
{{ end -}}
{{ range .api.args -}}
- {{ . | quote }}
{{ end -}}
{{- end -}}

{{- define "management-engine.apiMount" -}}
{{- if eq .api.stateAccess.mode "remote" }}
- name: api-datastore
  mountPath: /etc/cluster-service
  readOnly: true
{{- end }}
{{- range $kind := list "authentication" "authorization" }}
{{- $settings := index $.api $kind }}
{{- if or $settings.config $settings.existingConfigMap }}
- name: api-{{ $kind }}
  mountPath: /etc/cluster-service-{{ $kind }}
  readOnly: true
{{- end }}
{{- end }}
{{- end -}}

{{- define "management-engine.apiVolume" -}}
{{- if eq .api.stateAccess.mode "remote" }}
- name: api-datastore
  secret:
    secretName: {{ .api.stateAccess.kubeconfigSecret.name | quote }}
    defaultMode: 292
    items:
    - key: {{ .api.stateAccess.kubeconfigSecret.key | quote }}
      path: kubeconfig
{{- end }}
{{- range $kind := list "authentication" "authorization" }}
{{- $settings := index $.api $kind }}
{{- if or $settings.config $settings.existingConfigMap }}
- name: api-{{ $kind }}
  configMap:
    name: {{ include "management-engine.apiAuthConfigMap" (dict "root" $.root "api" $.api "surface" $.surface "kind" $kind) | quote }}
{{- end }}
{{- end }}
{{- end -}}

{{- define "management-engine.apiAuthConfigMap" -}}
{{- $settings := index .api .kind -}}
{{- default (include "management-engine.resourceName" (dict "suffix" (printf "%s-%s" .surface .kind) "context" .root)) $settings.existingConfigMap -}}
{{- end -}}
