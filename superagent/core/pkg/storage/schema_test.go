package storage

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStartupQueryIndexNamesMatchSchema(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	ctx := t.Context()

	readIndexNames := func() []string {
		t.Helper()
		rows, err := db.QueryContext(ctx, "SELECT name FROM sqlite_schema WHERE type='index'")
		require.NoError(t, err)
		defer rows.Close()

		var names []string
		for rows.Next() {
			var name string
			require.NoError(t, rows.Scan(&name))
			names = append(names, name)
		}
		require.NoError(t, rows.Err())
		return names
	}

	_, err = db.ExecContext(ctx, Schema)
	require.NoError(t, err)
	expected := append(readIndexNames(), queryIndexNames...)

	_, err = db.ExecContext(ctx, queryIndexSchema)
	require.NoError(t, err)
	require.ElementsMatch(t, expected, readIndexNames(),
		"queryIndexNames must list every startup query index")
}

func TestWorkItemStorageConstraints(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := Open(ctx, Config{
		DataDir: dir, RouterWorkspace: filepath.Join(dir, "router-workspace"),
		CredentialsDir: "credentials", EmbeddedMassdDir: "massd", MCPCredentialsDir: "mcp-credentials",
	}, OpenOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	db := store.DB()
	const insert = `INSERT INTO work_items(type,parent_id,title,workspace,status,revision,creation_key,created_at,updated_at)
 VALUES (?,?,'title','/workspace',?,1,?,'now','now') RETURNING id`
	var id string
	require.NoError(t, db.QueryRowContext(ctx, insert, "issue", nil, "active", "shared").Scan(&id))
	require.Equal(t, "mass-i1", id)
	require.NoError(t, db.QueryRowContext(ctx, insert, "ticket", id, "pending", "shared").Scan(&id))
	require.Equal(t, "mass-i1-t2", id)
	for _, test := range []struct {
		name, kind, status, key string
		parent                  any
	}{
		{"Issue with parent", "issue", "active", "other", "mass-i1"},
		{"Ticket without parent", "ticket", "active", "other", nil},
		{"Ticket with unknown parent", "ticket", "active", "other", "mass-i999"},
		{"Ticket with Ticket parent", "ticket", "active", "other", "mass-i1-t2"},
		{"unknown type", "task", "active", "other", nil},
		{"Issue in Ticket state", "issue", "pending", "other", nil},
		{"unknown state", "ticket", "open", "other", "mass-i1"},
		{"empty key", "issue", "active", "", nil},
		{"duplicate key within type", "ticket", "active", "shared", "mass-i1"},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Error(t, db.QueryRowContext(t.Context(), insert, test.kind, test.parent, test.status, test.key).Scan(&id))
		})
	}
	_, err = db.ExecContext(ctx, `INSERT INTO threads(id,source,native_id,created_at,last_message_at)
 VALUES ('thread','test','thread','now','now')`)
	require.NoError(t, err)

	for _, statement := range []string{
		"UPDATE work_items SET seq=4 WHERE id='mass-i1-t2'",
		"UPDATE work_items SET type='issue',parent_id=NULL WHERE id='mass-i1-t2'",
		"UPDATE work_items SET parent_id='mass-i8' WHERE id='mass-i1-t2'",
		"UPDATE work_items SET id='other' WHERE id='mass-i1-t2'",
		"DELETE FROM work_items WHERE id='mass-i1'",
		"INSERT INTO scheduled_tasks(owner_type,owner_id,created_at,schedule_anchor,body,creation_key,creation_digest) VALUES ('issue','mass-i1-t2','now','now','{\"status\":\"paused\"}','bad','digest')",
		"INSERT INTO thread_subscriptions(id,thread_id,issue_id,created_at,body) VALUES ('sub','thread','mass-i1-t2','now','{}')",
	} {
		_, err := db.ExecContext(ctx, statement)
		require.Error(t, err, statement)
	}
	for _, statement := range []string{
		"INSERT INTO scheduled_tasks(owner_type,owner_id,created_at,schedule_anchor,body,creation_key,creation_digest) VALUES ('issue','mass-i1','now','now','{\"status\":\"paused\"}','good','digest')",
		"INSERT INTO thread_subscriptions(id,thread_id,issue_id,created_at,body) VALUES ('sub','thread','mass-i1','now','{}')",
	} {
		_, err := db.ExecContext(ctx, statement)
		require.NoError(t, err, statement)
	}
}

func TestSessionBindingWorkItemOwnership(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := Open(ctx, Config{
		DataDir: dir, RouterWorkspace: filepath.Join(dir, "router-workspace"),
		CredentialsDir: "credentials", EmbeddedMassdDir: "massd", MCPCredentialsDir: "mcp-credentials",
	}, OpenOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	db := store.DB()
	_, err = db.ExecContext(ctx, `INSERT INTO work_items(type,parent_id,title,workspace,status,revision,creation_key,created_at,updated_at)
 VALUES ('issue',NULL,'','','active',1,'issue','now','now'),
 ('ticket','mass-i1','','','pending',1,'ticket','now','now'),
 ('issue',NULL,'','','active',1,'second-issue','now','now')`)
	require.NoError(t, err)

	const insertBinding = `INSERT INTO session_bindings(id,role,owner_id,generation,created_at,token,state,body)
 VALUES (?1,?2,?3,?4,'now',?1,?5,?6)`
	for _, test := range []struct {
		name, role, owner, state, body string
	}{
		{"Ticket bound to Issue", "ticket", "mass-i1", "pending", `{}`},
		{"Issue bound to Ticket", "issue", "mass-i1-t2", "pending", `{}`},
		{"missing Issue", "issue", "mass-i9", "pending", `{}`},
		{"empty Ticket owner", "ticket", "", "pending", `{}`},
		{"missing historical Ticket", "ticket", "mass-i1-t9", "revoked", `{"retiredAt":"then","retiredReason":"replaced"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := db.ExecContext(t.Context(), insertBinding, test.name, test.role, test.owner, 1, test.state, test.body)
			require.ErrorContains(t, err, "FOREIGN KEY constraint failed")
		})
	}
	_, err = db.ExecContext(ctx, insertBinding, "bad-router", "router", "mass-i1", 1, "pending", `{}`)
	require.ErrorContains(t, err, "CHECK constraint failed")
	_, err = db.ExecContext(ctx, insertBinding, "router", "router", "", 1, "pending", `{}`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, insertBinding, "issue", "issue", "mass-i1", 1, "pending", `{}`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, insertBinding, "old-ticket", "ticket", "mass-i1-t2", 1, "revoked", `{"retiredAt":"then","retiredReason":"replaced"}`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `DELETE FROM work_items WHERE id='mass-i1-t2'`)
	require.ErrorContains(t, err, "FOREIGN KEY constraint failed")
	_, err = db.ExecContext(ctx, insertBinding, "new-ticket", "ticket", "mass-i1-t2", 2, "unassigned", `{}`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE session_bindings SET owner_id='mass-i3' WHERE id='issue'`)
	require.ErrorContains(t, err, "binding identity is immutable")
	_, err = db.ExecContext(ctx, `UPDATE session_bindings SET role='issue',owner_id='mass-i3' WHERE id='new-ticket'`)
	require.ErrorContains(t, err, "binding identity is immutable")
	_, err = db.ExecContext(ctx, `UPDATE session_bindings SET state='pending' WHERE id='new-ticket'`)
	require.NoError(t, err)
}
