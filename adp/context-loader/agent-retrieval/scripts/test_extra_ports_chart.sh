#!/usr/bin/env bash
# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

# service.extraPorts is off by default and, when set, opens a named port on the
# container and the Service and hands it to the process through
# extra_listeners.<name>.port. It must never share the main port.
set -euo pipefail
chart_dir="$(cd "$(dirname "$0")/../helm/agent-retrieval" && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT

fail() { echo "$*" >&2; exit 1; }
render() { helm template rel "$chart_dir" --set namespace=ns1 "$@"; }

# Default: no second port anywhere.
plain="$(render)"
for pattern in 'ext-' 'extra_listeners' '30780'; do
    ! grep -qF -- "${pattern}" <<<"${plain}" || fail "default render must not contain ${pattern}"
done

cat >"${tmp}/ports.yaml" <<'YAML'
service:
  extraPorts:
    - name: sandbox
      port: 30780
    - name: probe
      port: 30781
YAML
out="$(render -f "${tmp}/ports.yaml")"
for want in 'name: ext-sandbox' 'port: 30780' 'targetPort: 30780' 'containerPort: 30780' \
    'name: ext-probe' 'containerPort: 30781' 'extra_listeners:' '      sandbox:' '      probe:' '        port: 30781'; do
    grep -qF -- "${want}" <<<"${out}" || fail "missing in rendered chart: ${want}"
done
grep -qF 'containerPort: 30779' <<<"${out}" || fail 'main port must stay'

# The values of an extra port are available to extraEnvOverlay templates.
cat >"${tmp}/overlay.yaml" <<'YAML'
extraEnvOverlay:
  - name: FIRST_EXTRA_PORT
    value: '{{ (index .Values.service.extraPorts 0).port }}'
YAML
render -f "${tmp}/ports.yaml" -f "${tmp}/overlay.yaml" --show-only templates/deployment.yaml \
    | grep -qE "value: '?\"?30780" || fail 'extraEnvOverlay cannot read service.extraPorts'

expect_fail() {
    local want="$1"; shift
    local err
    if err="$(render "$@" 2>&1)"; then fail "render must fail: ${want}"; fi
    grep -qF -- "${want}" <<<"${err}" || fail "wrong error for ${want}: ${err}"
}
expect_fail 'must differ' --set 'service.extraPorts[0].name=sandbox' --set 'service.extraPorts[0].port=30779'
expect_fail 'must differ' -f "${tmp}/ports.yaml" --set 'service.extraPorts[1].port=30780'
expect_fail 'between 1 and 65535' --set 'service.extraPorts[0].name=sandbox' --set 'service.extraPorts[0].port=70000'
expect_fail 'between 1 and 65535' --set 'service.extraPorts[0].name=sandbox' --set 'service.extraPorts[0].port=0'
expect_fail 'lower-case letters' --set 'service.extraPorts[0].name=Bad_Name' --set 'service.extraPorts[0].port=30780'
expect_fail 'listed twice' -f "${tmp}/ports.yaml" --set 'service.extraPorts[1].name=sandbox'
echo 'extraPorts chart regression checks passed'
