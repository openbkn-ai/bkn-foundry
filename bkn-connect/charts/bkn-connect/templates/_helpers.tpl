{{/* Origin of the platform's public address, without a default port. */}}
{{- define "bkn-connect.accessOrigin" -}}
{{- $aa := .Values.accessAddress | default dict -}}
{{- if $aa.host -}}
{{- $scheme := $aa.scheme | default "https" -}}
{{- $port := $aa.port | default "" | toString -}}
{{- if or (eq $port "") (and (eq $scheme "https") (eq $port "443")) (and (eq $scheme "http") (eq $port "80")) -}}
{{- printf "%s://%s" $scheme $aa.host -}}
{{- else -}}
{{- printf "%s://%s:%s" $scheme $aa.host $port -}}
{{- end -}}
{{- end -}}
{{- end -}}
