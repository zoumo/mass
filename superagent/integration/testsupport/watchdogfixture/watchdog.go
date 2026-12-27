// Package watchdogfixture prepares an isolated Core and Watchdog CLI for tests.
package watchdogfixture

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func startCore(t *testing.T, logger *slog.Logger) (coreserver.Config, *coreserver.Server, <-chan error) {
	t.Helper()
	dir := t.TempDir()
	yaml := "dataDir: .\nlisten: 127.0.0.1:0\nexternalURL: http://127.0.0.1:24370\n" + "massd: {endpoint: 'ws://127.0.0.1:1/jsonrpc'}\n"
	source := filepath.Join(dir, "core.yaml")
	corefixture.WriteFile(t, source, yaml)
	config, err := coreserver.LoadConfig(source)
	require.NoError(t, err)
	config.HTTPLogger = logger
	server, err := coreserver.StartWithContext(t.Context(), config, coreserver.TelemetryOptions{})
	require.NoError(t, err)
	served := make(chan error, 1)
	go func() {
		defer close(served)
		served <- server.Serve()
	}()
	return config, server, served
}

func stopCore(ctx context.Context, server *coreserver.Server, served <-chan error) error {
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

func SeedReplies(t *testing.T, db *sql.DB) {
	t.Helper()
	at := time.Now().UTC().Add(-3 * time.Hour)
	ctx := t.Context()
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `INSERT INTO work_items(type,title,workspace,status,revision,created_at,updated_at,creation_key) VALUES('issue','Fixture Issue','','active',1,?1,?1,'fixture')`, at.Format(time.RFC3339Nano))
	require.NoError(t, err)
	for n := 1; n <= 10; n++ {
		id := fmt.Sprintf("mass-i1-t%d", n+1)
		binding, event := "binding-"+id, fmt.Sprintf("evt-%d", n)
		ticket := ticketpkg.Ticket{
			ID: id, IssueID: "mass-i1", Status: "active", Title: "Verify output", CurrentSessionBindingID: binding,
			CreatedAt: at.Format(time.RFC3339Nano), UpdatedAt: at.Format(time.RFC3339Nano),
		}
		sent, status, recipient := at, "sent", "mass-i1"
		switch n {
		case 1:
			ticket.Status = "completed"
		case 2:
			ticket.Status = "pending"
		case 3:
			status = "pending"
		case 4:
			ticket.Status = "blocked"
		case 5:
			sent = at.Add(3 * time.Hour)
		case 6:
			ticket.Status = "canceled"
		case 7:
			recipient = "unrelated-issue"
		case 8:
			sent = at.Add(90 * time.Minute)
		case 9:
			sent = at.Add(time.Hour)
		case 10:
			ticket.CurrentSessionBindingID = "replacement-binding"
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO work_items(type,parent_id,title,workspace,status,revision,created_at,updated_at,creation_key) VALUES('ticket','mass-i1',?1,'',?2,1,?3,?3,?4)`, ticket.Title, ticket.Status, ticket.CreatedAt, id)
		require.NoError(t, err)
		_, err = tx.ExecContext(ctx, `INSERT INTO session_bindings(id,role,owner_id,generation,created_at,token,state,body)
 VALUES(?1,'ticket',?2,1,?3,?1,'blocked','{}')`, ticket.CurrentSessionBindingID, id, ticket.CreatedAt)
		require.NoError(t, err)
		_, err = tx.ExecContext(ctx, `INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,requires_delivery,created_at,delivery_status,attempts)
 VALUES('dispatch-'||?1,'ticket_session_started','issue','mass-i1','ticket',?1,1,?2,'sent',json_array(json_object('bindingId',?3)))`, id, ticket.CreatedAt, binding)
		require.NoError(t, err)
		insertReply := func(eventID string, sentAt time.Time) {
			_, err = tx.ExecContext(ctx, `INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,requires_delivery,internal_info,content,created_at,delivery_status,sent_at)
 VALUES(?1,'ticket_reply','ticket',?2,'issue',?3,1,json_object('sessionBindingId',?4,'dispatchEventId','dispatch-'||?2),
 '{"type":"markdown","data":{"text":"Fixture output checked."}}',?5,?6,CASE WHEN ?6='sent' THEN ?7 END)`,
				eventID, id, recipient, binding, ticket.CreatedAt, status, sentAt.Format(time.RFC3339Nano))
			require.NoError(t, err)
		}
		if n == 8 {
			for number := 2; number <= 60; number++ {
				insertReply(fmt.Sprintf("progress-%d", number), at)
			}
		}
		insertReply(event, sent)
	}
	require.NoError(t, tx.Commit())
}
