{{/* Chart name. */}}
{{- define "agentgw.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/* Fully qualified app name. */}}
{{- define "agentgw.fullname" -}}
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

{{- define "agentgw.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{ include "agentgw.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{- define "agentgw.selectorLabels" -}}
app.kubernetes.io/name: {{ include "agentgw.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "agentgw.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "agentgw.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/* Image reference; a digest takes precedence over a tag. */}}
{{- define "agentgw.image" -}}
{{- if .Values.image.digest }}
{{- printf "%s@%s" .Values.image.repository .Values.image.digest }}
{{- else }}
{{- printf "%s:%s" .Values.image.repository (default .Chart.AppVersion .Values.image.tag) }}
{{- end }}
{{- end }}

{{/*
Gateway configuration. The chart owns the listen addresses: the admin API
stays on localhost unless a token secret is configured.
*/}}
{{- define "agentgw.config" -}}
{{- $cfg := deepCopy (default dict .Values.config) }}
{{- $auth := default dict (get $cfg "auth") }}
{{- $jwt := default dict (get $auth "jwt") }}
{{- if and (eq (default "api_key" (get $auth "mode")) "jwt") (empty (get $jwt "issuers")) }}
{{- fail "config.auth.jwt.issuers is empty. Add your cluster's OIDC issuer with audiences [agentgw]; find it with: aws eks describe-cluster --name <cluster> --query cluster.identity.oidc.issuer --output text" }}
{{- end }}
{{- $_ := set $cfg "listen" ":8080" }}
{{- if .Values.admin.existingSecret }}
{{- $_ := set $cfg "admin_listen" (printf ":%v" .Values.admin.port) }}
{{- $_ := set $cfg "admin_token_env" "AGENTGW_ADMIN_TOKEN" }}
{{- else }}
{{- $_ := set $cfg "admin_listen" (printf "127.0.0.1:%v" .Values.admin.port) }}
{{- $_ := unset $cfg "admin_token_env" }}
{{- end }}
{{- if .Values.metrics.enabled }}
{{- $_ := set $cfg "metrics_listen" (printf ":%v" .Values.metrics.port) }}
{{- else }}
{{- $_ := unset $cfg "metrics_listen" }}
{{- end }}
{{- toYaml $cfg }}
{{- end }}
