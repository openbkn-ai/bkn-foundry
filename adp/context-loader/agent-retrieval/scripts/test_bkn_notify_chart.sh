#!/usr/bin/env bash
# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

set -euo pipefail
chart_dir="$(cd "$(dirname "$0")/../helm/agent-retrieval" && pwd)"
render() { helm template notify-test "$chart_dir" --show-only templates/deployment.yaml "$@"; }
assert_off() {
    if [[ "$1" == *'name: BKN_NOTIFY_URL'* ]]; then
        echo 'Notifications must stay off unless bknNotify.url is set' >&2
        exit 1
    fi
}
assert_off "$(render)"
assert_off "$(render --set bknNotify=null)"
assert_off "$(render --set-string bknNotify.url=)"
url=http://bkn-notify:8080
deployment="$(render --set-string "bknNotify.url=${url}")"
actual="$(awk '/name: BKN_NOTIFY_URL$/ {getline; sub(/^[[:space:]]+/, ""); print}' <<<"${deployment}")"
[[ "${actual}" == "value: \"${url}\"" ]] || { echo 'The configured bkn-notify address was not rendered exactly once' >&2; exit 1; }
echo 'bkn-notify chart regression checks passed'
