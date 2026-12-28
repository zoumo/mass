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

const exampleDWSStream = "user_im_message_receive_o2o_all"

type documentedDWSObservation struct {
	ConsumerReady                 bool
	ReadyConsumers, Consumers     int
	Accepted, Unmatched, Rejected int
	OwnDirectFiltered             int
}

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
	consumer := awaitDocumentedDWSConsumer(t, fixture, process, endpoint, dwsStatus, 0, 0, 0)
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
		t.Logf("documented %s check: %s", example.kind, result.Status)
	}

	feed := filepath.Join(fixture.dir, "feed-corp:alpha")
	for index, event := range []struct{ id, conversation, sender, content string }{
		{"docs-dws-wrong-direct-prefix", "CID:other-dm", "peer", "记录 only matches selfChat"},
		{"docs-dws-wrong-self-prefix", "CID:a/b%", "self", "助理 only matches direct"},
		{"docs-dws-outgoing-direct", "CID:other-dm", "self", "助理 outgoing"},
		{"docs-dws-direct", "CID:other-dm", "peer", "助理 offline direct example"},
		{"docs-dws-self", "CID:a/b%", "self", "记录 offline selfChat example"},
	} {
		body := fmt.Sprintf(`{"type":%q,"message_id":%q,"conversation_id":%q,"sender_open_dingtalk_id":%q,"content":%q,"event_time":1794761143211}`,
			exampleDWSStream, event.id, event.conversation, event.sender, event.content)
		pending := filepath.Join(feed, "pending.json")
		corefixture.WriteFile(t, pending, body)
		require.NoError(t, os.Rename(pending, filepath.Join(feed, fmt.Sprintf("event-%03d.json", index+1))))
	}
	require.Equal(t, consumer, awaitDocumentedDWSConsumer(t, fixture, process, endpoint, dwsStatus, 2, 2, 1),
		"both scopes must use the original native consumer")
	code, data, err := supervisorTriggerRequest(t.Context(), fixture, endpoint, http.MethodGet, "/apis/core/v1/trigger-messages", nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, code)
	var page struct {
		Items []struct {
			SourceMessageID string `json:"sourceMessageId"`
			ThreadID        string `json:"threadId"`
		} `json:"items"`
	}
	require.NoError(t, json.Unmarshal(data, &page))
	require.Len(t, page.Items, 2)
	routed := make(map[string]string, len(page.Items))
	for _, item := range page.Items {
		routed[item.SourceMessageID] = item.ThreadID
	}
	require.Equal(t, map[string]string{
		"docs-dws-direct": "dws:alpha:CID%3Aother-dm:docs-dws-direct",
		"docs-dws-self":   "dws:alpha:CID%3Aa%2Fb%25:docs-dws-self",
	}, routed)
	t.Logf("documented DWS: one %s pid=%d pgid=%d birth=%s, both scopes admitted and three controls filtered", exampleDWSStream, consumer.pid, consumer.group, consumer.birth)
	stopSupervisorFixture(t, process, endpoint)
	requireCoreReaped(t, coreStatus)
	requireTriggerReaped(t, dwsStatus.PID, consumer.pid)
	requireCoreReaped(t, githubStatus.CoreStatus)
	requireLifecycleGroupsGone(t, process.cmd.Process.Pid, coreStatus.PID, dwsStatus.PID, githubStatus.PID)
	requireDeploymentReleased(t, filepath.Join(fixture.dir, "deployment"), endpoint)
	fixture.checkMassd(t)
	t.Log("document examples: Core original session bootstrap plus explicit private MASS; DWS profile substituted with offline events; GitHub YAML byte-identical with synthetic token and loopback upstream")
}

func awaitDocumentedDWSConsumer(t *testing.T, fixture *supervisorFixture, process *fixtureProcess, endpoint string, generation supervisor.TriggerStatus, accepted, unmatched, ownDirectFiltered int) lifecycleProcess {
	t.Helper()
	path := supervisor.APIPrefix + "/components/triggers/alpha/status"
	prefix := filepath.Join(fixture.dir, "testdws") + " event consume "
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var lastObservation documentedDWSObservation
	for ctx.Err() == nil {
		table, err := testenv.ObserveProcesses(ctx)
		if ctx.Err() != nil {
			break
		}
		require.NoError(t, err)
		var consumer lifecycleProcess
		for _, row := range table {
			args, owned := strings.CutPrefix(row.Entry, prefix)
			if !owned || args == "--help" {
				continue
			}
			require.Equal(t, generation.PID, row.Parent)
			require.Equal(t, generation.PID, row.Group)
			require.NotEmpty(t, row.Birth)
			observed := lifecycleProcess{pid: row.PID, parent: row.Parent, group: row.Group, birth: row.Birth, entry: row.Entry}
			process.rememberDependent(observed)
			require.Equal(t, exampleDWSStream+" --profile corp:alpha --flatten --format ndjson", args)
			require.Zero(t, consumer.pid, "duplicate native consumer")
			consumer = observed
		}
		code, data, err := supervisorTriggerRequest(ctx, fixture, endpoint, http.MethodGet, path, nil)
		var status supervisor.TriggerStatus
		if err == nil && code == http.StatusOK && json.Unmarshal(data, &status) == nil {
			require.Equal(t, generation.Generation, status.Generation, "documented DWS generation changed while awaiting native consumers")
			require.Equal(t, generation.PID, status.PID)
			var observation documentedDWSObservation
			if json.Unmarshal(status.Observation, &observation) == nil {
				lastObservation = observation
				if status.State == "ready" && observation.ConsumerReady && observation.ReadyConsumers == 1 && observation.Consumers == 1 &&
					observation.Accepted == accepted && observation.Unmatched == unmatched &&
					observation.OwnDirectFiltered == ownDirectFiltered && observation.Rejected == 0 && consumer.pid > 1 {
					return consumer
				}
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(30 * time.Millisecond):
		}
	}
	t.Fatalf("documented DWS did not report one live consumer and expected admissions and filters (%d/%d/%d): observation=%+v; %v",
		accepted, unmatched, ownDirectFiltered, lastObservation, ctx.Err())
	return lifecycleProcess{}
}
