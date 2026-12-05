package compose_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/exporter/mirror"
	"github.com/zoumo/mass/superagent/pkg/core"
)

const (
	exportWorkspace = "10000000-0000-4000-8000-000000000001"
	exportProject   = "10000000-0000-4000-8000-000000000002"
	exportCard      = "10000000-0000-4000-8000-000000000003"
	exportIssue     = "mass-i1"
)

const composeExportSection = `exporter:
  interval: 50ms
  multica:
    binary: ./bin/multica
    workspace: fixture-workspace
    project: "` + exportProject + `"
`

func composeExportCLI(t *testing.T, dir string) {
	t.Helper()
	bin := filepath.Join(dir, "bin")
	require.NoError(t, os.Mkdir(bin, 0o700))
	script := `#!/bin/sh
set -eu
cd "$TEST_COMPOSE_EXPORT_DIR"
printf "%s\n" "$*" >> calls
[ -z "${MULTICA_FIXTURE_OVERRIDE:-}" ] || exit 9
case "$*" in
  "--debug config show")
    if [ -f block ]; then
      printf "%s\n" "$$" > cli.pid
      exec /bin/sleep 60
    fi
    if [ ! -f allow ]; then
      printf "PRIVATE-FIXTURE-CLI-DIAGNOSTIC\n" >&2
      exit 2
    fi
    printf "server_url: https://mirror.example.invalid\n"
    ;;
  "--debug workspace get fixture-workspace --output json")
    printf "%s\n" '{"id":"` + exportWorkspace + `"}'
    ;;
  "--debug --workspace-id ` + exportWorkspace + ` project get ` + exportProject + ` --output json")
    printf "%s\n" '{"id":"` + exportProject + `","workspace_id":"` + exportWorkspace + `"}'
    ;;
  "--debug --workspace-id ` + exportWorkspace + ` issue create "*)
    cat > card-description
    printf "%s\n" '{"id":"` + exportCard + `","workspace_id":"` + exportWorkspace + `","project_id":"` + exportProject + `"}'
    ;;
  *) exit 3 ;;
esac
`
	require.NoError(t, os.WriteFile(filepath.Join(bin, "multica"), []byte(script), 0o700))
}

func composeExporterEnv(dir string) []string {
	return []string{
		"TEST_COMPOSE_EXPORT_DIR=" + dir,
		"MULTICA_FIXTURE_OVERRIDE=must-not-inherit",
		"PATH=" + filepath.Join(dir, "bin") + string(os.PathListSeparator) + os.Getenv("PATH"),
	}
}

func TestComposeExporterCLI(t *testing.T) {
	binary := composeCoreExecutable(t)

	t.Run("omitted", func(t *testing.T) {
		dir := t.TempDir()
		composeExportCLI(t, dir)
		p := startComposeProcess(t, binary, dir, composeFixtureConfig("127.0.0.1:0", false, false), composeExporterEnv(dir)...)
		p.startup(t)
		require.NoError(t, p.cmd.Process.Signal(syscall.SIGTERM))
		require.NoError(t, p.wait(t), readComposeFile(t, p.logs))
		require.NoFileExists(t, filepath.Join(dir, "calls"))
		require.NoDirExists(t, filepath.Join(dir, "exporter-state"))
	})

	t.Run("syncs after retry and retains binding on restart", func(t *testing.T) {
		dir := t.TempDir()
		composeExportCLI(t, dir)
		yaml := composeFixtureConfig("127.0.0.1:0", false, false) + composeExportSection
		env := composeExporterEnv(dir)
		p := startComposeProcess(t, binary, dir, yaml, env...)
		startup := p.startup(t)
		origin, err := url.Parse(startup.Endpoint)
		require.NoError(t, err)
		require.NotEqual(t, "0", origin.Port())
		awaitExportLog(t, p, "Multica target unavailable")
		state := filepath.Join(dir, "exporter-state", "state.sqlite")
		require.NoFileExists(t, state)
		seedComposeExportIssue(t, dir)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "allow"), nil, 0o600))
		awaitExportLog(t, p, `"completed":1`)
		checkComposeExportMeta(t, dir, startup.Endpoint)
		description := readComposeFile(t, filepath.Join(dir, "card-description"))
		require.True(t, mirror.HasSourceMarker(description, mirror.SourceKey("issue", exportIssue)))
		require.NotContains(t, description, startup.Endpoint)
		require.Contains(t, readComposeFile(t, filepath.Join(dir, "calls")), "--title Compose fixture title")
		require.NotContains(t, readComposeFile(t, p.logs), "PRIVATE-FIXTURE-CLI-DIAGNOSTIC")
		require.NoError(t, p.cmd.Process.Signal(syscall.SIGTERM))
		require.NoError(t, p.wait(t), readComposeFile(t, p.logs))
		require.Equal(t, startup.Endpoint, composeExporterBinding(t, state))

		restart := startComposeProcess(t, binary, dir, composeFixtureConfig(origin.Host, false, false)+composeExportSection, env...)
		require.Equal(t, startup.Endpoint, restart.startup(t).Endpoint)
		awaitExportLog(t, restart, "export round complete")
		require.NoError(t, restart.cmd.Process.Signal(syscall.SIGTERM))
		require.NoError(t, restart.wait(t), readComposeFile(t, restart.logs))
		require.Equal(t, 1, strings.Count(readComposeFile(t, filepath.Join(dir, "calls")), "issue create"))

		// Occupy the original port so the next dynamic listener cannot reuse it.
		listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", origin.Host)
		require.NoError(t, err)
		defer listener.Close()
		moved := startComposeProcess(t, binary, dir, yaml, env...)
		movedEndpoint := moved.startup(t).Endpoint
		require.NotEqual(t, startup.Endpoint, movedEndpoint)
		awaitExportLog(t, moved, "candidate database belongs to a different Core endpoint")
		require.JSONEq(t, `{"status":"ready"}`, composeHTTPBody(t, movedEndpoint+"/readyz"))
		require.NoError(t, moved.cmd.Process.Signal(syscall.SIGTERM))
		require.NoError(t, moved.wait(t), readComposeFile(t, moved.logs))
		require.Equal(t, startup.Endpoint, composeExporterBinding(t, state))
	})
}

