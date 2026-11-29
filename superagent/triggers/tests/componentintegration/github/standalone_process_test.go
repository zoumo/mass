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

	"github.com/zoumo/mass/superagent/triggers/internal/triggertest"
)

func TestGitHubCheckProbesNotifications(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const coreEndpoint = "http://127.0.0.1:1"
	path := githubTestConfigFile(t, githubConfig{Dir: dir})
	missingToken := exec.CommandContext(t.Context(), githubTestBinary(t), "triggers", "github", "check", "--config", path)
	missingToken.Env = append(os.Environ(), githubFixtureEnv("", coreEndpoint)...)
	missingToken.Env = append(missingToken.Env, "SUPERAGENT_GITHUB_TOKEN=")
	output, err := missingToken.CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(output), "SUPERAGENT_GITHUB_TOKEN")
	for _, code := range []int{http.StatusOK, http.StatusForbidden} {
		provider := httptest.NewServer(githubFixtureHandler(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("per_page") != "1" {
				t.Error("check must make a minimal read")
			}
			w.WriteHeader(code)
			githubFixtureJSON(w, []any{})
		}, nil))
		cmd := exec.CommandContext(t.Context(), githubTestBinary(t), "triggers", "github", "check", "--config", path)
		cmd.Env = append(os.Environ(), githubFixtureEnv(provider.URL, coreEndpoint)...)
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
	_, err = os.Stat(filepath.Join(dir, "trigger-state", "github.sqlite"))
	require.ErrorIs(t, err, os.ErrNotExist)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.YAMLEq(t, "{}", string(data))
	triggertest.Write(t, path, []byte("unknownOption: true\n"))
	out, err := exec.CommandContext(t.Context(), githubTestBinary(t), "triggers", "github", "check", "--config", path).CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(out), "invalid configuration YAML on line")
}

func TestGitHubStandaloneServeAndStatus(t *testing.T) {
	t.Parallel()
	const coreEndpoint = "http://127.0.0.1:1"
	const rotated = "fixture-rotated-github-token"
	const different = "fixture-different-github-token"
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := json.Number(githubFixtureAccount)
		switch r.Header.Get("Authorization") {
		case "Bearer " + githubFixtureToken, "Bearer " + rotated:
		case "Bearer " + different:
			id = "100"
		default:
			t.Error("GitHub fixture received an unexpected token")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/user":
			githubFixtureJSON(w, map[string]any{"id": id})
		case "/notifications":
			githubFixtureJSON(w, []any{})
		default:
			t.Errorf("unexpected GitHub request %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer provider.Close()
	dir := t.TempDir()
	path := githubTestConfigFile(t, githubConfig{Dir: dir})
	env := githubFixtureEnv(provider.URL, coreEndpoint)
	serve := []string{"triggers", "github", "serve", "--config", path}
	process := triggertest.Start(t, githubTestBinary(t), serve, env)
	endpoint := process.Endpoint(t, "statusEndpoint")
	require.Regexp(t, `^http://127\.0\.0\.1:[1-9][0-9]*$`, endpoint)
	triggertest.Wait(t, "GitHub polls Notifications at the default interval", func() bool {
		status := readGitHubStatus(t, endpoint)
		interval := status.Notifications.NextAttemptAt.Sub(status.Notifications.LastSuccessAt)
		return status.Source == "github" && status.AccountID == githubFixtureAccount &&
			status.Notifications.State == "ready" && interval >= time.Minute && interval < 61*time.Second
	})
	require.FileExists(t, filepath.Join(dir, "trigger-state", "github.sqlite"))
	triggertest.Terminate(t, process)

	process = triggertest.Start(t, githubTestBinary(t), serve, append(env, "SUPERAGENT_GITHUB_TOKEN="+rotated))
	endpoint = process.Endpoint(t, "statusEndpoint")
	require.Equal(t, githubFixtureAccount, readGitHubStatus(t, endpoint).AccountID)
	triggertest.Terminate(t, process)

	for _, action := range []string{"check", "serve"} {
		cmd := exec.CommandContext(t.Context(), githubTestBinary(t), "triggers", "github", action, "--config", path)
		cmd.Env = append(os.Environ(), append(env, "SUPERAGENT_GITHUB_TOKEN="+different)...)
		output, err := cmd.CombinedOutput()
		require.Error(t, err)
		require.Contains(t, string(output), "different source or account")
		require.NotContains(t, string(output), different)
	}
}

// The local proxy refuses the HTTPS tunnel before the client can send a token.
func TestGitHubProductionEndpointFailsClosed(t *testing.T) {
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
	path := githubTestConfigFile(t, githubConfig{Dir: t.TempDir()})
	cmd := exec.CommandContext(t.Context(), triggerBinary, "triggers", "github", "serve", "--config", path)
	cmd.Env = append(os.Environ(), githubFixtureEnv("", "http://127.0.0.1:1")...)
	cmd.Env = append(cmd.Env, "HTTPS_PROXY="+proxy.URL, "NO_PROXY=")
	output, err := cmd.CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(output), "cannot identify GitHub account: github_user_request_failed")
	require.NotContains(t, string(output), githubFixtureToken)
	select {
	case target := <-requests:
		require.Equal(t, "CONNECT api.github.com:443", target)
	default:
		t.Fatal("no GitHub request reached the local proxy")
	}
}
