package session

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func TestBindingMatchesPreservesIdentityAndIgnoresConfirmedLiveValues(t *testing.T) {
	binding := SessionBinding{Namespace: "ns", Name: "session", SessionID: "sid", SessionUID: "uid"}
	spec := resource.SessionSpec{RuntimeRef: "claude", Config: &runtime.InitialSessionConfig{Model: "model-a", Effort: "high"}}
	observed := resource.Session{Metadata: resource.Metadata{Namespace: "ns", Name: "session", UID: "uid"}, Status: resource.SessionStatus{SessionID: "sid"}, Spec: resource.SessionSpec{RuntimeRef: "claude", Config: &runtime.InitialSessionConfig{Model: "model-b", Effort: "low"}}}

	require.True(t, BindingMatches(binding, spec, observed))
	observed.Metadata.Name = "other"
	require.False(t, BindingMatches(binding, spec, observed))
}

func TestAwaitingArchivedInput(t *testing.T) {
	require.True(t, (SessionBinding{State: "pending", LastError: "session_archived"}).AwaitingArchivedInput())
	require.False(t, (SessionBinding{State: "pending", LastError: "session_archived", HandoffPending: true}).AwaitingArchivedInput())
}
