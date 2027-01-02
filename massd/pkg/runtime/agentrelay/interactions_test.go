package agentrelay

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func TestNativeEventPreservesJSONOnTheWire(t *testing.T) {
	raw := json.RawMessage(`{"method":"hook/completed","params":{"future":[null,9007199254740993]}}`)
	source := events.NewSource()
	native := agent.Event{
		EventID: uuid.NewString(), Time: time.Now().UTC(), SessionID: "native",
		Payload: agent.NativeEventPayload{Reason: agent.NativeEventConsumed},
		Native:  &agent.NativeEvent{AgentType: "codex", Raw: raw},
	}
	mapped, err := MapEvent(runtime.Address{Namespace: "one", SessionName: "chat"}, source, native)
	require.NoError(t, err)
	require.False(t, mapped.Persistent())
	require.Empty(t, mapped.Meta)
	wire, err := json.Marshal(mapped)
	require.NoError(t, err)
	require.Contains(t, string(wire), `"native":{"agentType":"codex","raw":`+string(raw)+`}`)
	cloned, err := mapped.Clone()
	require.NoError(t, err)
	require.Equal(t, native.Payload, cloned.Payload())
	require.Equal(t, native.Native, cloned.Native)
	cloned.Native.Raw[0] = '['
	require.Equal(t, byte('{'), mapped.Native.Raw[0])
	cloned.Native.Raw[0] = '{'
	require.Equal(t, native.EventID, cloned.EventID)
	require.Equal(t, source, cloned.Source())
	cloned.Replay = &events.ReplaySource{LoadID: "replay"}
	require.Error(t, cloned.Validate())
}

type interactionAnswerer struct {
	agent.Session
	answers []agent.Answer
	reply   func() (agent.Acceptance, error)
}

func (s *interactionAnswerer) Answer(_ context.Context, ref agent.InteractionRef, answer agent.Answer) (agent.InteractionReceipt, error) {
	s.answers = append(s.answers, answer)
	acceptance, err := s.reply()
	return agent.InteractionReceipt{Interaction: ref, Acceptance: acceptance}, err
}

func observeInteraction(t *testing.T, pending *Interactions, source events.Source, payload agent.Payload) {
	t.Helper()
	event, err := events.NewEvent(events.EventBase{
		EventID: uuid.NewString(), Time: time.Now().UTC(), SessionID: "native",
		Namespace: "one", SessionName: "mcp",
	}, payload, source)
	require.NoError(t, err)
	require.NoError(t, pending.observe(event))
}

func urlRequest() events.InteractionRequested {
	return events.InteractionRequested{
		Interaction: "mcp-url", Blocking: true, Request: agent.InteractionRequest{
			Kind: agent.InteractionURL, Message: "Authorize", URL: "https://example.test/authorize",
		},
	}
}

type earlyAnswerSession struct {
	*fakeSession
	*interactionAnswerer
	request agent.Event
}

func (s *earlyAnswerSession) Status() agent.SessionStatus { return s.fakeSession.Status() }

func (s *earlyAnswerSession) PendingInteractions() ([]agent.Event, error) {
	return []agent.Event{s.request}, nil
}

func (s *earlyAnswerSession) Answer(ctx context.Context, ref agent.InteractionRef, answer agent.Answer) (agent.InteractionReceipt, error) {
	return s.interactionAnswerer.Answer(ctx, ref, answer)
}

func TestRelayAcceptsAnswerBeforeObservingRequest(t *testing.T) {
	for _, name := range []string{"settlement", "duplicate live reference"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			blocker, request, closed := testEvent(t), testEvent(t), testEvent(t)
			request.ItemID, closed.ItemID = "", ""
			request.EventID, request.Payload = uuid.NewString(), urlRequest()
			closed.EventID, closed.Payload = uuid.NewString(), events.InteractionClosed{
				Interaction: urlRequest().Interaction, Outcome: agent.InteractionCompleted,
			}
			tail := closed
			if name == "duplicate live reference" {
				tail.Payload = request.Payload
			}
			native := &earlyAnswerSession{
				fakeSession: &fakeSession{stream: &fakeStream{events: []agent.Event{blocker, request, tail}}},
				interactionAnswerer: &interactionAnswerer{reply: func() (agent.Acceptance, error) {
					return agent.Acceptance{Sent: new(true)}, nil
				}},
				request: request,
			}
			var pending Interactions
			blocked, release := make(chan struct{}), make(chan struct{})
			delivered := make(chan string, 2)
			relay, err := Start(ctx, Config{
				Session: native, Address: runtime.Address{Namespace: "one", SessionName: "chat"},
				Interactions: &pending, Source: events.NewSource(),
				Sink: func(ctx context.Context, event events.SessionEvent) error {
					if event.EventID == blocker.EventID {
						close(blocked)
						select {
						case <-release:
						case <-ctx.Done():
							return ctx.Err()
						}
					} else {
						delivered <- event.EventID
					}
					return nil
				},
			})
			require.NoError(t, err)
			t.Cleanup(func() { relay.Close(); <-relay.Done() })
			select {
			case <-blocked:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			ref := urlRequest().Interaction
			accept := map[string]any{"action": "accept"}
			receipt, err := pending.Answer(ctx, native, ref, accept, MapError)
			require.NoError(t, err)
			require.Equal(t, new(true), receipt.Sent)
			_, err = pending.Answer(ctx, native, ref, accept, MapError)
			require.ErrorIs(t, err, runtime.ErrFailedPrecondition)
			require.Equal(t, []agent.Answer{agent.URLAnswer{Outcome: agent.URLAccept}}, native.answers)
			close(release)
			select {
			case <-relay.Done():
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if name == "duplicate live reference" {
				require.EqualError(t, relay.Err(), "SDK reused a live interaction reference")
				require.Len(t, delivered, 1)
				require.Equal(t, request.EventID, <-delivered)
			} else {
				require.NoError(t, relay.Err())
				require.Len(t, delivered, 2)
				require.Equal(t, request.EventID, <-delivered)
				require.Equal(t, closed.EventID, <-delivered)
				require.Empty(t, pending.pending)
			}
		})
	}
}

