package session

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func TestBindingMatchesPreservesIdentityAndIgnoresConfirmedLiveValues(t *testing.T) {
	binding := SessionBinding{Namespace: "ns", Name: "session", SessionID: "sid", SessionUID: "ns/session"}
	spec := resource.SessionSpec{RuntimeRef: "claude", Config: &runtime.InitialSessionConfig{Model: "model-a", Effort: "high"}}
	binding.RuntimeRef, binding.IdentityDigest = spec.RuntimeRef, SpecDigest(spec, true)
	observed := resource.Session{Metadata: resource.Metadata{Namespace: "ns", Name: "session", UID: "uid"}, Status: resource.SessionStatus{NativeID: "sid"}, Spec: resource.SessionSpec{RuntimeRef: "claude", Config: &runtime.InitialSessionConfig{Model: "model-b", Effort: "low"}}}

	require.True(t, BindingMatches(binding, observed))
	observed.Metadata.Name = "other"
	require.False(t, BindingMatches(binding, observed))
}

func TestAwaitingArchivedInput(t *testing.T) {
	require.True(t, (SessionBinding{State: "pending", LastError: "session_archived"}).AwaitingArchivedInput())
	require.False(t, (SessionBinding{State: "pending", LastError: "session_archived", HandoffPending: true}).AwaitingArchivedInput())
}

func TestBindingMatchesUnconfirmedCreate(t *testing.T) {
	spec := resource.SessionSpec{RuntimeRef: "claude", Config: &runtime.InitialSessionConfig{Model: "model-a"}}
	binding := SessionBinding{
		ID: "binding", Generation: 2, Namespace: "ns", Name: "session", RuntimeRef: spec.RuntimeRef,
		PreparationStarted: true, CreationDigest: SpecDigest(spec, false), IdentityDigest: SpecDigest(spec, true),
	}
	observed := resource.Session{
		Metadata: resource.Metadata{Namespace: "ns", Name: "session", UID: "uid", Annotations: BindingAnnotations(binding)},
		Spec:     spec,
		Status:   resource.SessionStatus{NativeID: "sid"},
	}
	observed.Spec.Archived = true
	observed.Spec.MCPServers = &[]runtime.MCPServer{}
	require.True(t, BindingMatches(binding, observed))
	other := binding
	other.Generation++
	require.False(t, BindingMatches(other, observed))
	other = binding
	other.PreparationStarted = false
	require.False(t, BindingMatches(other, observed))
	other = binding
	other.CreationDigest = "v2:" + binding.CreationDigest
	require.False(t, BindingMatches(other, observed))
	other = binding
	other.IdentityDigest = "v2:" + binding.IdentityDigest
	require.False(t, BindingMatches(other, observed))
	observed.Spec.Config = &runtime.InitialSessionConfig{Model: "model-b"}
	require.False(t, BindingMatches(binding, observed))
}
