#!/usr/bin/env bash
set -euo pipefail

job=$1
shift
case $# in
  0)
    mkdir -p .cache/ci
    report=$(mktemp -d "$PWD/.cache/ci/$job.XXXXXX")
    bundle=$(mktemp -d "${TMPDIR:-/tmp}/mass-offline.XXXXXX")
    trap 'rm -rf "$bundle"' EXIT
    trap 'exit 1' HUP INT TERM
    echo "Offline test reports: $report"
    { time bash scripts/prepare-offline-ci.sh "$bundle"; } 2>&1 | tee "$report/go-fixture-build.log"
    ;;
  2)
    bundle=$1
    report=$2
    ;;
  *)
    echo "Usage: mise run test:$job -- [BUNDLE REPORT_DIR]" >&2
    exit 2
    ;;
esac
bash scripts/run-offline-ci.sh "$job" "$bundle" "$report"
