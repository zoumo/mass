package entrypoints_test

import (
	"encoding/json"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
)

func (s *entrypointSuite) TestCodexNativeUserContent() {
	ref, opened, _ := s.open("codex", "native-content")
	_, scan := s.observer(ref)
	s.call("session.input", workflowParams{Session: ref, Input: runtime.PromptInput{Content: []events.ContentBlock{events.Text("hello")}}}, nil)
	var user events.SessionEvent
	var answerID string
	for scan.Scan() {
		var eEnvelope rpcwire.ObservedEvent
		s.Require().NoError(json.Unmarshal(scan.Bytes(), &eEnvelope))
		e := eEnvelope.SessionEvent
		s.Require().NotEqual("session.error", e.Type(), "native text must not terminate observation")
		switch p := e.Payload().(type) {
		case agent.DialogueUser:
			s.Require().Empty(user.EventID, "started is not a second complete user fact")
			s.Equal("user-1", p.NativeItemID)
			s.Equal(opened.Status.Agent.SessionID, p.Root)
			s.Equal(fixture.ScopedItemID(p.Root, p.Key), e.ItemID)
			s.Equal([]events.ContentBlock{events.Text("hello")}, p.Content)
			user = e
		case events.AgentMessage:
			s.Equal([]events.ContentBlock{events.Text("complete answer")}, p.Content)
			answerID = e.EventID
		case events.StateUpdate:
			if p.State == events.Idle {
				s.Require().NotEmpty(answerID, "observation must reach native output and completion")
				goto settled
			}
		}
	}
	s.Require().NoError(scan.Err())
	s.FailNow("missing native completion")
settled:
	s.Require().NotEmpty(user.EventID)
	codexMeta, ok := user.Meta["codex"].(map[string]any)
	s.Require().True(ok)
	s.NotContains(codexMeta, "raw")
	s.Nil(user.Native, "canonical rows must not expose native user frames")
	raw, err := json.Marshal(user)
	s.Require().NoError(err)
	s.NotContains(string(raw), "futureNative")
	history := s.historyContaining(ref, answerID, events.DialogueUserType, "agent.message")
	found := false
	for _, e := range history.Events {
		if e.EventID == user.EventID {
			found = true
			s.Equal(user.Payload(), e.Payload())
			s.Equal(user.Meta, e.Meta)
			s.Nil(e.Native)
		}
	}
	s.True(found, "live user fact must be available to late history readers")
	s.call("session.close", workflowParams{Session: ref}, nil)
	s.call("runtime.stop", workflowParams{Name: "agent"}, nil)
}
