package core_test

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/routing"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

type routerMessageRow struct {
	ID, State, ActivityAt, ActivityID, ActivityKind, ActivityReason, ReturnedEventID string
	Targets                                                                          []struct{ ID, IssueID, Title, Reason string }
}

func routerRows(t *testing.T, p *corefixture.Process, query string) ([]routerMessageRow, string) {
	t.Helper()
	result := corefixture.Page(t, p, "trigger-messages?view=router"+strings.Replace(query, "?", "&", 1))
	items := make([]routerMessageRow, len(result.Items))
	for i, item := range result.Items {
		require.NoError(t, json.Unmarshal(item, &items[i]))
	}
	return items, result.NextCursor
}

func TestObserverBatchIgnoreReason(t *testing.T) {
	f := corefixture.New(t)
	f.ConfigureExecution(corefixture.NewRouteBoundary(t).URL)
	p := f.Start()
	before := corefixture.WaitBinding(t, p, "router", "", "ready")
	router := corefixture.RoleToken(t, f, before)
	first := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("ignore-first"))
	second := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("ignore-second"))
	batch := corefixture.NewRoute("ignore-batch", f.Dir, first, second)
	batch.Targets = nil
	batch.Reason = "Duplicate checks on the same revision"
	decision := corefixture.Decide(t, p, router, batch)
	other := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("ignore-other"))
	separate := corefixture.NewRoute("ignore-other", f.Dir, other)
	separate.Targets = nil
	separate.Reason = "No action requested"
	corefixture.Decide(t, p, router, separate)

	p.Stop(t, false)
	p = f.Start()
	after := corefixture.WaitBinding(t, p, "router", "", "ready")
	require.NotEmpty(t, before.SessionID)
	require.Equal(t, before.Namespace+"/"+before.Name, after.Namespace+"/"+after.Name)
	require.Equal(t, before.SessionID, after.SessionID)
	require.Equal(t, decision, corefixture.Decide(t, p, router, batch))
	for id, reason := range map[string]string{first.MessageID: batch.Reason, second.MessageID: batch.Reason, other.MessageID: separate.Reason} {
		record := corefixture.ReadRecord[struct{ Routing map[string]string }](t, p, "trigger-messages/"+id)
		require.Equal(t, "ignored", record.Routing["state"])
		require.Equal(t, reason, record.Routing["ignoreReason"])
		raw := corefixture.RoleCall(t, p, router, "get_trigger_message", map[string]any{"messageId": id, "include": []string{"routing"}})
		require.NotContains(t, string(raw), "ignoreReason")
		require.NotContains(t, string(raw), reason)
	}
}