func TestURLAnswerAuthorityFollowsSDKClosure(t *testing.T) {
	pending := Interactions{}
	source := events.NewSource()
	observeInteraction(t, &pending, source, urlRequest())
	answerer := &interactionAnswerer{reply: func() (agent.Acceptance, error) {
		return agent.Acceptance{Sent: new(true)}, nil
	}}
	accept := map[string]any{"action": "accept"}
	_, err := pending.Answer(t.Context(), answerer, "mcp-url", accept, MapError)
	require.NoError(t, err)
	_, err = pending.Answer(t.Context(), answerer, "mcp-url", accept, MapError)
	require.Error(t, err)
	observeInteraction(t, &pending, source, events.InteractionClosed{
		Interaction: "mcp-url", Outcome: agent.InteractionCompleted,
	})
	_, err = pending.Answer(t.Context(), answerer, "mcp-url", accept, MapError)
	require.Error(t, err)
	require.Equal(t, []agent.Answer{agent.URLAnswer{Outcome: agent.URLAccept}}, answerer.answers)
	require.Empty(t, pending.pending)
}

func TestFailedAnswerRetriesOnlyWhileStillPending(t *testing.T) {
	for _, tc := range []struct {
		name               string
		code               agent.ErrorCode
		reason             string
		sent               *bool
		wantSent           *bool
		closedDuringAnswer bool
		wantRetry          bool
	}{
		{name: "unsent", code: agent.ErrorUnavailable, sent: new(false), wantSent: new(false), wantRetry: true},
		{name: "closed before unsent reply", code: agent.ErrorUnavailable, sent: new(false), wantSent: new(false), closedDuringAnswer: true},
		{name: "option validation", code: agent.ErrorInvalidArgument, reason: agent.ErrorReasonPermissionOptionNotOffered, wantSent: new(false), wantRetry: true},
		{name: "form validation", code: agent.ErrorInvalidArgument, reason: agent.ErrorReasonInvalidFormAnswer, wantSent: new(false), wantRetry: true},
		{name: "question validation", code: agent.ErrorInvalidArgument, reason: agent.ErrorReasonUnknownFormQuestion, wantSent: new(false), wantRetry: true},
		{name: "closed before validation reply", code: agent.ErrorInvalidArgument, reason: agent.ErrorReasonInvalidFormAnswer, wantSent: new(false), closedDuringAnswer: true},
		{name: "unclassified invalid argument", code: agent.ErrorInvalidArgument},
		{name: "unknown even with validation reason", code: agent.ErrorOutcomeUnknown, reason: agent.ErrorReasonInvalidFormAnswer},
		{name: "explicitly sent", code: agent.ErrorInvalidArgument, reason: agent.ErrorReasonInvalidFormAnswer, sent: new(true), wantSent: new(true)},
		{name: "unknown dispatch outcome", code: agent.ErrorOutcomeUnknown},
		{name: "sent and rejected", code: agent.ErrorNativeRejected, sent: new(true), wantSent: new(true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pending Interactions
			source := events.NewSource()
			request := urlRequest()
			observeInteraction(t, &pending, source, request)
			session := &interactionAnswerer{reply: func() (agent.Acceptance, error) {
				if tc.closedDuringAnswer {
					observeInteraction(t, &pending, source, events.InteractionClosed{
						Interaction: request.Interaction, Outcome: agent.InteractionCancelled,
					})
				}
				return agent.Acceptance{Sent: tc.sent}, &agent.Error{Code: tc.code, Reason: tc.reason}
			}}
			accept := map[string]any{"action": "accept"}
			evidence, err := pending.Answer(t.Context(), session, request.Interaction, accept, MapError)
			require.Error(t, err)
			require.Equal(t, runtime.Acceptance{Sent: tc.wantSent}, evidence)
			session.reply = func() (agent.Acceptance, error) { return agent.Acceptance{Sent: new(true)}, nil }
			evidence, err = pending.Answer(t.Context(), session, request.Interaction, accept, MapError)
			if tc.wantRetry {
				require.NoError(t, err)
				require.Equal(t, runtime.Acceptance{Sent: new(true)}, evidence)
				evidence, err = pending.Answer(t.Context(), session, request.Interaction, accept, MapError)
				require.ErrorIs(t, err, runtime.ErrFailedPrecondition)
				require.Equal(t, runtime.Acceptance{Sent: new(false)}, evidence)
				require.Len(t, session.answers, 2)
			} else {
				require.ErrorIs(t, err, runtime.ErrFailedPrecondition)
				require.Equal(t, runtime.Acceptance{Sent: new(false)}, evidence)
				require.Len(t, session.answers, 1)
			}
		})
	}
}

func (*interactionAnswerer) Status() agent.SessionStatus { return (agent.SessionStatus{}).Clone() }
