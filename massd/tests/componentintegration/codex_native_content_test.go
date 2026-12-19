package componentintegration_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"time"

	"github.com/zoumo/agent-sdk-go/agent"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/zoumo/mass/superagent/integration/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/codex"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
)

func (s *failureSuite) TestCodexUnsupportedNativeImage() {
	s.codexUnsupportedNativeContent("native-image", []codexDiagnostic{
		{itemID: "user-1", nativeType: "userMessage", nativeSubtype: "localImage"},
	})
}

func (s *failureSuite) TestCodexUnsupportedNativeFutureContent() {
	s.codexUnsupportedNativeContent("native-unknown", []codexDiagnostic{
		{itemID: "user-1", nativeType: "userMessage", nativeSubtype: "futureUserContent"},
		{itemID: "future-1", nativeType: "futureNativeItem"},
	})
}

type codexDiagnostic struct {
	itemID        string
	nativeType    string
	nativeSubtype string
}

func (s *failureSuite) codexUnsupportedNativeContent(scenario string, wantDiagnostics []codexDiagnostic) {
	recorder := tracetest.NewSpanRecorder()
	traceProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	s.T().Cleanup(func() { s.NoError(traceProvider.Shutdown(context.Background())) })
	s.reg = runtime.NewCoreRegistry(map[string]runtime.CoreFactory{
		"codex": codex.Factory{TracerProvider: traceProvider},
	})
	s.start("codex", scenario, s.st.Events)
	ref := s.open("unsupported")
	handler, err := transport.New(s.svc, withTestWriteTimeout(transport.Options{}))
	s.Require().NoError(err)
	server := httptest.NewServer(handler)
	defer server.Close()
	c := fixture.NewRPCClient(s.T(), server.URL, "")
	observer, err := c.Subscribe(fixture.Context(s.T()), ref)
	s.Require().NoError(err)
	defer observer.Close()
	s.Require().NoError(c.SendPrompt(fixture.Context(s.T()), ref, runtime.Input{Content: []events.ContentBlock{events.Text("hello")}}, nil))
	var diagnostics []events.SessionEvent
	var answerID, partialID string
	for {
		e, err := observer.Next(fixture.Context(s.T()))
		s.Require().NoError(err)
		s.Equal(ref.SessionID, e.SessionID)
		switch problem := e.Payload().(type) {
		case events.NativeEventPayload:
			if problem.Reason == agent.NativeEventUnsupported {
				s.Require().NotNil(e.Native)
				s.Equal("codex", e.Native.AgentType)
				s.False(e.Persistent())
				diagnostics = append(diagnostics, e)
			}
		case events.UserMessage:
			s.Require().NotEmpty(diagnostics, "the partial mapping must follow its original frame")
			s.Equal("user-1", problem.MessageID)
			s.Equal([]events.ContentBlock{events.Text("hello")}, problem.Content)
			s.Nil(e.Native)
			s.Empty(partialID)
			partialID = e.EventID
		case events.SessionError:
			s.FailNow("native fallback was surfaced as a Session error", "%+v", problem)
		case events.AgentMessage:
			s.Equal([]events.ContentBlock{events.Text("complete answer")}, problem.Content)
			answerID = e.EventID
		case events.StateUpdate:
			meta, _ := e.Meta["codex"].(map[string]any)
			if meta["method"] == "turn/completed" {
				s.Require().NotNil(problem.State)
				s.Equal(events.Idle, problem.State)
				goto settled
			}
		}
	}
settled:
	s.Require().Len(diagnostics, len(wantDiagnostics))
	s.Require().NotEmpty(answerID)
	s.Require().Eventually(func() bool {
		var current resource.Session
		return c.GetSession(fixture.Context(s.T()), ref, &current) == nil &&
			current.Status.SessionID == ref.SessionID && current.Status.State == events.Idle
	}, time.Second, time.Millisecond)

	var diagnosticSpans []sdktrace.ReadOnlySpan
	for _, span := range recorder.Ended() {
		s.NotEqual("codex.unsupported_native_item", span.Name())
		if span.Name() == "agent.unsupported_native_event" {
			diagnosticSpans = append(diagnosticSpans, span)
		}
	}
	s.Require().Len(diagnosticSpans, len(wantDiagnostics))
	for i, want := range wantDiagnostics {
		event := diagnostics[i]
		s.Empty(event.ItemID)
		meta := event.Meta["codex"].(map[string]any)
		s.Equal("item/completed", meta["method"])
		s.NotContains(meta, "raw")
		var notification struct {
			Method string `json:"method"`
			Params struct {
				Item struct {
					ID   string `json:"id"`
					Type string `json:"type"`
				} `json:"item"`
			} `json:"params"`
		}
		s.Require().NoError(json.Unmarshal(event.Native.Raw, &notification))
		s.Equal("item/completed", notification.Method)
		s.Equal(want.nativeType, notification.Params.Item.Type)
		s.Equal(want.itemID, notification.Params.Item.ID)

		wantAttrs := []attribute.KeyValue{
			attribute.String("provider", "codex"),
			attribute.String("session.id", ref.SessionID),
			attribute.String("native.method", "item/completed"),
			attribute.String("native.type", want.nativeType),
		}
		if want.nativeSubtype != "" {
			wantAttrs = append(wantAttrs, attribute.String("native.subtype", want.nativeSubtype))
		}
		s.ElementsMatch(wantAttrs, diagnosticSpans[i].Attributes())
		s.Empty(diagnosticSpans[i].Events())
	}

	history := awaitRPCHistory(s.T(), c, ref, store.HistoryQuery{}, answerID)
	s.Require().Len(history.Events, 2)
	s.Require().NotEmpty(partialID)
	s.Equal(partialID, history.Events[0].EventID)
	s.Equal(answerID, history.Events[1].EventID)
	for _, e := range history.Events {
		s.True(e.Persistent())
		s.Nil(e.Native)
	}
	_, err = s.svc.CloseSession(fixture.Context(s.T()), ref)
	s.Require().NoError(err)
	_, err = s.svc.StopRuntime(fixture.Context(s.T()), "agent")
	s.Require().NoError(err)
}
