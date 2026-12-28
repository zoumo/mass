package supervisor_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
	"github.com/zoumo/mass/superagent/supervisor"
)

func TestSupervisorTriggerInventoryRejectsAliases(t *testing.T) {
	binary := corefixture.PrebuiltCore(t)
	const bravoAliasProblem = `trigger "bravo" needs a distinct regular bootstrap file outside the deployment without aliases`
	for _, test := range []struct{ name, secondID, problem string }{
		{"duplicate-id", "alpha", "duplicate Trigger ID"},
		{"same-file", "bravo", "aliases another Trigger"},
		{"symlink", "bravo", bravoAliasProblem},
		{"hard-link", "bravo", bravoAliasProblem},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			seed := filepath.Join(dir, "alpha.yaml")
			token := filepath.Join(dir, "management.token")
			require.NoError(t, os.WriteFile(token, []byte(supervisorTestToken), 0o600))
			require.NoError(t, os.WriteFile(seed, []byte(dwsSupervisorYAML("alpha", "ask")), 0o600))
			seedInfo, err := os.Lstat(seed)
			require.NoError(t, err)
			require.True(t, seedInfo.Mode().IsRegular())
			secondSeed := seed
			if test.name == "symlink" || test.name == "hard-link" {
				target := filepath.Join(dir, "bravo.yaml")
				require.NoError(t, os.WriteFile(target, []byte(dwsSupervisorYAML("bravo", "ask")), 0o600))
				secondSeed = filepath.Join(dir, "alias.yaml")
				if test.name == "symlink" {
					require.NoError(t, os.Symlink(target, secondSeed))
				} else {
					require.NoError(t, os.Link(target, secondSeed))
				}
				targetInfo, err := os.Lstat(target)
				require.NoError(t, err)
				require.True(t, targetInfo.Mode().IsRegular())
				require.False(t, os.SameFile(seedInfo, targetInfo))
				aliasInfo, err := os.Lstat(secondSeed)
				require.NoError(t, err)
				if test.name == "symlink" {
					require.NotZero(t, aliasInfo.Mode()&os.ModeSymlink)
					destination, err := os.Readlink(secondSeed)
					require.NoError(t, err)
					require.Equal(t, target, destination)
					require.EqualValues(t, 1, targetInfo.Sys().(*syscall.Stat_t).Nlink)
				} else {
					require.True(t, aliasInfo.Mode().IsRegular())
					require.True(t, os.SameFile(aliasInfo, targetInfo))
					require.EqualValues(t, 2, aliasInfo.Sys().(*syscall.Stat_t).Nlink)
				}
			}
			seedInfo, err = os.Lstat(seed)
			require.NoError(t, err)
			require.EqualValues(t, 1, seedInfo.Sys().(*syscall.Stat_t).Nlink)
			deployment := filepath.Join(dir, "deployment")
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			command := exec.CommandContext(ctx, binary, "serve",
				"--state-dir", deployment, "--listen", "127.0.0.1:0", "--token-file", token,
				"--trigger", "alpha:dws:"+seed, "--trigger", test.secondID+":dws:"+secondSeed)
			command.Dir = dir
			command.Env = []string{"HOME=" + dir, "PATH=" + dir, "TMPDIR=" + dir, "GORACE=atexit_sleep_ms=0"}
			command.WaitDelay = time.Second
			output, err := command.CombinedOutput()
			t.Logf("Supervisor rejection: %s", strings.TrimSpace(string(output)))
			require.Error(t, err)
			require.NoError(t, ctx.Err())
			var rejection struct {
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal(output, &rejection))
			require.Contains(t, rejection.Error.Message, test.problem)
			require.NotContains(t, string(output), "listening")
			require.NoFileExists(t, filepath.Join(deployment, "deployment.json"))
			require.NoDirExists(t, filepath.Join(deployment, "triggers"))
		})
	}
}

