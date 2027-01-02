package componentintegration_test

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
)

func TestTicket06CLIImportRPCHistoryAndFutureEvents(t *testing.T) {
	svc, cwd := ticket06Service(t, "cold-import")
	handler, err := transport.New(svc, withTestWriteTimeout(transport.Options{Token: "load-token"}))
	require.NoError(t, err)
	defer handler.Shutdown()
	server := httptest.NewServer(handler)
	defer server.Close()
	// This is the built CLI against the real HTTP/Service/SDK synthetic peer.
	cmd := exec.CommandContext(fixture.Context(t), ctl, "--url", fixture.RPCEndpoint(server.URL), "-o", "json", "session", "import", "imported", "-n", "one", "--runtime", "agent", "--cwd", cwd, "--session-id", "native-thread")
	cmd.Env = []string{"MASS_TOKEN=load-token"}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	require.NoError(t, err, stderr.String())
	var imported rpcwire.SessionV7
	require.NoError(t, json.Unmarshal(out, &imported), string(out))
	require.Equal(t, "native-thread", imported.Status.Agent.SessionID)
	require.EqualValues(t, "offline", imported.Status.State)
	c := fixture.NewRPCClient(t, server.URL, "load-token")
	ref := resource.SessionRef{NativeID: imported.Status.Agent.SessionID}
	// A late observer reads committed history independently; subscriptions are future-only.
	page, err := c.HistoryV7(fixture.Context(t), ref, store.HistoryQuery{Limit: 2})
	require.NoError(t, err)
	require.Len(t, page.Events, 2)
	require.Equal(t, "first", page.Events[0].Meta["nativeImport"].(map[string]any)["recordId"])
	require.NotEmpty(t, page.Next)
	var tail store.HistoryPage
	require.NoError(t, fixture.SaveResult(&tail)(c.HistoryV7(fixture.Context(t), ref, store.HistoryQuery{After: page.Next})))
	require.Len(t, tail.Events, 1)
	require.Equal(t, "last", tail.Events[0].Meta["nativeImport"].(map[string]any)["recordId"])
	observer, err := c.Subscribe(fixture.Context(t), ref)
	require.NoError(t, err)
	defer observer.Close()
	_, err = c.ResumeSessionV7(fixture.Context(t), ref, resource.SessionResumeV7{})
	require.NoError(t, err)
	var receipt rpcwire.PromptReceipt
	require.NoError(t, fixture.SaveResult(&receipt)(c.SendPromptV7(fixture.Context(t), ref, (runtime.PromptInput{Content: []events.ContentBlock{events.Text("continue retained native session")}}).WithID(), nil)))
	require.Equal(t, "continued", receipt.Submission)
	for {
		e, nextErr := observer.Next(fixture.Context(t))
		require.NoError(t, nextErr)
		if p, ok := e.Payload().(events.AgentMessage); ok {
			require.Nil(t, e.Replay, "current content must not gain old replay authority")
			require.Equal(t, events.Text("same resumed connection"), p.Content[0])
			break
		}
	}
	final, err := c.HistoryV7(fixture.Context(t), ref, store.HistoryQuery{})
	require.NoError(t, err)
	require.Equal(t, append(page.Events, tail.Events...), final.Events[:3])
}
