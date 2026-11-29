#!/usr/bin/env bash
set -euo pipefail
source scripts/offline-test-env.sh

bundle=$1
fixtures="$bundle/fixtures"
mkdir -p "$fixtures/mass-integration/fixtures"
git rev-parse HEAD > "$bundle/source-sha"

build() {
  local name=$1
  shift
  echo "Building offline fixture $name"
  go build -o "$fixtures/$name" "$@"
}

build superagent -race -trimpath ./cmd/superagent
build superagent-coretest -race -trimpath -tags coretest ./cmd/superagent
build testdws -race ./superagent/triggers/dws/testdata/dws-fixture
build massd-race -race ./cmd/massd
build live-config-peer-race -race ./massd/tests/integration/testdata/live-config-peer
build claude-mcp-peer ./superagent/pkg/core/testdata/claude-mcp-peer
build agent-replay github.com/zoumo/agent-sdk-go/cmd/agent-replay
build claude-replay ./internal/recordingtest/cmd/claudereplay
build codex-replay ./internal/recordingtest/cmd/codexreplay
build mass-integration/massd ./cmd/massd
build mass-integration/massctl ./cmd/massctl
build mass-integration/mass-testpeer-codex ./internal/testpeer/cmd/testpeer
for peer in claude-continuity claude-linked-replay claude-load-peer history-load-peer lifecycle-peer \
  live-config-peer ticket08-continuity-peer ticket08-lifecycle-peer ticket08-load-peer \
  ticket14-codex-peer ticket14-recovery-peer ticket18-approval-peer; do
  build "mass-integration/fixtures/$peer" "./massd/tests/integration/testdata/$peer"
done

cp bin/massd "$fixtures/massd-release"
cp -R superagent/web/dist "$bundle/web-dist"
node scripts/offline-ci-go.mjs prepare "$bundle"
