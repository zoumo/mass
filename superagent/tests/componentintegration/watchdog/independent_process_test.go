package watchdog_test

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/internal/childproc"
	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/massd"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
	"github.com/zoumo/mass/superagent/integration/testsupport/watchdogfixture"
	"github.com/zoumo/mass/superagent/watchdog"
)

func TestWatchdogIndependentEvidence(t *testing.T) {
	const massEndpoint = "ws://127.0.0.1:1/jsonrpc"
	core := watchdogfixture.StartEvidenceCore(t, massEndpoint, "")
	dir := watchdogStateDir(t)
	component := watchdogfixture.StartIndependent(t, dir, core, massEndpoint, "", 0)
	status := independentStatus(t, component)
	require.False(t, status.Periodic)
	require.Nil(t, status.Latest)
	_, err := watchdog.OfflineConfig(dir, nil)
	require.ErrorIs(t, err, childproc.ErrLockHeld)

	operator, err := coreserver.ReadOperatorToken(core.OperatorFile)
	require.NoError(t, err)
	endpoint := core.Endpoint + sessionpkg.WatchdogEvidencePath
	for _, token := range []string{"", operator, component.ControlToken} {
		code, _ := watchdogHTTP(t, http.MethodGet, endpoint, token, "", nil)
		require.Equal(t, http.StatusNotFound, code)
	}
	code, _ := watchdogHTTP(t, http.MethodGet, endpoint, core.EvidenceToken, core.Endpoint, nil)
	require.Equal(t, http.StatusNotFound, code)
	for _, token := range []string{core.EvidenceToken, operator} {
		retiredCode, _ := watchdogHTTP(t, http.MethodPost, core.Endpoint+"/apis/core/v1/watchdog/check", token, "", nil)
		require.Equal(t, http.StatusNotFound, retiredCode)
	}
	checkEndpoint := component.Endpoint + watchdog.CheckPath
	for _, credential := range []struct {
		name  string
		token string
	}{
		{name: "no credential"},
		{name: "Core evidence credential", token: core.EvidenceToken},
		{name: "Core operator credential", token: operator},
	} {
		deniedCode, _ := watchdogHTTP(t, http.MethodPost, checkEndpoint, credential.token, "", nil)
		require.Equal(t, http.StatusUnauthorized, deniedCode, "%s must not trigger Watchdog", credential.name)
	}
	require.Nil(t, independentStatus(t, component).Latest)
	result := component.RunOnce(t)
	require.Equal(t, "no_candidate", result.Reason)
	require.Empty(t, result.RoundID)

	watchdogfixture.SeedReplies(t, core.DB)
	reply := "Fixture reply " + core.EvidenceToken
	content, err := json.Marshal(map[string]any{
		"type": "markdown",
		"data": map[string]string{"text": reply},
	})
	require.NoError(t, err)
	_, err = core.DB.ExecContext(t.Context(), "UPDATE internal_events SET content=? WHERE event_id='evt-9'",
		string(content))
	require.NoError(t, err)
	var storedReply string
	err = core.DB.QueryRowContext(t.Context(), "SELECT json_extract(content, '$.data.text') FROM internal_events WHERE event_id='evt-9'").Scan(&storedReply)
	require.NoError(t, err)
	require.Equal(t, 1, subtle.ConstantTimeCompare([]byte(storedReply), []byte(reply)), "candidate reply must contain the synthetic marker before redaction")
	code, data := watchdogHTTP(t, http.MethodGet, endpoint, core.EvidenceToken, "", nil)
	require.Equal(t, http.StatusOK, code)
	require.False(t, bytes.Contains(data, []byte(core.EvidenceToken)), "evidence response leaked the synthetic marker")
	var evidence sessionpkg.WatchdogEvidence
	require.NoError(t, json.Unmarshal(data, &evidence))
	require.Equal(t, "evt-9", evidence.Delivery.EventID)
	require.Equal(t, 1, subtle.ConstantTimeCompare([]byte(evidence.Reply), []byte("Fixture reply [redacted]")), "candidate reply must retain its text and redact the marker")
	require.LessOrEqual(t, len(evidence.IssueActivity), 10)

	core.Stop()
	result = component.RunOnce(t)
	require.Equal(t, "evidence_unavailable", result.Reason)
	require.Equal(t, "incomplete", result.Status)
	require.Empty(t, result.RoundID)
	status = independentStatus(t, component)
	require.NotNil(t, status.Latest)
	require.Equal(t, result.Reason, status.Latest.Reason)
}

