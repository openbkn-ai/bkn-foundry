#!/usr/bin/env bash
# Checks the chart as it renders. Run: bash scripts/test_chart.sh
set -euo pipefail

chart="$(cd "$(dirname "$0")/.." && pwd)/charts/bkn-connect"

render() { helm template bkn-connect "$chart" --namespace openbkn "$@"; }
fail() { echo "FAIL: $1" >&2; exit 1; }

expect() { # <what> <text to find> <helm arguments…>
  local what="$1" text="$2" out
  shift 2
  out="$(render "$@")" || fail "$what: does not render"
  grep -qF -- "$text" <<<"$out" || fail "$what: no '$text'"
}

refuse() { # <what> <part of the message> <helm arguments…>
  local what="$1" text="$2" out
  shift 2
  if out="$(render "$@" 2>&1)"; then fail "$what: renders"; fi
  grep -qF -- "$text" <<<"$out" || fail "$what: another error: $out"
}

helm lint "$chart" >/dev/null || fail "helm lint"

expect "public path" "path: /api/bkn-connect/v1"
expect "keys come from the Secret" "secretName: bkn-connect-keys"
expect "upgrade keeps a pod running" "maxUnavailable: 0"

# The internal API hands out credentials: no route may reach it.
for path in / /api/bkn-connect /api/bkn-connect/in/v1 /api/bkn-connect/v12; do
  refuse "ingress path $path" "only the public API" --set "ingress.paths={$path}"
done

expect "default port left out" 'CONNECT_PUBLIC_URL: "https://bkn.example.com"' \
  --set accessAddress.host=bkn.example.com
expect "Studio address" 'CONNECT_STUDIO_URL: "http://10.0.0.1:8088/studio"' \
  --set accessAddress.scheme=http,accessAddress.host=10.0.0.1,accessAddress.port=8088
expect "no address, no OAuth" 'CONNECT_PUBLIC_URL: ""'
expect "addresses can be overridden" 'CONNECT_PUBLIC_URL: "https://other.example.com"' \
  --set accessAddress.host=bkn.example.com,config.publicUrl=https://other.example.com

expect "Hydra" 'CONNECT_HYDRA_ADMIN_URL: "http://bkn-safe-hydra-admin:4445"'
expect "bkn-safe" 'CONNECT_SAFE_URL: "https://safe.other:3001"' \
  --set depServices.bkn-safe.protocol=https,depServices.bkn-safe.host=safe.other,depServices.bkn-safe.port=3001

names='CONNECT_INTERNAL_HOSTS: "*.svc,*.cluster.local"'
expect "the platform's services are not to be asked" "$names"
expect "networks can be added" 'CONNECT_INTERNAL_HOSTS: "*.svc,10.96.0.0/12"' \
  --set 'outbound.internalHosts={*.svc,10.96.0.0/12}'
expect "nothing but what is always refused" 'CONNECT_INTERNAL_HOSTS: ""' --set-json 'outbound.internalHosts=[]'
expect "no client document" 'CONNECT_CLIENT_METADATA_DOCUMENT: "false"'
expect "client document" 'CONNECT_CLIENT_METADATA_DOCUMENT: "true"' --set oauth.clientMetadataDocument=true

expect "nobody is told" 'BKN_NOTIFY_URL: ""'
expect "bkn-notify" 'BKN_NOTIFY_URL: "http://bkn-notify:8080"' --set bknNotify.url=http://bkn-notify:8080

audit=auditPublisher.enabled=true,auditPublisher.environment=production
audit+=,auditPublisher.brokers=kafka:9092,auditPublisher.credentialsSecretName=kafka-audit
for text in 'value: "kafka:9092"' 'value: "production"' 'name: "kafka-audit"' 'key: "password"' 'name: EXTRA'; do
  expect "audit" "$text" --set "$audit,extraEnv[0].name=EXTRA,extraEnv[0].value=x"
done
expect "extra variables without audit" "name: EXTRA" --set 'extraEnv[0].name=EXTRA,extraEnv[0].value=x'
if render | grep -q BKN_AUDIT; then fail "audit is off by default"; fi
for name in environment brokers credentialsSecretName; do
  refuse "audit without $name" "auditPublisher.$name is required" --set "$audit,auditPublisher.$name="
done

# `helm upgrade --reuse-values` keeps the old release's values, without keys
# that are new in this chart.
expect "values of an older release" "kind: Deployment" \
  --set accessAddress=null,networkPolicy=null,auditPublisher=null \
  --set depServices.hydra-admin=null,depServices.bkn-safe=null

for text in "$names" 'CONNECT_CLIENT_METADATA_DOCUMENT: "false"' 'BKN_NOTIFY_URL: ""'; do
  expect "settings an older release does not have" "$text" --set outbound=null,oauth=null,bknNotify=null
done

refuse "network policy without rules" "networkPolicy.ingress is empty" --set networkPolicy.enabled=true
refuse "no keys Secret" "keysSecret is required" --set keysSecret=

echo "chart: ok"
