package github

import (
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/triggers/internal/triggertest"
)

func TestGitHubConfigAndOptionalContext(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "github.yaml")
	const standalone = "http://127.0.0.1:8080"
	const auth = "auth: {tokenEnv: TEST_GITHUB_CREDENTIAL}\n"
	t.Setenv(coreEndpointEnv, standalone)
	triggertest.Write(t, path, []byte(auth))
	loaded, err := loadGitHubConfig(path, nil, "")
	require.NoError(t, err)
	require.Equal(t, 60, loaded.PollSeconds)
	require.Equal(t, standalone, loaded.CoreEndpoint)
	require.Equal(t, filepath.Join(dir, "trigger-state", "github.sqlite"), loaded.DatabasePath)
	repo, accepted := loaded.repository("any/repo")
	require.True(t, accepted)
	require.Equal(t, "any/repo", repo.Repository)
	require.False(t, repo.ReplyEnabled)

	const composed = "http://127.0.0.1:8081"
	const full = "pollIntervalSeconds: 120\nrepos:\n  - repo: Example/Demo\n    prompt: |-\n      第一行\n      第二行\n"
	loaded, err = loadGitHubConfig(path, strings.NewReader(auth+full), composed)
	require.NoError(t, err)
	require.Equal(t, 120, loaded.PollSeconds)
	require.Equal(t, composed, loaded.CoreEndpoint)
	require.Equal(t, []githubRepository{{Repository: "example/demo", Prompt: "第一行\n第二行"}}, loaded.Repositories)
	_, accepted = loaded.repository("other/repo")
	require.False(t, accepted)

	loaded, err = loadGitHubConfig(path, strings.NewReader(auth+"repos: [{repo: Example/Demo, replyEnabled: true}, {repo: example/other}]"), composed)
	require.NoError(t, err)
	require.Equal(t, []githubRepository{{Repository: "example/demo", ReplyEnabled: true}, {Repository: "example/other"}}, loaded.Repositories)

	for _, config := range []string{
		full + "  - repo: example/DEMO\n",
		"repos: [{repo: example/demo, prompt: " + strings.Repeat("界", 1366) + "}]\n",
		"pollIntervalSeconds: 0\n",
		"pollIntervalSeconds: 86401\n",
		"accountId: old-alias\n",
		"repositories: []\n",
		"repos: [{repository: example/demo}]\n",
		"githubEndpoint: http://127.0.0.1:1\n",
		"databasePath: /unused/path\n",
	} {
		_, err := loadGitHubConfig(path, strings.NewReader(auth+config), composed)
		require.Error(t, err)
	}

	t.Setenv(coreTokenEnv, triggertest.Token)
	t.Setenv("TEST_GITHUB_CREDENTIAL", "")
	component, err := Load(path, nil, "")
	require.NoError(t, err)
	require.ErrorContains(t, component.Check(t.Context(), io.Discard), "auth.tokenEnv")
	t.Setenv("TEST_GITHUB_CREDENTIAL", triggertest.Token)
	require.ErrorContains(t, component.Check(t.Context(), io.Discard), "distinct from the Core token")
	if text := githubMessageText("source", "body", " \t\n"); strings.Contains(text, "repository-context") {
		t.Fatalf("a blank prompt produced a context section: %s", text)
	}
}

func TestGitHubAuthRequiresExactlyOneSource(t *testing.T) {
	path := filepath.Join(t.TempDir(), "github.yaml")
	const endpoint = "http://127.0.0.1:8080"
	for _, tc := range []struct {
		config string
		want   string
	}{
		{"{}", "exactly one"},
		{"auth: {}", "exactly one"},
		{"auth: null", "exactly one"},
		{"auth: {tokenFile: token, tokenEnv: TOKEN}", "exactly one"},
		{"auth: {tokenFile: '', ghUser: octocat}", "exactly one"},
		{"auth: {ghUser: octocat, tokenEnv: TOKEN}", "exactly one"},
		{"auth: {tokenFile: '  '}", "auth.tokenFile"},
		{"auth: {ghUser: --other}", "auth.ghUser"},
		{"auth: {tokenEnv: TWO WORDS}", "auth.tokenEnv"},
		{"auth: {tokenEnv: SUPERAGENT_TRIGGER_TOKEN}", "auth.tokenEnv"},
		{"auth: {token: secret}", "invalid configuration YAML"},
	} {
		t.Run(tc.config, func(t *testing.T) {
			_, err := Load(path, strings.NewReader(tc.config), endpoint)
			require.ErrorContains(t, err, tc.want)
			require.NotContains(t, err.Error(), "secret")
		})
	}
}
