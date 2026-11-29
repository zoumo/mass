#!/usr/bin/env bash
set -euo pipefail
fixture_package=./superagent/tests/system/browserfixture

prepare_fixture_runner() {
  test_bin=$(mktemp -d "${TMPDIR:-/tmp}/mass-web.XXXXXX")
  trap 'rm -rf "$test_bin"' EXIT
  trap 'exit 1' HUP INT TERM
  go test -c -mod=readonly -tags superagentweb -o "$test_bin/core-browser.test" "$fixture_package"
}

if [ "${1:-}" = --fixture ]; then
  # Playwright signals this process group. Keep the shell alive while the Go
  # runner stops its Core processes and removes the test directories.
  prepare_fixture_runner
  "$test_bin/core-browser.test" -test.run "^${2:?missing Go fixture name}$" -test.count=1 -test.v -test.timeout=8m &
  fixture_pid=$!
  trap 'wait "$fixture_pid"; exit $?' TERM
  trap 'kill -TERM "$fixture_pid" 2>/dev/null || true; wait "$fixture_pid"; exit $?' INT
  wait "$fixture_pid"
  exit
fi

offline_fixtures=${MASS_OFFLINE_FIXTURES:-}
source scripts/offline-test-env.sh

if [ -n "$offline_fixtures" ]; then
  export SUPERAGENT_CORE_CLOCK="$offline_fixtures/superagent-web"
  export SUPERAGENT_BROWSER_FIXTURE="$offline_fixtures/core-browser.test"
  test -x "$SUPERAGENT_CORE_CLOCK"
  test -x "$SUPERAGENT_BROWSER_FIXTURE"
else
  echo 'Preparing Playwright fixtures (Web-enabled Core and Go fixture runner)'
  time {
    prepare_fixture_runner
    go build -race -tags coretest,superagentweb -o "$test_bin/superagent" ./cmd/superagent
  }
  export SUPERAGENT_CORE_CLOCK="$test_bin/superagent"
  export SUPERAGENT_BROWSER_FIXTURE="$test_bin/core-browser.test"
fi

cd superagent/web
npm exec --offline -- playwright test "$@"
