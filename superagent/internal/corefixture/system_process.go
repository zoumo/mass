package corefixture

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/pkg/core"
)

func AssertResolvedQuote(t *testing.T, issue core.Issue, ref core.BlockerRef, answerID string) {
	t.Helper()
	require.Empty(t, issue.Blockers)
	require.Len(t, issue.ResolvedBlockers, 1)
	resolved := issue.ResolvedBlockers[0]
	require.Equal(t, ref.IssueID, issue.ID)
	require.Equal(t, ref.BlockerID, resolved.ID)
	require.NotNil(t, resolved.Resolution)
	require.Equal(t, answerID, resolved.Resolution.MessageID)
}
