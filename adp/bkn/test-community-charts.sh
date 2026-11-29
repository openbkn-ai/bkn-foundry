#!/usr/bin/env bash
# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.
#
# The Community charts of bkn-backend and ontology-query must render without an
# Execution Factory entry: it ships with the Professional edition and above, and
# the commercial values supply it there.
set -euo pipefail
root="$(cd "$(dirname "$0")" && pwd)"
for chart in bkn-backend ontology-query; do
  out="$(helm template r "${root}/${chart}/helm/${chart}" \
    --set depServices.rds.host=db --set depServices.rds.user=u --set depServices.rds.password=p)"
  if grep -q agent-operator-integration <<<"${out}"; then
    echo "FAIL: ${chart} renders an agent-operator-integration entry" >&2
    exit 1
  fi
  echo "ok: ${chart} renders without an Execution Factory entry"
done
