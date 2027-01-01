package entrypoints_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

func TestCodexNativeHistoryUsesRuntimeEnvironment(t *testing.T) {
	testNativeHistoryEnvironment(t, "codex", false)
}

func TestClaudeNativeHistoryUsesRuntimeEnvironment(t *testing.T) {
	t.Run("relative_override", func(t *testing.T) { testNativeHistoryEnvironment(t, "claude", false) })
	t.Run("empty_config_uses_effective_home", func(t *testing.T) { testNativeHistoryEnvironment(t, "claude", true) })
}

func testNativeHistoryEnvironment(t *testing.T, kind string, defaultClaudeHome bool) {
	t.Helper()
	for _, scenario := range []string{"runtime_history", "host_only_history"} {
		t.Run(scenario, func(t *testing.T) {
			const hostAnswer, runtimeAnswer = "host A saved answer", "runtime B saved answer"
			const runtimeName = "isolated"
			cwd, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			hostHome, runtimeHome := t.TempDir(), t.TempDir()
			daemonEnv := []string{"HOME=" + hostHome, "MASS_NATIVE_HOST_ONLY=host"}
			evidence := filepath.Join(t.TempDir(), "peer.jsonl")
			env := map[string]string{
				"HOME": runtimeHome, "LOAD_CWD": cwd, "LOAD_EVIDENCE": evidence, "LOAD_PROVIDER": kind, "LOAD_SCOPED": "1",
			}
			id, hostStore, runtimeStore := "native-thread", hostHome, runtimeHome
			directoryKey, directoryValue := "CODEX_HOME", runtimeStore
			if kind == "codex" {
				daemonEnv = append(daemonEnv, "CODEX_HOME="+hostStore)
			} else {
				directoryKey, directoryValue = "CLAUDE_CONFIG_DIR", "runtime-config"
				id = fixture.ClaudeLoadID
				env["LOAD_ID"] = id
				hostStore = filepath.Join(hostHome, ".claude")
				daemonEnv = append(daemonEnv, "CLAUDE_CONFIG_DIR="+hostStore)
				if defaultClaudeHome {
					directoryValue = ""
					runtimeStore = filepath.Join(runtimeHome, ".claude")
				} else {
					runtimeStore = filepath.Join(cwd, directoryValue)
				}
			}
			source := filepath.Join(t.TempDir(), "directory.env")
			writeDirectory := func(value string) {
				require.NoError(t, os.WriteFile(source, []byte("DIRECTORY='"+value+"'\n"), 0o600))
			}
			writeDirectory(directoryValue)

			hostPath := nativeHistoryPath(kind, hostStore, cwd, id)
			runtimePath := nativeHistoryPath(kind, runtimeStore, cwd, id)
			writeNativeHistory(t, kind, hostPath, cwd, id, hostAnswer)
			require.NoError(t, os.MkdirAll(filepath.Dir(runtimePath), 0o700))
			if scenario == "runtime_history" {
				writeNativeHistory(t, kind, runtimePath, cwd, id, runtimeAnswer)
			}

			peer := fixtureBinary(t, "ticket08-load-peer")
			daemon := new(entrypointSuite)
			daemon.SetT(t)
			daemon.prepareDaemon("listen: 127.0.0.1:0\n", 40*time.Second)
			daemon.startDaemon("", append(daemonEnv, "OTEL_TRACES_EXPORTER=none", "OTEL_METRICS_EXPORTER=none")...)
			ctx := fixture.Context(t)
			client := fixture.NewRPCClient(t, daemon.url, "")
			entries := append(testpeer.RuntimeEnv(env), map[string]any{
				"name": directoryKey, "valueFrom": map[string]any{
					"fileKeyRef": map[string]any{"path": source, "key": "DIRECTORY"},
				},
			})
			config := resource.Runtime{Metadata: resource.Metadata{Name: runtimeName}, Spec: resource.RuntimeSpec{
				Type: kind, Config: runtime.Config{"launch": map[string]any{
					"executable": peer,
					"env":        entries,
				}},
			}}
			require.NoError(t, client.CreateRuntime(ctx, config, nil))
			require.NoError(t, client.StartRuntime(ctx, runtimeName, nil))
			writeDirectory(hostStore)
			metadata := resource.Metadata{Namespace: "demo", Name: "imported"}
			spec := resource.SessionSpec{RuntimeRef: runtimeName, Cwd: cwd}
			loaded, err := client.ImportSessionV7(ctx, metadata, spec, id)
			ref := resource.SessionRef{NativeID: id}
			if scenario == "host_only_history" {
				var rejected *runtime.OperationError
				require.ErrorAs(t, err, &rejected)
				require.Equal(t, "import_source_missing", rejected.Reason)
				require.ErrorAs(t, fixture.DiscardResult(client.GetSessionV7(ctx, ref)), &rejected)
				require.Equal(t, "resource_not_found", rejected.Reason)
				require.NoError(t, client.StopRuntime(ctx, runtimeName, nil))
				if kind == "claude" {
					require.NoFileExists(t, evidence, "failed preflight must not start a Claude session")
				} else {
					requireNativeEnvironmentEvidence(t, evidence, "missing", 1, map[string]any{"home": runtimeStore, "method": "thread/read"})
				}
				require.FileExists(t, hostPath)
				return
			}

			require.NoError(t, err)
			require.EqualValues(t, "offline", loaded.Status.State)
			require.Equal(t, id, loaded.Status.Agent.SessionID)
			page, err := client.HistoryV7(ctx, ref, store.HistoryQuery{})
			require.NoError(t, err)
			require.Len(t, page.Events, 2)
			require.Equal(t, &page.Events[1].EventID, page.SyncedEventID)
			history, err := json.Marshal(page.Events)
			require.NoError(t, err)
			require.Contains(t, string(history), runtimeAnswer)
			require.NotContains(t, string(history), hostAnswer)
			require.NoError(t, fixture.DiscardResult(client.CloseSessionV7(ctx, ref, nil)))
			require.NoError(t, client.StopRuntime(ctx, runtimeName, nil))
			writeDirectory(directoryValue)
			require.NoError(t, client.StartRuntime(ctx, runtimeName, nil))

			var resumed rpcwire.SessionV7
			require.NoError(t, fixture.SaveResult(&resumed)(client.ResumeSessionV7(ctx, ref, resource.SessionResumeV7{})))
			require.Equal(t, id, resumed.Status.Agent.SessionID)
			require.Equal(t, loaded.Metadata.CreatedAt, resumed.Metadata.CreatedAt)
			require.NoError(t, fixture.DiscardResult(client.CloseSessionV7(ctx, ref, nil)))
			require.NoError(t, os.Remove(runtimePath))
			err = fixture.DiscardResult(client.ResumeSessionV7(ctx, ref, resource.SessionResumeV7{}))
			var rejected *runtime.OperationError
			require.ErrorAs(t, err, &rejected)
			if kind == "claude" {
				require.Equal(t, resource.SessionReasonRecoveryMissing, rejected.Reason)
			} else {
				require.Equal(t, "unavailable", rejected.Code)
				require.Equal(t, "read_historyfailed", rejected.Reason)
			}
			var offline rpcwire.SessionV7
			require.NoError(t, fixture.SaveResult(&offline)(client.GetSessionV7(ctx, ref)))
			require.Equal(t, events.SessionState("offline"), offline.Status.State)
			var after store.HistoryPage
			require.Eventually(t, func() bool {
				return fixture.SaveResult(&after)(client.HistoryV7(ctx, ref, store.HistoryQuery{})) == nil && len(after.Events) == len(page.Events)+1
			}, 5*time.Second, 10*time.Millisecond, "coverage must reach the history projection")
			require.Equal(t, page.Events, after.Events[:len(page.Events)])
			coverage, ok := after.Events[len(page.Events)].Payload().(events.HistoryCoverage)
			require.True(t, ok)
			if kind == "claude" {
				require.Equal(t, "delivery_boundary_unverified", coverage.Reason)
			} else {
				require.Equal(t, "missing_initial_turns_page", coverage.Reason)
			}
			require.NoError(t, client.StopRuntime(ctx, runtimeName, nil))
			require.FileExists(t, hostPath)
			if kind == "claude" {
				effective := map[string]any{"home": runtimeHome, "configDir": directoryValue, "hostOnly": "host"}
				requireNativeEnvironmentEvidence(t, evidence, "opened", 1, effective)
			} else {
				requireNativeEnvironmentEvidence(t, evidence, "resumed", 1, map[string]any{"home": runtimeStore, "id": id})
				requireNativeEnvironmentEvidence(t, evidence, "missing", 1, map[string]any{"home": runtimeStore, "method": "thread/read"})
			}
		})
	}
}

