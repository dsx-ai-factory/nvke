{{- /*
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
*/ -}}

{{ define "cluster-service.managerArgs" }}
        - --leader-election-namespace=$(STATE_NAMESPACE)
        - {{ printf "--nvke-controller-endpoint=%s" .Values.manager.nvkeController.endpoint | quote }}
        {{- if .Values.manager.nvkeController.tokenSecret.name }}
        - --nvke-controller-token-file=/etc/nvke-controller/auth/token
        {{- end }}
        {{- if eq .Values.manager.stateAccess.mode "remote" }}
        - --kubeconfig=/etc/cluster-service/kubeconfig
        {{- end }}
        {{- if .Values.manager.infrastructureTemplateConfigMap }}
        - --infra-template-dir=/etc/cluster-service-infra
        {{- end }}
        {{- range .Values.manager.args }}
        - {{ . | quote }}
        {{- end }}
{{ end }}

{{ define "cluster-service.managerEnv" }}
        - name: STATE_NAMESPACE
          value: {{ include "cluster-service.stateNamespace" . | quote }}
        {{- range .Values.manager.env }}
        {{- if ne .name "STATE_NAMESPACE" }}
        - {{ toYaml . | nindent 10 | trim }}
        {{- end }}
        {{- end }}
        {{- range $k, $v := .Values.manager.envOverrides }}
        - name: {{ $k }}
          value: {{ $v | quote }}
        {{- end }}
{{ end }}

{{ define "cluster-service.managedMounts" }}
        - mountPath: /etc/cluster-service-infra
          name: infrastructure-templates
          readOnly: true
        {{- if eq .Values.manager.stateAccess.mode "remote" }}
        - mountPath: /etc/cluster-service
          name: cluster-service-datastore
          readOnly: true
        {{- end }}
        {{- if .Values.manager.nvkeController.tokenSecret.name }}
        - mountPath: /etc/nvke-controller/auth
          name: nvke-controller-token
          readOnly: true
        {{- end }}
{{ end }}

{{ define "cluster-service.managedVolumes" }}
      - name: infrastructure-templates
        configMap:
          name: {{ .Values.manager.infrastructureTemplateConfigMap | quote }}
      {{- if eq .Values.manager.stateAccess.mode "remote" }}
      - name: cluster-service-datastore
        secret:
          defaultMode: 292
          secretName: {{ .Values.manager.stateAccess.kubeconfigSecret.name | quote }}
          items:
          - key: {{ .Values.manager.stateAccess.kubeconfigSecret.key | quote }}
            path: kubeconfig
      {{- end }}
      {{- if .Values.manager.nvkeController.tokenSecret.name }}
      - name: nvke-controller-token
        secret:
          secretName: {{ .Values.manager.nvkeController.tokenSecret.name | quote }}
          defaultMode: 292
          items:
          - key: {{ .Values.manager.nvkeController.tokenSecret.key | quote }}
            path: token
      {{- end }}
{{ end }}

{{- define "cluster-service.infraTemplateChecksum" -}}
{{- range .Values.state.configMaps -}}
{{- if and (eq .name $.Values.manager.infrastructureTemplateConfigMap) (eq .namespace $.Release.Namespace) }}
        checksum/infrastructure-template: {{ toJson .data | sha256sum | quote }}
{{- end -}}
{{- end -}}
{{- end -}}