func TestWatchdogIndependentSingleFlightTimeout(t *testing.T) {
	mass, peerDir, log := independentPeer(t, "hang")
	core := watchdogfixture.StartEvidenceCore(t, mass.Endpoint, mass.TokenFile)
	watchdogfixture.SeedReplies(t, core.DB)
	dir := watchdogStateDir(t)
	component := watchdogfixture.StartIndependent(t, dir, core, mass.Endpoint, mass.TokenFile, 0)
	revision := uint64(1)
	config := corehttp.ConfigUpdate{ExpectedRevision: &revision, ConfigYAML: "interval: 1m\ntimeout: 8s\nruntime: claude\n"}
	code, data := watchdogHTTP(t, http.MethodPut, component.Endpoint+watchdog.ConfigPath, component.ControlToken, "", config)
	require.Equal(t, http.StatusOK, code, "%s", data)
	var view corehttp.ConfigView
	require.NoError(t, json.Unmarshal(data, &view))
	require.EqualValues(t, 2, view.SavedRevision)
	require.EqualValues(t, 1, view.AppliedRevision)
	require.True(t, view.PendingRestart)
	code, _ = watchdogHTTP(t, http.MethodPut, component.Endpoint+watchdog.ConfigPath, component.ControlToken, "", config)
	require.Equal(t, http.StatusConflict, code)
	require.False(t, independentStatus(t, component).Periodic)
	require.Never(t, func() bool { return len(readPeerEvents(log)) != 0 }, time.Second, 50*time.Millisecond)
	stopWatchdog(t, component)

	component = watchdogfixture.StartIndependent(t, dir, core, mass.Endpoint, mass.TokenFile, 0)
	require.True(t, independentStatus(t, component).Periodic)
	require.Eventually(t, func() bool { return len(readPeerEvents(log)) == 1 }, 6*time.Second, 30*time.Millisecond)
	code, _ = watchdogHTTP(t, http.MethodPost, component.Endpoint+watchdog.CheckPath, component.ControlToken, "", nil)
	require.Equal(t, http.StatusConflict, code)
	status := waitIndependentStatus(t, component, 12*time.Second, func(status watchdog.Status) bool {
		return status.Latest != nil && status.Latest.Reason == "timed_out"
	})
	require.Empty(t, status.PendingRound)
	require.False(t, status.Latest.ReleaseUnconfirmed)
	turns := readPeerEvents(log)
	require.Len(t, turns, 1)
	require.NoDirExists(t, turns[0].Cwd)
	require.Equal(t, os.Getpid(), turns[0].ParentPID, "MASS, not Watchdog, owns the native process")
	watchdogfixture.AssertReleased(t, []int{turns[0].PID}, 1)
	assertReleasedSession(t, mass, status.Latest.SessionID)
	writePeerMode(t, peerDir, "normal_waiting")
	result := component.RunOnce(t)
	require.Equal(t, "normal_waiting", result.Reason)
	require.Equal(t, "no_finding", result.Status)
	require.NotEqual(t, status.Latest.RoundID, result.RoundID)
	require.Equal(t, "evt-9", result.EventID)
	require.False(t, result.ReleaseUnconfirmed)
	turns = readPeerEvents(log)
	require.Len(t, turns, 2)
	assertWatchdogPrompt(t, turns[1])
	require.NoDirExists(t, turns[1].Cwd)
	assertReleasedSession(t, mass, result.SessionID)
	watchdogfixture.AssertReleased(t, []int{turns[1].PID}, 1)
}

