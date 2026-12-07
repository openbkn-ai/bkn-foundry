#!/usr/bin/env bash
# Copyright (c) 2026 OpenBKN
# SPDX-License-Identifier: LicenseRef-OpenBKN
# Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
# Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

set -euo pipefail

runtime_image="${OTELCOL_RUNTIME_IMAGE:-otelcol-openbkn:0.2.0-local}"

chart_dir="${1:-charts/otelcol-contrib}"
admission_args=(
  --set traceAdmission.workloadIdentity=spiffe://cluster-a/ns/openbkn/sa/otelcol
)

checksum() {
  helm template otelcol-contrib "${chart_dir}" "${admission_args[@]}" "$@" |
    awk '/checksum\/collector-config:/ { print $2; exit }'
}

baseline="$(checksum)"
changed_exporter="$(checksum --set opensearchExporter.http.endpoint=http://example.invalid:9200)"
timestamp_pipeline_rendered="$(helm template otelcol-contrib "${chart_dir}" "${admission_args[@]}" --set opensearchExporter.pipeline=bkn-trace-span-timestamp-v1)"
unchanged="$(checksum)"

if [[ -z "${baseline}" ]]; then
  echo "collector config checksum was not rendered" >&2
  exit 1
fi

if [[ "${baseline}" == "${changed_exporter}" ]]; then
  echo "collector config checksum did not change after exporter configuration changed" >&2
  exit 1
fi

if [[ "${baseline}" != "${unchanged}" ]]; then
  echo "collector config checksum changed without a configuration change" >&2
  exit 1
fi

if grep -Fq "pipeline: bkn-trace-span-timestamp-v1" <<<"${timestamp_pipeline_rendered}"; then
  echo "collector OpenSearch exporter must not render unsupported pipeline configuration" >&2
  exit 1
fi

rendered_config="$(mktemp)"
trap 'rm -f "${rendered_config}" "${rendered_config}.manifest"' EXIT
# Validate the configuration without Trace Admission using the same OCB image
# that test_ocb_image_local.sh uses for the default configuration.
helm template otelcol-contrib "${chart_dir}" "${admission_args[@]}" \
  --set config.processors.traceadmission=null \
  --set-json 'config.service.pipelines.traces.processors=["memory_limiter","batch"]' \
  >"${rendered_config}.manifest"
awk '
  $0 == "  collector-config.yaml: |" { in_config=1; next }
  in_config && $0 == "---" { exit }
  in_config { sub(/^    /, ""); print }
' "${rendered_config}.manifest" >"${rendered_config}"
chmod a+r "${rendered_config}"
docker run --rm \
  -v "${rendered_config}:/tmp/collector-config.yaml:ro" \
  "${runtime_image}" validate --config=/tmp/collector-config.yaml

echo "collector config rollout checksum verified"
