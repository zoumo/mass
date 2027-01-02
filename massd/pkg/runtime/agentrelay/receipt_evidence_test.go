package agentrelay

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"
	"github.com/zoumo/agent-sdk-go/client/claude"
	"github.com/zoumo/agent-sdk-go/client/codex"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

type receiptSDKSession struct{ *configSDKSession }

func (session receiptSDKSession) Inject(context.Context, agent.Input) (agent.InjectReceipt, error) {
	return agent.InjectReceipt{Acceptance: session.receipt.Acceptance}, session.err
}

func TestClaudeInjectAndConfigDispatchEvidence(t *testing.T) {
	for _, operation := range []struct {
		name string
		call func(context.Context, *Session) (runtime.Acceptance, error)
	}{
		{"submit", func(ctx context.Context, session *Session) (runtime.Acceptance, error) {
			receipt, err := session.Inject(ctx, runtime.Input{Content: []events.ContentBlock{events.Text("context")}})
			return receipt.Acceptance, err
		}},
		{"set_model", func(ctx context.Context, session *Session) (runtime.Acceptance, error) {
			receipt, err := session.SetConfig(ctx, runtime.ConfigChange{ID: agent.ConfigModel, Value: "model"})
			return receipt.Acceptance, err
		}},
		{"apply_flag_settings", func(ctx context.Context, session *Session) (runtime.Acceptance, error) {
			receipt, err := session.SetConfig(ctx, runtime.ConfigChange{ID: agent.ConfigEffort, Value: "high"})
			return receipt.Acceptance, err
		}},
	} {
		t.Run(operation.name, func(t *testing.T) {
			for _, test := range []struct {
				name  string
				cause error
				want  *bool
			}{
				{"not sent", &claude.DispatchError{Op: operation.name, State: claude.NotSent, Err: context.DeadlineExceeded}, new(false)},
				{"partial write", &claude.DispatchError{
					Op: operation.name, State: claude.OutcomeUnknown,
					Err: &claude.Error{Op: "write", Err: io.ErrShortWrite, OutcomeUnknown: true},
				}, nil},
				{"complete write", &claude.DispatchError{
					Op: operation.name, State: claude.OutcomeUnknown,
					Err: &claude.Error{Op: "write", Err: io.ErrClosedPipe, OutcomeUnknown: true, Written: true},
				}, new(true)},
				{"unscoped write", &claude.Error{Op: "write", Err: io.ErrClosedPipe, OutcomeUnknown: true, Written: true}, nil},
				{"other control", &claude.DispatchError{
					Op: "get_settings", State: claude.OutcomeUnknown,
					Err: &claude.Error{Op: "get_settings", Err: io.EOF, OutcomeUnknown: true, Written: true},
				}, nil},
			} {
				t.Run(test.name, func(t *testing.T) {
					native := receiptSDKSession{&configSDKSession{
						receipt: agent.ConfigReceipt{Acceptance: agent.Acceptance{Sent: new(true)}},
						err:     &agent.Error{Code: agent.ErrorOutcomeUnknown, Reason: "fixture", Cause: test.cause},
					}}
					relay, err := Start(t.Context(), Config{
						Session: native, Address: runtime.Address{Namespace: "one", SessionName: "receipt"},
						Sink: func(context.Context, events.SessionEvent) error { return nil },
					})
					require.NoError(t, err)
					t.Cleanup(func() { relay.Close(); <-relay.Done() })
					session := &Session{core: &Core{options: Options{ClaudeReceipts: true}}, native: native, relay: relay}
					actual, err := operation.call(t.Context(), session)
					require.ErrorIs(t, err, test.cause)
					require.Equal(t, runtime.Acceptance{Sent: test.want}, actual)
				})
			}
		})
	}
}

func TestAnswerEvidenceKeepsUnknownAndRejectsStale(t *testing.T) {
	for _, test := range []struct {
		name  string
		cause error
		sent  *bool
	}{
		{"codex answer drops written", &codex.AnswerError{Dispatch: codex.OutcomeUnknown}, nil},
		{"claude partial", &claude.PermissionError{RequestID: "request", Err: &claude.Error{Op: "write", Err: io.ErrShortWrite, OutcomeUnknown: true}}, nil},
		{"claude full write", &claude.PermissionError{RequestID: "request", Err: &claude.Error{Op: "write", Err: io.ErrClosedPipe, OutcomeUnknown: true, Written: true}}, new(true)},
		{"claude missing cause", errors.New("no dispatch proof"), nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			pending := Interactions{}
			source, request := events.NewSource(), urlRequest()
			observeInteraction(t, &pending, source, request)
			answerer := &interactionAnswerer{reply: func() (agent.Acceptance, error) {
				return agent.Acceptance{}, &agent.Error{Code: agent.ErrorOutcomeUnknown, Reason: agent.ErrorReasonAnswerOutcomeUnknown, Cause: test.cause}
			}}
			answer := map[string]any{"action": "accept"}
			evidence, err := pending.Answer(t.Context(), answerer, request.Interaction, answer, MapError)
			require.ErrorIs(t, err, test.cause)
			require.Equal(t, runtime.Acceptance{Sent: test.sent}, evidence)
			observeInteraction(t, &pending, source, events.InteractionClosed{Interaction: request.Interaction, Outcome: agent.InteractionExpired})
			evidence, err = pending.Answer(t.Context(), answerer, request.Interaction, answer, MapError)
			require.ErrorIs(t, err, runtime.ErrFailedPrecondition)
			require.Equal(t, runtime.Acceptance{Sent: new(false)}, evidence)
			require.Len(t, answerer.answers, 1)
		})
	}
}