func TestWatchdogIndependentCreateRejectionRecovery(t *testing.T) {
	const runtimeRef = "watchdog-under-test"
	for _, scenario := range []struct {
		name    string
		unknown bool
	}{
		{name: "confirmed-rejection"},
		{name: "unknown-outcome", unknown: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			mass, _, log := independentPeer(t, "normal_waiting")
			core := watchdogfixture.StartEvidenceCore(t, mass.Endpoint, mass.TokenFile)
			watchdogfixture.SeedReplies(t, core.DB)
			connection, err := client.New(mass.Endpoint, mass.Token,
				client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: 16})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, connection.Close()) })
			ctx := t.Context()
			var template resource.Runtime
			require.NoError(t, connection.GetRuntime(ctx, "claude", &template))
			declaration := resource.Runtime{Metadata: resource.Metadata{Name: runtimeRef}, Spec: template.Spec}
			var created, started resource.Runtime
			require.NoError(t, connection.CreateRuntime(ctx, declaration, &created))
			require.Equal(t, "stopped", created.Status.State)
			require.NoError(t, connection.StartRuntime(ctx, runtimeRef, &started))
			require.Equal(t, "running", started.Status.State)
			require.Equal(t, created.Metadata.UID, started.Metadata.UID)

			type removal struct {
				stopped            resource.Runtime
				stopErr, deleteErr error
			}
			var creates atomic.Int32
			removed := make(chan removal, 1)
			endpoint := corefixture.ControlRPC(t, mass.Endpoint, func(method string) (string, string, bool) {
				if method != "session/create" || creates.Add(1) != 1 {
					return "", "", false
				}
				remove, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				var observed removal
				observed.stopErr = connection.StopRuntime(remove, runtimeRef, &observed.stopped)
				settled := observed.stopErr == nil && observed.stopped.Status.State == "stopped" &&
					observed.stopped.Metadata.UID == started.Metadata.UID
				if settled {
					observed.deleteErr = connection.DeleteRuntime(remove, runtimeRef)
				}
				removed <- observed
				return "outcome_unknown", "operation_unconfirmed", scenario.unknown || !settled || observed.deleteErr != nil
			}, nil)
			dir := watchdogStateDir(t)
			component := watchdogfixture.StartIndependent(t, dir, core, endpoint, mass.TokenFile, 0, runtimeRef)
			first := component.RunOnce(t, 10*time.Second)
			select {
			case observed := <-removed:
				require.NoError(t, observed.stopErr)
				require.Equal(t, started.Metadata.UID, observed.stopped.Metadata.UID)
				require.Equal(t, "stopped", observed.stopped.Status.State)
				require.NoError(t, observed.deleteErr)
			default:
				t.Fatal("Watchdog did not attempt Session creation after reading the Runtime")
			}
			require.EqualValues(t, 1, creates.Load())
			require.Equal(t, "evt-9", first.EventID)
			require.Equal(t, "incomplete", first.Status)
			require.NotEmpty(t, first.RoundID)
			require.Empty(t, first.SessionID)
			require.Empty(t, watchdogSessions(t, mass).Items)
			require.Empty(t, readPeerEvents(log))
			workspace := filepath.Join(dir, "check-"+first.RoundID)
			status := independentStatus(t, component)
			if scenario.unknown {
				require.Equal(t, "release_unconfirmed", first.Reason)
				require.True(t, first.OutcomeUnknown)
				require.True(t, first.ReleaseUnconfirmed)
				require.Equal(t, first.RoundID, status.PendingRound)
				require.DirExists(t, workspace)
			} else {
				require.Equal(t, "runtime_unavailable", first.Reason)
				require.False(t, first.OutcomeUnknown)
				require.False(t, first.ReleaseUnconfirmed)
				require.Empty(t, status.PendingRound)
				require.NoDirExists(t, workspace)
			}

			var recreated resource.Runtime
			require.NoError(t, connection.CreateRuntime(ctx, declaration, &recreated))
			require.Equal(t, "stopped", recreated.Status.State)
			require.NotEqual(t, created.Metadata.UID, recreated.Metadata.UID)
			next := component.RunOnce(t)
			status = independentStatus(t, component)
			if scenario.unknown {
				require.Equal(t, first.RoundID, next.RoundID)
				require.Equal(t, first.RoundID, status.PendingRound)
				require.Equal(t, "release_unconfirmed", next.Reason)
				require.True(t, next.OutcomeUnknown)
				require.True(t, next.ReleaseUnconfirmed)
				require.DirExists(t, workspace)
				require.EqualValues(t, 1, creates.Load())
				require.Empty(t, watchdogSessions(t, mass).Items)
				require.Empty(t, readPeerEvents(log))
				return
			}

			require.Equal(t, "no_finding", next.Status)
			require.Equal(t, "normal_waiting", next.Reason)
			require.NotEmpty(t, next.RoundID)
			require.NotEqual(t, first.RoundID, next.RoundID)
			require.Empty(t, status.PendingRound)
			require.EqualValues(t, 2, creates.Load())
			turns := readPeerEvents(log)
			require.Len(t, turns, 1)
			require.Equal(t, next.SessionID, turns[0].SessionID)
			require.NoDirExists(t, turns[0].Cwd)
			assertReleasedSession(t, mass, next.SessionID)
			watchdogfixture.AssertReleased(t, []int{turns[0].PID}, 1)
		})
	}
}

