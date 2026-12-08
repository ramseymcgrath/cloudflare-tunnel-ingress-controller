{{/* Chart name. */}}
{{- define "ctic.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/* Fully qualified app name. */}}
{{- define "ctic.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{- define "ctic.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "ctic.labels" -}}
helm.sh/chart: {{ include "ctic.chart" . }}
{{ include "ctic.selectorLabels" . }}
app.kubernetes.io/version: {{ include "ctic.imageTag" . | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{- define "ctic.selectorLabels" -}}
app.kubernetes.io/name: {{ include "ctic.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "ctic.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "ctic.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{- define "ctic.imageTag" -}}
{{- default .Chart.AppVersion .Values.image.tag }}
{{- end }}

{{/* Value of IngressClass spec.controller. Fixed by the controller binary. */}}
{{- define "ctic.controllerName" -}}
github.com/ramseymcgrath/cloudflare-tunnel-ingress-controller
{{- end }}

{{/* Secret holding the Cloudflare API token. */}}
{{- define "ctic.apiTokenSecretName" -}}
{{- if .Values.cloudflare.existingSecret }}
{{- .Values.cloudflare.existingSecret }}
{{- else }}
{{- printf "%s-api-token" (include "ctic.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}

{{/* Fail early on missing required settings. */}}
{{- define "ctic.validate" -}}
{{- if not .Values.cloudflare.accountId }}
{{- fail "cloudflare.accountId is required" }}
{{- end }}
{{- if and (not .Values.cloudflare.existingSecret) (not .Values.cloudflare.apiToken) }}
{{- fail "set cloudflare.apiToken or cloudflare.existingSecret" }}
{{- end }}
{{- if and .Values.metrics.serviceMonitor.enabled (not .Values.metrics.service.enabled) }}
{{- fail "metrics.serviceMonitor.enabled requires metrics.service.enabled" }}
{{- end }}
{{- end }}
