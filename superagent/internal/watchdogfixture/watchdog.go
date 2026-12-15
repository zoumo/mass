// Package watchdogfixture prepares an isolated Core and Watchdog CLI for tests.
package watchdogfixture

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/pkg/core"
)

func BuildSuperagent(t *testing.T) string {
	t.Helper()
	if binary := os.Getenv("SUPERAGENT_CORE"); binary != "" {
		return binary
	}
	binary := filepath.Join(t.TempDir(), "superagent")
	_, source, _, ok := runtime.Caller(0)
	require.True(t, ok)
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "./cmd/superagent")
	cmd.Dir = filepath.Join(filepath.Dir(source), "..", "..", "..")
	cmd.Env = append(os.Environ(), "GOPROXY=off", "GOSUMDB=off", "GOWORK=off")
	data, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", data)
	return binary
}

func StartCore(t *testing.T, external bool) (string, string, *sql.DB) {
	t.Helper()
	config, server, served := startCore(t, external, nil)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()
		require.NoError(t, stopCore(ctx, server, served))
	})
	db, err := sql.Open("sqlite", filepath.Join(config.DataDir, "core.sqlite")+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close(), "close Watchdog fixture database connection") })
	return server.Endpoint(), config.AdminTokenPath(), db
}

func startCore(t *testing.T, external bool, logger *slog.Logger) (core.Config, *core.Server, <-chan error) {
	t.Helper()
	dir := t.TempDir()
	yaml := "dataDir: .\nlisten: 127.0.0.1:0\nexternalURL: http://127.0.0.1:24370\n"
	if external {
		yaml += "massd: {endpoint: 'ws://127.0.0.1:1/jsonrpc'}\n"
	}
	config, err := core.LoadComposeConfig(filepath.Join(dir, "stack.yaml"), strings.NewReader(yaml))
	require.NoError(t, err)
	config.HTTPLogger = logger
	server, err := core.StartWithContext(t.Context(), config, core.TelemetryOptions{})
	require.NoError(t, err)
	served := make(chan error, 1)
	go func() {
		defer close(served)
		served <- server.Serve()
	}()
	return config, server, served
}

func stopCore(ctx context.Context, server *core.Server, served <-chan error) error {
	shutdownErr := server.Shutdown(ctx)
	var serveErr error
	select {
	case serveErr = <-served:
	case <-ctx.Done():
		select {
		case serveErr = <-served:
		default:
			return errors.Join(shutdownErr, fmt.Errorf("wait for Watchdog fixture Core Serve to return: %w", ctx.Err()))
		}
	}
	if serveErr != nil {
		return errors.Join(shutdownErr, fmt.Errorf("watchdog fixture Core Serve returned: %w", serveErr))
	}
	if shutdownErr != nil {
		return fmt.Errorf("watchdog fixture Core shutdown failed (Serve returned cleanly): %w", shutdownErr)
	}
	return nil
}

