#!/usr/bin/env bash
set -euo pipefail
fixture_package=./superagent/tests/system/browserfixture

prepare_fixture_runner() {
  test_bin=$(mktemp -d "${TMPDIR:-/tmp}/mass-web.XXXXXX")
  trap 'rm -rf "$test_bin"' EXIT
  trap 'exit 1' HUP INT TERM
  go test -c -mod=readonly -tags superagentweb -o "$test_bin/core-browser.test" "$fixture_package"
}

offline_fixtures=${MASS_OFFLINE_FIXTURES:-}
source scripts/offline-test-env.sh

if [ -n "$offline_fixtures" ]; then
  export SUPERAGENT_CORE_CLOCK="$offline_fixtures/superagent-web"
  export SUPERAGENT_BROWSER_FIXTURE="$offline_fixtures/core-browser.test"
  export SUPERAGENT_WATCHDOG_MASS="$offline_fixtures/massd-race"
  test -x "$SUPERAGENT_CORE_CLOCK"
  test -x "$SUPERAGENT_BROWSER_FIXTURE"
  test -x "$SUPERAGENT_WATCHDOG_MASS"
else
  echo 'Preparing Playwright fixtures (Web-enabled Core and Go fixture runner)'
  time {
    prepare_fixture_runner
    go run ./superagent/tests/testdata/corebuild -tags superagentweb -o "$test_bin/superagent" ./cmd/superagent
    go build -race -o "$test_bin/massd" ./cmd/massd
  }
  export SUPERAGENT_CORE_CLOCK="$test_bin/superagent"
  export SUPERAGENT_BROWSER_FIXTURE="$test_bin/core-browser.test"
  export SUPERAGENT_WATCHDOG_MASS="$test_bin/massd"
fi

cd superagent/web
if [ -n "$offline_fixtures" ]; then
  exec node node_modules/playwright/cli.js test "$@"
fi
node node_modules/playwright/cli.js test "$@" &
playwright_pid=$!
trap 'kill -TERM "$playwright_pid" 2>/dev/null || true; wait "$playwright_pid"; exit $?' HUP INT TERM
wait "$playwright_pid"
