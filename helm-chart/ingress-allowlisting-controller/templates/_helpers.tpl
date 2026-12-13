{{/* vim: set filetype=mustache: */}}
{{/*
Expand the name of the chart.
*/}}
{{- define "name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 24 | trimSuffix "-" -}}
{{- end -}}

{{/*
Create a default fully qualified app name.
We truncate at 24 chars because some Kubernetes name fields are limited to this (by the DNS naming spec).
*/}}
{{- define "fullname" -}}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- printf "%s-%s" .Release.Name $name | trunc 24 | trimSuffix "-" -}}
{{- end -}}

{{/*
"true" when the admission webhook of the AllowListPatch and AllowListGenerate kinds is served: it
belongs to their controllers.
*/}}
{{- define "webhook.enabled" -}}
{{- if and .Values.allowlistPatch.enabled .Values.allowlistPatch.webhook.enabled -}}true{{- end -}}
{{- end -}}

{{/* The name of the webhook's Service, Certificate and Issuer prefix. */}}
{{- define "webhook.name" -}}
{{ .Release.Name }}-webhook
{{- end -}}

{{/*
Who makes the serving certificate: "cert-manager" or "generated". auto picks cert-manager when the
cluster serves cert-manager.io/v1 (helm template, which asks no cluster, gets generated).
*/}}
{{- define "webhook.certSource" -}}
{{- $source := .Values.allowlistPatch.webhook.certificate.source | default "auto" -}}
{{- if eq $source "auto" -}}
{{- if .Capabilities.APIVersions.Has "cert-manager.io/v1" -}}cert-manager{{- else -}}generated{{- end -}}
{{- else -}}
{{- $source -}}
{{- end -}}
{{- end -}}

{{- define "deployment.apiVersion" -}}
{{- if ge .Capabilities.KubeVersion.Minor "16" -}}
"apps/v1"
{{- else -}}
"extensions/v1beta1"
{{- end -}}
{{- end -}}
