package coreclient

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestMatchesIdentity(t *testing.T) {
	client, err := New("http://localhost", time.Second, strings.Repeat("x", 32), "github", "1")
	require.NoError(t, err)
	require.True(t, client.MatchesIdentity("github", "1"))
	require.False(t, client.MatchesIdentity("github", "2"))
	require.False(t, client.MatchesIdentity("other", "1"))
	require.False(t, (&Client{source: "github"}).MatchesIdentity("github", ""))
	require.False(t, (&Client{account: "1"}).MatchesIdentity("", "1"))
	require.False(t, (*Client)(nil).MatchesIdentity("github", "1"))
}
