package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/runtime"
)

func TestCodexSessionTitleWritesSameNativeThread(t *testing.T) {
	driver, cwd, trace := newCodexMCPDriverTestPeer(t)
	ctx := t.Context()
	opened, err := driver.Open(ctx, runtime.Address{Namespace: "demo", SessionName: "one"}, runtime.OpenRequest{Spec: runtime.SessionSpec{Cwd: cwd}})
	require.NoError(t, err)
	require.Equal(t, "native-thread", opened.SessionID)
	const title = " 中文 标题 "
	evidence, err := driver.Current.SetTitle(ctx, title)
	require.NoError(t, err)
	require.Equal(t, runtime.Acceptance{Sent: new(true), NativeAccepted: new(true)}, evidence)
	for _, test := range []struct{ title, code string }{
		{"unsupported fixture", "unsupported"},
		{"rejected fixture", "native_rejected"},
		{"timeout fixture", "outcome_unknown"},
	} {
		callCtx, cancel := context.WithTimeout(ctx, time.Second)
		actual, callErr := driver.Current.SetTitle(callCtx, test.title)
		cancel()
		var problem *runtime.OperationError
		require.ErrorAs(t, callErr, &problem)
		require.Equal(t, test.code, problem.Code)
		require.Equal(t, new(true), actual.Sent)
		if test.code == "native_rejected" {
			require.Equal(t, new(false), actual.NativeAccepted)
		} else {
			require.Nil(t, actual.NativeAccepted)
		}
	}
	require.NoError(t, driver.Current.Close(ctx))
	evidence, err = driver.Current.SetTitle(ctx, "closed")
	require.ErrorIs(t, err, runtime.ErrFailedPrecondition)
	require.Equal(t, runtime.Acceptance{Sent: new(false)}, evidence)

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
