package github_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/zoumo/mass/superagent/triggers/internal/triggertest"
)

func TestGitHubCheckProbesNotifications(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := githubConfig{
		AccountID: "account", InstanceID: "fixture-instance", CoreEndpoint: "http://127.0.0.1:1",
		DatabasePath: filepath.Join(dir, "github.sqlite"), TokenEnv: "TEST_CORE_TOKEN", GitHubTokenEnv: "TEST_GITHUB_TOKEN",
	}
	path := githubTestConfigFile(t, cfg)
	missingToken := exec.CommandContext(t.Context(), githubTestBinary(t), "triggers", "github", "check", "--config", path)
	missingToken.Env = append(os.Environ(), "TEST_CORE_TOKEN="+triggertest.Token, "TEST_GITHUB_TOKEN=")
	output, err := missingToken.CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(output), "GitHub credential reference")
	for _, code := range []int{http.StatusOK, http.StatusForbidden} {
		provider := httptest.NewServer(githubFixtureHandler(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("per_page") != "1" {
				t.Error("check must make a minimal read")
			}
			w.WriteHeader(code)
			githubFixtureJSON(w, []any{})
		}, nil))
		cmd := exec.CommandContext(t.Context(), githubTestBinary(t), "triggers", "github", "check", "--config", path)
		cmd.Env = append(os.Environ(), githubFixtureEnv(provider.URL)...)
		out, err := cmd.CombinedOutput()
		provider.Close()
		if code == http.StatusOK {
			require.NoError(t, err, string(out))
			require.Contains(t, string(out), "notifications_checked")
		} else {
			require.Error(t, err)
			require.Contains(t, string(out), "cannot read GitHub Notifications")
			require.Contains(t, string(out), "github_http_403")
		}
	}
	_, err = os.Stat(cfg.DatabasePath)
	require.ErrorIs(t, err, os.ErrNotExist)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	triggertest.Write(t, path, append(data, []byte("unknownOption: true\n")...))
	out, err := exec.CommandContext(t.Context(), githubTestBinary(t), "triggers", "github", "check", "--config", path).CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(out), "invalid configuration YAML on line")
}

// The local proxy refuses the HTTPS tunnel before the client can send a token.
func TestGitHubStandaloneServeAndStatus(t *testing.T) {
	t.Parallel()
	requests := make(chan string, 4)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case requests <- r.Method + " " + r.Host:
		default:
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer proxy.Close()
	dir := t.TempDir()
	path := filepath.Join(dir, "github.yaml")
	config, err := yaml.Marshal(githubConfig{
		AccountID: "account", InstanceID: "fixture-instance", CoreEndpoint: "http://127.0.0.1:1",
		DatabasePath: filepath.Join(dir, "github.sqlite"), TokenEnv: "TEST_CORE_TOKEN", GitHubTokenEnv: "TEST_GITHUB_TOKEN",
		Repositories: []githubRepository{{Repository: "demo/project"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	triggertest.Write(t, path, config)
	process := triggertest.Start(t, triggerBinary, []string{"triggers", "github", "serve", "--config", path}, []string{
		"TEST_CORE_TOKEN=" + triggertest.Token, "TEST_GITHUB_TOKEN=" + githubFixtureToken,
		"HTTPS_PROXY=" + proxy.URL, "NO_PROXY=",
	})
	endpoint := process.Endpoint(t, "statusEndpoint")
	select {
	case target := <-requests:
		if target != "CONNECT api.github.com:443" {
			t.Fatalf("unexpected GitHub endpoint %q", target)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("no GitHub request reached the local proxy: %s", process.Text())
	}
	triggertest.Wait(t, "GitHub CLI status shows the repository in retry backoff", func() bool {
		cmd := exec.CommandContext(t.Context(), triggerBinary, "triggers", "github", "status", "--endpoint", endpoint)
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("GitHub status failed: %s %v", output, err)
		}
		var status githubStatus
		if err := json.Unmarshal(output, &status); err != nil {
			t.Fatalf("GitHub status was not JSON: %s %v", output, err)
		}
		return status.Source == "github" && status.InstanceID == "fixture-instance" &&
			status.Notifications.State == "stale"
	})
	triggertest.Terminate(t, process)
}
