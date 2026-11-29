package github

import (
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/zoumo/mass/superagent/triggers/internal/triggertest"
)

func TestGitHubConfigAndOptionalContext(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "github.yaml")
	cfg := githubConfig{AccountID: "github-account", InstanceID: "github-instance", CoreEndpoint: "http://127.0.0.1:8080", TokenEnv: "CORE_TOKEN", GitHubTokenEnv: "GITHUB_TOKEN", DatabasePath: filepath.Join(dir, "github.sqlite")}
	write := func() {
		data, err := yaml.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		triggertest.Write(t, path, data)
	}
	cfg.Repositories = []githubRepository{{Repository: "Example/Demo", Prompt: "第一行\n第二行"}}
	write()
	loaded, err := loadGitHubConfig(path, nil, "")
	if err != nil || loaded.GitHubTokenEnv != "GITHUB_TOKEN" || loaded.PollSeconds != 60 || loaded.Repositories[0].Repository != "example/demo" || loaded.Repositories[0].Prompt != cfg.Repositories[0].Prompt {
		t.Fatalf("configuration lost defaults, normalization or multiline prompt: %+v %v", loaded, err)
	}
	cfg.Repositories = append(cfg.Repositories, githubRepository{Repository: "example/DEMO"})
	write()
	if _, err := loadGitHubConfig(path, nil, ""); err == nil {
		t.Fatal("accepted duplicate repository")
	}
	cfg.Repositories = cfg.Repositories[:1]
	cfg.Repositories[0].Prompt = strings.Repeat("界", 1366)
	write()
	if _, err := loadGitHubConfig(path, nil, ""); err == nil {
		t.Fatal("accepted a prompt exceeding its UTF-8 byte limit")
	}
	cfg.Repositories[0].Prompt = ""
	cfg.GitHubTokenEnv = cfg.TokenEnv
	write()
	if _, err := loadGitHubConfig(path, nil, ""); err == nil {
		t.Fatal("accepted shared Core and GitHub credential references")
	}
	cfg.GitHubTokenEnv = "TEST_GITHUB_TOKEN"
	write()
	t.Setenv("CORE_TOKEN", triggertest.Token)
	t.Setenv("TEST_GITHUB_TOKEN", "")
	component, err := Load(path, nil, "")
	require.NoError(t, err)
	require.ErrorContains(t, component.Check(t.Context(), io.Discard), "GitHub credential reference")
	cfg.Repositories = nil
	write()
	require.NoError(t, configCheck(path))
	data, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	triggertest.Write(t, path, append(data, []byte("githubEndpoint: http://127.0.0.1:1\n")...))
	if _, err := loadGitHubConfig(path, nil, ""); err == nil {
		t.Fatal("accepted an alternate GitHub endpoint in YAML")
	}
	cfg.DatabasePath = "relative.sqlite"
	write()
	if _, err := loadGitHubConfig(path, nil, ""); err == nil {
		t.Fatal("accepted a relative GitHub database path")
	}
	if text := githubMessageText("source", "body", " \t\n"); strings.Contains(text, "repository-context") {
		t.Fatalf("a blank prompt produced a context section: %s", text)
	}
}

func configCheck(path string) error {
	_, err := loadGitHubConfig(path, nil, "")
	return err
}
