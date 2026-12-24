package server

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/resource"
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
	observed := resource.Session{
		Metadata: resource.Metadata{ResourceVersion: "1"},
		Status:   resource.SessionStatus{State: "offline", Reason: resource.SessionReasonOwnerReleased},
	}
	require.False(t, verifiedIsolation(nil, observed))
	require.False(t, verifiedIsolation(&sessionpkg.BindingClose{Method: resource.SessionReasonOwnerReleased, ResourceVersion: "1"}, observed))
	require.False(t, verifiedIsolation(&sessionpkg.BindingClose{Method: "runtime_stopped", ResourceVersion: "old"}, observed))
	require.True(t, verifiedIsolation(&sessionpkg.BindingClose{Method: "runtime_stopped", ResourceVersion: "1"}, observed))
}
