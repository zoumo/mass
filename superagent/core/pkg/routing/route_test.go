package routing

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg/model"
)

func TestValidateRouteRequiresExplicitMessagesAndRequestEvents(t *testing.T) {
	t.Parallel()

	request := RouteRequest{OperationID: "op-1", Reason: "route"}
	err := validateRoute(request, "route")

	require.Equal(t, "invalid_argument", err.(*model.Error).Code)
}

func TestValidateRouteRequiresCompleteTargetCoverage(t *testing.T) {
	t.Parallel()

	request := RouteRequest{
		OperationID:     "op-1",
		MessageIDs:      []string{"message-1", "message-2"},
		RequestEventIDs: map[string]string{"message-1": "event-1", "message-2": "event-2"},
		Reason:          "route",
		Targets:         []RouteTarget{{IssueID: "issue-1", MessageIDs: []string{"message-1"}}},
	}
	err := validateRoute(request, "route")

	require.Equal(t, "invalid_argument", err.(*model.Error).Code)
}

func TestValidateRouteAcceptsIssueAndCreateTargets(t *testing.T) {
	t.Parallel()

	request := RouteRequest{
		OperationID:     "op-1",
		MessageIDs:      []string{"message-1", "message-2"},
		RequestEventIDs: map[string]string{"message-1": "event-1", "message-2": "event-2"},
		Reason:          "route",
		Targets: []RouteTarget{
			{IssueID: "issue-1", MessageIDs: []string{"message-1"}},
			{Create: &NewIssue{Title: "New issue", Workspace: "/workspace"}, MessageIDs: []string{"message-2"}},
		},
	}

	require.NoError(t, validateRoute(request, "route"))
}

func TestValidateRouteIgnoreRejectsTargets(t *testing.T) {
	t.Parallel()

	request := RouteRequest{
		OperationID:     "op-1",
		MessageIDs:      []string{"message-1"},
		RequestEventIDs: map[string]string{"message-1": "event-1"},
		Reason:          "ignore",
		Targets:         []RouteTarget{{IssueID: "issue-1", MessageIDs: []string{"message-1"}}},
	}
	err := validateRoute(request, "ignore")

	require.Equal(t, "invalid_argument", err.(*model.Error).Code)
}
