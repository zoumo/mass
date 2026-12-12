package codex

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/internal/massdtest/runtimefixture"
	"github.com/zoumo/mass/internal/testpeer"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func TestCodexTerminalWorkSource(t *testing.T) {
	requiresAction := events.RequiresAction
	running := events.Running
	for _, tc := range []struct {
		name     string
		method   string
		work     string
		thread   string
		payload  events.Payload
		terminal bool
	}{
		{"completed turn with pending action", "turn/completed", "turn-1", "", events.StateUpdate{State: &requiresAction}, true},
		{"completed child turn with shared ID", "turn/completed", "turn-1", "child-thread", events.StateUpdate{State: &requiresAction}, false},
		{"stale completion diagnostic", "turn/completed", "turn-1", "", events.SessionError{Reason: "stale_native_turn", Message: "stale"}, false},
		{"started turn", "turn/started", "turn-1", "", events.StateUpdate{State: &running}, false},
		{"untagged state", "thread/status/changed", "", "", events.StateUpdate{State: &running}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := events.NewSource()
			meta := map[string]any{"method": tc.method, "turnId": tc.work}
			if tc.thread != "" {
				meta["sourceThreadId"] = tc.thread
			}
			event, err := events.NewEvent(events.EventBase{
				EventID: "01234567-89ab-4cde-8fab-0123456789ab", Namespace: "one", SessionName: "prompt", SessionID: "native",
				Time: time.Now(), Meta: map[string]any{"codex": meta},
			}, tc.payload, original)
			require.NoError(t, err)
			source := codexEventSource(event)
			require.True(t, source.SameRun(original))
			require.Equal(t, tc.work, source.Work())
			require.Equal(t, tc.terminal, source.WorkTerminal())
		})
	}
}

func TestAdditionalSystemPromptOpenResumeAndLoad(t *testing.T) {
	executable, err := os.Executable()
	require.NoError(t, err)
	cwd := t.TempDir()
	trace := filepath.Join(t.TempDir(), "peer.jsonl")
	core, err := (Factory{}).New("agent", runtime.Config{"launch": map[string]any{
		"executable": executable, "args": []string{"-test.run=^TestCodexDriverTestPeer$"},
		"env": testpeer.RuntimeEnv(map[string]string{"MASS_CODEX_DRIVER_PEER": "1", "MASS_CODEX_DRIVER_TRACE": trace, "MASS_CODEX_DRIVER_CWD": cwd, "CODEX_HOME": t.TempDir(), "HOME": t.TempDir()}),
	}})
	require.NoError(t, err)
	driver := runtimefixture.Start(t, core)
	_, err = driver.Start(t.Context())
	require.NoError(t, err)
	address := runtime.Address{Namespace: "one", SessionName: "prompt"}
	spec := runtime.SessionSpec{Cwd: cwd, SystemPrompt: "Append these instructions.\n保留默认提示词。"}
	for i, invalid := range []struct{ prompt, reason string }{{string([]byte{0xff}), "additional_system_prompt_invalid_utf8"}, {"bad\x00prompt", "additional_system_prompt_contains_nul"}} {
		bad := spec
		bad.SystemPrompt = invalid.prompt
		for _, resume := range []bool{false, true} {
			var rejected runtime.SessionInfo
			if resume {
				rejected, err = driver.Open(t.Context(), address, runtime.OpenRequest{ResumeID: "native-thread", Spec: bad})
			} else {
				rejected, err = driver.Open(t.Context(), address, runtime.OpenRequest{Spec: bad})
			}
			require.Empty(t, rejected.SessionID)
			var public *runtime.OperationError
			require.ErrorAs(t, err, &public)
			require.Equal(t, "invalid_argument", public.Code)
			require.Equal(t, invalid.reason, public.Reason)
			require.ErrorIs(t, err, runtime.ErrResourcesReleased)
		}
		invalidID := fmt.Sprintf("invalid-%d", i)

		_, err = driver.Open(t.Context(), address, runtime.OpenRequest{ResumeID: invalidID, Spec: bad, LoadID: "invalid-load"})
		var public *runtime.OperationError
		require.ErrorAs(t, err, &public)
		require.Equal(t, invalid.reason, public.Reason)
	}
	extra := spec
	extra.AdditionalDirs = []string{"/extra"}
	rejected, err := driver.Open(t.Context(), address, runtime.OpenRequest{Spec: extra})
	require.Empty(t, rejected.SessionID)
	var unsupported *runtime.OperationError
	require.ErrorAs(t, err, &unsupported)
	require.Equal(t, "additional_dirs_unsupported", unsupported.Reason)
	rejected, err = driver.Open(t.Context(), address, runtime.OpenRequest{ResumeID: "native-thread", Spec: extra})
	require.Empty(t, rejected.SessionID)
	require.ErrorAs(t, err, &unsupported)
	require.Equal(t, "additional_dirs_unsupported", unsupported.Reason)

	_, err = driver.Open(t.Context(), address, runtime.OpenRequest{ResumeID: "invalid-dirs", Spec: extra, LoadID: "invalid-dirs-load"})
	require.ErrorAs(t, err, &unsupported)
	require.Equal(t, "additional_dirs_unsupported", unsupported.Reason)
	require.NoFileExists(t, trace, "invalid prompt must precede native open/resume")
	opened, err := driver.Open(t.Context(), address, runtime.OpenRequest{Spec: spec})
	require.NoError(t, err)
	require.Equal(t, spec.SystemPrompt, waitCodexPeerTrace(t, trace, "thread/start")["params"].(map[string]any)["developerInstructions"])
	require.NoError(t, driver.Current.Close(t.Context()))
	for range 2 {
		resumed, resumeErr := driver.Open(t.Context(), address, runtime.OpenRequest{ResumeID: opened.SessionID, Spec: spec})
		require.NoError(t, resumeErr)
		require.Equal(t, opened.SessionID, resumed.SessionID)
		require.Equal(t, spec.SystemPrompt, waitCodexPeerTrace(t, trace, "thread/resume")["params"].(map[string]any)["developerInstructions"])
		require.NoError(t, driver.Current.Close(t.Context()))
	}
	_, err = driver.Open(t.Context(), address, runtime.OpenRequest{ResumeID: opened.SessionID, Spec: spec, LoadID: "prompt-load"})
	require.NoError(t, err)
	require.Equal(t, spec.SystemPrompt, waitCodexPeerTrace(t, trace, "thread/resume")["params"].(map[string]any)["developerInstructions"])
	data, err := os.ReadFile(trace)
	require.NoError(t, err)
	resumes := 0
	for line := range bytes.SplitSeq(data, []byte{'\n'}) {
		var record struct {
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if json.Unmarshal(line, &record) != nil || record.Method != "thread/resume" {
			continue
		}
		resumes++
		require.Equal(t, spec.SystemPrompt, record.Params["developerInstructions"])
	}
	require.Equal(t, 3, resumes)
	closeErr := driver.Current.Close(t.Context())
	stopErr := driver.Stop(t.Context())
	require.NoError(t, closeErr, "loaded session must be released before the test succeeds")
	require.NoError(t, stopErr, "provider release must be confirmed before the test succeeds")
}
