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
	t.Setenv(coreEndpointEnv, standalone)
	triggertest.Write(t, path, []byte("{}\n"))
	loaded, err := loadGitHubConfig(path, nil, "")
	require.NoError(t, err)
	require.Equal(t, 60, loaded.PollSeconds)
	require.Equal(t, standalone, loaded.CoreEndpoint)
	require.Equal(t, filepath.Join(dir, "trigger-state", "github.sqlite"), loaded.DatabasePath)
	repo, accepted := loaded.repository("any/repo")
	require.True(t, accepted)
	require.Equal(t, "any/repo", repo.Repository)

	const composed = "http://127.0.0.1:8081"
	const full = "pollIntervalSeconds: 120\nrepos:\n  - repo: Example/Demo\n    prompt: |-\n      第一行\n      第二行\n"
	loaded, err = loadGitHubConfig(path, strings.NewReader(full), composed)
	require.NoError(t, err)
	require.Equal(t, 120, loaded.PollSeconds)
	require.Equal(t, composed, loaded.CoreEndpoint)
	require.Equal(t, []githubRepository{{Repository: "example/demo", Prompt: "第一行\n第二行"}}, loaded.Repositories)
	_, accepted = loaded.repository("other/repo")
	require.False(t, accepted)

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
		_, err := loadGitHubConfig(path, strings.NewReader(config), composed)
		require.Error(t, err)
	}

	t.Setenv(coreTokenEnv, triggertest.Token)
	t.Setenv(githubTokenEnv, "")
	component, err := Load(path, nil, "")
	require.NoError(t, err)
	require.ErrorContains(t, component.Check(t.Context(), io.Discard), githubTokenEnv)
	t.Setenv(githubTokenEnv, triggertest.Token)
	require.ErrorContains(t, component.Check(t.Context(), io.Discard), "distinct from the Core token")
	if text := githubMessageText("source", "body", " \t\n"); strings.Contains(text, "repository-context") {
		t.Fatalf("a blank prompt produced a context section: %s", text)
	}
}