func TestSupervisorTriggerLifecycle(t *testing.T) {
	fixture := newSupervisorFixture(t)
	flags := prepareSupervisorTriggerFixtures(t, fixture)
	process, endpoint := fixture.start(t, "127.0.0.1:0", 15*time.Second, flags...)
	core := fixture.await(t, endpoint, "ready", "").Core
	alpha := awaitSupervisorTrigger(t, fixture, endpoint, "alpha", "ready", "")
	bravo := awaitSupervisorTrigger(t, fixture, endpoint, "bravo", "ready", "")
	protectTriggerFixture(t, fixture, process, "alpha", alpha)
	protectTriggerFixture(t, fixture, process, "bravo", bravo)
	for _, id := range []string{"alpha", "bravo"} {
		slot := filepath.Join(fixture.dir, "deployment", "triggers", id)
		require.FileExists(t, filepath.Join(slot, "trigger.sqlite"))
		require.FileExists(t, filepath.Join(slot, "trigger.sqlite.feedback.json"))
		require.False(t, managedLockAvailable(filepath.Join(slot, ".trigger.lock")))
	}
	path := supervisor.APIPrefix + "/components/triggers/"
	require.Equal(t, http.StatusUnauthorized, fixture.response(t, endpoint, http.MethodGet, path+"alpha/status", "", "", ""))
	require.Equal(t, http.StatusNotFound, fixture.response(t, endpoint, http.MethodGet, path+"missing/status", supervisorTestToken, "", ""))
	require.Equal(t, http.StatusBadRequest, fixture.response(t, endpoint, http.MethodPost, path+"alpha/restart", supervisorTestToken, "", ""))
	require.Equal(t, http.StatusNotFound, fixture.response(t, endpoint, http.MethodGet, "/internal/supervisor/trigger/config", supervisorTestToken, "", ""))

	pid := triggerConsumerPID(t, fixture, "alpha", alpha.PID)
	require.NoError(t, syscall.Kill(pid, syscall.SIGTERM))
	recovered := awaitSupervisorTrigger(t, fixture, endpoint, "alpha", "ready", alpha.Generation)
	requireTriggerReaped(t, alpha.PID, pid)
	require.Equal(t, bravo, fixture.cli(t, endpoint, "status").Triggers["bravo"])
	require.Equal(t, core, fixture.cli(t, endpoint, "status").Core)
	protectTriggerFixture(t, fixture, process, "alpha", recovered)

	restart := fixture.cli(t, endpoint, "restart-trigger", "alpha", "--request-id", "same-key")
	rolled := awaitSupervisorTrigger(t, fixture, endpoint, "alpha", "ready", recovered.Generation)
	require.Equal(t, restart.OperationRevision, fixture.cli(t, endpoint, "restart-trigger", "alpha", "--request-id", "same-key").OperationRevision)
	peerRestart := fixture.cli(t, endpoint, "restart-trigger", "bravo", "--request-id", "same-key")
	require.Greater(t, peerRestart.OperationRevision, restart.OperationRevision)
	bravo = awaitSupervisorTrigger(t, fixture, endpoint, "bravo", "ready", bravo.Generation)
	protectTriggerFixture(t, fixture, process, "alpha", rolled)
	protectTriggerFixture(t, fixture, process, "bravo", bravo)

	fixture.stall.Store(true)
	fixture.cli(t, endpoint, "restart-core", "--request-id", "roll-core")
	require.Equal(t, http.StatusServiceUnavailable, fixture.response(t, endpoint, http.MethodGet, "/readyz", "", "", ""))
	for _, account := range []string{"alpha", "bravo"} {
		writeSupervisorTriggerEvent(t, fixture, account)
	}
	require.Eventually(t, func() bool {
		return supervisorTriggerBacklog(t, fixture, endpoint, "alpha") == 1 &&
			supervisorTriggerBacklog(t, fixture, endpoint, "bravo") == 1
	}, 5*time.Second, 50*time.Millisecond, "both Triggers must retain pending delivery during the Core outage")
	fixture.stall.Store(false)
	core = fixture.await(t, endpoint, "ready", core.Generation).Core
	require.Eventually(t, func() bool {
		return supervisorTriggerBacklog(t, fixture, endpoint, "alpha") == 0 &&
			supervisorTriggerBacklog(t, fixture, endpoint, "bravo") == 0
	}, 8*time.Second, 50*time.Millisecond)
	coreMessages := fixtureHTTPBody(t, endpoint+"/apis/core/v1/trigger-messages")
	require.Equal(t, 1, strings.Count(coreMessages, `"sourceMessageId":"pending-alpha"`))
	require.Equal(t, 1, strings.Count(coreMessages, `"sourceMessageId":"pending-bravo"`))
	current := fixture.cli(t, endpoint, "status")
	require.Equal(t, rolled, current.Triggers["alpha"])
	require.Equal(t, bravo, current.Triggers["bravo"])
	require.False(t, current.Degraded)

	alphaConsumer := triggerConsumerPID(t, fixture, "alpha", rolled.PID)
	bravoConsumer := triggerConsumerPID(t, fixture, "bravo", bravo.PID)
	stopped := fixture.cli(t, endpoint, "stop-trigger", "alpha")
	require.False(t, stopped.Triggers["alpha"].Enabled)
	require.Equal(t, stopped.Revision, fixture.cli(t, endpoint, "stop-trigger", "alpha").Revision)
	awaitSupervisorTrigger(t, fixture, endpoint, "alpha", "stopped", "")
	requireTriggerReaped(t, rolled.PID, alphaConsumer)
	require.Equal(t, bravo, fixture.cli(t, endpoint, "status").Triggers["bravo"])
	stopSupervisorFixture(t, process, endpoint)
	requireTriggerReaped(t, bravo.PID, bravoConsumer)
	requireCoreReaped(t, core)

	replacement, sameEndpoint := fixture.start(t, strings.TrimPrefix(endpoint, "http://"), 15*time.Second)
	require.Equal(t, endpoint, sameEndpoint)
	bravo = awaitSupervisorTrigger(t, fixture, endpoint, "bravo", "ready", bravo.Generation)
	bravoConsumer = triggerConsumerPID(t, fixture, "bravo", bravo.PID)
	require.False(t, fixture.cli(t, endpoint, "status").Triggers["alpha"].Enabled)
	require.Equal(t, restart.OperationRevision, fixture.cli(t, endpoint, "restart-trigger", "alpha", "--request-id", "same-key").OperationRevision)
	fixture.cli(t, endpoint, "start-trigger", "alpha")
	alpha = awaitSupervisorTrigger(t, fixture, endpoint, "alpha", "ready", rolled.Generation)
	protectTriggerFixture(t, fixture, process, "alpha", alpha)
	alphaConsumer = triggerConsumerPID(t, fixture, "alpha", alpha.PID)
	fixture.cli(t, endpoint, "stop")
	fixture.await(t, endpoint, "stopped", "")
	requireTriggerReaped(t, alpha.PID, alphaConsumer)
	requireTriggerReaped(t, bravo.PID, bravoConsumer)
	stopSupervisorFixture(t, replacement, endpoint)
	fixture.checkMassd(t)
}

