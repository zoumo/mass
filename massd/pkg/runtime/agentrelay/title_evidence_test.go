package agentrelay

import (
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"
	"github.com/zoumo/agent-sdk-go/client/claude"
	"github.com/zoumo/agent-sdk-go/client/codex"

	"github.com/zoumo/mass/massd/pkg/runtime"
)

func TestTitleDispatchEvidence(t *testing.T) {
	const nameMethod = "thread/name/set"
	const renameControl = "rename_session"
	requestID := codex.IntegerID(1)
	for _, test := range []struct {
		name string
		code agent.ErrorCode
		err  error
		want runtime.Acceptance
	}{
		{"bare rejection", agent.ErrorNativeRejected, nil, runtime.Acceptance{}},
		{"bare conflict", agent.ErrorClosed, nil, runtime.Acceptance{}},
		{
			"codex rejection response before writer settles", agent.ErrorNativeRejected,
			&codex.CallError{Method: nameMethod, ID: requestID, Dispatch: codex.Responded, Cause: &codex.RPCError{Code: -32000}},
			runtime.Acceptance{Sent: new(true), NativeAccepted: new(false)},
		},
		{
			"codex unrelated response", agent.ErrorNativeRejected,
			&codex.CallError{Method: "thread/settings/update", ID: requestID, Dispatch: codex.Responded, Cause: &codex.RPCError{Code: -32000}},
			runtime.Acceptance{},
		},
		{
			"codex response without correlation", agent.ErrorNativeRejected,
			&codex.CallError{Method: nameMethod, Dispatch: codex.Responded, Cause: &codex.RPCError{Code: -32000}},
			runtime.Acceptance{},
		},
		{
			"codex not sent", agent.ErrorUnavailable,
			&codex.CallError{Method: nameMethod, Dispatch: codex.NotSent, Cause: context.DeadlineExceeded},
			runtime.Acceptance{Sent: new(false)},
		},
		{
			"codex partial write", agent.ErrorOutcomeUnknown,
			&codex.CallError{Method: nameMethod, ID: requestID, Dispatch: codex.OutcomeUnknown, Cause: io.ErrShortWrite},
			runtime.Acceptance{},
		},
		{
			"codex complete write", agent.ErrorOutcomeUnknown,
			&codex.CallError{Method: nameMethod, ID: requestID, Dispatch: codex.OutcomeUnknown, Written: true, Cause: io.EOF},
			runtime.Acceptance{Sent: new(true)},
		},
		{
			"claude rejection response", agent.ErrorNativeRejected,
			&claude.ControlError{Subtype: renameControl, RequestID: "go_1"},
			runtime.Acceptance{Sent: new(true), NativeAccepted: new(false)},
		},
		{
			"claude unrelated response", agent.ErrorNativeRejected,
			&claude.ControlError{Subtype: "get_settings", RequestID: "go_1"},
			runtime.Acceptance{},
		},
		{
			"claude response without correlation", agent.ErrorNativeRejected,
			&claude.ControlError{Subtype: renameControl},
			runtime.Acceptance{},
		},
		{
			"claude not sent", agent.ErrorUnavailable,
			&claude.DispatchError{Op: renameControl, State: claude.NotSent, Err: context.DeadlineExceeded},
			runtime.Acceptance{Sent: new(false)},
		},
		{
			"claude partial write", agent.ErrorOutcomeUnknown,
			&claude.DispatchError{Op: renameControl, State: claude.OutcomeUnknown, Err: &claude.Error{Op: "write", Err: io.ErrShortWrite, OutcomeUnknown: true}},
			runtime.Acceptance{},
		},
		{
			"claude complete write", agent.ErrorOutcomeUnknown,
			&claude.DispatchError{Op: renameControl, State: claude.OutcomeUnknown, Err: &claude.Error{Op: renameControl, Err: io.EOF, Written: true, OutcomeUnknown: true}},
			runtime.Acceptance{Sent: new(true)},
		},
		{
			"claude unscoped complete write", agent.ErrorOutcomeUnknown,
			&claude.Error{Op: "write", Err: io.EOF, Written: true, OutcomeUnknown: true},
			runtime.Acceptance{},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, titleDispatchEvidence(&agent.Error{Code: test.code, Cause: test.err}))
		})
	}
}
