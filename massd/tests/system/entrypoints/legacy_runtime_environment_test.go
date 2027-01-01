package entrypoints_test

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

func TestPersistedRuntimeEnvironmentPolicyIsRetired(t *testing.T) {
	for _, mode := range []string{"sqlite", "file"} {
		t.Run(mode, func(t *testing.T) {
			data := t.TempDir()
			ctx := fixture.Context(t)
			meta, err := backend.Open(data, metastore.Config{Backend: mode}, false)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, meta.Close()) })
			type legacy struct {
				kind, policy, binary, scenario string
			}
			peers := []legacy{{"codex", "inherit", mock, "lifecycle-create"}, {"claude", "replace", claudeMock, "question"}}
			workspaces := make(map[string]string)
			evidence := make(map[string]string)
			records := make(map[string]resource.Runtime)
			for _, peer := range peers {
				scenario, work := fixture.NativeScenario(t, peer.kind, peer.scenario)
				workspaces[peer.kind] = work
				workDir := t.TempDir()
				launcher := filepath.Join(workDir, "launch")
				envFile := filepath.Join(workDir, "imported.env")
				evidence[peer.kind] = filepath.Join(workDir, "verified")
				require.NoError(t, os.WriteFile(envFile, []byte("MASS_FROM_FILE='from-file'\nMASS_OVERRIDE='from-file'\n"), 0o600))
				require.NoError(t, os.WriteFile(launcher, []byte(`#!/bin/sh
[ "$MASS_LEGACY_HOST" = inherited ] || exit 71
[ "$MASS_FROM_FILE" = from-file ] || exit 72
[ "$MASS_OVERRIDE" = from-env ] || exit 73
printf 'verified\n' > "$MASS_EVIDENCE" || exit 74
exec "$MASS_AGENT" "$@"
`), 0o700))
				r, err := meta.CreateRuntime(resource.Runtime{
					Metadata: resource.Metadata{Name: "legacy-" + peer.kind},
					Spec: resource.RuntimeSpec{Type: peer.kind, Config: runtime.Config{"launch": map[string]any{
						"executable": launcher, "scenario": scenario, "contextSampling": runtime.ContextSamplingDisabled,
						"envFrom": []any{map[string]any{"fileRef": map[string]any{"path": envFile}}},
						"env": testpeer.RuntimeEnv(map[string]string{
							"CLAUDE_CONFIG_DIR": t.TempDir(),
							"MASS_EVIDENCE":     evidence[peer.kind],
							"MASS_AGENT":        peer.binary,
							"MASS_OVERRIDE":     "from-env",
						}),
					}}},
					Status: resource.RuntimeStatus{State: "stopped"},
				})
				require.NoError(t, err)
				r.Spec.Config["envPolicy"] = peer.policy
				records[r.Metadata.Name] = r
			}
			untouched, err := meta.CreateRuntime(resource.Runtime{
				Metadata: resource.Metadata{Name: "untouched"},
				Spec:     resource.RuntimeSpec{Type: "codex", Config: runtime.Config{}},
				Status:   resource.RuntimeStatus{State: "stopped"},
			})
			require.NoError(t, err)
			untouched.Spec.Config["envPolicy"] = "replace"
			untouched.Spec.Config["unrecognized"] = true
			records[untouched.Metadata.Name] = untouched
			require.NoError(t, meta.Close())
			seedLegacyRuntimeRecords(t, mode, data, records)

			daemonEnv := []string{
				"HOME=" + t.TempDir(), "CODEX_HOME=" + t.TempDir(), "MASS_LEGACY_HOST=inherited",
				"OTEL_TRACES_EXPORTER=none", "OTEL_METRICS_EXPORTER=none",
			}
			client, _, stop := defaultRuntimeDaemon(t, mode, data, daemonEnv)
			var listed resource.RuntimePage
			require.NoError(t, client.ListRuntimes(ctx, resource.RuntimeQuery{}, &listed))
			byName := make(map[string]resource.Runtime, len(listed.Items))
			for _, item := range listed.Items {
				byName[item.Metadata.Name] = item
			}
			for _, peer := range peers {
				name := "legacy-" + peer.kind
				require.Equal(t, peer.policy, byName[name].Spec.Config["envPolicy"])
			}
			require.Equal(t, "replace", byName["untouched"].Spec.Config["envPolicy"])
			require.Equal(t, true, byName["untouched"].Spec.Config["unrecognized"])

			var readUntouched resource.Runtime
			require.NoError(t, client.GetRuntime(ctx, "untouched", &readUntouched))
			require.Equal(t, "replace", readUntouched.Spec.Config["envPolicy"])
			require.Equal(t, true, readUntouched.Spec.Config["unrecognized"])

			for _, peer := range peers {
				name := "legacy-" + peer.kind
				var read resource.Runtime
				require.NoError(t, client.GetRuntime(ctx, name, &read))
				require.Equal(t, peer.policy, read.Spec.Config["envPolicy"])
			}

			// Reading and listing must preserve the legacy keys without rewriting disk.
			persistedAfterRead := readLegacyRuntimeRecords(t, mode, data)
			for name, want := range records {
				require.Equal(t, want, persistedAfterRead[name])
			}

			for _, peer := range peers {
				name := "legacy-" + peer.kind
				var read resource.Runtime
				require.NoError(t, client.GetRuntime(ctx, name, &read))

				// Starting a runtime with persisted legacy envPolicy must fail before spawning the agent process.
				require.ErrorContains(t, client.StartRuntime(ctx, name, nil), "invalid_argument")
				_, statErr := os.Stat(evidence[peer.kind])
				require.ErrorIs(t, statErr, fs.ErrNotExist)

				// Updating while retaining the legacy key must also be rejected.
				require.ErrorContains(t, client.UpdateRuntime(ctx, name, read.Spec, nil), "invalid_argument")

				cleanSpec := read.Spec
				cleanSpec.Config = maps.Clone(read.Spec.Config)
				delete(cleanSpec.Config, "envPolicy")
				var updated resource.Runtime
				require.NoError(t, client.UpdateRuntime(ctx, name, cleanSpec, &updated))
				require.NotContains(t, updated.Spec.Config, "envPolicy")
				require.Equal(t, records[name].Metadata.Generation+1, updated.Metadata.Generation)
			}

			require.ErrorContains(t, client.UpdateRuntime(ctx, "untouched", resource.RuntimeSpec{
				Type: "codex", Config: runtime.Config{"unrecognized": true},
			}, nil), "invalid_argument")
			stop()

			// Restart the daemon and verify persisted config, runtime behavior, and untouched records.
			client, _, stop = defaultRuntimeDaemon(t, mode, data, daemonEnv)
			var restartedList resource.RuntimePage
			require.NoError(t, client.ListRuntimes(ctx, resource.RuntimeQuery{}, &restartedList))
			restartedByName := make(map[string]resource.Runtime, len(restartedList.Items))
			for _, item := range restartedList.Items {
				restartedByName[item.Metadata.Name] = item
			}
			for _, peer := range peers {
				name := "legacy-" + peer.kind
				var read resource.Runtime
				require.NoError(t, client.GetRuntime(ctx, name, &read))
				require.NotContains(t, read.Spec.Config, "envPolicy")
				require.NotContains(t, restartedByName[name].Spec.Config, "envPolicy")

				require.NoError(t, client.StartRuntime(ctx, name, nil))
				if peer.kind == "claude" {
					var opened rpcwire.SessionV7
					require.NoError(t, fixture.SaveResult(&opened)(client.CreateSessionV7(ctx, resource.Session{
						Metadata: resource.Metadata{Namespace: "demo", Name: "legacy"},
						Spec:     resource.SessionSpec{RuntimeRef: name, SessionSpec: runtime.SessionSpec{Cwd: workspaces[peer.kind]}},
					})))
					require.NoError(t, fixture.DiscardResult(client.CloseSessionV7(ctx, resource.SessionRef{NativeID: opened.Status.Agent.SessionID}, nil)))
				}
				verified, err := os.ReadFile(evidence[peer.kind])
				require.NoError(t, err)
				require.Equal(t, "verified\n", string(verified))
				require.NoError(t, client.StopRuntime(ctx, name, nil))
			}
			var restartedUntouched resource.Runtime
			require.NoError(t, client.GetRuntime(ctx, "untouched", &restartedUntouched))
			require.Equal(t, untouched, restartedUntouched)
			stop()

			persisted := readLegacyRuntimeRecords(t, mode, data)
			require.NotContains(t, persisted["legacy-codex"].Spec.Config, "envPolicy")
			require.NotContains(t, persisted["legacy-claude"].Spec.Config, "envPolicy")
			require.Equal(t, untouched, persisted["untouched"])
		})
	}
}