func TestSupervisorDWSStopRetainsPending(t *testing.T) {
	fixture := newSupervisorFixture(t)
	flags := prepareSupervisorTriggerFixtures(t, fixture)
	process, endpoint := fixture.start(t, "127.0.0.1:0", 20*time.Second, flags[:2]...)
	core := fixture.await(t, endpoint, "ready", "").Core
	alpha := awaitSupervisorTrigger(t, fixture, endpoint, "alpha", "ready", "")
	protectTriggerFixture(t, fixture, process, "alpha", alpha)
	consumer := triggerConsumerPID(t, fixture, "alpha", alpha.PID)

	fixture.stall.Store(true)
	fixture.cli(t, endpoint, "restart-core", "--request-id", "hold-pending")
	require.Equal(t, http.StatusServiceUnavailable, fixture.response(t, endpoint, http.MethodGet, "/readyz", "", "", ""))
	writeSupervisorTriggerEvent(t, fixture, "alpha")
	require.Eventually(t, func() bool { return supervisorTriggerBacklog(t, fixture, endpoint, "alpha") == 1 }, 5*time.Second, 50*time.Millisecond)
	fixture.cli(t, endpoint, "stop-trigger", "alpha")
	awaitSupervisorTrigger(t, fixture, endpoint, "alpha", "stopped", "")
	requireTriggerReaped(t, alpha.PID, consumer)
	require.Eventually(t, func() bool {
		return strings.Contains(readFixtureFile(t, process.logs), "pending SQLite submissions retained")
	}, 5*time.Second, 50*time.Millisecond)
	require.FileExists(t, filepath.Join(fixture.dir, "deployment", "triggers", "alpha", "trigger.sqlite"))

	fixture.stall.Store(false)
	core = fixture.await(t, endpoint, "ready", core.Generation).Core
	fixture.cli(t, endpoint, "start-trigger", "alpha")
	restarted := awaitSupervisorTrigger(t, fixture, endpoint, "alpha", "ready", alpha.Generation)
	protectTriggerFixture(t, fixture, process, "alpha", restarted)
	consumer = triggerConsumerPID(t, fixture, "alpha", restarted.PID)
	require.Eventually(t, func() bool { return supervisorTriggerBacklog(t, fixture, endpoint, "alpha") == 0 }, 8*time.Second, 50*time.Millisecond)
	require.Equal(t, 1, strings.Count(fixtureHTTPBody(t, endpoint+"/apis/core/v1/trigger-messages"), `"sourceMessageId":"pending-alpha"`))
	stopSupervisorFixture(t, process, endpoint)
	requireTriggerReaped(t, restarted.PID, consumer)
	requireCoreReaped(t, core)
	fixture.checkMassd(t)
}

