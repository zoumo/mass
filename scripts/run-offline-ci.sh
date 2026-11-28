#!/usr/bin/env bash
set -euo pipefail
source scripts/offline-test-env.sh

job=$1
bundle=$2
report=$3
mkdir -p "$report"
git rev-parse HEAD > "$report/source-sha"
cmp "$bundle/source-sha" "$report/source-sha"
go env GOVERSION GOOS GOARCH > "$report/go-env"
node --version > "$report/node-version"

export MASS_OFFLINE_FIXTURES="$bundle/fixtures"
export MASS_SMOKE_TEST_CANDIDATE="$MASS_OFFLINE_FIXTURES/massd-release"
export SUPERAGENT_CORE="$MASS_OFFLINE_FIXTURES/superagent"
export SUPERAGENT_CORE_CLOCK="$MASS_OFFLINE_FIXTURES/superagent-coretest"
export SUPERAGENT_CUTOVER_CORE="$SUPERAGENT_CORE"
export SUPERAGENT_CUTOVER_DWS="$MASS_OFFLINE_FIXTURES/testdws"
export TRIGGER_TEST_RACE=1

status=0
if ! { time node scripts/offline-ci-go.mjs run "$bundle" "$job" "$report"; } 2> >(tee "$report/go-setup.log" >&2); then
  status=1
fi

if [ "$job" = system ]; then
  mkdir -p superagent/web/dist
  cp -R "$bundle/web-dist/." superagent/web/dist/
  echo chromium > "$report/browser"
  if ! { time MASS_PLAYWRIGHT_CHROMIUM=1 PLAYWRIGHT_JSON_OUTPUT_FILE="$report/playwright.json" \
    mise run superagent:web:test; } 2>&1 | tee "$report/playwright.log"; then
    status=1
  fi
fi

node scripts/offline-test-report.mjs "$report" "$job" || status=1
if [ -n "${GITHUB_STEP_SUMMARY:-}" ] && [ -f "$report/summary.md" ]; then
  cat "$report/summary.md" >> "$GITHUB_STEP_SUMMARY"
fi
exit "$status"
