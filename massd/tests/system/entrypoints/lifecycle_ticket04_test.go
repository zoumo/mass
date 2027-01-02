package entrypoints_test

import (
	"encoding/json"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
)

func (s *entrypointSuite) TestCodexCloseDrainsFinalFact() { s.ticket04Drain("codex", false) }

func (s *entrypointSuite) TestClaudeCloseDrainsFinalFact() { s.ticket04Drain("claude", false) }

func (s *entrypointSuite) TestCodexStopDrainsFinalFact() { s.ticket04Drain("codex", true) }

func (s *entrypointSuite) TestClaudeStopDrainsFinalFact() { s.ticket04Drain("claude", true) }

func (s *entrypointSuite) ticket04Drain(kind string, stop bool) {
	mode := "ticket04-close-drain"
	expectedFact := "final-close-fact"
	if stop {
		mode = "ticket04-drain"
		expectedFact = "final-cancellation-fact"
	}
	ref, _, _ := s.open(kind, mode)
	_, scan := s.observer(ref)
	s.call("session.input", workflowParams{Session: ref, Input: runtime.PromptInput{Content: []events.ContentBlock{events.Text("hello")}}}, nil)
	running := false
	for scan.Scan() {
		var eEnvelope rpcwire.ObservedEvent
		s.Require().NoError(json.Unmarshal(scan.Bytes(), &eEnvelope))
		e := eEnvelope.SessionEvent
		if state, ok := e.Payload().(events.StateUpdate); ok && state.State == events.Running {
			running = true
			break
		}
	}
	s.Require().True(running, "native work must be executing before lifecycle control")
	if stop {
		s.call("runtime.stop", workflowParams{Name: "agent"}, nil)
	} else {
		s.call("session.close", workflowParams{Session: ref}, nil)
		var session rpcwire.SessionV7
		s.call("session.get", workflowParams{Session: ref}, &session)
		s.EqualValues("offline", session.Status.State)
	}
	// Match the final delivery through the subscription and the projected history.
	var finalFact events.SessionEvent
	finalItem := fixture.MessageItemID(kind, expectedFact)
	for scan.Scan() {
		var eEnvelope rpcwire.ObservedEvent
		s.Require().NoError(json.Unmarshal(scan.Bytes(), &eEnvelope))
		e := eEnvelope.SessionEvent
		if p, ok := e.Payload().(events.AgentMessage); ok && p.MessageID == finalItem {
			finalFact = e
			break
		}
	}
	s.Require().NotEmpty(finalFact.EventID, "the final fact must reach the required subscription observer")
	page := s.historyContaining(ref, finalFact.EventID, "agent.message")
	s.Equal(finalFact.WithoutNative(), page.Events[len(page.Events)-1])
	if !stop {
		s.call("runtime.stop", workflowParams{Name: "agent"}, nil)
	}
}
