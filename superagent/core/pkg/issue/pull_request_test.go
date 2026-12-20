package issue

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPullRequestURLIdentity(t *testing.T) {
	for raw, expected := range map[string]string{
		"http://GitHub.com:80/Org/Repo/pull/0007/?view=all#review":        "https://github.com/org/repo/pull/7",
		"https://antcode.example/org/repo/pull_requests/7?view=all#files": "https://antcode.example/org/repo/pull_requests/7",
		"https://review.example/R%2Fx?pr=7#version":                       "https://review.example/R%2Fx?pr=7#version",
	} {
		got, err := CanonicalPullRequestURL(raw)
		require.NoError(t, err, raw)
		require.Equal(t, expected, got)
	}
	for _, raw := range []string{
		"https://github.com/org/repo/pull/0", "https://github.com/org/repo/issues/7",
		"ftp://host/pull/7", "https://host/pull/7?query=%", "https://host/a b",
	} {
		_, err := CanonicalPullRequestURL(raw)
		require.Error(t, err, raw)
	}
}
