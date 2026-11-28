#!/usr/bin/env bash
# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

# extraEnvOverlay must be rendered after extraEnv without replacing it, and its
# entries are templated against the chart values.
set -euo pipefail
chart_dir="$(cd "$(dirname "$0")/../helm/agent-retrieval" && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT

cat >"${tmp}/base.yaml" <<'YAML'
extraEnv:
  - name: BASE_ONE
    value: "base"
YAML
cat >"${tmp}/overlay.yaml" <<'YAML'
extraEnvOverlay:
  - name: OVERLAY_ONE
    value: "overlay"
  - name: OVERLAY_URL
    value: 'http://{{ .Release.Name }}.{{ .Values.namespace }}.svc.cluster.local:{{ .Values.service.port }}/x/'
YAML

out="$(helm template rel "$chart_dir" --show-only templates/deployment.yaml -f "${tmp}/base.yaml" -f "${tmp}/overlay.yaml" --set namespace=ns1)"
for want in 'name: BASE_ONE' 'name: OVERLAY_ONE' 'value: http://rel.ns1.svc.cluster.local:30779/x/'; do
    grep -qF -- "${want}" <<<"${out}" || { echo "missing in rendered deployment: ${want}" >&2; exit 1; }
done
base_line="$(grep -n 'name: BASE_ONE' <<<"${out}" | head -1 | cut -d: -f1)"
over_line="$(grep -n 'name: OVERLAY_ONE' <<<"${out}" | head -1 | cut -d: -f1)"
[[ "${base_line}" -lt "${over_line}" ]] || { echo 'extraEnvOverlay must render after extraEnv' >&2; exit 1; }

plain="$(helm template rel "$chart_dir" --show-only templates/deployment.yaml)"
! grep -q 'OVERLAY_' <<<"${plain}" || { echo 'default render must not carry overlay entries' >&2; exit 1; }
echo 'extraEnvOverlay chart regression checks passed'
