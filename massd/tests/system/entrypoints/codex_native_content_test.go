package entrypoints_test

import (
	"encoding/json"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func (s *entrypointSuite) TestCodexNativeUserContent() {
	ref, _, _ := s.open("codex", "native-content")
	_, scan := s.observer(ref)
	s.call("session.input", workflowParams{Session: ref, Input: runtime.Input{Content: []events.ContentBlock{events.Text("hello")}}}, nil)
	var user events.SessionEvent
	var answerID string
	for scan.Scan() {
		var e events.SessionEvent
		s.Require().NoError(json.Unmarshal(scan.Bytes(), &e))
		s.Require().NotEqual("session.error", e.Type(), "native text must not terminate observation")
		switch p := e.Payload().(type) {
		case events.UserMessage:
			s.Require().Empty(user.EventID, "started is not a second complete user fact")
			s.Equal("user-1", p.MessageID)
			s.Equal([]events.ContentBlock{events.Text("hello")}, p.Content)
			user = e
		case events.AgentMessage:
			s.Equal([]events.ContentBlock{events.Text("complete answer")}, p.Content)
			answerID = e.EventID
		case events.StateUpdate:
			if p.State != nil && *p.State == events.Idle {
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
	native, err := json.Marshal(codexMeta["raw"])
	s.Require().NoError(err)
	s.Contains(string(native), `"text_elements":[{"byteRange":{"end":5,"start":0},"placeholder":"hello"}]`)
	s.Contains(string(native), `"futureNative":{"big":9007199254740993,"nullable":null}`)
	history := s.historyAt(ref, answerID)
	found := false
	for _, e := range history.Events {
		if e.EventID == user.EventID {
			found = true
			s.Equal(user.Payload(), e.Payload())
			s.Equal(user.Meta, e.Meta, "native provenance must survive persistence and public history")
		}
	}
	s.True(found, "live user fact must be available to late history readers")
	s.call("session.close", workflowParams{Session: ref}, nil)
	s.call("runtime.stop", workflowParams{Name: "agent"}, nil)
}