func TestSupervisorGitHubFailureIsolatesDWSAndCore(t *testing.T) {
	fixture := newSupervisorFixture(t)
	fixture.binary = os.Getenv("SUPERAGENT_CORE_CLOCK")
	require.NotEmpty(t, fixture.binary, "provide the instrumented Core binary")
	var failing atomic.Bool
	var notifications atomic.Int32
	const githubToken = "loopback-fixture-credential"
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "Bearer "+githubToken || failing.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/user":
			_, _ = io.WriteString(w, `{"id":99}`)
		case "/notifications":
			notifications.Add(1)
			_, _ = io.WriteString(w, `[]`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(provider.Close)
	fixture.childEnv = []string{"MASS_FIXTURE_GITHUB_ADDR=" + provider.Listener.Addr().String()}
	seed := filepath.Join(fixture.dir, "github.yaml")
	corefixture.WriteFile(t, filepath.Join(fixture.dir, "github.token"), githubToken)
	corefixture.WriteFile(t, seed, "auth: {tokenFile: ./github.token}\n")
	flags := prepareSupervisorTriggerFixtures(t, fixture)
	process, endpoint := fixture.start(t, "127.0.0.1:0", 15*time.Second, append(flags[:2], "--trigger", "github:github:"+seed)...)
	core := fixture.await(t, endpoint, "ready", "").Core
	dws := awaitSupervisorTrigger(t, fixture, endpoint, "alpha", "ready", "")
	github := awaitSupervisorTrigger(t, fixture, endpoint, "github", "ready", "")
	protectTriggerFixture(t, fixture, process, "alpha", dws)
	protectManagedFixture(t, process, github.PID, github.PID)
	require.Eventually(t, func() bool { return notifications.Load() > 0 }, 8*time.Second, 50*time.Millisecond)
	require.FileExists(t, filepath.Join(fixture.dir, "deployment", "triggers", "github", "trigger.sqlite"))

	failing.Store(true)
	fixture.cli(t, endpoint, "restart-trigger", "github", "--request-id", "provider-failure")
	awaitSupervisorTrigger(t, fixture, endpoint, "github", "backoff", "")
	awaitManagedExit(t, github.PID)
	status := fixture.cli(t, endpoint, "status")
	require.Equal(t, core, status.Core)
	require.Equal(t, dws, status.Triggers["alpha"])
	require.True(t, status.Degraded)

	failing.Store(false)
	replacement := awaitSupervisorTrigger(t, fixture, endpoint, "github", "ready", github.Generation)
	protectManagedFixture(t, process, replacement.PID, replacement.PID)
	dwsChild := triggerConsumerPID(t, fixture, "alpha", dws.PID)
	stopSupervisorFixture(t, process, endpoint)
	requireTriggerReaped(t, dws.PID, dwsChild)
	awaitManagedExit(t, replacement.PID)
	requireCoreReaped(t, core)
	fixture.checkMassd(t)
}

func TestSupervisorTriggerConfigIsolated(t *testing.T) {
	fixture := newSupervisorFixture(t)
	process, endpoint := fixture.start(t, "127.0.0.1:0", 15*time.Second, prepareSupervisorTriggerFixtures(t, fixture)...)
	core := fixture.await(t, endpoint, "ready", "").Core
	alpha := awaitSupervisorTrigger(t, fixture, endpoint, "alpha", "ready", "")
	bravo := awaitSupervisorTrigger(t, fixture, endpoint, "bravo", "ready", "")
	protectTriggerFixture(t, fixture, process, "alpha", alpha)
	protectTriggerFixture(t, fixture, process, "bravo", bravo)
	initial := readSupervisorTriggerConfig(t, fixture, endpoint, "alpha")
	peer := readSupervisorTriggerConfig(t, fixture, endpoint, "bravo")
	require.EqualValues(t, 1, initial.AppliedRevision)
	require.EqualValues(t, 1, peer.AppliedRevision)
	path := supervisor.APIPrefix + "/components/triggers/alpha/config"
	statuses := make(chan int, 2)
	var writers sync.WaitGroup
	for _, prefix := range []string{"first", "second"} {
		writers.Go(func() {
			body, err := json.Marshal(corehttp.ConfigUpdate{ExpectedRevision: &initial.SavedRevision, ConfigYAML: dwsSupervisorYAML("alpha", prefix)})
			if err != nil {
				statuses <- 0
				return
			}
			code, _, err := supervisorTriggerRequest(t.Context(), fixture, endpoint, http.MethodPut, path, body)
			if err != nil {
				statuses <- 0
				return
			}
			statuses <- code
		})
	}
	writers.Wait()
	require.ElementsMatch(t, []int{http.StatusOK, http.StatusConflict}, []int{<-statuses, <-statuses})
	staged := readSupervisorTriggerConfig(t, fixture, endpoint, "alpha")
	require.EqualValues(t, 2, staged.SavedRevision)
	require.EqualValues(t, 1, staged.AppliedRevision)
	require.True(t, staged.PendingRestart)
	require.Equal(t, alpha, fixture.cli(t, endpoint, "status").Triggers["alpha"])

	applied := fixture.cli(t, endpoint, "apply-trigger-config", "alpha", "--expected-revision", "2", "--request-id", "apply-alpha")
	rolled := awaitSupervisorTrigger(t, fixture, endpoint, "alpha", "ready", alpha.Generation)
	require.EqualValues(t, 2, readSupervisorTriggerConfig(t, fixture, endpoint, "alpha").AppliedRevision)
	require.Equal(t, applied.OperationRevision, fixture.cli(t, endpoint, "apply-trigger-config", "alpha", "--expected-revision", "2", "--request-id", "apply-alpha").OperationRevision)
	require.Equal(t, peer, readSupervisorTriggerConfig(t, fixture, endpoint, "bravo"))
	require.Equal(t, bravo, fixture.cli(t, endpoint, "status").Triggers["bravo"])
	require.Equal(t, core, fixture.cli(t, endpoint, "status").Core)
	protectTriggerFixture(t, fixture, process, "alpha", rolled)

	badPath := filepath.Join(fixture.dir, "invalid-profile.yaml")
	require.NoError(t, os.WriteFile(badPath, []byte(dwsSupervisorYAML("broken", "ask")), 0o600))
	output, err := fixture.cliOutput(t, endpoint, "save-trigger-config", "alpha", "--expected-revision", "2", "--file", badPath)
	require.NoError(t, err, "%s", output)
	fixture.cli(t, endpoint, "apply-trigger-config", "alpha", "--expected-revision", "3", "--request-id", "fail-alpha")
	alpha = awaitSupervisorTrigger(t, fixture, endpoint, "alpha", "ready", rolled.Generation)
	failed := readSupervisorTriggerConfig(t, fixture, endpoint, "alpha")
	require.EqualValues(t, 3, failed.SavedRevision)
	require.EqualValues(t, 2, failed.AppliedRevision)
	require.True(t, failed.PendingRestart)
	require.Equal(t, &corehttp.ConfigFailure{Revision: 3, Reason: "startup_failed"}, failed.LastFailure)
	require.Equal(t, bravo, fixture.cli(t, endpoint, "status").Triggers["bravo"])
	require.Equal(t, core, fixture.cli(t, endpoint, "status").Core)

	fixture.cli(t, endpoint, "stop-trigger", "alpha")
	awaitSupervisorTrigger(t, fixture, endpoint, "alpha", "stopped", "")
	require.ErrorIs(t, syscall.Kill(alpha.PID, 0), syscall.ESRCH)
	triggerState := filepath.Join(fixture.dir, "deployment", "triggers")
	alias := filepath.Join(triggerState, "alpha", "trigger.sqlite-wal")
	require.NoError(t, os.Symlink(filepath.Join(triggerState, "bravo", "trigger.sqlite"), alias))
	code, _, err := supervisorTriggerRequest(t.Context(), fixture, endpoint, http.MethodGet, path, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusConflict, code)
	require.NoError(t, os.Remove(alias))
	goodPath := filepath.Join(fixture.dir, "updated.yaml")
	require.NoError(t, os.WriteFile(goodPath, []byte(dwsSupervisorYAML("alpha", "fixed")), 0o600))
	output, err = fixture.cliOutput(t, endpoint, "save-trigger-config", "alpha", "--expected-revision", "3", "--file", goodPath)
	require.NoError(t, err, "%s", output)
	offline := readSupervisorTriggerConfig(t, fixture, endpoint, "alpha")
	require.EqualValues(t, 4, offline.SavedRevision)
	require.Zero(t, offline.AppliedRevision)
	require.Equal(t, core, fixture.cli(t, endpoint, "status").Core)
	require.Equal(t, bravo, fixture.cli(t, endpoint, "status").Triggers["bravo"])
	stopSupervisorFixture(t, process, endpoint)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, fixture.binary, "trigger-config", "save", "alpha", "--state-dir",
		filepath.Join(fixture.dir, "deployment"), "--expected-revision", "4", "--file", goodPath)
	command.Dir, command.Env, command.WaitDelay = fixture.dir, fixture.environment(), time.Second
	output, err = command.CombinedOutput()
	require.NoError(t, err, "%s", output)
	require.NoError(t, json.Unmarshal(output, &offline))
	require.EqualValues(t, 5, offline.SavedRevision)
	require.Zero(t, offline.AppliedRevision)
}