func seedLegacyRuntimeRecords(t *testing.T, mode, data string, records map[string]resource.Runtime) {
	t.Helper()
	if mode == "sqlite" {
		db := legacyRuntimeFixtureDB(t, data)
		defer func() { require.NoError(t, db.Close()) }()
		for name, record := range records {
			payload, err := json.Marshal(record)
			require.NoError(t, err)
			result, err := db.ExecContext(t.Context(), "UPDATE runtime SET payload = ? WHERE name = ?", payload, name)
			require.NoError(t, err)
			count, err := result.RowsAffected()
			require.NoError(t, err)
			require.EqualValues(t, 1, count)
		}
		return
	}
	var content bytes.Buffer
	encoder := json.NewEncoder(&content)
	for _, record := range records {
		require.NoError(t, encoder.Encode(record))
	}
	require.NoError(t, os.WriteFile(filepath.Join(data, "runtime.jsonl"), content.Bytes(), 0o600))
}

func readLegacyRuntimeRecords(t *testing.T, mode, data string) map[string]resource.Runtime {
	t.Helper()
	records := make(map[string]resource.Runtime)
	put := func(payload []byte) {
		var record resource.Runtime
		require.NoError(t, json.Unmarshal(payload, &record))
		records[record.Metadata.Name] = record
	}
	if mode == "sqlite" {
		db := legacyRuntimeFixtureDB(t, data)
		defer func() { require.NoError(t, db.Close()) }()
		rows, err := db.QueryContext(t.Context(), "SELECT payload FROM runtime")
		require.NoError(t, err)
		defer func() { require.NoError(t, rows.Close()) }()
		for rows.Next() {
			var payload []byte
			require.NoError(t, rows.Scan(&payload))
			put(payload)
		}
		require.NoError(t, rows.Err())
		return records
	}
	dataBytes, err := os.ReadFile(filepath.Join(data, "runtime.jsonl"))
	require.NoError(t, err)
	scanner := bufio.NewScanner(bytes.NewReader(dataBytes))
	for scanner.Scan() {
		put(scanner.Bytes())
	}
	require.NoError(t, scanner.Err())
	return records
}

func legacyRuntimeFixtureDB(t *testing.T, data string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(data, "metadata-authority.sqlite"))
	require.NoError(t, err)
	return db
}
