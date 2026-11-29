#!/usr/bin/env bash
set -euo pipefail
source scripts/offline-test-env.sh

if [ "$#" -lt 1 ] || [ "$#" -gt 2 ]; then
  echo 'Usage: mise run test:prepare -- BUNDLE' >&2
  exit 2
fi
bundle=$1
candidate=${2:-}
if [ -z "$candidate" ]; then
  test_bin=$(mktemp -d "${TMPDIR:-/tmp}/mass-release.XXXXXX")
  trap 'rm -rf "$test_bin"' EXIT
  trap 'exit 1' HUP INT TERM
  candidate="$test_bin/massd"
  echo 'Preparing release-built massd for the controlled smoke harness'
  go build -trimpath -o "$candidate" ./cmd/massd
fi

mise run superagent:web:build
bash scripts/build-offline-ci.sh "$bundle" "$candidate"