func SeedReports(t *testing.T, db *sql.DB) {
	t.Helper()
	at := time.Now().UTC().Add(-3 * time.Hour)
	ctx := t.Context()
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `INSERT INTO issues(created_at,body,creation_key,creation_digest)
 VALUES(?1,'{"title":"Fixture Issue","status":"active"}','fixture','')`, at.Format(time.RFC3339Nano))
	require.NoError(t, err)
	for n := 1; n <= 10; n++ {
		id := fmt.Sprintf("mass-i1-t%d", n)
		binding, event := "binding-"+id, fmt.Sprintf("evt-%d", n)
		ticket := struct {
			core.Ticket
			RequirementsRevision int                 `json:"goalRevision"`
			Reports              []core.Report       `json:"reports"`
			Blockers             []map[string]string `json:"blockers,omitempty"`
		}{Ticket: core.Ticket{
			ID: id, IssueID: "mass-i1", Status: "active", Template: "default", CurrentSessionBindingID: binding,

			CreatedAt: at.Format(time.RFC3339Nano), UpdatedAt: at.Format(time.RFC3339Nano)}, RequirementsRevision: 1,
			Reports: []core.Report{{
				ID: id + "-r1", IssueID: "mass-i1", TicketID: id, SessionBindingID: binding,
				Revision: 1, Kind: "ready", Summary: "Fixture output checked.",
				Details:   "The fixture's results are ready for acceptance.",
				CreatedAt: at.Add(time.Duration(n) * time.Second).Format(time.RFC3339Nano), EventID: event,
			}},
		}
		sent, status, recipient := at, "sent", "mass-i1"
		switch n {
		case 1:
			ticket.Status = "completed"

		case 2:
			ticket.RequirementsRevision++
		case 3:
			status = "pending"
		case 4:
			ticket.Blockers = []map[string]string{{"id": "wait", "kind": "human", "reason": "Waiting for manual verification."}}
		case 5:
			sent = at.Add(3 * time.Hour)
		case 6:
			ticket.Status = "canceled"
		case 7:
			recipient = "unrelated-issue"
		case 8:
			sent = at.Add(90 * time.Minute)
			for number := 2; number <= 60; number++ {
				progress := ticket.Reports[0]
				progress.ID, progress.EventID, progress.Kind = fmt.Sprintf("%s-r%d", id, number), fmt.Sprintf("progress-%d", number), "progress"
				ticket.Reports = append(ticket.Reports, progress)
			}
		case 9:
			sent = at.Add(time.Hour)
		case 10:
			ticket.CurrentSessionBindingID = "replacement-binding"
		}
		body, err := json.Marshal(ticket)
		require.NoError(t, err)
		_, err = tx.ExecContext(ctx, `INSERT INTO tickets(issue_id,number,created_at,body,creation_key,creation_digest)
 VALUES('mass-i1',?1,?2,?3,?4,'')`, n, ticket.CreatedAt, string(body), id)
		require.NoError(t, err)
		for _, report := range ticket.Reports {
			sentAt := sent
			if report.Kind == "progress" {
				sentAt = at
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,requires_delivery,refs,created_at,delivery_status,sent_at)
 VALUES(?1,'report_submitted','ticket',?2,'issue',?3,1,
 json_array(json_object('kind','report','id',?4,'ticket_id',?5,'goal_revision',1)),?6,?7,CASE WHEN ?7='sent' THEN ?8 END)`,
				report.EventID, id, recipient, report.ID, id, ticket.CreatedAt, status, sentAt.Format(time.RFC3339Nano))
			require.NoError(t, err)
		}
	}
	require.NoError(t, tx.Commit())
}

func Command(t *testing.T, binary, endpoint, tokenFile string, extra ...string) *exec.Cmd {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 150*time.Second)
	t.Cleanup(cancel)
	args := append([]string{"watchdog", "--endpoint", endpoint, "--operator-token-file", tokenFile}, extra...)
	return exec.CommandContext(ctx, binary, args...)
}

func RunCLI(t *testing.T, binary, endpoint, tokenFile string, extra ...string) core.WatchdogResult {
	t.Helper()
	process := StartProcess(t, Command(t, binary, endpoint, tokenFile, extra...))
	if err := process.Wait(150 * time.Second); err != nil {
		t.Fatalf("wait for Watchdog CLI: %v%s", err, process.diagnostics())
	}
	stderr, err := os.ReadFile(process.StderrPath)
	require.NoError(t, err)
	require.Empty(t, string(stderr))
	stdout, err := os.ReadFile(process.StdoutPath)
	require.NoError(t, err)
	return DecodeResult(t, stdout)
}

func DecodeResult(t *testing.T, output []byte) core.WatchdogResult {
	t.Helper()
	require.Equal(t, 1, bytes.Count(output, []byte{'\n'}), "%s", output)
	var result core.WatchdogResult
	require.NoError(t, json.Unmarshal(output, &result), "%s", output)
	return result
}
