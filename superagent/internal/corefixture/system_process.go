package corefixture

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/pkg/core"
)

func AssertResolvedQuote(t *testing.T, ticket core.Ticket, ref core.BlockerRef, answerID string) {
	t.Helper()
	require.Empty(t, ticket.Blockers)
	require.Len(t, ticket.ResolvedBlockers, 1)
	resolved := ticket.ResolvedBlockers[0]
	require.Equal(t, ref.TicketID, ticket.ID)
	require.Equal(t, ref.BlockerID, resolved.ID)
	require.NotNil(t, resolved.Resolution)
	require.Equal(t, answerID, resolved.Resolution.MessageID)
}
