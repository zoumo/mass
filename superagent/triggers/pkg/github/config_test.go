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
	require.False(t, repo.repliesEnabled())

	const composed = "http://127.0.0.1:8081"
	const full = "pollIntervalSeconds: 120\nrepos:\n  - repo: Example/Demo\n    prompt: |-\n      第一行\n      第二行\n"
	loaded, err = loadGitHubConfig(path, strings.NewReader(auth+full), composed)
	require.NoError(t, err)
	require.Equal(t, 120, loaded.PollSeconds)
	require.Equal(t, composed, loaded.CoreEndpoint)
	require.Equal(t, []githubRepository{{Repository: "example/demo", Prompt: "第一行\n第二行", ReplyEnabled: new(true)}}, loaded.Repositories)
	_, accepted = loaded.repository("other/repo")
	require.False(t, accepted)

	state := filepath.Join(dir, "alternate", "github.sqlite")
	stateField := "stateFile: " + state + "\n"
	loaded, err = loadGitHubConfig(path, strings.NewReader(auth+stateField), composed)
	require.NoError(t, err)
	require.Equal(t, state, loaded.DatabasePath)
	triggertest.Write(t, path, []byte(auth+stateField))
	_, err = loadGitHubConfig(path, nil, "")
	require.Error(t, err, "standalone must not accept Compose-only stateFile")
	triggertest.Write(t, path, []byte(auth))

	for _, config := range []string{
		full + "  - repo: example/DEMO\n",
		"repos: [{repo: example/demo, prompt: " + strings.Repeat("界", 1366) + "}]\n",
		"pollIntervalSeconds: 0\n",
		"pollIntervalSeconds: 86401\n",
		"accountId: old-alias\n",
		"repositories: []\n",
		"repos: [{repository: example/demo}]\n",
		"routingPolicy: router\n",
		"repos: [{repo: example/demo, routingPolicy: router}]\n",
		"githubEndpoint: http://127.0.0.1:1\n",
		"databasePath: /unused/path\n",
		"stateFile: ./relative.sqlite\n",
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

func TestGitHubReplyConfiguration(t *testing.T) {
	const auth = "auth: {tokenEnv: TEST_GITHUB_CREDENTIAL}\n"
	const endpoint = "http://127.0.0.1:8080"
	t.Setenv(coreEndpointEnv, endpoint)

	for _, mode := range []string{"standalone", "compose"} {
		t.Run(mode, func(t *testing.T) {
			for _, tc := range []struct {
				name, repos                string
				replies, unlisted, invalid bool
			}{
				{name: "omitted switch", repos: "repos: [{repo: Example/Demo}]", replies: true},
				{name: "explicit true", repos: "repos: [{repo: Example/Demo, replyEnabled: true}]", replies: true},
				{name: "explicit false", repos: "repos: [{repo: Example/Demo, replyEnabled: false}]"},
				{name: "empty repos", repos: "repos: []", unlisted: true},
				{name: "omitted repos", unlisted: true},
				{name: "unknown repository field", repos: "repos: [{repo: Example/Demo, replyEnable: false}]", invalid: true},
				{name: "invalid switch", repos: "repos: [{repo: Example/Demo, replyEnabled: invalid}]", invalid: true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					path := filepath.Join(t.TempDir(), "config.yaml")
					var section io.Reader
					if mode == "standalone" {
						triggertest.Write(t, path, []byte(auth+tc.repos))
					} else {
						section = strings.NewReader(auth + tc.repos)
					}
					config, err := loadGitHubConfig(path, section, endpoint)
					if tc.invalid {
						require.ErrorContains(t, err, "invalid configuration YAML")
						return
					}
					require.NoError(t, err)
					repo, accepted := config.repository("example/demo")
					require.True(t, accepted)
					require.Equal(t, tc.replies, repo.repliesEnabled())
					other, accepted := config.repository("example/other")
					require.Equal(t, tc.unlisted, accepted)
					require.False(t, other.repliesEnabled())
				})
			}
		})
	}
}

func TestGitHubLabelFilterConfiguration(t *testing.T) {
	const auth = "auth: {tokenEnv: TEST_GITHUB_CREDENTIAL}\n"
	const endpoint = "http://127.0.0.1:8080"
	t.Setenv(coreEndpointEnv, endpoint)

	for _, mode := range []string{"standalone", "compose"} {
		t.Run(mode, func(t *testing.T) {
			for _, tc := range []struct {
				name, field string
				enabled     bool
				invalid     bool
			}{
				{name: "omitted", field: ""},
				{name: "explicit false", field: "labelFilterEnabled: false\n"},
				{name: "explicit true", field: "labelFilterEnabled: true\n", enabled: true},
				{name: "explicit upper true", field: "labelFilterEnabled: TRUE\n", enabled: true},
				{name: "quoted string", field: "labelFilterEnabled: \"true\"\n", invalid: true},
				{name: "null", field: "labelFilterEnabled: null\n", invalid: true},
				{name: "quoted yes", field: "labelFilterEnabled: \"yes\"\n", invalid: true},
				{name: "quoted off", field: "labelFilterEnabled: \"off\"\n", invalid: true},
				{name: "unquoted yes", field: "labelFilterEnabled: yes\n", invalid: true},
				{name: "unquoted off", field: "labelFilterEnabled: off\n", invalid: true},
				{name: "number", field: "labelFilterEnabled: 1\n", invalid: true},
				{name: "sequence", field: "labelFilterEnabled: [true]\n", invalid: true},
				{name: "merged true", field: "<<:\n  labelFilterEnabled: true\n", enabled: true},
				{name: "merged quoted yes", field: "<<:\n  labelFilterEnabled: \"yes\"\n", invalid: true},
				{name: "merged unquoted off", field: "<<:\n  labelFilterEnabled: off\n", invalid: true},
				{name: "merged null", field: "<<:\n  labelFilterEnabled: null\n", invalid: true},
				{name: "direct true overrides merged invalid", field: "<<:\n  labelFilterEnabled: \"yes\"\nlabelFilterEnabled: true\n", enabled: true},
				{name: "direct invalid overrides merged true", field: "<<:\n  labelFilterEnabled: true\nlabelFilterEnabled: \"off\"\n", invalid: true},
				{name: "earlier merged bool shadows invalid", field: "<<:\n  - labelFilterEnabled: true\n  - labelFilterEnabled: \"yes\"\n", enabled: true},
				{name: "alias true", field: "<<: &flags\n  labelFilterEnabled: &enabled true\nlabelFilterEnabled: *enabled\n", enabled: true},
				{name: "alias quoted yes", field: "<<: &flags\n  labelFilterEnabled: &enabled \"yes\"\nlabelFilterEnabled: *enabled\n", invalid: true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					path := filepath.Join(t.TempDir(), "config.yaml")
					var section io.Reader
					if mode == "standalone" {
						triggertest.Write(t, path, []byte(auth+tc.field))
					} else {
						section = strings.NewReader(auth + tc.field)
					}
					config, err := loadGitHubConfig(path, section, endpoint)
					if tc.invalid {
						require.ErrorContains(t, err, "invalid configuration YAML")
						return
					}
					require.NoError(t, err)
					require.Equal(t, tc.enabled, config.LabelFilterEnabled)
				})
			}
		})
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