func TestWatchdogIndependentRecoversKilledRound(t *testing.T) {
	mass, _, log := independentPeer(t, "hang")
	core := watchdogfixture.StartEvidenceCore(t, mass.Endpoint, mass.TokenFile)
	watchdogfixture.SeedReplies(t, core.DB)
	dir := watchdogStateDir(t)
	component := watchdogfixture.StartIndependent(t, dir, core, mass.Endpoint, mass.TokenFile, time.Minute)
	require.Eventually(t, func() bool { return len(readPeerEvents(log)) == 1 }, 8*time.Second, 30*time.Millisecond)
	turn := readPeerEvents(log)[0]
	round := independentStatus(t, component).PendingRound
	require.NotEmpty(t, round)
	pid := component.Handle.Identity().PID
	require.NoError(t, syscall.Kill(pid, syscall.SIGKILL))
	wait, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	exited, err := component.Handle.Wait(wait)
	require.NoError(t, err)
	require.True(t, exited.CanReplace(), "%+v", exited)
	require.Equal(t, syscall.SIGKILL, exited.Signal)
	require.DirExists(t, turn.Cwd)

	mass.Unavailable.Store(true)
	component = watchdogfixture.StartIndependent(t, dir, core, mass.Endpoint, mass.TokenFile, 0)
	status := waitIndependentStatus(t, component, 8*time.Second, func(status watchdog.Status) bool {
		return status.Latest != nil && status.Latest.ReleaseUnconfirmed
	})
	require.Equal(t, round, status.PendingRound)
	require.True(t, status.Latest.OutcomeUnknown)
	require.DirExists(t, turn.Cwd)
	require.Len(t, readPeerEvents(log), 1)

	waitIndependentStatus(t, component, 2*time.Second, func(status watchdog.Status) bool { return !status.Running })
	unavailable := component.RunOnce(t)
	require.Equal(t, round, unavailable.RoundID)
	require.True(t, unavailable.ReleaseUnconfirmed)
	require.True(t, unavailable.OutcomeUnknown)
	require.Len(t, readPeerEvents(log), 1)

	mass.Unavailable.Store(false)
	waitIndependentStatus(t, component, 2*time.Second, func(status watchdog.Status) bool { return !status.Running })
	result := component.RunOnce(t)
	require.Equal(t, round, result.RoundID)
	require.Equal(t, "recovered_without_result", result.Reason)
	require.True(t, result.OutcomeUnknown)
	require.False(t, result.ReleaseUnconfirmed)
	require.Empty(t, independentStatus(t, component).PendingRound)
	require.NoDirExists(t, turn.Cwd)
	require.Len(t, readPeerEvents(log), 1)
	assertReleasedSession(t, mass, turn.SessionID)
	watchdogfixture.AssertReleased(t, []int{turn.PID}, 1)
}

