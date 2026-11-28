#!/usr/bin/env bash
set -euo pipefail
source scripts/offline-test-env.sh

test_bin=$(mktemp -d "${TMPDIR:-/tmp}/mass-web.XXXXXX")
trap 'rm -rf "$test_bin"' EXIT
trap 'exit 1' HUP INT TERM

echo 'Preparing Playwright fixtures (Web-enabled Core and Go fixture runner)'
time {
  go build -race -tags coretest,superagentweb -o "$test_bin/superagent" ./cmd/superagent
  go test -c -tags superagentweb -o "$test_bin/core.test" ./superagent/pkg/core
}
export SUPERAGENT_CORE_CLOCK="$test_bin/superagent"
export SUPERAGENT_BROWSER_FIXTURE="$test_bin/core.test"

cd superagent/web
npm exec --offline -- playwright test "$@"
