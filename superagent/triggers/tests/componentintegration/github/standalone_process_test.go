package github_test

import (
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"syscall"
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
	missingToken.Env = append(missingToken.Env, githubFixtureEnvName+"=")
	output, err := missingToken.CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(output), "auth.tokenEnv")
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
	require.YAMLEq(t, "auth: {tokenEnv: "+githubFixtureEnvName+"}", string(data))
	triggertest.Write(t, path, []byte("unknownOption: true\n"))
	out, err := exec.CommandContext(t.Context(), githubTestBinary(t), "triggers", "github", "check", "--config", path).CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(out), "invalid configuration YAML on line")
}

func TestGitHubEmptyWALCrashRestart(t *testing.T) {
	t.Run("no additional writes", func(t *testing.T) { testEmptyWALRestart(t, false) })
	t.Run("sentinel", func(t *testing.T) { testEmptyWALRestart(t, true) })
}

func testEmptyWALRestart(t *testing.T, writeSentinel bool) {
	dir := t.TempDir()
	path := filepath.Join(dir, "trigger-state", "github.sqlite")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	var mode string
	require.NoError(t, db.QueryRowContext(t.Context(), "PRAGMA journal_mode=WAL").Scan(&mode))
	require.Equal(t, "wal", mode)
	require.NoError(t, db.Close())
	require.NoError(t, os.Chmod(path, 0o600))
	header, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, []byte{2, 2}, header[18:20])
	require.Zero(t, binary.BigEndian.Uint32(header[60:64]))
	require.Zero(t, binary.BigEndian.Uint32(header[68:72]))
	require.NoFileExists(t, path+"-wal")
	require.NoFileExists(t, path+"-shm")
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" {
			githubFixtureJSON(w, map[string]int{"id": 2})
			return
		}
		githubFixtureJSON(w, []any{})
	}))
	defer provider.Close()
	cfg := githubTestConfigFile(t, githubConfig{Dir: dir})
	env := githubFixtureEnv(provider.URL, "http://127.0.0.1:1")
	args := []string{"triggers", "github", "serve", "--config", cfg}
	check := func() {
		cmd := exec.CommandContext(t.Context(), githubTestBinary(t), "triggers", "github", "check", "--config", cfg)
		cmd.Env = append(os.Environ(), env...)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		require.Contains(t, string(out), "notifications_checked")
	}
	check()
	proc := triggertest.Start(t, githubTestBinary(t), args, env)
	endpoint := proc.Endpoint(t, "statusEndpoint")
	triggertest.Wait(t, "first poll persisted", func() bool { return readGitHubStatus(t, endpoint).Notifications.State == "ready" })
	if writeSentinel {
		sentinel, err := sql.Open("sqlite", path)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sentinel.Close()) })
		_, err = sentinel.ExecContext(t.Context(), "INSERT INTO github_repositories(account_id,name,accepted) VALUES ('2','demo/sentinel',73)")
		require.NoError(t, err)
		require.NoError(t, sentinel.Close())
	}
	require.NoError(t, proc.Kill())
	select {
	case err := <-proc.Done:
		proc.Done <- err
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit)
		require.Equal(t, syscall.SIGKILL, exit.Sys().(syscall.WaitStatus).Signal())
	case <-time.After(5 * time.Second):
		t.Fatal("trigger did not exit")
	}
	header, err = os.ReadFile(path)
	require.NoError(t, err)
	wal, err := os.Stat(path + "-wal")
	require.NoError(t, err)
	require.Positive(t, wal.Size())
	version := binary.BigEndian.Uint32(header[60:64])
	t.Logf("after kill main=%d version=%d wal=%d", len(header), version, wal.Size())
	require.EqualValues(t, 8, version)
	require.EqualValues(t, 0x47485452, binary.BigEndian.Uint32(header[68:72]))
	check()
	for range 2 {
		proc = triggertest.Start(t, githubTestBinary(t), args, env)
		status := readGitHubStatus(t, proc.Endpoint(t, "statusEndpoint"))
		require.Equal(t, "2", status.AccountID)
		if writeSentinel {
			require.EqualValues(t, 73, status.Repositories["demo/sentinel"].Accepted)
		}
		triggertest.Terminate(t, proc)
	}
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
	tokenPath := filepath.Join(dir, "github.token")
	triggertest.Write(t, tokenPath, []byte(githubFixtureToken+"\n"))
	path := githubTestConfigFile(t, githubConfig{Dir: dir, Auth: map[string]string{"tokenFile": "./github.token"}})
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

	triggertest.Write(t, tokenPath, []byte(rotated+"\n"))
	process = triggertest.Start(t, githubTestBinary(t), serve, env)
	endpoint = process.Endpoint(t, "statusEndpoint")
	require.Equal(t, githubFixtureAccount, readGitHubStatus(t, endpoint).AccountID)
	triggertest.Terminate(t, process)

	triggertest.Write(t, tokenPath, []byte(different+"\n"))
	for _, account := range []string{"100", githubFixtureAccount} {
		if account == githubFixtureAccount {
			triggertest.Write(t, tokenPath, []byte(rotated+"\n"))
		}
		check := exec.CommandContext(t.Context(), githubTestBinary(t), "triggers", "github", "check", "--config", path)
		check.Env = append(os.Environ(), env...)
		output, err := check.CombinedOutput()
		require.NoError(t, err)
		require.Contains(t, string(output), "notifications_checked")
		process = triggertest.Start(t, githubTestBinary(t), serve, env)
		require.Equal(t, account, readGitHubStatus(t, process.Endpoint(t, "statusEndpoint")).AccountID)
		triggertest.Terminate(t, process)
	}
	require.NoError(t, os.Chmod(tokenPath, 0o644))
	cmd := exec.CommandContext(t.Context(), githubTestBinary(t), "triggers", "github", "check", "--config", path)
	cmd.Env = append(os.Environ(), env...)
	output, err := cmd.CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(output), "auth.tokenFile must be a readable private regular file")
	require.NotContains(t, string(output), different)
}

func TestGitHubStandaloneResolvesGHUserOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	gh := `#!/bin/sh
[ "$*" = "auth token --hostname github.com --user fixture-account" ] || exit 2
[ -z "$GH_TOKEN$GITHUB_TOKEN$GH_ENTERPRISE_TOKEN$GITHUB_ENTERPRISE_TOKEN$SUPERAGENT_TRIGGER_TOKEN" ] || exit 3
[ "$GH_PROMPT_DISABLED" = 1 ] || exit 4
printf 'gh\n' >> "$TEST_GH_CALLS"
printf '%s\n' '` + githubFixtureToken + `'
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0o700))
	logPath := filepath.Join(dir, "gh-calls")
	path := githubTestConfigFile(t, githubConfig{
		Dir: dir, PollSeconds: 1, Auth: map[string]string{"ghUser": "fixture-account"},
	})
	var polls atomic.Int32
	provider := httptest.NewServer(githubFixtureHandler(t, func(w http.ResponseWriter, _ *http.Request) {
		polls.Add(1)
		githubFixtureJSON(w, []any{})
	}, nil))
	t.Cleanup(provider.Close)
	env := append(githubFixtureEnv(provider.URL, "http://127.0.0.1:1"),
		"PATH="+dir, "TEST_GH_CALLS="+logPath, "GH_TOKEN=ignored", "GITHUB_TOKEN=ignored",
		"GH_ENTERPRISE_TOKEN=ignored", "GITHUB_ENTERPRISE_TOKEN=ignored")
	process := triggertest.Start(t, githubTestBinary(t), []string{"triggers", "github", "serve", "--config", path}, env)
	process.Endpoint(t, "statusEndpoint")
	triggertest.Wait(t, "GitHub polls at least twice", func() bool { return polls.Load() >= 2 })
	triggertest.Terminate(t, process)
	calls, err := os.ReadFile(logPath)
	require.NoError(t, err)
	require.Equal(t, "gh\n", string(calls))

	gh = "#!/bin/sh\nprintf '%s\\n' '" + githubFixtureToken + "' >&2\nexit 1\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0o700))
	cmd := exec.CommandContext(t.Context(), githubTestBinary(t), "triggers", "github", "check", "--config", path)
	cmd.Env = append(os.Environ(), env...)
	output, err := cmd.CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(output), "auth.ghUser could not obtain a token from gh")
	require.NotContains(t, string(output), githubFixtureToken)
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
	cmd.Env = append(os.Environ(), githubFixtureEnv(proxy.URL, "http://127.0.0.1:1")...)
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