func watchdogStateDir(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	return filepath.Join(root, "watchdog")
}

func independentPeer(t *testing.T, mode string) (*watchdogfixture.DedicatedMASS, string, string) {
	t.Helper()
	dir := t.TempDir()
	executable, err := os.Executable()
	require.NoError(t, err)
	peer := filepath.Join(dir, "claude")
	require.NoError(t, os.Symlink(executable, peer))
	writePeerMode(t, dir, mode)
	environment := map[string]string{
		"WATCHDOG_CLAUDE_PEER_DIR": dir, "HOME": dir, "XDG_CONFIG_HOME": dir, "CLAUDE_CONFIG_DIR": dir,
		"PATH": dir, "TMPDIR": dir, "GORACE": "atexit_sleep_ms=0",
	}
	if limit := os.Getenv("GOMAXPROCS"); limit != "" {
		environment["GOMAXPROCS"] = limit
	}
	mass := watchdogfixture.StartDedicatedMASS(t, massd.RuntimeDeclaration{
		Name: "claude", Type: "claude", Config: runtime.Config{"launch": map[string]any{"executable": peer, "env": testpeer.RuntimeEnv(environment), "contextSampling": "disabled"}},
	})
	return mass, dir, filepath.Join(dir, "turns.jsonl")
}

func stopWatchdog(t *testing.T, component watchdogfixture.Component) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), watchdog.ShutdownTimeout+4*time.Second)
	defer cancel()
	result, err := component.Handle.Stop(ctx)
	require.NoError(t, err)
	require.True(t, result.CanReplace(), "%+v", result)
	require.Zero(t, result.ExitCode, "%+v", result)
	require.False(t, result.Escalated)
}

func assertReleasedSession(t *testing.T, mass *watchdogfixture.DedicatedMASS, id string) {
	t.Helper()
	connection, err := client.New(mass.Endpoint, mass.Token,
		client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: 16})
	require.NoError(t, err)
	defer connection.Close()
	var session resource.Session
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	require.NoError(t, connection.GetSession(ctx, resource.SessionRef{SessionID: id}, &session))
	require.Equal(t, resource.SessionReasonOwnerReleased, session.Status.Reason)
	require.Equal(t, "offline", string(session.Status.State))
}

func independentStatus(t *testing.T, component watchdogfixture.Component) watchdog.Status {
	t.Helper()
	code, data := watchdogHTTP(t, http.MethodGet, component.Endpoint+watchdog.StatusPath, component.ControlToken, "", nil)
	require.Equal(t, http.StatusOK, code, "%s", data)
	var status watchdog.Status
	require.NoError(t, json.Unmarshal(data, &status))
	return status
}

func waitIndependentStatus(t *testing.T, component watchdogfixture.Component, timeout time.Duration, accept func(watchdog.Status) bool) watchdog.Status {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		status := independentStatus(t, component)
		if accept(status) {
			return status
		}
		select {
		case <-deadline.C:
			t.Fatalf("independent Watchdog did not reach expected state: %+v", status)
		case <-ticker.C:
		}
	}
}

func watchdogHTTP(t *testing.T, method, endpoint, token, origin string, payload any) (int, []byte) {
	t.Helper()
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		require.NoError(t, err)
		body = bytes.NewReader(data)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	require.NoError(t, err)
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if origin != "" {
		request.Header.Set("Origin", origin)
	}
	transport := &http.Transport{DisableKeepAlives: true}
	response, err := (&http.Client{Transport: transport}).Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 128<<10))
	require.NoError(t, err)
	return response.StatusCode, data
}
