package server

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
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
	rt := resource.Runtime{
		Metadata: resource.Metadata{UID: "runtime-uid", Generation: 2},
		Spec:     resource.RuntimeSpec{Type: "codex", Config: runtime.Config{}},
		Status:   resource.RuntimeStatus{State: "stopped"},
	}
	binding := sessionpkg.SessionBinding{RuntimeUID: rt.Metadata.UID, RuntimeGeneration: 2}
	require.False(t, verifiedIsolation(binding, observed, rt))
	binding.Close = &sessionpkg.BindingClose{Method: resource.SessionReasonOwnerReleased, ResourceVersion: "1"}
	require.False(t, verifiedIsolation(binding, observed, rt))
	binding.Close = &sessionpkg.BindingClose{Method: "runtime_stopped", ResourceVersion: "old"}
	require.False(t, verifiedIsolation(binding, observed, rt))
	binding.Close.ResourceVersion = "1"
	require.True(t, verifiedIsolation(binding, observed, rt))
	binding.Close.Method = stoppedRuntimeUID + "other"
	require.False(t, verifiedIsolation(binding, observed, rt))
	binding.Close.Method = stoppedRuntimeUID + rt.Metadata.UID
	require.True(t, verifiedIsolation(binding, observed, rt))
	rt.Metadata.Generation++
	require.False(t, verifiedIsolation(binding, observed, rt))
	rt.Metadata.Generation = binding.RuntimeGeneration
	rt.Spec.Config = runtime.Config{"connect": map[string]any{"url": "ws://127.0.0.1:9876"}}
	require.False(t, verifiedIsolation(binding, observed, rt))
	binding.RuntimeGeneration = 0
	rt.Spec.Config = runtime.Config{}
	require.False(t, verifiedIsolation(binding, observed, rt))
	rt.Metadata.Generation = 1
	require.True(t, verifiedIsolation(binding, observed, rt))
	rt.Spec.Config = runtime.Config{"connect": map[string]any{"url": "ws://127.0.0.1:9876"}}
	require.False(t, verifiedIsolation(binding, observed, rt))
	rt.Spec.Config = runtime.Config{}
	binding.RuntimeUID = ""
	require.False(t, verifiedIsolation(binding, observed, rt))
}

func TestAppliedRuntimeModeRequiresMatchingGeneration(t *testing.T) {
	rt := resource.Runtime{
		Metadata: resource.Metadata{UID: "runtime-uid", Generation: 2},
		Spec:     resource.RuntimeSpec{Type: "codex", Config: runtime.Config{"launch": map[string]any{}}},
		Status:   resource.RuntimeStatus{State: "running", AppliedGeneration: 1},
	}
	observed := resource.Session{Status: resource.SessionStatus{RuntimeGeneration: 1}}
	binding := sessionpkg.SessionBinding{RuntimeUID: rt.Metadata.UID, RuntimeGeneration: 1}
	require.False(t, appliedLocalRuntime(binding, observed, rt))
	rt.Status.AppliedGeneration, observed.Status.RuntimeGeneration = 2, 2
	require.False(t, appliedLocalRuntime(binding, observed, rt))
	binding.RuntimeGeneration = 2
	require.True(t, appliedLocalRuntime(binding, observed, rt))
	rt.Spec.Config = runtime.Config{"connect": map[string]any{"url": "ws://127.0.0.1:9876"}}
	require.False(t, appliedLocalRuntime(binding, observed, rt))
}
