package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	ct "github.com/zoumo/agent-sdk-go/client/codex/types"

	"github.com/zoumo/mass/massd/pkg/runtime"
)

func TestCodexSessionTitleWritesAndReadsSameNativeThread(t *testing.T) {
	driver, cwd, trace, openedID := newCodexMCPDriverTestPeer(t)
	ctx := t.Context()
	opened, err := driver.OpenSession(ctx, runtime.Address{Namespace: "demo", SessionName: "one"}, runtime.SessionSpec{Cwd: cwd})
	*openedID = opened.SessionID
	require.NoError(t, err)
	require.Equal(t, "native-thread", opened.SessionID)
	var titles runtime.SessionTitleDriver = driver
	reader, err := driver.reader()
	require.NoError(t, err)
	const title = " 中文 标题 "
	require.NoError(t, titles.SetSessionTitle(ctx, opened.SessionID, title))
	thread, err := reader.ReadThread(ctx, ct.ThreadReadParams{ThreadID: opened.SessionID})
	require.NoError(t, err)
	require.Equal(t, opened.SessionID, thread.Thread.ID)
	require.Equal(t, title, thread.Thread.Name.ValueOr(""))

	for _, test := range []struct{ title, code string }{
		{"unsupported fixture", "unsupported"},
		{"rejected fixture", "native_rejected"},
		{"timeout fixture", "outcome_unknown"},
	} {
		callCtx, cancel := context.WithTimeout(ctx, time.Second)
		err := titles.SetSessionTitle(callCtx, opened.SessionID, test.title)
		cancel()
		var problem *runtime.OperationError
		require.ErrorAs(t, err, &problem)
		require.Equal(t, test.code, problem.Code)
	}
	thread, err = reader.ReadThread(ctx, ct.ThreadReadParams{ThreadID: opened.SessionID})
	require.NoError(t, err)
	require.Equal(t, title, thread.Thread.Name.ValueOr(""))
	require.NoError(t, driver.CloseSession(ctx, opened.SessionID))
	*openedID = ""
	require.ErrorIs(t, titles.SetSessionTitle(ctx, opened.SessionID, "closed"), runtime.ErrFailedPrecondition)

	data, err := os.ReadFile(trace)
	require.NoError(t, err)
	var writes []string
	for line := range bytes.SplitSeq(bytes.TrimSpace(data), []byte{'\n'}) {
		var record struct {
			Method string
			Params map[string]any
		}
		require.NoError(t, json.Unmarshal(line, &record))
		if record.Method != "thread/name/set" {
			continue
		}
		require.Equal(t, opened.SessionID, record.Params["threadId"])
		name, ok := record.Params["name"].(string)
		require.True(t, ok)
		writes = append(writes, name)
	}
	require.Equal(t, []string{title, "unsupported fixture", "rejected fixture", "timeout fixture"}, writes)
}
