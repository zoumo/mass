package server

import (
	"testing"

	"github.com/stretchr/testify/require"

	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

func TestTicketWriterReleaseRequiresIsolation(t *testing.T) {
	binding := sessionpkg.SessionBinding{
		Role: "ticket", RuntimeType: "codex", SessionID: "sid", SessionUID: "uid",
		HandoffPending: true, Stop: &sessionpkg.StopRequest{Status: "observed"},
		Close: &sessionpkg.BindingClose{Method: "session_closed", ResourceVersion: "1"},
	}
	require.False(t, writerReleased(binding), "closing one Session cannot isolate the shared writer")
	binding.Close.Method = "runtime_stopped"
	require.True(t, writerReleased(binding))
	binding.PreviousOwnerUnknown = true
	require.False(t, writerReleased(binding))
	binding.PreviousOwnerUnknown, binding.SessionUID = false, ""
	require.False(t, writerReleased(binding))
}

func TestIssueWriterReleaseAfterObservedStop(t *testing.T) {
	binding := sessionpkg.SessionBinding{
		Role: "issue", OwnerID: "mass-i1", SessionID: "original", SessionUID: "uid",
		HandoffPending: true, Stop: &sessionpkg.StopRequest{Status: "observed"},
	}
	for _, runtimeType := range []string{"codex", ""} {
		binding.RuntimeType = runtimeType
		require.False(t, writerReleased(binding), "observed stop alone cannot isolate runtime %q", runtimeType)
	}
}

func TestAutomaticReplacementRequiresMoreThanOwnerRelease(t *testing.T) {
	for _, role := range []string{"issue", "ticket"} {
		binding := sessionpkg.SessionBinding{Role: role, RuntimeType: "claude", SessionID: "sid", SessionUID: "uid"}
		require.False(t, canReplaceAfterWeakRelease(binding))
		binding.Close = &sessionpkg.BindingClose{Method: "runtime_stopped", ResourceVersion: "1"}
		require.True(t, canReplaceAfterWeakRelease(binding))
	}
}
