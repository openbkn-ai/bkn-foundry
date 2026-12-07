{{/* vim: set filetype=mustache: */}}
{{/* Expand the name of the chart. */}}

{{- define "bkn-backend.name" -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" }}
{{- end -}}


{{/* A stable release Secret keeps authenticated query cursors usable after restart. */}}
{{- define "bkn-backend.cursorSecretName" -}}
{{- default (printf "%s-query-cursor" .Release.Name | trunc 63 | trimSuffix "-") .Values.cursorEncryption.existingSecret -}}
{{- end -}}

{{/* Generate bkn-backend image */}}
{{- define "bkn-backend.image" -}}
{{- if .Values.image.registry }}
{{- printf "%s/%s:%s" .Values.image.registry .Values.image.repository .Values.image.tag -}}
{{- else -}}
{{- printf "%s:%s" .Values.image.repository .Values.image.tag -}}
{{- end -}}
{{- end -}}