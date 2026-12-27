package supervisor_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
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

func TestSupervisorGitHubRejectsEffectiveMASSCredential(t *testing.T) {
	fixture := newSupervisorFixture(t)
	fixture.binary = os.Getenv("SUPERAGENT_CORE_CLOCK")
	require.FileExists(t, fixture.binary, "provide the revision-matched instrumented Superagent")
	githubToken := strings.Repeat("g", 40)
	massToken := strings.TrimSpace(readFixtureFile(t, filepath.Join(fixture.dir, "mass.token")))
	corefixture.WriteFile(t, filepath.Join(fixture.dir, "copied-mass.token"), massToken)
	corefixture.WriteFile(t, filepath.Join(fixture.dir, "github.token"), githubToken)
	corefixture.WriteFile(t, filepath.Join(fixture.dir, "rotated-mass.token"), githubToken)
	original, err := os.Stat(filepath.Join(fixture.dir, "mass.token"))
	require.NoError(t, err)
	copied, err := os.Stat(filepath.Join(fixture.dir, "copied-mass.token"))
	require.NoError(t, err)
	require.False(t, os.SameFile(original, copied))
	require.Equal(t, os.FileMode(0o600), copied.Mode().Perm())

	var forbidden, notifications, accounts atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "Bearer "+githubToken {
			forbidden.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/user":
			accounts.Add(1)
			_, _ = io.WriteString(w, `{"id":99}`)
		case "/notifications":
			notifications.Add(1)
			_, _ = io.WriteString(w, `[]`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(provider.Close)
	replacementMASS := rotatingMASSCredentialFixture(t, fixture, massToken, githubToken)
	fixture.childEnv = []string{"MASS_FIXTURE_GITHUB_ADDR=" + provider.Listener.Addr().String()}

	githubConfig := func(tokenFile string) string {
		return fmt.Sprintf("auth: {tokenFile: %q}\npollIntervalSeconds: 1\n", tokenFile)
	}
	seed := filepath.Join(fixture.dir, "github.yaml")
	corefixture.WriteFile(t, seed, githubConfig("mass.token"))
	dwsFlags := prepareSupervisorTriggerFixtures(t, fixture)
	process, endpoint := fixture.start(t, "127.0.0.1:0", 15*time.Second,
		append(dwsFlags[:2], "--trigger", "github:github:"+seed)...)
	core := fixture.await(t, endpoint, "ready", "").Core
	dws := awaitSupervisorTrigger(t, fixture, endpoint, "alpha", "ready", "")
	protectTriggerFixture(t, fixture, process, "alpha", dws)
	dwsChild := triggerConsumerPID(t, fixture, "alpha", dws.PID)
	const triggerPath = supervisor.APIPrefix + "/components/triggers/github"
	const corePath = supervisor.APIPrefix + "/components/core/config"
	const refusal = "github_credential_reuses_mass"
	manage := func(method, path, requestID string, input any, want int) []byte {
		t.Helper()
		status, body := supervisorConfigRequest(t, fixture, endpoint, method, path, supervisorTestToken, requestID, input)
		require.Equal(t, want, status, "%s %s", method, path)
		return body
	}
	saveTrigger := func(tokenFile string, revision uint64) uint64 {
		t.Helper()
		var view corehttp.ConfigView
		body := manage(http.MethodPut, triggerPath+"/config", "", corehttp.ConfigUpdate{
			ExpectedRevision: &revision, ConfigYAML: githubConfig(tokenFile),
		}, http.StatusOK)
		require.NoError(t, json.Unmarshal(body, &view))
		require.Equal(t, revision+1, view.SavedRevision)
		return view.SavedRevision
	}
	refusals := func() int {
		logs, _ := os.ReadFile(process.logs)
		return strings.Count(string(logs), refusal)
	}
	checkRejectedStartup := func(previous int) {
		t.Helper()
		awaitSupervisorTrigger(t, fixture, endpoint, "github", "backoff", "")
		require.Eventually(t, func() bool { return refusals() > previous }, 5*time.Second, 20*time.Millisecond)
		require.Zero(t, forbidden.Load(), "a refused startup reached the provider")
		require.Zero(t, accounts.Load(), "a refused startup reached the provider")
		require.Zero(t, notifications.Load(), "a refused startup reached the provider")
	}
	stopGitHub := func() {
		t.Helper()
		manage(http.MethodPost, triggerPath+"/stop", "", nil, http.StatusAccepted)
		awaitSupervisorTrigger(t, fixture, endpoint, "github", "stopped", "")
	}

	checkRejectedStartup(0)
	stopGitHub()
	previous := refusals()
	corefixture.WriteFile(t, filepath.Join(fixture.dir, "mass.token"), githubToken)
	manage(http.MethodPost, triggerPath+"/start", "", nil, http.StatusAccepted)
	checkRejectedStartup(previous)
	stopGitHub()
	corefixture.WriteFile(t, filepath.Join(fixture.dir, "mass.token"), massToken)

	previous = refusals()
	revision := saveTrigger("copied-mass.token", 1)
	manage(http.MethodPost, triggerPath+"/start", "", nil, http.StatusAccepted)
	checkRejectedStartup(previous)

	stopGitHub()
	revision = saveTrigger("github.token", revision)
	manage(http.MethodPost, triggerPath+"/start", "", nil, http.StatusAccepted)
	github := awaitSupervisorTrigger(t, fixture, endpoint, "github", "ready", "")
	protectManagedFixture(t, process, github.PID, github.PID)
	require.Eventually(t, func() bool { return accounts.Load() > 0 && notifications.Load() > 0 }, 8*time.Second, 30*time.Millisecond)

	previous = refusals()
	revision = saveTrigger("copied-mass.token", revision)
	manage(http.MethodPost, triggerPath+"/config/apply", "reused-trigger-token",
		corehttp.ConfigApply{ExpectedRevision: &revision}, http.StatusAccepted)
	fallback := awaitSupervisorTrigger(t, fixture, endpoint, "github", "ready", github.Generation)
	protectManagedFixture(t, process, fallback.PID, fallback.PID)
	awaitManagedExit(t, github.PID)
	require.Eventually(t, func() bool { return refusals() > previous }, 5*time.Second, 20*time.Millisecond)
	var rolledBack corehttp.ConfigView
	require.NoError(t, json.Unmarshal(manage(http.MethodGet, triggerPath+"/config", "", nil, http.StatusOK), &rolledBack))
	require.Equal(t, revision-1, rolledBack.AppliedRevision)
	require.Equal(t, &corehttp.ConfigFailure{Revision: revision, Reason: "startup_failed"}, rolledBack.LastFailure)
	require.Zero(t, forbidden.Load(), "Trigger apply forwarded the reused credential")
	require.Equal(t, core, fixture.await(t, endpoint, "ready", "").Core)
	require.Equal(t, dws, awaitSupervisorTrigger(t, fixture, endpoint, "alpha", "ready", ""))

	initialCore := readSupervisorConfig(t, fixture, endpoint)
	rotated := fmt.Sprintf("dataDir: ./deployment/core\nmassd:\n  endpoint: %q\n  tokenFile: ./rotated-mass.token\n", replacementMASS)
	manage(http.MethodPut, corePath, "", corehttp.ConfigUpdate{
		ExpectedRevision: &initialCore.SavedRevision, ConfigYAML: rotated,
	}, http.StatusOK)
	savedCore := readSupervisorConfig(t, fixture, endpoint)
	beforeApply := notifications.Load()
	require.Eventually(t, func() bool { return notifications.Load() > beforeApply }, 8*time.Second, 30*time.Millisecond,
		"saving but not applying Core configuration must not block the independent GitHub credential")
	manage(http.MethodPost, corePath+"/apply", "rotate-mass-to-github-token",
		corehttp.ConfigApply{ExpectedRevision: &savedCore.SavedRevision}, http.StatusAccepted)
	rotatedCore := fixture.await(t, endpoint, "ready", core.Generation).Core
	requireCoreReaped(t, core)
	require.Equal(t, savedCore.SavedRevision, readSupervisorConfig(t, fixture, endpoint).AppliedRevision)
	atRotation := notifications.Load()
	require.Eventually(t, func() bool {
		code, body, err := supervisorTriggerRequest(t.Context(), fixture, endpoint, http.MethodGet, triggerPath+"/status", nil)
		var status struct {
			Observation struct {
				Notifications struct {
					LastError string `json:"lastError"`
				} `json:"notifications"`
			} `json:"observation"`
		}
		return err == nil && code == http.StatusOK && json.Unmarshal(body, &status) == nil &&
			status.Observation.Notifications.LastError == refusal
	}, 8*time.Second, 30*time.Millisecond, "the same GitHub process must reject the credential after Core applies it")
	require.Equal(t, atRotation, notifications.Load(), "the rejected notification poll reached the provider")
	require.Equal(t, fallback, awaitSupervisorTrigger(t, fixture, endpoint, "github", "ready", ""))
	require.Equal(t, dws, awaitSupervisorTrigger(t, fixture, endpoint, "alpha", "ready", ""))
	require.Equal(t, dwsChild, triggerConsumerPID(t, fixture, "alpha", dws.PID))

	manage(http.MethodPut, corePath, "", corehttp.ConfigUpdate{
		ExpectedRevision: &savedCore.SavedRevision, ConfigYAML: initialCore.ConfigYAML,
	}, http.StatusOK)
	restored := savedCore.SavedRevision + 1
	manage(http.MethodPost, corePath+"/apply", "restore-independent-mass-token",
		corehttp.ConfigApply{ExpectedRevision: &restored}, http.StatusAccepted)
	finalCore := fixture.await(t, endpoint, "ready", rotatedCore.Generation).Core
	requireCoreReaped(t, rotatedCore)
	require.Eventually(t, func() bool { return notifications.Load() > atRotation }, 12*time.Second, 30*time.Millisecond)
	require.Equal(t, fallback, awaitSupervisorTrigger(t, fixture, endpoint, "github", "ready", ""))
	require.Zero(t, forbidden.Load())
	stopSupervisorFixture(t, process, endpoint)
	requireTriggerReaped(t, dws.PID, dwsChild)
	awaitManagedExit(t, fallback.PID, -fallback.PID)
	requireCoreReaped(t, finalCore)
	fixture.checkMassd(t)
	logs := readFixtureFile(t, process.logs)
	require.False(t, strings.Contains(logs, massToken) || strings.Contains(logs, githubToken), "credential value found in logs")
}

func rotatingMASSCredentialFixture(t *testing.T, fixture *supervisorFixture, original, replacement string) string {
	t.Helper()
	target, err := url.Parse(fixture.massEndpoint)
	require.NoError(t, err)
	target.Scheme, target.Path = "http", ""
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	proxy := &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(request *httputil.ProxyRequest) {
			request.SetURL(target)
			request.Out.Header.Set("Authorization", "Bearer "+original)
		},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "Bearer "+replacement {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		proxy.ServeHTTP(w, request)
	}))
	t.Cleanup(server.Close)
	return "ws" + strings.TrimPrefix(server.URL, "http") + "/jsonrpc"
}