func prepareSupervisorTriggerFixtures(t *testing.T, fixture *supervisorFixture) []string {
	t.Helper()
	dws := os.Getenv("SUPERAGENT_CUTOVER_DWS")
	if dws == "" && os.Getenv("MASS_OFFLINE_FIXTURES") != "" {
		dws = filepath.Join(os.Getenv("MASS_OFFLINE_FIXTURES"), "testdws")
	}
	require.NotEmpty(t, dws, "provide a revision-matched SUPERAGENT_CUTOVER_DWS or MASS_OFFLINE_FIXTURES")
	dws, err := filepath.Abs(dws)
	require.NoError(t, err)
	require.FileExists(t, dws)
	require.NoError(t, os.Symlink(dws, filepath.Join(fixture.dir, "testdws")))
	const script = `#!/bin/sh
want_profile=
for arg do
  if [ "$want_profile" = yes ]; then
    export DWS_FIXTURE_PROFILE="$arg"
    export DWS_FIXTURE_INPUT="$HOME/feed-$arg"
    export DWS_FIXTURE_PID="$HOME/pid-$arg"
    export DWS_FIXTURE_MODE=feed
    if [ "$arg" = corp:broken ]; then export DWS_FIXTURE_IDENTITY=mismatch; fi
    break
  fi
  if [ "$arg" = --profile ]; then want_profile=yes; fi
done
if [ "$1" = event ] && [ "$2" = consume ] && [ -d "$DWS_FIXTURE_INPUT-$3" ]; then
  export DWS_FIXTURE_INPUT="$DWS_FIXTURE_INPUT-$3"
fi
if [ -f "$HOME/hold-dws-version" ]; then
  if [ "$1" = event ] && [ "$2" = consume ] && [ "$3" != --help ]; then
    printf '%s\n' "$$" > "$HOME/dws-consume-entered"
  fi
  export DWS_FIXTURE_VERSION_RECEIPT="$HOME/dws-version.json"
fi
exec "$HOME/testdws" "$@"
`
	require.NoError(t, os.WriteFile(filepath.Join(fixture.dir, "dws"), []byte(script), 0o700))
	var flags []string
	for _, id := range []string{"alpha", "bravo"} {
		seed := filepath.Join(fixture.dir, id+".yaml")
		require.NoError(t, os.WriteFile(seed, []byte(dwsSupervisorYAML(id, "ask")), 0o600))
		require.NoError(t, os.Mkdir(filepath.Join(fixture.dir, "feed-corp:"+id), 0o700))
		flags = append(flags, "--trigger", id+":dws:"+seed)
	}
	return flags
}

