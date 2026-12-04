{{/*
Validate service.extraPorts: each entry is {name, port}. The name selects the
extra listener a binary registered (config key extra_listeners.<name>.port) and
names the Service and container port ("ext-<name>"). Fails the render on a bad
name, a port outside 1-65535, or a name or port used twice or equal to
service.port, so an extra listener can never share the main (trusted) port.
*/}}
{{- define "agent-retrieval.validateExtraPorts" -}}
{{- $names := dict }}
{{- $ports := dict (toString .Values.service.port) "service.port" }}
{{- range $i, $p := (.Values.service.extraPorts | default list) }}
{{- if not (regexMatch "^[a-z0-9][a-z0-9-]{0,10}$" (toString $p.name)) }}
{{- fail (printf "service.extraPorts[%d].name must be 1-11 characters of lower-case letters, digits and hyphens" $i) }}
{{- end }}
{{- if or (lt (int $p.port) 1) (gt (int $p.port) 65535) }}
{{- fail (printf "service.extraPorts[%d].port must be a number between 1 and 65535" $i) }}
{{- end }}
{{- if hasKey $names $p.name }}
{{- fail (printf "service.extraPorts name %q is listed twice" $p.name) }}
{{- end }}
{{- if hasKey $ports (toString (int $p.port)) }}
{{- fail (printf "service.extraPorts[%d].port %d must differ from %s and the other extra ports" $i (int $p.port) (get $ports (toString (int $p.port)))) }}
{{- end }}
{{- $_ := set $names $p.name true }}
{{- $_ := set $ports (toString (int $p.port)) (printf "service.extraPorts[%d]" $i) }}
{{- end }}
{{- end }}
