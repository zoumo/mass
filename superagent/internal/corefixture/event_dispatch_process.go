package corefixture

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const TestProducerToken = "test-internal-event-producer"

func EventFixture(t *testing.T, endpoint string) (*Fixture, string) {
	t.Helper()
	f := New(t)
	saved, err := os.ReadFile(f.Config)
	require.NoError(t, err)
	token := f.SeedToken("admin.token", strings.Repeat("O", 48))
	cwd, err := filepath.EvalSymlinks(f.Dir)
	require.NoError(t, err)
	WriteFile(t, f.Config, FixedListen(t, string(saved))+"massd:\n  endpoint: "+endpoint+"\n"+fmt.Sprintf(FixtureSessions, cwd))
	return f, token
}

func ReadRecord[T any](t *testing.T, p *Process, path string) T {
	t.Helper()
	status, data := Request(t, http.MethodGet, p.Endpoint, "/apis/core/v1/"+path, "", nil)
	require.Equal(t, http.StatusOK, status, string(data))
	var out T
	require.NoError(t, json.Unmarshal(data, &out))
	return out
}

func FixedListen(t *testing.T, config string) string {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())
	return strings.Replace(strings.Replace(config, FixtureStableMCP, "", 1), "127.0.0.1:0", address, 1)
}
