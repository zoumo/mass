#!/usr/bin/env bash
set -euo pipefail
source scripts/offline-test-env.sh

job=$1
bundle=$(cd "$2" && pwd -P)
mkdir -p "$3"
report=$(cd "$3" && pwd -P)
git rev-parse HEAD > "$report/source-sha"
if ! cmp "$bundle/source-sha" "$report/source-sha"; then
  echo "Offline bundle source commit differs from this checkout" >&2
  exit 1
fi
node scripts/offline-ci-source.mjs > "$report/source-inputs-sha256"
if ! cmp "$bundle/source-inputs-sha256" "$report/source-inputs-sha256"; then
  echo "Offline bundle source files differ from this checkout" >&2
  exit 1
fi
go env GOVERSION GOOS GOARCH CGO_ENABLED GOFLAGS GOEXPERIMENT GOAMD64 GOARM64 > "$report/go-env"
node --version > "$report/node-version"
cmp "$bundle/go-env" "$report/go-env"
cmp "$bundle/node-version" "$report/node-version"
cp "$bundle"/test-plan.json "$bundle"/top-level.jsonl "$bundle"/fixture-builds.tsv "$bundle"/fixture-build-info.txt "$report/"
while IFS=$'\t' read -r path _; do
  if [[ "$path" == web-dist/* ]]; then
    test -f "$bundle/$path" && continue
  elif [ -f "$bundle/$path" ] && [ -x "$bundle/$path" ]; then
    continue
  fi
  echo "Missing offline build artifact: $bundle/$path" >&2
  exit 1
done < "$bundle/fixture-builds.tsv"

export MASS_OFFLINE_FIXTURES="$bundle/fixtures"
export MASS_SMOKE_TEST_CANDIDATE="$MASS_OFFLINE_FIXTURES/massd-release"
export SUPERAGENT_CORE="$MASS_OFFLINE_FIXTURES/superagent"
export SUPERAGENT_CORE_CLOCK="$MASS_OFFLINE_FIXTURES/superagent-instrumented"
export SUPERAGENT_CUTOVER_CORE="$SUPERAGENT_CORE"
export SUPERAGENT_CUTOVER_DWS="$MASS_OFFLINE_FIXTURES/testdws"
export TRIGGER_TEST_RACE=1

status=0
if [ "$job" != web ] && ! { time node scripts/offline-ci-go.mjs run "$bundle" "$job" "$report"; } 2>&1 | tee "$report/go-setup.log" >&2; then
  status=1
fi

if [ "$job" = system ] || [ "$job" = web ]; then
  npm exec --offline --prefix superagent/web -- playwright --version > "$report/playwright-version"
  cmp "$bundle/playwright-version" "$report/playwright-version"
  export MASS_PLAYWRIGHT_CHROMIUM=${MASS_PLAYWRIGHT_CHROMIUM:-1}
  if [ "$MASS_PLAYWRIGHT_CHROMIUM" = 1 ]; then
    echo chromium > "$report/browser"
  else
    echo chrome > "$report/browser"
  fi
  if ! { time PLAYWRIGHT_JSON_OUTPUT_FILE="$report/playwright.json" \
    mise run superagent:web:test; } 2>&1 | tee "$report/playwright.log"; then
    status=1
  fi
fi

node scripts/offline-test-report.mjs "$report" "$job" || status=1
if [ -n "${GITHUB_STEP_SUMMARY:-}" ] && [ -f "$report/summary.md" ]; then
  cat "$report/summary.md" >> "$GITHUB_STEP_SUMMARY"
fi
exit "$status"
