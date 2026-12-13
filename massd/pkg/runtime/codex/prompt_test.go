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
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/internal/massdtest/runtimefixture"
	"github.com/zoumo/mass/internal/testpeer"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/agentrelay"
)

func TestCodexWorkEvidence(t *testing.T) {
	state := agent.StateIdle
	for _, tc := range []struct {
		name     string
		evidence *agent.WorkEvidence
		work     string
		terminal bool
	}{
		{"terminal", &agent.WorkEvidence{ID: "root", Status: agent.WorkTerminal}, "root", true},
		{"inactive", &agent.WorkEvidence{ID: "root", Status: agent.WorkInactive}, "root", false},
		{"anonymous inactive", &agent.WorkEvidence{Status: agent.WorkInactive}, "", false},
		{"child sharing ID", &agent.WorkEvidence{ID: "root", Child: true}, "", false},
		{"metadata alone", nil, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := events.NewSource()
			native := agent.Event{
				EventID: "01234567-89ab-4cde-8fab-0123456789ab", SessionID: "native",
				Time: time.Now(), Work: tc.evidence, Payload: agent.StateUpdatePayload{SessionStatus: agent.SessionStatus{State: state}},
				Meta: map[string]any{"codex": map[string]any{"method": "turn/completed", "turnId": "legacy"}},
			}
			event, err := agentrelay.MapEvent(runtime.Address{Namespace: "one", SessionName: "prompt"}, original, native)
			require.NoError(t, err)
			source := event.Source()
			require.True(t, source.SameRun(original))
			require.Equal(t, tc.work, source.Work())
			require.Equal(t, tc.terminal, source.WorkTerminal())
			wire, err := json.Marshal(event)
			require.NoError(t, err)
			var decoded events.SessionEvent
			require.NoError(t, json.Unmarshal(wire, &decoded))
			require.Equal(t, native.Work, decoded.Work)
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(wire, &fields))
			delete(fields, "namespace")
			delete(fields, "sessionName")
			plain, err := json.Marshal(fields)
			require.NoError(t, err)
			expected, err := json.Marshal(native)
			require.NoError(t, err)
			require.JSONEq(t, string(expected), string(plain))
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
