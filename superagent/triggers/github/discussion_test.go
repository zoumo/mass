package github

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGitHubDiscussionThreadUsesCanonicalObjectURL(t *testing.T) {
	const repo = "demo/project"
	number, thread, err := githubDiscussionThreadID("https://github.com/Demo/Project/pull/42#discussion_r123", repo, "review_comment", 123)
	require.NoError(t, err)
	require.Equal(t, 42, number)
	require.Equal(t, "https://github.com/demo/project/pull/42", thread)

	number, thread, err = githubDiscussionThreadID("https://github.com/Demo/Project/issues/42?notification_referrer_id=456#issuecomment-123", repo, "issue_comment", 123)
	require.NoError(t, err)
	require.Equal(t, 42, number)
	require.Equal(t, "https://github.com/demo/project/issues/42", thread)
}
