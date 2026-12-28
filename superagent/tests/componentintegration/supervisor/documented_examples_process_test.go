package supervisor_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testenv"
	"github.com/zoumo/mass/superagent/supervisor"
)

const (
	exampleDWSDirect = "user_im_message_receive_o2o_all"
	exampleDWSSelf   = "user_im_message_receive_o2o"
)

func TestSupervisorDocumentedExamples(t *testing.T) {
	fixture := newSupervisorFixture(t)
	fixture.binary = os.Getenv("SUPERAGENT_CORE_CLOCK")
	require.True(t, filepath.IsAbs(fixture.binary), "requires the revision-matched loopback GitHub fixture")
	require.FileExists(t, fixture.binary)
	superagent := filepath.Join("..", "..", "..")
	core := readFixtureFile(t, filepath.Join(superagent, "core.bootstrap.example.yaml"))
	dws := readFixtureFile(t, filepath.Join(superagent, "triggers", "pkg", "config.example.yaml"))
	github := readFixtureFile(t, filepath.Join(superagent, "triggers", "github.config.example.yaml"))
	require.Equal(t, 1, strings.Count(dws, "CORP_ID:USER_ID"))
	corePath := filepath.Join(fixture.dir, "example-core.yaml")
	dwsPath := filepath.Join(fixture.dir, "alpha.yaml")
	githubPath := filepath.Join(fixture.dir, "example-github.yaml")
	flags := prepareSupervisorTriggerFixtures(t, fixture)
	feed := filepath.Join(fixture.dir, "feed-corp:alpha-"+exampleDWSSelf)
	require.NoError(t, os.Mkdir(feed, 0o700))
	corefixture.WriteFile(t, corePath, core+fmt.Sprintf("\nmassd:\n  endpoint: %q\n  tokenFile: ./mass.token\n", fixture.massEndpoint))
	corefixture.WriteFile(t, dwsPath, strings.Replace(dws, "CORP_ID:USER_ID", "corp:alpha", 1))
	corefixture.WriteFile(t, githubPath, github)
	require.Equal(t, github, readFixtureFile(t, githubPath))

	credential := rand.Text() + rand.Text()
	require.NoError(t, os.Mkdir(filepath.Join(fixture.dir, "secrets"), 0o700))
	corefixture.WriteFile(t, filepath.Join(fixture.dir, "secrets", "github.token"), credential)
	var identity, notifications atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "Bearer "+credential {
			response.WriteHeader(http.StatusUnauthorized)
			return
		}
		response.Header().Set("Content-Type", "application/json")
		switch request.Method + " " + request.URL.Path {
		case "GET /user":
			identity.Add(1)
			_, _ = io.WriteString(response, `{"id":99,"login":"offline-example"}`)
		case "GET /notifications":
			notifications.Add(1)
			_, _ = io.WriteString(response, `[]`)
		default:
			response.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(provider.Close)
	fixture.childEnv = []string{"MASS_FIXTURE_GITHUB_ADDR=" + provider.Listener.Addr().String()}
	process, endpoint := fixture.startUsingCoreConfig(t, "127.0.0.1:0", 15*time.Second, corePath,
		append(flags[:2], "--trigger", "github:github:"+githubPath)...)
	coreStatus := fixture.await(t, endpoint, "ready", "").Core
	dwsStatus := awaitSupervisorTrigger(t, fixture, endpoint, "alpha", "ready", "")
	protectManagedFixture(t, process, dwsStatus.PID, dwsStatus.PID)
	consumers := awaitDocumentedDWSConsumers(t, fixture, process, endpoint, dwsStatus)
	githubStatus := awaitSupervisorTrigger(t, fixture, endpoint, "github", "ready", "")
	protectManagedFixture(t, process, githubStatus.PID, githubStatus.PID)
	require.Equal(t, http.StatusOK, fixture.response(t, endpoint, http.MethodGet, "/readyz", "", "", ""))
	output, err := fixture.cliOutput(t, endpoint, "core-config")
	require.NoError(t, err)
	var config corehttp.ConfigView
	require.NoError(t, json.Unmarshal(output, &config))
	require.EqualValues(t, 1, config.AppliedRevision)
	require.Contains(t, config.ConfigYAML, "runtimeRef: claude")
	require.Contains(t, config.ConfigYAML, "runtimeRef: codex")
	require.Contains(t, config.ConfigYAML, "name: default")
	require.Contains(t, readSupervisorTriggerConfig(t, fixture, endpoint, "github").ConfigYAML, "example-org/example-sdk")
	require.Contains(t, readSupervisorTriggerConfig(t, fixture, endpoint, "alpha").ConfigYAML, "corp:alpha")
	require.Eventually(t, func() bool { return identity.Load() > 0 && notifications.Load() > 0 }, 10*time.Second, 30*time.Millisecond)
	triggerToken := strings.TrimSpace(readFixtureFile(t, filepath.Join(fixture.dir, "deployment", "core", "credentials", "triggers.token")))
	for _, example := range []struct{ kind, path, receipt string }{
		{"dws", dwsPath, "contract_checked"},
		{"github", githubPath, "notifications_checked"},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		command := exec.CommandContext(ctx, fixture.binary, "triggers", example.kind, "check", "--config", example.path)
		command.Dir = fixture.dir
		command.Env = append(append(fixture.environment(), fixture.childEnv...),
			"SUPERAGENT_CORE_ENDPOINT="+endpoint, "SUPERAGENT_TRIGGER_TOKEN="+triggerToken)
		output, err := command.CombinedOutput()
		cancel()
		require.NoError(t, err, "%s example check: %s", example.kind, output)
		var result struct{ Status string }
		require.NoError(t, json.Unmarshal(output, &result))
		require.Equal(t, example.receipt, result.Status)
	}

	event := `{"type":"user_im_message_receive_o2o","message_id":"docs-dws-example","conversation_id":"CID:a/b%","sender_open_dingtalk_id":"self","content":"记录 offline documentation example","event_time":1794761143211}`
	corefixture.WriteFile(t, filepath.Join(feed, "pending.json"), event)
	require.NoError(t, os.Rename(filepath.Join(feed, "pending.json"), filepath.Join(feed, "event-001.json")))
	require.Eventually(t, func() bool {
		code, data, err := supervisorTriggerRequest(t.Context(), fixture, endpoint, http.MethodGet, "/apis/core/v1/trigger-messages", nil)
		return err == nil && code == http.StatusOK && strings.Contains(string(data), `"sourceMessageId":"docs-dws-example"`)
	}, 8*time.Second, 30*time.Millisecond)
	stopSupervisorFixture(t, process, endpoint)
	requireCoreReaped(t, coreStatus)
	for _, consumer := range consumers {
		requireTriggerReaped(t, dwsStatus.PID, consumer)
	}
	requireCoreReaped(t, githubStatus.CoreStatus)
	requireLifecycleGroupsGone(t, process.cmd.Process.Pid, coreStatus.PID, dwsStatus.PID, githubStatus.PID)
	requireDeploymentReleased(t, filepath.Join(fixture.dir, "deployment"), endpoint)
	fixture.checkMassd(t)
	t.Log("document examples: Core original session bootstrap plus explicit private MASS; DWS profile substituted with offline events; GitHub YAML byte-identical with synthetic token and loopback upstream")
}

func awaitDocumentedDWSConsumers(t *testing.T, fixture *supervisorFixture, process *fixtureProcess, endpoint string, generation supervisor.TriggerStatus) map[string]int {
	t.Helper()
	path := supervisor.APIPrefix + "/components/triggers/alpha/status"
	prefix := filepath.Join(fixture.dir, "testdws") + " event consume "
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	type consumerStatus struct {
		ConsumerReady             bool
		ReadyConsumers, Consumers int
	}
	var lastObservation consumerStatus
	for ctx.Err() == nil {
		table, err := testenv.ObserveProcesses(ctx)
		if ctx.Err() != nil {
			break
		}
		require.NoError(t, err)
		consumers := make(map[string]int, 2)
		for _, row := range table {
			args, owned := strings.CutPrefix(row.Entry, prefix)
			if !owned || row.Parent != generation.PID || row.Group != generation.PID {
				continue
			}
			process.rememberDependent(lifecycleProcess{pid: row.PID, parent: row.Parent, group: row.Group, birth: row.Birth, entry: row.Entry})
			event, _, _ := strings.Cut(args, " ")
			require.Contains(t, []string{exampleDWSDirect, exampleDWSSelf}, event)
			require.NotContains(t, consumers, event, "duplicate native consumer")
			consumers[event] = row.PID
		}
		code, data, err := supervisorTriggerRequest(ctx, fixture, endpoint, http.MethodGet, path, nil)
		var status supervisor.TriggerStatus
		if err == nil && code == http.StatusOK && json.Unmarshal(data, &status) == nil {
			require.Equal(t, generation.Generation, status.Generation, "documented DWS generation changed while awaiting native consumers")
			require.Equal(t, generation.PID, status.PID)
			var observation consumerStatus
			if json.Unmarshal(status.Observation, &observation) == nil {
				lastObservation = observation
				if status.State == "ready" && observation.ConsumerReady && observation.ReadyConsumers == 2 && observation.Consumers == 2 &&
					consumers[exampleDWSDirect] > 1 && consumers[exampleDWSSelf] > 1 {
					require.NotEqual(t, consumers[exampleDWSDirect], consumers[exampleDWSSelf])
					t.Logf("documented DWS ready: direct=%d selfChat=%d pgid=%d", consumers[exampleDWSDirect], consumers[exampleDWSSelf], generation.PID)
					return consumers
				}
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(30 * time.Millisecond):
		}
	}
	t.Fatalf("documented DWS did not report two live native consumers: observation=%+v; %v", lastObservation, ctx.Err())
	return nil
}
