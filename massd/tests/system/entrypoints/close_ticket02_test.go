package entrypoints_test

import (
	"os/exec"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
)

func (s *entrypointSuite) TestTicket02CodexCloseByNameThroughCLI() {
	s.openCodexWithoutInput()
	s.ticket02CloseRef("codex", resource.SessionRef{Namespace: "demo", Name: "session"})
}

func (s *entrypointSuite) TestTicket02ClaudeCloseByIDThroughCLI() {
	ref, _, _ := s.open("claude", "basic")
	s.ticket02CloseRef("claude", ref)
}

func (s *entrypointSuite) TestTicket02CodexCloseByIDThroughCLI() {
	ref := s.openCodexWithoutInput()
	s.ticket02CloseRef("codex", ref)
}

func (s *entrypointSuite) openCodexWithoutInput() resource.SessionRef {
	path, work := fixture.CodexIdentityScenario(s.T(), "codex-session")
	ref, _, _ := s.openPrepared("codex", mock, path, work)
	return ref
}

func (s *entrypointSuite) ticket02CloseRef(kind string, ref resource.SessionRef) {
	var closed rpcwire.SessionV7
	s.call("session.close", workflowParams{Session: ref}, &closed)
	s.Equal(events.SessionState("offline"), closed.Status.State)
	s.Equal(resource.SessionReasonOwnerReleased, closed.Status.Reason)
	s.Zero(closed.Status.AppliedGeneration)
	s.Zero(closed.Status.RuntimeGeneration)
	s.Nil(closed.Status.Capabilities)
	s.Nil(closed.Status.EffectiveTools)

	var idempotent rpcwire.SessionV7
	s.call("session.close", workflowParams{Session: ref}, &idempotent)
	s.Equal(closed.Status, idempotent.Status)

	// Close preserves both read paths and does not stop the owning Runtime.
	var current rpcwire.SessionV7
	s.call("session.get", workflowParams{Session: ref}, &current)
	s.Equal(closed.Status, current.Status)
	s.Equal(closed.Metadata, current.Metadata)
	s.history(ref)
	var ownedRuntime resource.Runtime
	s.call("runtime.get", workflowParams{Name: "agent"}, &ownedRuntime)
	s.Equal("running", ownedRuntime.Status.State)

	args := []string{"--url", s.url, "-o", "json", "session", "prompt"}
	if ref.NativeID != "" {
		args = append(args, ref.NativeID)
	} else {
		args = append(args, ref.Name, "-n", ref.Namespace)
	}
	args = append(args, "--text", "must not dispatch")
	raw, err := exec.CommandContext(fixture.Context(s.T()), ctl, args...).CombinedOutput()
	s.Require().Error(err, "prompt after close must fail: %s", raw)
	s.Contains(string(raw), `"code":"conflict"`)
	s.T().Logf("PASS %s close through CLI, HTTP, Service and file store; Runtime remains running", kind)
}
