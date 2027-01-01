#!/usr/bin/env bash
set -euo pipefail
source scripts/offline-test-env.sh

bundle=$1
candidate=${2:-bin/massd}
mkdir -p "$bundle"
bundle=$(cd "$bundle" && pwd -P)
if [ -n "$(ls -A "$bundle")" ]; then
  echo "Offline bundle directory must be empty: $bundle" >&2
  exit 1
fi
node --test scripts/offline-test-report.test.mjs scripts/browser-fixture-process.test.mjs
fixtures="$bundle/fixtures"
mkdir -p "$fixtures/mass-integration/fixtures"
source_sha=$(git rev-parse HEAD)
node scripts/offline-ci-source.mjs > "$bundle/source-inputs-sha256"
go env GOVERSION GOOS GOARCH CGO_ENABLED GOFLAGS GOEXPERIMENT GOAMD64 GOARM64 > "$bundle/go-env"
node --version > "$bundle/node-version"
npm exec --offline --prefix superagent/web -- playwright --version > "$bundle/playwright-version"
manifest="$bundle/fixture-builds.tsv"
node scripts/offline-ci-go.mjs prepare "$bundle"

build() {
  local name=$1
  shift
  echo "Building offline fixture $name"
  go build -o "$fixtures/$name" "$@"
  printf 'fixtures/%s\tgo build %s\n' "$name" "$*" >> "$manifest"
}

build_core_fixture() {
  local name=$1
  shift
  local builder=./superagent/tests/testdata/corebuild
  go run "$builder" -o "$fixtures/$name" "$@"
  printf 'fixtures/%s\tgo run %s %s\n' "$name" "$builder" "$*" >> "$manifest"
}

build superagent -race -trimpath ./cmd/superagent
build_core_fixture superagent-instrumented -trimpath ./cmd/superagent
build testdws -race ./superagent/triggers/tests/testdata/dws-fixture
build massd-race -race -ldflags '-X main.fixtureV7Methods=enabled' ./cmd/massd
build live-config-peer-race -race ./massd/tests/testdata/integration/live-config-peer
build claude-mcp-peer ./superagent/tests/testdata/claude-mcp-peer
build mass-replay-peer ./massd/tests/testsupport/recordingtest/cmd/replaypeer
build claude-replay ./massd/tests/testsupport/recordingtest/cmd/claudereplay
build codex-replay ./massd/tests/testsupport/recordingtest/cmd/codexreplay
build mass-integration/massd ./cmd/massd
build mass-integration/massctl ./cmd/massctl
build mass-integration/mass-testpeer-codex ./superagent/integration/testsupport/testpeer/cmd/testpeer
for peer in claude-continuity claude-linked-replay claude-load-peer history-load-peer lifecycle-peer \
  live-config-peer ticket08-continuity-peer ticket08-lifecycle-peer ticket08-load-peer \
  ticket14-codex-peer ticket14-recovery-peer ticket18-approval-peer; do
  build "mass-integration/fixtures/$peer" "./massd/tests/testdata/integration/$peer"
done

cp "$candidate" "$fixtures/massd-release"
printf 'fixtures/massd-release\tgo build -trimpath ./cmd/massd (prepared release candidate)\n' >> "$manifest"
cp -R superagent/web/dist "$bundle/web-dist"
printf 'web-dist/index.html\tnpm run build (prepared Web assets)\n' >> "$manifest"

build_core_fixture superagent-web -tags superagentweb ./cmd/superagent
echo 'Building offline fixture core-browser.test'
browser_fixture_package=./superagent/tests/system/browserfixture
go test -c -tags superagentweb -o "$fixtures/core-browser.test" "$browser_fixture_package"
printf 'fixtures/core-browser.test\tgo test -c -tags superagentweb %s\n' "$browser_fixture_package" >> "$manifest"

while IFS=$'\t' read -r path _; do
  if [[ "$path" != web-dist/* ]]; then
    go version -m "$bundle/$path"
  fi
done < "$manifest" > "$bundle/fixture-build-info.txt"
node scripts/offline-ci-source.mjs | cmp "$bundle/source-inputs-sha256" -
test "$(git rev-parse HEAD)" = "$source_sha"
printf '%s\n' "$source_sha" > "$bundle/source-sha"