func TestObserverRouterMessages(t *testing.T) {
	f := corefixture.New(t)
	f.ConfigureExecution(corefixture.NewRouteBoundary(t).URL)
	p := f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	token := corefixture.RoleToken(t, f, router)
	var ids []string
	for i := range 24 {
		ids = append(ids, corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("router-page-"+strconv.Itoa(i))).MessageID)
	}
	// Equal registration times exercise the stable Message ID tiebreaker.
	db, err := sql.Open("sqlite", filepath.Join(f.Data, "core.sqlite")+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	const tied = "2024-01-01T00:00:00.000000000Z"
	_, err = db.ExecContext(t.Context(), "UPDATE internal_events SET created_at=? WHERE kind='route_request'", tied)
	require.NoError(t, err)
	slices.Sort(ids)
	slices.Reverse(ids)
	first, next := routerRows(t, p, "")
	require.Len(t, first, 20)
	require.NotEmpty(t, next)
	for i, row := range first {
		require.Equal(t, ids[i], row.ID)
		require.Equal(t, tied, row.ActivityAt)
	}
	promoted := ids[len(ids)-1]
	newMessage := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("after-router-cursor"))
	route := corefixture.NewRoute("router-promote-old", f.Dir, model.Receipt{MessageID: promoted, EventID: corefixture.ReadRecord[model.Message](t, p, "trigger-messages/"+promoted).EventID})
	route.Reason = "核对发布项目"
	decision := corefixture.Decide(t, p, token, route)
	issue := corefixture.WaitBinding(t, p, "issue", decision.Targets[0].IssueID, "ready")
	second, end := routerRows(t, p, "?cursor="+url.QueryEscape(next))
	require.Empty(t, end)
	require.Len(t, second, 4)
	for i, row := range second {
		require.Equal(t, ids[20+i], row.ID)
		require.Equal(t, tied, row.ActivityAt)
		require.Equal(t, "route_request", row.ActivityKind)
	}
	// The cursor freezes traversal, while current state and its supporting
	// targets are both read at the time the row is requested.
	require.Equal(t, "routed", second[3].State)
	require.Len(t, second[3].Targets, 1)
	require.Equal(t, route.Reason, second[3].Targets[0].Reason)
	fresh, _ := routerRows(t, p, "?limit=2")
	require.Equal(t, promoted, fresh[0].ID)
	require.Equal(t, newMessage.MessageID, fresh[1].ID)
	require.Len(t, fresh[0].Targets, 1)
	require.Equal(t, route.Reason, fresh[0].Targets[0].Reason)
	for _, path := range []string{
		"trigger-messages?view=router&order=oldest", "trigger-messages?order=newest&cursor=" + next,
		"trigger-messages?view=router&messageId=" + promoted + "&cursor=" + next, "trigger-messages?view=router&issueId=" + issue.OwnerID,
	} {
		status, _ := corefixture.Request(t, http.MethodGet, p.Endpoint, "/apis/core/v1/"+path, "", nil)
		require.Equal(t, http.StatusBadRequest, status, path)
	}
	status, _ := corefixture.Request(t, http.MethodHead, p.Endpoint, "/apis/core/v1/trigger-messages?view=router", "", nil)
	require.Equal(t, http.StatusOK, status)
	status, _ = corefixture.Request(t, http.MethodPut, p.Endpoint, "/apis/core/v1/trigger-messages?view=router", "", nil)
	require.Equal(t, http.StatusMethodNotAllowed, status)

	direct := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("direct-after-route"))
	filter := "?messageId=" + direct.MessageID
	onlyDirect, _ := routerRows(t, p, filter)
	require.Empty(t, onlyDirect)
	includedDirect, _ := routerRows(t, p, filter+"&includeDirect=true")
	require.Len(t, includedDirect, 1)
	require.Equal(t, direct.EventID, includedDirect[0].ActivityID)
	for _, path := range []string{
		"trigger-messages?view=router&includeDirect=true",
		"trigger-messages?includeDirect=true&messageId=" + direct.MessageID,
		"trigger-messages?view=router&includeDirect=true&messageId=" + direct.MessageID + "&cursor=" + url.QueryEscape(next),
	} {
		status, _ := corefixture.Request(t, http.MethodGet, p.Endpoint, "/apis/core/v1/"+path, "", nil)
		require.Equal(t, http.StatusBadRequest, status, path)
	}
	issueToken := corefixture.RoleToken(t, f, issue)
	initialReturn := corefixture.RoleCall(t, p, issueToken, "decline_trigger_message", routing.DeclineMessageRequest{EventID: direct.EventID, Reason: "请检查其他目标"})
	returned, _ := routerRows(t, p, filter)
	require.Len(t, returned, 1)
	require.Equal(t, "pending", returned[0].State)
	require.Equal(t, direct.EventID, returned[0].ReturnedEventID)
	require.Equal(t, "请检查其他目标", returned[0].ActivityReason)
	both := corefixture.NewRoute("router-both", f.Dir, direct)
	both.RequestEventIDs[direct.MessageID] = readReturnID(t, initialReturn)
	both.Targets = append(both.Targets, routing.RouteTarget{Create: &routing.NewIssue{Title: "other", Workspace: f.Dir}, MessageIDs: both.MessageIDs})
	both.Reason = "两个目标分别核对"
	multi := corefixture.Decide(t, p, token, both)
	targets, _ := routerRows(t, p, filter)
	require.Len(t, targets, 1)
	require.Len(t, targets[0].Targets, 2)
	another := corefixture.WaitBinding(t, p, "issue", multi.Targets[1].IssueID, "ready")
	nextReturn := corefixture.RoleCall(t, p, corefixture.RoleToken(t, f, another), "decline_trigger_message", routing.DeclineMessageRequest{EventID: multi.Targets[1].EventIDs[direct.MessageID], Reason: "转交剩余检查"})
	partial, _ := routerRows(t, p, filter)
	require.Len(t, partial[0].Targets, 1)
	require.Equal(t, both.Reason, partial[0].Targets[0].Reason)
	require.Equal(t, multi.Targets[0].EventIDs[direct.MessageID], partial[0].Targets[0].ID)
	require.Equal(t, "转交剩余检查", partial[0].ActivityReason)
	both.OperationID, both.Reason = "router-again", "只复核退回项目"
	both.RequestEventIDs[direct.MessageID] = readReturnID(t, nextReturn)
	both.Targets = both.Targets[1:]
	again := corefixture.Decide(t, p, token, both)
	final, _ := routerRows(t, p, filter)
	require.Len(t, final, 1)
	require.Equal(t, "routed", final[0].State)
	require.Len(t, final[0].Targets, 2)
	require.Equal(t, multi.Targets[0].EventIDs[direct.MessageID], final[0].Targets[0].ID)
	require.Equal(t, "两个目标分别核对", final[0].Targets[0].Reason)
	require.Equal(t, again.Targets[0].EventIDs[direct.MessageID], final[0].Targets[1].ID)
	require.Equal(t, "只复核退回项目", final[0].Targets[1].Reason)
}
