package entrypoints_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
)

func (s *entrypointSuite) TestTicket05CloseResumeAndRestart() {
	t := s.T()
	ref, _, _ := s.open("codex", "close-resume")
	s.ticket05Input(ref, "hello")

	var closed rpcwire.SessionV7
	s.call("session.close", workflowParams{Session: ref}, &closed)
	s.Equal(events.SessionState("offline"), closed.Status.State)
	s.Equal(ref.NativeID, closed.Status.Agent.SessionID)

	var runtimeAfterClose resource.Runtime
	s.call("runtime.get", workflowParams{Name: "agent"}, &runtimeAfterClose)
	s.Equal("running", runtimeAfterClose.Status.State, "close must not stop the owning Runtime")

	raw, err := exec.CommandContext(fixture.Context(s.T()), ctl, "--url", s.url, "-o", "json", "session", "prompt", ref.NativeID, "--text", "blocked").CombinedOutput()
	require.Error(t, err, "prompt after close must fail")
	require.Contains(t, string(raw), `"reason":"session_resume_required"`)
	require.Contains(t, string(raw), "resume")

	err = workflowHTTP(fixture.NewRPCClient(s.T(), s.url, ""), fixture.Context(s.T()), "session.list", workflowParams{SessionQuery: resource.SessionQuery{State: "archived"}}, nil)
	var invalid *runtime.OperationError
	require.ErrorAs(t, err, &invalid)
	require.Equal(t, "invalid_argument", invalid.Code)
	require.Equal(t, "invalid_request", invalid.Reason)

	var resumed rpcwire.SessionV7
	s.call("session.resume", workflowParams{Session: ref}, &resumed)
	s.Equal(ref.NativeID, resumed.Status.Agent.SessionID)
	s.Equal(closed.Metadata.CreatedAt, resumed.Metadata.CreatedAt)
	s.ticket05Input(ref, "continue")
	s.call("session.close", workflowParams{Session: ref}, &closed)
	s.Equal(events.SessionState("offline"), closed.Status.State)

	probe := filepath.Join(s.data, "must-not-activate")
	require.NoError(t, os.WriteFile(probe, []byte("#!/bin/sh\n: > \"$0.called\"\nexit 79\n"), 0o700))
	runtimeAfterClose.Spec.Config["launch"].(map[string]any)["executable"] = probe
	s.call("runtime.update", workflowParams{Name: "agent", Spec: &runtimeAfterClose.Spec}, nil)

	history := s.history(ref)
	s.stopForHistory()
	s.startDaemon("")

	var reopened rpcwire.SessionV7
	s.call("session.get", workflowParams{Session: ref}, &reopened)
	s.Equal(events.SessionState("offline"), reopened.Status.State)
	s.Equal(closed.Metadata.CreatedAt, reopened.Metadata.CreatedAt)
	s.Equal(closed.Metadata.CreatedAt, reopened.Metadata.CreatedAt)
	s.Equal(closed.Metadata.Generation, reopened.Metadata.Generation)
	s.Equal(closed.Spec, reopened.Spec)
	s.Equal(ref.NativeID, reopened.Status.Agent.SessionID)
	s.Equal(history, s.history(ref), "restart must preserve committed history and synchronization position")

	var runtimeAfterRestart resource.Runtime
	s.call("runtime.get", workflowParams{Name: "agent"}, &runtimeAfterRestart)
	s.Equal("stopped", runtimeAfterRestart.Status.State)
	_, err = os.Stat(probe + ".called")
	s.True(os.IsNotExist(err), "startup must not activate the Runtime or Session")
}

func (s *entrypointSuite) ticket05Input(ref resource.SessionRef, text string) {
	before := len(s.history(ref).Events)
	s.call("session.input", workflowParams{Session: ref, Input: runtime.PromptInput{Content: []events.ContentBlock{events.Text(text)}}}, nil)
	s.Require().Eventually(func() bool {
		var current rpcwire.SessionV7
		s.call("session.get", workflowParams{Session: ref}, &current)
		if current.Status.State != events.Idle {
			return false
		}
		history := s.history(ref)
		return len(history.Events) > before && slices.ContainsFunc(history.Events[before:], func(event events.SessionEvent) bool {
			_, answer := event.Payload().(events.AgentMessage)
			return answer
		})
	}, 5*time.Second, 10*time.Millisecond)
}