func dwsSupervisorYAML(account, prefix string) string {
	return fmt.Sprintf("profile: corp:%s\nselfChat:\n  match:\n    - prefix: %q\n", account, prefix)
}

func writeSupervisorTriggerEvent(t *testing.T, fixture *supervisorFixture, account string) {
	t.Helper()
	data := fmt.Appendf(nil, `{"type":"user_im_message_receive_o2o","message_id":"pending-%s","conversation_id":"CID:a/b%%","sender_open_dingtalk_id":"self","content":"ask after Core restart","event_time":1794761143211}`, account)
	dir := filepath.Join(fixture.dir, "feed-corp:"+account)
	temp := filepath.Join(dir, "next.json")
	require.NoError(t, os.WriteFile(temp, data, 0o600))
	require.NoError(t, os.Rename(temp, filepath.Join(dir, "event-001.json")))
}

func supervisorTriggerRequest(ctx context.Context, fixture *supervisorFixture, endpoint, method, path string, body []byte) (int, []byte, error) {
	request, err := http.NewRequestWithContext(ctx, method, endpoint+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	request.Header.Set("Authorization", "Bearer "+supervisorTestToken)
	request.Header.Set("Content-Type", "application/json")
	response, err := fixture.client.Do(request)
	if err != nil {
		return 0, nil, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	return response.StatusCode, data, err
}

func awaitSupervisorTrigger(t *testing.T, fixture *supervisorFixture, endpoint, id, state, previous string) supervisor.TriggerStatus {
	t.Helper()
	var status supervisor.Status
	require.Eventually(t, func() bool {
		code, data, err := supervisorTriggerRequest(t.Context(), fixture, endpoint, http.MethodGet, supervisor.APIPrefix+"/status", nil)
		if err != nil || code != http.StatusOK || json.Unmarshal(data, &status) != nil {
			return false
		}
		trigger := status.Triggers[id]
		return trigger.State == state && (previous == "" || trigger.Generation != previous)
	}, 12*time.Second, 30*time.Millisecond, "Trigger %s did not reach %s", id, state)
	trigger := status.Triggers[id]
	t.Logf("Trigger %s: state=%s generation=%s pid=%d", id, trigger.State, trigger.Generation, trigger.PID)
	return trigger
}

func supervisorTriggerBacklog(t *testing.T, fixture *supervisorFixture, endpoint, id string) int {
	path := supervisor.APIPrefix + "/components/triggers/" + id + "/status"
	code, data, err := supervisorTriggerRequest(t.Context(), fixture, endpoint, http.MethodGet, path, nil)
	var status supervisor.TriggerStatus
	var observation struct{ Backlog int }
	if err != nil || code != http.StatusOK || json.Unmarshal(data, &status) != nil ||
		json.Unmarshal(status.Observation, &observation) != nil {
		return -1
	}
	return observation.Backlog
}

func readSupervisorTriggerConfig(t *testing.T, fixture *supervisorFixture, endpoint, id string) corehttp.ConfigView {
	t.Helper()
	output, err := fixture.cliOutput(t, endpoint, "trigger-config", id)
	require.NoError(t, err, "%s", output)
	var view corehttp.ConfigView
	require.NoError(t, json.Unmarshal(output, &view))
	return view
}

func triggerConsumerPID(t *testing.T, fixture *supervisorFixture, account string, group int) int {
	t.Helper()
	data := readFixtureFile(t, filepath.Join(fixture.dir, "pid-corp:"+account))
	pid, err := strconv.Atoi(strings.TrimSpace(data))
	require.NoError(t, err)
	require.Greater(t, pid, 1)
	pgid, err := syscall.Getpgid(pid)
	require.NoError(t, err)
	require.Equal(t, group, pgid)
	return pid
}

func protectTriggerFixture(t *testing.T, fixture *supervisorFixture, process *fixtureProcess, account string, status supervisor.TriggerStatus) {
	t.Helper()
	protectManagedFixture(t, process, status.PID, status.PID)
	protectManagedFixture(t, process, triggerConsumerPID(t, fixture, account, status.PID), status.PID)
}

func requireTriggerReaped(t *testing.T, group, child int) {
	t.Helper()
	require.ErrorIs(t, syscall.Kill(group, 0), syscall.ESRCH)
	require.ErrorIs(t, syscall.Kill(child, 0), syscall.ESRCH)
	require.ErrorIs(t, syscall.Kill(-group, 0), syscall.ESRCH)
}
