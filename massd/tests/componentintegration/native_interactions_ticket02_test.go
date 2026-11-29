package componentintegration_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/internal/massdtest/fixture"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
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
					_, err = svc.AnswerInteraction(fixture.Context(t), ref, string(p.Interaction), map[string]any{"action": "accept", "content": map[string]any{"answers": map[string]any{"not-a-native-question": map[string]any{"answers": []any{"json"}}}}})
					require.Error(t, err, "unknown question identity must reject before dispatch")
					answer := fixture.QuestionAnswer(kind)
					canceled, cancel := context.WithCancel(t.Context())
					cancel()
					_, err = svc.AnswerInteraction(canceled, ref, string(p.Interaction), answer)
					require.ErrorIs(t, err, context.Canceled)
					receipt, err := svc.AnswerInteraction(fixture.Context(t), ref, string(p.Interaction), answer)
					require.NoError(t, err, "validation must not consume live native authority")
					require.Equal(t, runtime.Bool(true), receipt.Evidence.Sent)
					require.Nil(t, receipt.Evidence.NativeAccepted)
					_, err = svc.AnswerInteraction(fixture.Context(t), ref, string(p.Interaction), answer)
					require.Error(t, err)
					answered = true
				}
				if p, ok := e.Payload().(events.StateUpdate); ok && p.State != nil && *p.State == events.Idle && answered {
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
						_, err = svc.AnswerInteraction(fixture.Context(t), ref, string(p.Interaction), map[string]any{"outcome": "selected", "optionId": "allow-once"})
						require.Error(t, err)
					}
					_, err = svc.AnswerInteraction(fixture.Context(t), ref, string(p.Interaction), map[string]any{"outcome": "selected", "optionId": "not-offered"})
					require.Error(t, err)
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
				if state, ok := e.Payload().(events.StateUpdate); ok && state.State != nil && *state.State == events.Idle && answered {
					break
				}
			}
		})
	}
}
