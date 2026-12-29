package supervisor_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
	"github.com/zoumo/mass/superagent/supervisor"
)

func TestSupervisorGitHubGHUserBindsCredentialToGeneration(t *testing.T) {
	fixture := newSupervisorFixture(t)
	fixture.binary = os.Getenv("SUPERAGENT_CORE_CLOCK")
	require.FileExists(t, fixture.binary, "provide the revision-matched instrumented Superagent")
	alphaToken, bravoToken := strings.Repeat("a", 40), strings.Repeat("b", 40)
	var alphaPolls, bravoPolls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		var account string
		var polls *atomic.Int32
		switch request.Header.Get("Authorization") {
		case "Bearer " + alphaToken:
			account, polls = `{"id":99,"login":"Alpha"}`, &alphaPolls
		case "Bearer " + bravoToken:
			account, polls = `{"id":100,"login":"bravo"}`, &bravoPolls
		default:
			t.Error("unexpected credential reached the provider")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch request.Method + " " + request.URL.Path {
		case "GET /user":
			_, _ = io.WriteString(w, account)
		case "GET /notifications":
			polls.Add(1)
			_, _ = io.WriteString(w, `[]`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(provider.Close)
	fixture.childEnv = githubGHUserFixtureEnv(provider)
	gh := filepath.Join(fixture.dir, "gh")
	require.NoError(t, os.WriteFile(gh, []byte(fmt.Sprintf(`#!/bin/sh
[ "$#" = 6 ] && [ "$1 $2 $3 $4 $5" = 'auth token --hostname github.com --user' ] || exit 2
[ "$GH_PROMPT_DISABLED" = 1 ] || exit 3
[ -z "$GH_TOKEN$GITHUB_TOKEN$GH_ENTERPRISE_TOKEN$GITHUB_ENTERPRISE_TOKEN$SUPERAGENT_TRIGGER_TOKEN" ] || exit 4
printf '%%s\n' "$6" >> "$HOME/gh-calls"
case "$6" in
  alpha) printf '%%s\n' '%s';;
  bravo) printf '%%s\n' '%s';;
  *) exit 1;;
esac
`, alphaToken, bravoToken)), 0o700))
	seed := filepath.Join(fixture.dir, "github.yaml")
	corefixture.WriteFile(t, seed, "auth: {ghUser: alpha}\npollIntervalSeconds: 1\n")
	process, endpoint := fixture.start(t, "127.0.0.1:0", 15*time.Second, "--trigger", "github:github:"+seed)
	core := fixture.await(t, endpoint, "ready", "").Core
	const triggerPath = supervisor.APIPrefix + "/components/triggers/github"
	observe := func(accountID string) {
		t.Helper()
		require.Eventually(t, func() bool {
			var status supervisor.TriggerStatus
			var observation struct{ AccountID string }
			code, body, err := supervisorTriggerRequest(t.Context(), fixture, endpoint, http.MethodGet, triggerPath+"/status", nil)
			return err == nil && code == http.StatusOK && json.Unmarshal(body, &status) == nil &&
				json.Unmarshal(status.Observation, &observation) == nil && observation.AccountID == accountID
		}, 5*time.Second, 30*time.Millisecond, "Trigger never reported account %s", accountID)
	}
	alpha := awaitSupervisorTrigger(t, fixture, endpoint, "github", "ready", "")
	protectManagedFixture(t, process, alpha.PID, alpha.PID)
	observe("99")
	require.Eventually(t, func() bool { return alphaPolls.Load() >= 2 }, 8*time.Second, 30*time.Millisecond)
	calls := filepath.Join(fixture.dir, "gh-calls")
	require.Equal(t, "alpha\n", readFixtureFile(t, calls))
	revision := readSupervisorTriggerConfig(t, fixture, endpoint, "github").SavedRevision
	for _, invalidAuth := range []string{
		"tokenFile: ./github.token, ghUser: alpha", "tokenEnv: GH_TOKEN", "ghUser: --default",
	} {
		status, _ := supervisorConfigRequest(t, fixture, endpoint, http.MethodPut, triggerPath+"/config", supervisorTestToken, "",
			corehttp.ConfigUpdate{ExpectedRevision: &revision, ConfigYAML: "auth: {" + invalidAuth + "}\n"})
		require.Equal(t, http.StatusBadRequest, status)
	}
	status, body := supervisorConfigRequest(t, fixture, endpoint, http.MethodPut, triggerPath+"/config", supervisorTestToken, "",
		corehttp.ConfigUpdate{ExpectedRevision: &revision, ConfigYAML: "auth: {ghUser: bravo}\npollIntervalSeconds: 1\n"})
	require.Equal(t, http.StatusOK, status)
	var saved corehttp.ConfigView
	require.NoError(t, json.Unmarshal(body, &saved))
	require.Equal(t, revision+1, saved.SavedRevision)
	require.Equal(t, revision, saved.AppliedRevision)
	beforeSave := alphaPolls.Load()
	require.Eventually(t, func() bool { return alphaPolls.Load() > beforeSave }, 5*time.Second, 30*time.Millisecond)
	observe("99")
	require.Equal(t, "alpha\n", readFixtureFile(t, calls))
	require.Zero(t, bravoPolls.Load())
	status, _ = supervisorConfigRequest(t, fixture, endpoint, http.MethodPost, triggerPath+"/config/apply", supervisorTestToken, "switch-github-account",
		corehttp.ConfigApply{ExpectedRevision: &saved.SavedRevision})
	require.Equal(t, http.StatusAccepted, status)
	bravo := awaitSupervisorTrigger(t, fixture, endpoint, "github", "ready", alpha.Generation)
	protectManagedFixture(t, process, bravo.PID, bravo.PID)
	awaitManagedExit(t, alpha.PID)
	observe("100")
	alphaAtSwitch := alphaPolls.Load()
	require.Eventually(t, func() bool { return bravoPolls.Load() >= 2 }, 8*time.Second, 30*time.Millisecond)
	require.Equal(t, alphaAtSwitch, alphaPolls.Load())
	require.Equal(t, "alpha\nbravo\n", readFixtureFile(t, calls))
	applied := readSupervisorTriggerConfig(t, fixture, endpoint, "github")
	require.Equal(t, saved.SavedRevision, applied.AppliedRevision)
	require.Contains(t, applied.ConfigYAML, "ghUser: bravo")
	require.Equal(t, core, fixture.await(t, endpoint, "ready", "").Core)
	stopSupervisorFixture(t, process, endpoint)
	awaitManagedExit(t, bravo.PID)
	requireCoreReaped(t, core)
	logs := readFixtureFile(t, process.logs)
	for _, credential := range []string{alphaToken, bravoToken} {
		require.False(t, strings.Contains(logs, credential) || strings.Contains(applied.ConfigYAML, credential), "credential escaped to config or logs")
	}
}

func TestSupervisorGitHubGHUserFailsClosed(t *testing.T) {
	wrongToken := strings.Repeat("w", 40)
	for _, scenario := range []struct {
		name, script, wantError string
		accountLookups          bool
	}{
		{name: "missing gh", wantError: "auth.ghUser requires gh on PATH"},
		{
			name: "unknown account", script: "printf '%s\\n' " + wrongToken + "; printf '%s\\n' " + wrongToken + " >&2; exit 1",
			wantError: "auth.ghUser could not obtain a token from gh",
		},
		{
			name: "wrong account", script: "printf '%s\\n' " + wrongToken,
			wantError: "auth.ghUser does not match the authenticated GitHub account", accountLookups: true,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			fixture := newSupervisorFixture(t)
			fixture.binary = os.Getenv("SUPERAGENT_CORE_CLOCK")
			require.FileExists(t, fixture.binary, "provide the revision-matched instrumented Superagent")
			var lookups atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				if request.Method != http.MethodGet || request.URL.Path != "/user" ||
					request.Header.Get("Authorization") != "Bearer "+wrongToken || !scenario.accountLookups {
					t.Error("unexpected provider operation from a rejected credential")
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				lookups.Add(1)
				_, _ = io.WriteString(w, `{"id":99,"login":"active-default"}`)
			}))
			t.Cleanup(provider.Close)
			fixture.childEnv = githubGHUserFixtureEnv(provider)
			if scenario.script != "" {
				gh := "#!/bin/sh\n[ \"$*\" = 'auth token --hostname github.com --user selected' ] || exit 2\n" + scenario.script + "\n"
				require.NoError(t, os.WriteFile(filepath.Join(fixture.dir, "gh"), []byte(gh), 0o700))
			}
			seed := filepath.Join(fixture.dir, "github.yaml")
			corefixture.WriteFile(t, seed, "auth: {ghUser: selected}\npollIntervalSeconds: 1\n")
			process, endpoint := fixture.start(t, "127.0.0.1:0", 15*time.Second, "--trigger", "github:github:"+seed)
			core := fixture.await(t, endpoint, "ready", "").Core
			awaitSupervisorTrigger(t, fixture, endpoint, "github", "backoff", "")
			stopSupervisorFixture(t, process, endpoint)
			requireCoreReaped(t, core)
			logs := readFixtureFile(t, process.logs)
			if strings.Contains(logs, wrongToken) {
				t.Fatal("credential value found in logs")
			}
			require.Contains(t, logs, scenario.wantError)
			require.Equal(t, scenario.accountLookups, lookups.Load() > 0)
		})
	}
}

func githubGHUserFixtureEnv(provider *httptest.Server) []string {
	return []string{
		"MASS_FIXTURE_GITHUB_ADDR=" + provider.Listener.Addr().String(),
		"GH_TOKEN=unexpected", "GITHUB_TOKEN=unexpected", "GH_ENTERPRISE_TOKEN=unexpected",
		"GITHUB_ENTERPRISE_TOKEN=unexpected", "SUPERAGENT_TRIGGER_TOKEN=unexpected",
	}
}
