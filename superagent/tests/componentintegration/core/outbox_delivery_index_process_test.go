package core_test

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
)

func TestOutboxDeliveryPaginationAcrossIndexInstall(t *testing.T) {
	t.Parallel()
	primary := corefixture.TriggerSource
	secondAccount := core.Source{Source: primary.Source, AccountID: "account-2"}
	secondSource := core.Source{Source: "another", AccountID: primary.AccountID}
	unmatched := core.Source{Source: primary.Source, AccountID: "missing"}

	indexCount := func(t *testing.T, db *sql.DB) int {
		t.Helper()
		var count int
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_schema
 WHERE type='index' AND name IN ('outbox_delivery_pending','outbox_delivery_retry')`).Scan(&count))
		return count
	}
	openDatabase := func(t *testing.T, f *corefixture.Fixture) *sql.DB {
		t.Helper()
		db, err := sql.Open("sqlite", "file:"+filepath.Join(f.Data, "core.sqlite")+"?_pragma=busy_timeout(5000)")
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		return db
	}
	t.Run("fresh", func(t *testing.T) {
		f := corefixture.New(t)
		p := f.Start()
		require.Equal(t, 2, indexCount(t, openDatabase(t, f)))
		page := corefixture.ListOutbox(t, p.Endpoint, f.Token, "")
		require.Empty(t, page.Items)
		require.Empty(t, page.NextCursor)
	})

	f := corefixture.New(t)
	f.ConfigureExecution(corefixture.NewRouteBoundary(t).URL)
	clock, advance := outboxClock(t, f)
	// Coordinated upgrade verification supplies a binary built from the v29 baseline.
	baseline := os.Getenv("MASS_TEST_CORE_V29")
	f.Executable = baseline
	p := f.Start(clock)
	db := openDatabase(t, f)
	if baseline != "" {
		var version int
		require.NoError(t, db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version))
		require.Equal(t, 29, version)
		require.Zero(t, indexCount(t, db))
		t.Log("Seeded the data directory through the Core v29 baseline binary.")
	}
	routerToken := func() string {
		t.Helper()
		return corefixture.RoleToken(t, f, corefixture.WaitBinding(t, p, "router", "", "ready"))
	}
	enqueue := func(name string, source core.Source) core.OutboxItem {
		t.Helper()
		input := corefixture.TriggerInput(name)
		if source.Source != primary.Source {
			input.Message.ThreadID = "opaque/" + name
			input.ReplyTarget = json.RawMessage(`{"address":["channel",null]}`)
		}
		code, raw := corefixture.Request(t, http.MethodPost, p.Endpoint, "/apis/core/v1/trigger-messages", f.Token, input, source)
		require.Equal(t, http.StatusOK, code, "%s", raw)
		var receipt core.Receipt
		require.NoError(t, json.Unmarshal(raw, &receipt))
		return corefixture.RoleWork[core.OutboxItem](t, p, routerToken(), "send_reply", core.ReplyRequest{
			OperationID: name, MessageID: receipt.MessageID, Content: corefixture.MarkdownReply(name),
		})
	}
	settle := func(item core.OutboxItem, outcome, code string) core.OutboxItem {
		t.Helper()
		return corefixture.ResultOutbox(t, p, f.Token, corefixture.OutboxResult(item, outcome, code))
	}
	delivery := func(source core.Source, query string) core.Page {
		t.Helper()
		return corefixture.ListOutbox(t, p.Endpoint, f.Token, query, source)
	}
	readIDs := func(page core.Page, items ...core.OutboxItem) {
		t.Helper()
		require.Len(t, page.Items, len(items))
		for i, want := range items {
			var item core.OutboxItem
			require.NoError(t, json.Unmarshal(page.Items[i], &item))
			require.Equal(t, want, item)
		}
	}

	first := enqueue("initial-pending", primary)
	otherAccountItem := enqueue("other-account", secondAccount)
	otherSourceItem := enqueue("other-source", secondSource)
	due := settle(enqueue("due", primary), "retryable_failure", "later")
	waiting := enqueue("waiting-on-task", primary)
	cmd := corefixture.OutboxResult(waiting, "pending", "")
	cmd.TaskID = "saved-task"
	waiting = corefixture.ResultOutbox(t, p, f.Token, cmd)
	sent := settle(enqueue("sent", primary), "sent", "")
	permanent := settle(enqueue("permanent-failure", primary), "permanent_failure", "rejected")
	advance(61 * time.Second)
	future := settle(enqueue("future", primary), "retryable_failure", "future")
	beforePage := enqueue("before-page", primary)

	oldFirst := delivery(primary, "limit=2")
	readIDs(oldFirst, first, due)
	require.NotEmpty(t, oldFirst.NextCursor)
	afterPage := enqueue("after-page", primary)
	continuation := "limit=2&cursor=" + url.QueryEscape(oldFirst.NextCursor)
	oldTail := delivery(primary, continuation)
	readIDs(oldTail, waiting, beforePage)
	require.Empty(t, oldTail.NextCursor)
	oldHistory := corefixture.Page(t, p, "outbox-messages")
	allItems := []core.OutboxItem{first, otherAccountItem, otherSourceItem, due, waiting, sent, permanent, future, beforePage, afterPage}
	readIDs(oldHistory, allItems...)
	oldDelivery := delivery(primary, "")
	readIDs(oldDelivery, first, due, waiting, beforePage, afterPage)

	p.Stop(t, false)
	if baseline == "" {
		_, err := db.ExecContext(t.Context(), "DROP INDEX outbox_delivery_pending; DROP INDEX outbox_delivery_retry")
		require.NoError(t, err)
		t.Log("Removed the two indexes to exercise startup installation.")
	}
	require.Zero(t, indexCount(t, db))
	f.Executable = ""

	const stage = "query_indexes_before_commit"
	gate := t.TempDir()
	interrupted := corefixture.Command(t.Context(), corefixture.BuildCoreWithGates(t), "serve", "--config", f.Config)
	interrupted.Env = append(interrupted.Env, "HOME="+f.Dir, "PATH="+f.Dir, clock,
		"SUPERAGENT_TEST_GATE_STAGE="+stage, "SUPERAGENT_TEST_GATE_DIR="+gate)
	require.NoError(t, interrupted.Start())
	t.Cleanup(func() {
		if interrupted.ProcessState == nil {
			_ = interrupted.Process.Kill()
			_ = interrupted.Wait()
		}
	})
	waitWorkGate(t, gate, stage)
	require.Zero(t, indexCount(t, db), "both index builds must be uncommitted at the gate")
	require.NoError(t, interrupted.Process.Kill())
	require.Error(t, interrupted.Wait())
	require.Zero(t, indexCount(t, db), "an interrupted install must leave neither index")
	t.Log("Killed Core after it built both indexes and before it committed the startup transaction.")

	for range 2 {
		p = f.Start(clock)
		require.Equal(t, 2, indexCount(t, db))
		require.Equal(t, oldHistory, corefixture.Page(t, p, "outbox-messages"))
		require.Equal(t, oldDelivery, delivery(primary, ""))
		require.Equal(t, oldTail, delivery(primary, continuation))
		readIDs(delivery(secondAccount, ""), otherAccountItem)
		readIDs(delivery(secondSource, ""), otherSourceItem)
		readIDs(delivery(unmatched, ""))
		for _, source := range []core.Source{secondAccount, secondSource} {
			code, raw := corefixture.Request(t, http.MethodGet, p.Endpoint,
				corefixture.ChannelOutboxPath+"?view=delivery&"+continuation, f.Token, nil, source)
			errorCode(t, code, raw, http.StatusBadRequest, "invalid_argument")
		}
		for _, item := range allItems {
			require.Equal(t, item, corefixture.ReadOutbox(t, p, item.ID))
		}
		for _, item := range []core.OutboxItem{sent, permanent, future, waiting} {
			code, raw := corefixture.Request(t, http.MethodGet, p.Endpoint,
				corefixture.ChannelOutboxPath+"/"+item.ID+"?view=delivery", f.Token, nil, primary)
			require.Equal(t, http.StatusOK, code, "%s", raw)
			readIDs(core.Page{Items: []json.RawMessage{raw}}, item)
		}
		// Replay a settlement using the original expected state after a restart.
		require.Equal(t, waiting, corefixture.ResultOutbox(t, p, f.Token, cmd))
		p.Stop(t, false)
	}

	// A retry that becomes eligible after the page boundary can enter the
	// continuation if its rowid was already within the snapshot's upper bound.
	p = f.Start(clock)
	newFirst := delivery(primary, "limit=2")
	readIDs(newFirst, first, due)
	afterSecondPage := enqueue("after-second-page", primary)
	advance(121 * time.Second)
	newTailQuery := "limit=2&cursor=" + url.QueryEscape(newFirst.NextCursor)
	newTail := delivery(primary, newTailQuery)
	readIDs(newTail, waiting, future)
	require.NotEmpty(t, newTail.NextCursor)
	last := delivery(primary, "limit=2&cursor="+url.QueryEscape(newTail.NextCursor))
	readIDs(last, beforePage, afterPage)
	require.Empty(t, last.NextCursor)
	readIDs(delivery(primary, ""), first, due, waiting, future, beforePage, afterPage, afterSecondPage)

	var integrity string
	require.NoError(t, db.QueryRowContext(t.Context(), "PRAGMA integrity_check").Scan(&integrity))
	require.Equal(t, "ok", integrity)
	var foreignKeyViolations int
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT count(*) FROM pragma_foreign_key_check").Scan(&foreignKeyViolations))
	require.Zero(t, foreignKeyViolations)
}
