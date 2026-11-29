package integration_test

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/internal/massdtest"
	"github.com/zoumo/mass/internal/massdtest/fixture"
)

var (
	fixtures                         *massdtest.IntegrationFixtures
	mock, claudeMock, app, ctl, root string
)

func TestMain(m *testing.M) {
	os.Exit(massdtest.RunIntegrationFixtures("mass-integration-", true, func(f *massdtest.IntegrationFixtures) int {
		fixtures = f
		mock, claudeMock = f.Codex, f.Claude
		app, ctl, root = f.Daemon, f.CLI, f.Root
		return m.Run()
	}))
}

func fixtureBinary(t *testing.T, name string) string {
	t.Helper()
	path, err := fixtures.Peer(fixture.Context(t), name)
	require.NoError(t, err)
	return path
}

func linkFixture(t *testing.T, path, name string) {
	t.Helper()
	require.NoError(t, fixtures.LinkPeer(fixture.Context(t), path, name))
}
