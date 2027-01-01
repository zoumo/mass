#!/usr/bin/env bash
set -euo pipefail
source scripts/offline-test-env.sh
export MASS_SMOKE_TEST_CANDIDATE="$1"
shift

test_bin=$(mktemp -d "${TMPDIR:-/tmp}/mass-race.XXXXXX")
trap 'rm -rf "$test_bin"' EXIT
trap 'exit 1' HUP INT TERM

echo 'Preparing shared Superagent Go fixtures' >&2
time {
  go build -race -trimpath -o "$test_bin/superagent" ./cmd/superagent
  go run ./superagent/tests/testdata/corebuild -trimpath -o "$test_bin/superagent-instrumented" ./cmd/superagent
  go build -race -o "$test_bin/testdws" ./superagent/triggers/tests/testdata/dws-fixture
  go build -race -ldflags '-X main.fixtureV7Methods=enabled' -o "$test_bin/massd-race" ./cmd/massd
  go build -race -o "$test_bin/live-config-peer-race" ./massd/tests/testdata/integration/live-config-peer
  go build -o "$test_bin/claude-mcp-peer" ./superagent/tests/testdata/claude-mcp-peer
  mkdir -p "$test_bin/mass-integration/fixtures"
  go build -o "$test_bin/mass-integration/massd" ./cmd/massd
  go build -o "$test_bin/mass-integration/massctl" ./cmd/massctl
  go build -o "$test_bin/mass-integration/fixtures/lifecycle-peer" ./massd/tests/testdata/integration/lifecycle-peer
  go build -o "$test_bin/mass-integration/fixtures/ticket14-recovery-peer" ./massd/tests/testdata/integration/ticket14-recovery-peer
}
export MASS_OFFLINE_FIXTURES="$test_bin"
export SUPERAGENT_CORE="$test_bin/superagent" SUPERAGENT_CORE_CLOCK="$test_bin/superagent-instrumented"
export SUPERAGENT_CUTOVER_CORE="$SUPERAGENT_CORE" SUPERAGENT_CUTOVER_DWS="$test_bin/testdws"
export TRIGGER_TEST_RACE=1

go test -race -count=1 "$@"
