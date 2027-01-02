package entrypoints_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
)

func (s *entrypointSuite) TestTicket02CodexQuestionAuthority() { s.ticket02Question("codex") }

func (s *entrypointSuite) TestTicket02ClaudeQuestionAuthority() { s.ticket02Question("claude") }

func (s *entrypointSuite) ticket02Question(kind string) {
	var ref resource.SessionRef
	answerGate := ""
	if kind == "claude" {
		bin := filepath.Join(s.T().TempDir(), "claude-linked-replay")
		linkFixture(s.T(), bin, "claude-linked-replay")
		path, work := fixture.NativeScenario(s.T(), kind, "ticket02-question")
		path = fixture.ReplaceClaudeScenarioSessionID(s.T(), path, "55555555-5555-4555-8555-555555555555")
		data, err := os.ReadFile(path)
		s.Require().NoError(err)
		var scenario map[string]any
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		s.Require().NoError(dec.Decode(&scenario))
		answerGate = filepath.Join(s.T().TempDir(), "complete")
		scenario["answerGate"] = answerGate
		path, _ = fixture.WriteNativeScenario(s.T(), scenario)
		ref, _, _ = s.openPrepared(kind, bin, path, work)
	} else {
		ref, _, _ = s.open(kind, "ticket02-question")
	}
	_, scan := s.observer(ref)
	s.call("session.input", workflowParams{Session: ref, Input: runtime.PromptInput{Content: []events.ContentBlock{events.Text("hello")}}}, nil)
	var request *events.InteractionRequested
	var nativeQuestions int
	answered, progressed := false, false
	waitingItem := fixture.MessageItemID(kind, "waiting-message")
	for scan.Scan() {
		var eEnvelope rpcwire.ObservedEvent
		s.Require().NoError(json.Unmarshal(scan.Bytes(), &eEnvelope))
		e := eEnvelope.SessionEvent
		if e.Native != nil && bytes.Contains(e.Native.Raw, []byte(`"futureCounter"`)) {
			nativeQuestions++
			s.Equal(kind, e.Native.AgentType)
			if kind == "codex" {
				s.Require().Equal("session.interaction_requested", e.Type())
			} else {
				s.Require().Equal("session.native_event", e.Type())
				s.Equal("expanded", string(e.Payload().(events.NativeEventPayload).Reason))
			}
			s.Contains(string(e.Native.Raw), "9007199254740993")
			s.Contains(string(e.Native.Raw), "futureQuestion")
		}
		if p, ok := e.Payload().(events.InteractionRequested); ok {
			request = &p
			s.Equal(1, nativeQuestions)
			if kind == "codex" {
				s.NotNil(e.Native)
			} else {
				s.Nil(e.Native)
			}
			s.Contains(string(scan.Bytes()), "futureQuestion")
		}
		if message, ok := e.Payload().(events.AgentMessage); ok && message.MessageID == waitingItem {
			progressed = true
		}
		if request != nil && progressed && !answered {
			invalidClient := fixture.NewRPCClient(s.T(), s.url, "")
			err := workflowHTTP(invalidClient, fixture.Context(s.T()), "session.answer", workflowParams{Session: ref, Interaction: string(request.Interaction), Answer: map[string]any{"action": "accept"}}, nil)
			var public *transport.Error
			s.Require().ErrorAs(err, &public)
			s.Equal("invalid_argument", public.Code)
			var answers map[string]any
			if kind == "codex" {
				answers = map[string]any{"format": map[string]any{"answers": []any{"json", "free text"}}}
			} else {
				answers = map[string]any{"Which format?": "json, free text"}
			}
			answer := map[string]any{"action": "accept", "content": map[string]any{"answers": answers}}
			type result struct {
				receipt rpcwire.AnswerReceipt
				err     error
			}
			clients := []*client.Client{
				fixture.NewRPCClient(s.T(), s.url, ""),
				fixture.NewRPCClient(s.T(), s.url, ""),
			}
			answerCtx := fixture.Context(s.T())
			results := make(chan result, 2)
			start := make(chan struct{})
			for _, c := range clients {
				go func() {
					<-start
					var receipt rpcwire.AnswerReceipt
					err := workflowHTTP(c, answerCtx, "session.answer", workflowParams{Session: ref, Interaction: string(request.Interaction), Answer: answer}, &receipt)
					results <- result{receipt, err}
				}()
			}
			close(start)
			successes := 0
			for range 2 {
				result := <-results
				if result.err == nil {
					successes++
					s.Equal(rpcwire.EvidenceYes, result.receipt.Evidence.Sent)
					s.Equal(rpcwire.EvidenceUnknown, result.receipt.Evidence.Accepted)
				} else {
					s.Require().ErrorAs(result.err, &public)
					s.Equal("conflict", public.Code)
				}
			}
			s.Equal(1, successes)
			if answerGate != "" {
				s.Require().NoError(os.WriteFile(answerGate, nil, 0o600))
			}
			answered = true
		}
		if state, ok := e.Payload().(events.StateUpdate); ok && state.State == events.Idle && answered {
			break
		}
	}
	s.Require().NoError(scan.Err())
	s.Equal(1, nativeQuestions)
	s.True(progressed, "waiting for the UI must not block Receive")
	s.True(answered)
	s.call("session.close", workflowParams{Session: ref}, nil)
	s.call("runtime.stop", workflowParams{Name: "agent"}, nil)
}
