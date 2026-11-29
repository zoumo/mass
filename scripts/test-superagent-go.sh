#!/usr/bin/env bash
set -euo pipefail
source scripts/offline-test-env.sh
export MASS_SMOKE_TEST_CANDIDATE="$1"
shift

test_bin=$(mktemp -d "${TMPDIR:-/tmp}/mass-race.XXXXXX")
trap 'rm -rf "$test_bin"' EXIT
trap 'exit 1' HUP INT TERM

echo 'Preparing Go race fixtures (Core, Core with test gates, testdws)' >&2
time {
  go build -race -trimpath -o "$test_bin/superagent" ./cmd/superagent
  go build -race -trimpath -tags coretest -o "$test_bin/superagent-coretest" ./cmd/superagent
  go build -race -o "$test_bin/testdws" ./superagent/triggers/dws/testdata/dws-fixture
}
export SUPERAGENT_CORE="$test_bin/superagent" SUPERAGENT_CORE_CLOCK="$test_bin/superagent-coretest"
export SUPERAGENT_CUTOVER_CORE="$SUPERAGENT_CORE" SUPERAGENT_CUTOVER_DWS="$test_bin/testdws"
export TRIGGER_TEST_RACE=1

go test -race -count=1 "$@"