func seedComposeExportIssue(t *testing.T, dir string) {
	t.Helper()
	dsn := url.URL{Scheme: "file", Path: filepath.Join(dir, "core-state", "core.sqlite"), RawQuery: "_pragma=busy_timeout(5000)"}
	db, err := sql.Open("sqlite", dsn.String())
	require.NoError(t, err)
	defer db.Close()
	const stamp = "2026-01-02T00:00:00.000000000Z"
	raw := fmt.Sprintf(`{"id":%q,"title":"Compose fixture title","status":"active","revision":1,"createdAt":%q,"updatedAt":%q}`, exportIssue, stamp, stamp)
	_, err = db.ExecContext(t.Context(), `INSERT INTO issues(seq,created_at,updated_at,body,creation_key,creation_digest)
VALUES(1,?,?,?,?,?)`, stamp, stamp, raw, exportIssue, "")
	require.NoError(t, err)
}

func checkComposeExportMeta(t *testing.T, dir, endpoint string) {
	t.Helper()
	token, err := core.ReadOperatorToken(composeTokenPath(dir, "admin.token"))
	require.NoError(t, err)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, endpoint+"/apis/core/v1/issues/"+exportIssue+"/meta/multica", http.NoBody)
	require.NoError(t, err)
	request.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var binding struct{ IssueID string }
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&binding))
	require.Equal(t, exportCard, binding.IssueID)
}

func composeExporterBinding(t *testing.T, state string) string {
	t.Helper()
	dsn := url.URL{Scheme: "file", Path: state, RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", dsn.String())
	require.NoError(t, err)
	defer db.Close()
	var endpoint, route, workspace, project string
	require.NoError(t, db.QueryRowContext(t.Context(),
		"SELECT core_endpoint, target_route, workspace_id, project_id FROM queue_binding").Scan(&endpoint, &route, &workspace, &project))
	require.Equal(t, mirror.RouteFingerprint("https://mirror.example.invalid"), route)
	require.Equal(t, exportWorkspace, workspace)
	require.Equal(t, exportProject, project)
	return endpoint
}

func awaitExportLog(t *testing.T, p *composeProcess, message string) {
	t.Helper()
	require.Eventually(t, func() bool {
		log, _ := os.ReadFile(p.logs)
		return strings.Contains(string(log), message)
	}, 5*time.Second, 20*time.Millisecond, "%s", message)
}

func TestComposeExporterShutdown(t *testing.T) {
	for _, stage := range []string{"signal", "core exit", "trigger startup failure"} {
		t.Run(stage, func(t *testing.T) {
			dir := t.TempDir()
			composeExportCLI(t, dir)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "block"), nil, 0o600))
			env := composeExporterEnv(dir)
			stack := composeFixtureConfig("127.0.0.1:0", stage == "trigger startup failure", stage == "trigger startup failure")
			if stage == "trigger startup failure" {
				p := startComposeFixture(t, dir, stack+composeExportSection, append(env, "TEST_COMPOSE_INVALID_DWS_DATABASE_ON_SERVE=1")...)
				require.Error(t, p.wait(t))
				require.Empty(t, readComposeFile(t, p.stdout))
				require.Contains(t, readComposeFile(t, p.logs), "triggers.dws")
				require.NoFileExists(t, filepath.Join(dir, "calls"))
				require.NoDirExists(t, filepath.Join(dir, "exporter-state"))
				return
			}
			p := startComposeFixture(t, dir, stack+composeExportSection, env...)
			p.startup(t)
			var pid int
			require.Eventually(t, func() bool {
				data, _ := os.ReadFile(filepath.Join(dir, "cli.pid"))
				pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
				return pid > 0
			}, 5*time.Second, 20*time.Millisecond)
			require.NoError(t, syscall.Kill(pid, 0))

			if stage == "core exit" {
				event := awaitComposeEvent(t, dir, "core:start")
				require.NoError(t, syscall.Kill(event.PID, syscall.SIGTERM))
				require.Error(t, p.wait(t))
				require.Contains(t, readComposeFile(t, p.logs), "core exited unexpectedly")
			} else {
				require.NoError(t, p.cmd.Process.Signal(syscall.SIGTERM))
				require.NoError(t, p.wait(t), readComposeFile(t, p.logs))
			}
			require.ErrorIs(t, syscall.Kill(pid, 0), syscall.ESRCH)
			require.NoDirExists(t, filepath.Join(dir, "exporter-state"))
		})
	}
}
