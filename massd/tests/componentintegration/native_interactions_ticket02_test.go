package componentintegration_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"
	codexagent "github.com/zoumo/agent-sdk-go/agent/codex"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
)

func TestNativeInteractionAnswerCorrection(t *testing.T) {
	for _, kind := range []string{"codex", "claude"} {
		t.Run(kind, func(t *testing.T) {
			svc, _ := setup(t, nil)
			session := openNative(t, svc, kind, "question", "questions")
			ref := resource.SessionRef{SessionID: session.Status.SessionID}
			sub, err := svc.SubscribeEvents(ref)
			require.NoError(t, err)
			defer sub.Close()
			_, err = svc.SendPrompt(fixture.Context(t), ref, runtime.Input{Content: []events.ContentBlock{events.Text("hello")}})
			require.NoError(t, err)
			answered := false
			for {
				e, err := nextSubscription(sub, fixture.Context(t))
				require.NoError(t, err)
				if p, ok := e.Payload().(events.InteractionRequested); ok {
					_, err = svc.AnswerInteraction(fixture.Context(t), ref, string(p.Interaction), map[string]any{"action": "accept"})
					require.Error(t, err)
					rejected, err := svc.AnswerInteraction(fixture.Context(t), ref, string(p.Interaction), map[string]any{"action": "accept", "content": map[string]any{"answers": map[string]any{"not-a-native-question": map[string]any{"answers": []any{"json"}}}}})
					requireAnswerRejection(t, rejected, err, agent.ErrorInvalidArgument, agent.ErrorReasonUnknownFormQuestion)
					if kind == "codex" {
						rejected, err = svc.AnswerInteraction(fixture.Context(t), ref, string(p.Interaction), map[string]any{"action": "decline"})
						requireAnswerRejection(t, rejected, err, agent.ErrorUnsupported, codexagent.ErrorReasonFormOutcomeUnsupported)
					}
					answer := fixture.QuestionAnswer(kind)
					canceled, cancel := context.WithCancel(t.Context())
					cancel()
					_, err = svc.AnswerInteraction(canceled, ref, string(p.Interaction), answer)
					require.ErrorIs(t, err, context.Canceled)
					receipt, err := svc.AnswerInteraction(fixture.Context(t), ref, string(p.Interaction), answer)
					require.NoError(t, err, "validation must not consume live native authority")
					require.Equal(t, runtime.Bool(true), receipt.Evidence.Sent)
					require.Nil(t, receipt.Evidence.NativeAccepted)
					rejected, err = svc.AnswerInteraction(fixture.Context(t), ref, string(p.Interaction), answer)
					require.ErrorIs(t, err, runtime.ErrFailedPrecondition)
					require.Equal(t, runtime.Acceptance{Sent: new(false)}, rejected.Evidence)
					answered = true
				}
				if p, ok := e.Payload().(events.StateUpdate); ok && p.State == events.Idle && answered {
					break
				}
			}
		})
	}
}

func TestNativePermissionDecisions(t *testing.T) {
	for _, scenario := range []struct{ kind, mode string }{{"codex", "deny"}, {"claude", "deny"}, {"claude", "update"}, {"codex", "restricted"}} {
		t.Run(scenario.kind+"/"+scenario.mode, func(t *testing.T) {
			svc, _ := setup(t, nil)
			session := openNative(t, svc, scenario.kind, "ticket02-permission-"+scenario.mode, "permission")
			ref := resource.SessionRef{SessionID: session.Status.SessionID}
			sub, err := svc.SubscribeEvents(ref)
			require.NoError(t, err)
			defer sub.Close()
			_, err = svc.SendPrompt(fixture.Context(t), ref, runtime.Input{Content: []events.ContentBlock{events.Text("hello")}})
			require.NoError(t, err)
			answered := false
			for {
				e, err := nextSubscription(sub, fixture.Context(t))
				require.NoError(t, err)
				if p, ok := e.Payload().(events.InteractionRequested); ok {
					require.Equal(t, events.InteractionPermission, p.Request.Kind)
					require.NotEmpty(t, p.Request.ToolCallID)
					require.NotEmpty(t, p.Request.Options)
					if scenario.mode == "restricted" && p.Request.Title == "item/commandExecution/requestApproval" {
						require.Len(t, p.Request.Options, 1, "only native offered options may be exposed")
						rejected, err := svc.AnswerInteraction(fixture.Context(t), ref, string(p.Interaction), map[string]any{"outcome": "selected", "optionId": "allow-once"})
						requireAnswerRejection(t, rejected, err, agent.ErrorInvalidArgument, agent.ErrorReasonPermissionOptionNotOffered)
						rejected, err = svc.AnswerInteraction(fixture.Context(t), ref, string(p.Interaction), map[string]any{"outcome": string(agent.PermissionCancelled)})
						requireAnswerRejection(t, rejected, err, agent.ErrorUnsupported, codexagent.ErrorReasonPermissionCancelUnsupported)
					}
					rejected, err := svc.AnswerInteraction(fixture.Context(t), ref, string(p.Interaction), map[string]any{"outcome": "selected", "optionId": "not-offered"})
					requireAnswerRejection(t, rejected, err, agent.ErrorInvalidArgument, agent.ErrorReasonPermissionOptionNotOffered)
					answer := map[string]any{"outcome": "selected", "optionId": "reject-once"}
					if scenario.mode == "update" {
						// The SDK PermissionAnswer accepts the selected option only.
						// Reject legacy input mutation before sending the valid answer.
						_, err = svc.AnswerInteraction(fixture.Context(t), ref, string(p.Interaction), map[string]any{
							"outcome": "selected", "optionId": "allow-once",
							"updatedInput": map[string]any{"command": "echo corrected", "future": json.Number("9007199254740993")},
						})
						require.ErrorIs(t, err, runtime.ErrInvalidArgument)
						answer["optionId"] = "allow-once"
					}
					receipt, err := svc.AnswerInteraction(fixture.Context(t), ref, string(p.Interaction), answer)
					require.NoError(t, err)
					require.Equal(t, runtime.Bool(true), receipt.Evidence.Sent)
					require.Nil(t, receipt.Evidence.NativeAccepted)
					answered = true
				}
				if state, ok := e.Payload().(events.StateUpdate); ok && state.State == events.Idle && answered {
					break
				}
			}
		})
	}
}

func requireAnswerRejection(t *testing.T, receipt runtime.InteractionReceipt, err error, code agent.ErrorCode, reason string) {
	t.Helper()
	var operation *runtime.OperationError
	require.ErrorAs(t, err, &operation)
	require.Equal(t, string(code), operation.Code)
	require.Equal(t, reason, operation.Reason)
	require.Equal(t, runtime.Acceptance{Sent: new(false)}, receipt.Evidence)
}
