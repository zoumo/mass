package cua

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	pb "github.com/zoumo/mass/extensions/cua/internal/processpb"
)

func TestStaticRelayResolvesCurrentComputer(t *testing.T) {
	const admin = "fixture-admin-token"
	const access = "fixture-access-token"
	dir := t.TempDir()
	adminFile := filepath.Join(dir, "admin.token")
	accessFile := filepath.Join(dir, "access.token")
	require.NoError(t, os.WriteFile(adminFile, []byte(admin), 0o600))
	require.NoError(t, os.WriteFile(accessFile, []byte(access), 0o600))
	var generation atomic.Int32
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/cua/relay/v1/machines":
			if req.Header.Get("Authorization") != "Bearer "+admin {
				t.Error("Relay directory received the wrong credential")
			}
			switch generation.Load() {
			case 0:
				_, _ = w.Write([]byte(`[{"id":"machine-01","url":"https://untrusted.test/machine"}]`))
			case 1:
				_, _ = w.Write([]byte(`[{"id":"machine-01"},{"id":"machine-02"}]`))
			default:
				_, _ = w.Write([]byte(`[]`))
			}
		case "/cua/m/machine-01/cua.env.v1.ProcessService/ListProcesses":
			if req.Header.Get("Authorization") != "Bearer "+access {
				t.Error("machine request received the wrong credential")
			}
			http.Redirect(w, req, "/redirect-target", http.StatusTemporaryRedirect)
		default:
			t.Errorf("unexpected request path %q", req.URL.Path)
			http.NotFound(w, req)
		}
	}))
	defer relay.Close()
	r, err := NewStaticRelay(StaticRelayOptions{RelayURL: relay.URL + "/cua/", AdminTokenFile: adminFile, AccessTokenFile: accessFile})
	require.NoError(t, err)
	defer r.CloseIdleConnections()

	first, err := r.resolveComputer(t.Context(), nil)
	require.NoError(t, err)
	require.Equal(t, "machine-01", first.id)
	require.Equal(t, relay.URL+"/cua/m/machine-01", first.url.String())
	process := newProcessClient(r.client, first)
	_, err = process.list.CallUnary(t.Context(), processRequest(process, &pb.ListProcessesRequest{}))
	require.Error(t, err) // The client rejects the redirect and makes no second request.

	generation.Store(1)
	_, err = r.resolveComputer(t.Context(), nil)
	require.ErrorContains(t, err, "computer_id is required")
	second, err := r.resolveComputer(t.Context(), new("machine-02"))
	require.NoError(t, err)
	require.Equal(t, relay.URL+"/cua/m/machine-02", second.url.String())
	_, err = r.resolveComputer(t.Context(), new("../relay/v1/machines"))
	require.ErrorContains(t, err, "unknown or offline")

	generation.Store(2)
	_, err = r.resolveComputer(t.Context(), nil)
	require.ErrorContains(t, err, "no computers are online")
	_, err = r.resolveComputer(t.Context(), &first.id)
	require.ErrorContains(t, err, "unknown or offline")
	require.Equal(t, relay.URL+"/cua/m/machine-01", first.url.String())
}