func nativeHistoryPath(kind, dir, cwd, id string) string {
	if kind == "codex" {
		return filepath.Join(dir, id)
	}
	project := regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(cwd, "-")
	return filepath.Join(dir, "projects", project, id+".jsonl")
}

func writeNativeHistory(t *testing.T, kind, path, cwd, id, answer string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	payload := []byte(answer)
	if kind == "claude" {
		var transcript bytes.Buffer
		rows := fixture.ClaudeLoadRows()
		rows[1]["message"] = map[string]any{"id": "answer", "role": "assistant", "content": []any{map[string]any{"type": "text", "text": answer}}}
		encoder := json.NewEncoder(&transcript)
		for _, row := range rows {
			row["sessionId"], row["cwd"] = id, cwd
			require.NoError(t, encoder.Encode(row))
		}
		payload = transcript.Bytes()
	}
	require.NoError(t, os.WriteFile(path, payload, 0o600))
}

func requireNativeEnvironmentEvidence(t *testing.T, path, event string, expectedCount int, fields map[string]any) {
	t.Helper()
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	count := 0
	scanner := bufio.NewScanner(bytes.NewReader(content))
	for scanner.Scan() {
		var record map[string]any
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &record))
		if record["event"] != event {
			continue
		}
		count++
		for name, value := range fields {
			require.Equal(t, value, record[name], "%s %s", event, name)
		}
	}
	require.NoError(t, scanner.Err())
	require.Equal(t, expectedCount, count, "native %s evidence", event)
}
