package supervisor_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
	"github.com/zoumo/mass/superagent/supervisor"
)

func TestSupervisorGitHubEgressRejectsManagementCredential(t *testing.T) {
	fixture := newSupervisorFixture(t)
	fixture.binary = os.Getenv("SUPERAGENT_CORE_CLOCK")
	require.FileExists(t, fixture.binary, "provide the revision-matched instrumented Superagent")
	const commentPath = "/repos/demo/project/issues/42/comments"
	const query = `{"query":"query { viewer { login } }"}`
	const comment = `{"body":"synthetic reply"}`
	independent := strings.Repeat("g", 40)
	var providerCalls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		providerCalls.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+independent {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /user":
			_, _ = io.WriteString(w, `{"id":99}`)
		case "POST /graphql", "POST " + commentPath:
			body, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if r.URL.Path == "/graphql" && string(body) == query {
				_, _ = io.WriteString(w, `{"data":{"viewer":{"login":"fixture"}}}`)
			} else if r.URL.Path == commentPath && string(body) == comment {
				w.WriteHeader(http.StatusCreated)
				_, _ = io.WriteString(w, `{"id":1}`)
			} else {
				w.WriteHeader(http.StatusBadRequest)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(provider.Close)
	fixture.childEnv = []string{"MASS_FIXTURE_GITHUB_ADDR=" + provider.Listener.Addr().String()}
	reusedPath := filepath.Join(fixture.dir, "copied-management.token")
	independentPath := filepath.Join(fixture.dir, "github.token")
	seed := filepath.Join(fixture.dir, "github.yaml")
	corefixture.WriteFile(t, reusedPath, supervisorTestToken)
	corefixture.WriteFile(t, independentPath, independent)
	corefixture.WriteFile(t, seed, "auth: {tokenFile: ./copied-management.token}\n")
	process, endpoint := fixture.start(t, "127.0.0.1:0", 15*time.Second, "--trigger", "github:github:"+seed)
	core := fixture.await(t, endpoint, "ready", "").Core
	coreToken := strings.TrimSpace(readFixtureFile(t, filepath.Join(fixture.dir, "deployment", "core", "credentials", "triggers.token")))
	egressClient := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{}}
	t.Cleanup(egressClient.CloseIdleConnections)
	requests := []struct {
		method, uri, body string
		status            int
	}{
		{http.MethodGet, "/user", "", http.StatusOK},
		{http.MethodPost, "/graphql", query, http.StatusOK},
		{http.MethodPost, commentPath, comment, http.StatusCreated},
	}
	forward := func(frame corehttp.GitHubEgressRequest, auth string, status int, upstreamStatus string) {
		t.Helper()
		payload, err := json.Marshal(frame)
		require.NoError(t, err)
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint+corehttp.GitHubEgressPath, bytes.NewReader(payload))
		require.NoError(t, err)
		request.GetBody = nil
		request.Header.Set("Authorization", "Bearer "+auth)
		response, err := egressClient.Do(request)
		require.NoError(t, err)
		defer response.Body.Close()
		_, err = io.Copy(io.Discard, response.Body)
		require.NoError(t, err)
		require.Equal(t, status, response.StatusCode, "%s %s", frame.Method, frame.URI)
		require.Equal(t, upstreamStatus, response.Header.Get(corehttp.GitHubEgressStatus))
	}
	frameFor := func(path, token string) corehttp.GitHubEgressRequest {
		t.Helper()
		info, err := os.Stat(path)
		require.NoError(t, err)
		return corehttp.GitHubEgressRequest{Token: token, File: corehttp.OpenedCredentialFileID(info), PathHash: sha256.Sum256([]byte(path))}
	}
	reused := frameFor(reusedPath, supervisorTestToken)
	for _, request := range requests {
		reused.Method, reused.URI, reused.Body = request.method, request.uri, []byte(request.body)
		forward(reused, coreToken, http.StatusForbidden, "")
		require.Zero(t, providerCalls.Load(), "refused %s %s reached the provider", request.method, request.uri)
	}
	const triggerPath = supervisor.APIPrefix + "/components/triggers/github"
	awaitSupervisorTrigger(t, fixture, endpoint, "github", "backoff", "")
	require.Eventually(t, func() bool {
		logs, _ := os.ReadFile(process.logs)
		return bytes.Contains(logs, []byte("github_credential_reuses_supervisor"))
	}, 5*time.Second, 20*time.Millisecond, "standard startup must use the same refusal")
	status, _ := supervisorConfigRequest(t, fixture, endpoint, http.MethodPost, triggerPath+"/stop", supervisorTestToken, "", nil)
	require.Equal(t, http.StatusAccepted, status)
	awaitSupervisorTrigger(t, fixture, endpoint, "github", "stopped", "")
	allowed := frameFor(independentPath, independent)
	allowed.Method, allowed.URI = http.MethodGet, "/user"
	forward(allowed, supervisorTestToken, http.StatusNotFound, "")
	require.Zero(t, providerCalls.Load(), "the management bearer was forwarded")
	for index, request := range requests {
		allowed.Method, allowed.URI, allowed.Body = request.method, request.uri, []byte(request.body)
		forward(allowed, coreToken, http.StatusOK, strconv.Itoa(request.status))
		require.EqualValues(t, index+1, providerCalls.Load())
	}
	fileless := corehttp.GitHubEgressRequest{Method: http.MethodPost, URI: commentPath, Body: []byte(comment)}
	fileless.Token = supervisorTestToken
	forward(fileless, coreToken, http.StatusForbidden, "")
	fileless.Token = strings.TrimSpace(readFixtureFile(t, filepath.Join(fixture.dir, "mass.token")))
	forward(fileless, coreToken, http.StatusConflict, "")
	fileless.Token = coreToken
	forward(fileless, coreToken, http.StatusConflict, "")
	fileless.Token = independent
	fileless.File = allowed.File
	forward(fileless, coreToken, http.StatusBadRequest, "")
	fileless.File, fileless.PathHash = corehttp.CredentialFileID{}, allowed.PathHash
	forward(fileless, coreToken, http.StatusBadRequest, "")
	require.EqualValues(t, len(requests), providerCalls.Load())
	fileless.PathHash = [sha256.Size]byte{}
	forward(fileless, coreToken, http.StatusOK, strconv.Itoa(http.StatusCreated))
	require.EqualValues(t, len(requests)+1, providerCalls.Load())
	require.Equal(t, core, fixture.await(t, endpoint, "ready", "").Core)
	stopSupervisorFixture(t, process, endpoint)
	requireCoreReaped(t, core)
	logs := readFixtureFile(t, process.logs)
	require.False(t, strings.Contains(logs, supervisorTestToken) || strings.Contains(logs, independent) || strings.Contains(logs, coreToken),
		"credential value found in logs")
}

