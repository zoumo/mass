package drivercontract_test

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/integration/testsupport/massdtest"
	"github.com/zoumo/mass/superagent/integration/testsupport/massdtest/fixture"
)

var (
	fixtures         *massdtest.IntegrationFixtures
	mock, claudeMock string
)

func TestMain(m *testing.M) {
	os.Exit(massdtest.RunIntegrationFixtures("mass-driver-contract-", false, func(f *massdtest.IntegrationFixtures) int {
		fixtures = f
		mock, claudeMock = f.Codex, f.Claude
		return m.Run()
	}))
}

func linkFixture(t *testing.T, path, name string) {
	t.Helper()
	require.NoError(t, fixtures.LinkPeer(fixture.Context(t), path, name))
}
