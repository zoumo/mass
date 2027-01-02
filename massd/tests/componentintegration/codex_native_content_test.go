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

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/codex"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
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
	opened, err := s.svc.GetSession(ref)
	s.Require().NoError(err)
	wireRef := resource.SessionRef{NativeID: opened.Status.NativeID}
	handler, err := transport.New(s.svc, withTestWriteTimeout(transport.Options{}))
	s.Require().NoError(err)
	server := httptest.NewServer(handler)
	defer server.Close()
	c := fixture.NewRPCClient(s.T(), server.URL, "")
	observer, err := c.Subscribe(fixture.Context(s.T()), wireRef)
	s.Require().NoError(err)
	defer observer.Close()
	s.Require().NoError(fixture.DiscardResult(c.SendPromptV7(fixture.Context(s.T()), wireRef, (runtime.PromptInput{Content: []events.ContentBlock{events.Text("hello")}}).WithID(), nil)))
	var diagnostics []events.SessionEvent
	var answerID, partialID string
	for {
		e, err := observer.Next(fixture.Context(s.T()))
		s.Require().NoError(err)
		s.Equal(opened.Metadata.Namespace+"/"+opened.Metadata.Name, e.SessionID)
		s.Equal(wireRef.NativeID, e.Agent.SessionID)
		switch problem := e.Payload().(type) {
		case events.NativeEventPayload:
			if problem.Reason == agent.NativeEventUnsupported {
				s.Require().NotNil(e.Native)
				s.Equal("codex", e.Native.AgentType)
				s.False(e.Persistent())
				diagnostics = append(diagnostics, e)
			}
		case agent.DialogueUser:
			s.Require().NotEmpty(diagnostics, "the partial mapping must follow its original frame")
			s.NotEmpty(problem.Key)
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
		var current rpcwire.SessionV7
		return fixture.SaveResult(&current)(c.GetSessionV7(fixture.Context(s.T()), wireRef)) == nil &&
			current.Status.Agent.SessionID == wireRef.NativeID && current.Status.State == events.Idle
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
			attribute.String("session.id", "codex-session"),
			attribute.String("native.method", "item/completed"),
			attribute.String("native.type", want.nativeType),
		}
		if want.nativeSubtype != "" {
			wantAttrs = append(wantAttrs, attribute.String("native.subtype", want.nativeSubtype))
		}
		s.ElementsMatch(wantAttrs, diagnosticSpans[i].Attributes())
		s.Empty(diagnosticSpans[i].Events())
	}

	history := awaitRPCHistory(s.T(), c, wireRef, store.HistoryQuery{}, answerID)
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
