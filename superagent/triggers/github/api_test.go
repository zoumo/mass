package github

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGitHubDatabaseIDUsesDecimalJSONString(t *testing.T) {
	const databaseID = 9007199254740993
	wire, err := json.Marshal(githubDatabaseID(databaseID))
	require.NoError(t, err)
	require.Equal(t, `"9007199254740993"`, string(wire))

	var decoded githubDatabaseID
	require.NoError(t, json.Unmarshal(wire, &decoded))
	require.Equal(t, githubDatabaseID(databaseID), decoded)
}