func TestSupervisorGitHubRejectsEffectiveMASSCredential(t *testing.T) {
	fixture := newSupervisorFixture(t)
	fixture.binary = os.Getenv("SUPERAGENT_CORE_CLOCK")
	require.FileExists(t, fixture.binary, "provide the revision-matched instrumented Superagent")
	githubToken := strings.Repeat("g", 40)
	massPath := filepath.Join(fixture.dir, "mass.token")
	githubPath := filepath.Join(fixture.dir, "github.token")
	massToken := strings.TrimSpace(readFixtureFile(t, massPath))
	require.NoError(t, os.Symlink(fixture.dir, filepath.Join(fixture.dir, "mass-alias")))
	coreConfigPath := filepath.Join(fixture.dir, "core.yaml")
	corefixture.WriteFile(t, coreConfigPath, strings.Replace(readFixtureFile(t, coreConfigPath), "./mass.token", "./mass-alias/mass.token", 1))
	corefixture.WriteFile(t, filepath.Join(fixture.dir, "copied-mass.token"), massToken)
	corefixture.WriteFile(t, githubPath, githubToken)
	corefixture.WriteFile(t, filepath.Join(fixture.dir, "rotated-mass.token"), githubToken)
	original, err := os.Stat(massPath)
	require.NoError(t, err)
	aliased, err := os.Stat(filepath.Join(fixture.dir, "mass-alias", "mass.token"))
	require.NoError(t, err)
	require.True(t, os.SameFile(original, aliased))
	copied, err := os.Stat(filepath.Join(fixture.dir, "copied-mass.token"))
	require.NoError(t, err)
	require.False(t, os.SameFile(original, copied))
	require.Equal(t, os.FileMode(0o600), copied.Mode().Perm())

	var forbidden, notifications, accounts, posts atomic.Int32
	postEntered, postCanceled := make(chan struct{}), make(chan struct{})
	releaseProvider := make(chan struct{})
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
		case "/repos/demo/project/issues/42/comments":
			if request.Method != http.MethodPost {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			_, _ = io.Copy(io.Discard, request.Body)
			if posts.Add(1) == 1 {
				close(postEntered)
				select {
				case <-request.Context().Done():
					close(postCanceled)
				case <-releaseProvider:
				}
				return
			}
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(provider.Close)
	t.Cleanup(func() { close(releaseProvider) })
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
		require.Zero(t, posts.Load(), "a refused startup reached the provider")
	}
	stopGitHub := func() {
		t.Helper()
		manage(http.MethodPost, triggerPath+"/stop", "", nil, http.StatusAccepted)
		awaitSupervisorTrigger(t, fixture, endpoint, "github", "stopped", "")
	}

	checkRejectedStartup(0)
	stopGitHub()
	previous := refusals()
	corefixture.WriteFile(t, massPath, githubToken)
	revision := saveTrigger("github.token", 1)
	manage(http.MethodPost, triggerPath+"/start", "", nil, http.StatusAccepted)
	checkRejectedStartup(previous)
	stopGitHub()

	previous = refusals()
	former := filepath.Join(fixture.dir, "former-mass.token")
	require.NoError(t, os.Link(massPath, former))
	replacementToken := strings.Repeat("n", 40)
	nextPath := filepath.Join(fixture.dir, "next-mass.token")
	corefixture.WriteFile(t, nextPath, replacementToken)
	require.NoError(t, os.Rename(nextPath, massPath))
	priorFile, err := os.Stat(former)
	require.NoError(t, err)
	newFile, err := os.Stat(massPath)
	require.NoError(t, err)
	require.True(t, os.SameFile(original, priorFile))
	require.False(t, os.SameFile(priorFile, newFile))
	revision = saveTrigger("former-mass.token", revision)
	manage(http.MethodPost, triggerPath+"/start", "", nil, http.StatusAccepted)
	checkRejectedStartup(previous)
	stopGitHub()

	previous = refusals()
	revision = saveTrigger("copied-mass.token", revision)
	manage(http.MethodPost, triggerPath+"/start", "", nil, http.StatusAccepted)
	checkRejectedStartup(previous)

	stopGitHub()
	corefixture.WriteFile(t, massPath, massToken)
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

	githubFile, err := os.Stat(githubPath)
	require.NoError(t, err)
	frame, err := json.Marshal(corehttp.GitHubEgressRequest{
		Method: http.MethodPost, URI: "/repos/demo/project/issues/42/comments", Body: []byte(`{"body":"synthetic reply"}`),
		Token: githubToken, File: corehttp.OpenedCredentialFileID(githubFile), PathHash: sha256.Sum256([]byte(githubPath)),
	})
	require.NoError(t, err)
	coreToken := strings.TrimSpace(readFixtureFile(t, filepath.Join(fixture.dir, "deployment", "core", "credentials", "triggers.token")))
	egressClient := &http.Client{Timeout: 8 * time.Second, Transport: &http.Transport{}}
	t.Cleanup(egressClient.CloseIdleConnections)
	type postResult struct {
		status, providerStatus int
		err                    error
	}
	post := func() postResult {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint+corehttp.GitHubEgressPath, bytes.NewReader(frame))
		if err != nil {
			return postResult{err: err}
		}
		request.GetBody = nil
		request.Header.Set("Authorization", "Bearer "+coreToken)
		response, err := egressClient.Do(request)
		if err != nil {
			return postResult{err: err}
		}
		defer response.Body.Close()
		_, err = io.Copy(io.Discard, response.Body)
		providerStatus := 0
		if response.Header.Get(corehttp.GitHubEgressStatus) == "201" {
			providerStatus = http.StatusCreated
		}
		return postResult{status: response.StatusCode, providerStatus: providerStatus, err: err}
	}
	unavailablePath := filepath.Join(fixture.dir, "unavailable-mass.token")
	require.NoError(t, os.Rename(massPath, unavailablePath))
	unavailable := post()
	require.NoError(t, os.Rename(unavailablePath, massPath))
	require.Equal(t, postResult{status: http.StatusServiceUnavailable}, unavailable)
	require.Zero(t, posts.Load(), "unverified MASS credential allowed a provider POST")

	inFlight := make(chan postResult, 1)
	go func() { inFlight <- post() }()
	select {
	case <-postEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("comment POST did not reach the old Core generation's provider")
	}
	manage(http.MethodPost, corePath+"/apply", "rotate-mass-to-github-token",
		corehttp.ConfigApply{ExpectedRevision: &savedCore.SavedRevision}, http.StatusAccepted)
	rotatedCore := fixture.await(t, endpoint, "ready", core.Generation).Core
	requireCoreReaped(t, core)
	select {
	case <-postCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("the old Core generation did not cancel the in-flight provider call")
	}
	select {
	case result := <-inFlight:
		require.Equal(t, postResult{status: http.StatusBadGateway}, result, "a dispatched comment has an unknown outcome")
	case <-time.After(3 * time.Second):
		t.Fatal("the relay did not close the old generation's request")
	}
	require.Equal(t, postResult{status: http.StatusConflict}, post(), "the new generation must reject this comment before sending")
	require.EqualValues(t, 1, posts.Load(), "the old POST was replayed or the new generation sent the rejected POST")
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
	require.Equal(t, postResult{status: http.StatusOK, providerStatus: http.StatusCreated}, post())
	require.EqualValues(t, 2, posts.Load())
	require.Equal(t, fallback, awaitSupervisorTrigger(t, fixture, endpoint, "github", "ready", ""))
	require.Zero(t, forbidden.Load())
	stopSupervisorFixture(t, process, endpoint)
	requireTriggerReaped(t, dws.PID, dwsChild)
	awaitManagedExit(t, fallback.PID, -fallback.PID)
	requireCoreReaped(t, finalCore)
	fixture.checkMassd(t)
	logs := readFixtureFile(t, process.logs)
	require.False(t, strings.Contains(logs, massToken) || strings.Contains(logs, replacementToken) ||
		strings.Contains(logs, githubToken) || strings.Contains(logs, coreToken), "credential value found in logs")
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
