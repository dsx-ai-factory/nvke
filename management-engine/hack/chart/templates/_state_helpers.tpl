{{- /*
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
*/ -}}

{{/* State namespace is an existing namespace for controller-only installations. */}}
{{- define "management-engine.stateNamespace" -}}
{{- $namespace := coalesce .Values.manager.stateNamespace .Values.state.namespace .Release.Namespace -}}
{{- range .Values.manager.env -}}
{{- if eq .name "STATE_NAMESPACE" -}}{{- $namespace = .value -}}{{- end -}}
{{- end -}}
{{- $namespace -}}
{{- end -}}

{{/* Select canonical rules from a role or mixed development RBAC bundle. */}}
{{- define "management-engine.roleRules" -}}
{{- $rules := list -}}
{{- range splitList "\n---\n" (.root.Files.Get (printf "files/%s.yaml" .file)) -}}
{{- $role := fromYaml . -}}
{{- if and (eq $role.kind $.kind) (or (empty $.name) (eq $role.metadata.name $.name)) -}}{{- $rules = $role.rules -}}{{- end -}}
{{- end -}}
{{- required (printf "missing %s rules in %s" .kind .file) $rules | toYaml -}}
{{- end -}}

{{- define "management-engine.infraTemplateNamespace" -}}
{{- default (include "management-engine.stateNamespace" .) .Values.manager.infrastructureTemplateNamespace -}}
{{- end -}}

{{/* Admission and RBAC must use the same datastore workload identities. */}}
{{- define "management-engine.managerSubjects" -}}
{{- $subjects := .Values.state.rbac.subjects -}}
{{- if and (empty $subjects) .Values.controller.enabled .Values.manager.enabled (eq .Values.manager.stateAccess.mode "inCluster") -}}
{{- $subjects = list (dict "kind" "ServiceAccount" "name" (include "management-engine.serviceAccountName" .) "namespace" .Release.Namespace) -}}
{{- end -}}
{{- $subjects | toYaml -}}
{{- end -}}

{{- define "management-engine.tenantAPISubjects" -}}
{{- $subjects := deepCopy .Values.state.rbac.tenantAPISubjects -}}
{{- if and .Values.tenantAPI.enabled (eq .Values.tenantAPI.stateAccess.mode "inCluster") -}}
{{- $subject := dict "kind" "ServiceAccount" "name" (include "management-engine.apiServiceAccount" (dict "root" . "api" .Values.tenantAPI "surface" "tenant")) "namespace" .Release.Namespace -}}
{{- $subjects = uniq (append $subjects $subject) -}}
{{- end -}}
{{- $subjects | toYaml -}}
{{- end -}}

{{/* CEL accepts JSON lists, including safely escaped external User/Group names. */}}
{{- define "management-engine.admissionIdentities" -}}
{{- $users := list -}}
{{- $groups := list -}}
{{- range . -}}
{{- if eq .kind "ServiceAccount" -}}
{{- $users = append $users (printf "system:serviceaccount:%s:%s" .namespace .name) -}}
{{- else if eq .kind "User" -}}
{{- $users = append $users .name -}}
{{- else if eq .kind "Group" -}}
{{- $groups = append $groups .name -}}
{{- end -}}
{{- end -}}
{{- dict "componentUsers" (toJson (uniq $users)) "componentGroups" (toJson (uniq $groups)) | toYaml -}}
{{- end -}}
