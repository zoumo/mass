package browserfixture

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
)

// Give the path scenarios their own Core so extra Topics, subscriptions and
// Tickets cannot change the diagnostic and legacy workbench fixtures' totals.
func seedMessagePathObserver(t *testing.T) string {
	t.Helper()
	boundary := corefixture.NewRouteBoundary(t)
	f, _ := corefixture.EventFixture(t, boundary.URL)
	p := f.Start()
	router := corefixture.RoleToken(t, f, corefixture.WaitBinding(t, p, "router", "", "ready"))
	setup := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("observer-path-setup"))
	route := corefixture.NewRoute("path-setup", []string{setup.MessageID}, f.Dir)
	route.Targets[0].Create.Title = "发布准备"
	first := corefixture.Decide(t, p, router, route).Targets[0].TopicID
	firstBinding := corefixture.WaitBinding(t, p, "topic", first, "ready")
	firstToken := corefixture.RoleToken(t, f, firstBinding)
	direct := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("observer-path-direct"))
	corefixture.WaitDelivered(t, p, direct.MessageID, "topic", first)

	r := corefixture.TriggerInput("observer-path-rerouted")
	r.Message.Content[0].Text.Text = "发布前检查：请确认版本、回归结果与值班交接。"
	// Hold native acceptance until the Topic has returned the original delivery.
	m := func() core.Receipt {
		boundary.Driver.Mu.Lock()
		defer boundary.Driver.Mu.Unlock()
		msg := corefixture.SubmitTriggerInput(t, p, f, r)
		corefixture.RoleCall(t, p, firstToken, "decline_message", core.DeclineMessageRequest{EventID: msg.EventID, Reason: "需要值班同学一起确认"})
		return msg
	}()
	ids := []string{m.MessageID}
	reroute := corefixture.NewRoute("path-reroute", ids, f.Dir)
	reroute.Rounds[m.MessageID] = 2
	reroute.Reason = "发布准备与值班交接分别核对各自的检查项"
	reroute.Targets[0].Create.Title = "值班交接与发布后验证"
	reroute.Targets = append(reroute.Targets, core.RouteTarget{TopicID: first, MessageIDs: ids})
	decision := corefixture.Decide(t, p, router, reroute)
	second := decision.Targets[0].TopicID
	secondBinding := corefixture.WaitBinding(t, p, "topic", second, "ready")
	secondToken := corefixture.RoleToken(t, f, secondBinding)
	corefixture.WaitDelivered(t, p, m.MessageID, "topic", first)
	corefixture.WaitDelivered(t, p, m.MessageID, "topic", second)

	for i := range 8 {
		create := corefixture.TicketInput(f.Dir, fmt.Sprintf("path-reference-%d", i))
		create.Title = fmt.Sprintf("检查发布材料 %d", i+1)
		create.Materials = []core.Material{{Label: "发布前检查", MessageID: m.MessageID}}
		token := firstToken
		if i == 0 || i == 7 {
			token = secondToken
		}
		corefixture.RoleWork[core.WorkReceipt](t, p, token, "create_ticket", create)
	}
	unrelated := corefixture.TicketInput(f.Dir, "path-unrelated")
	unrelated.Title = "归档旧版本日志"
	corefixture.RoleWork[core.WorkReceipt](t, p, firstToken, "create_ticket", unrelated)

	partial := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("observer-path-partial-return"))
	partialIDs := []string{partial.MessageID}
	pass := core.RouteRequest{
		OperationID: "path-first-pass", MessageIDs: partialIDs, Rounds: map[string]int{partial.MessageID: 1},
		Kind: "route", Reason: "两个 Topic 各自核对", Targets: []core.RouteTarget{{TopicID: first, MessageIDs: partialIDs}, {TopicID: second, MessageIDs: partialIDs}},
	}
	dispatched := corefixture.Decide(t, p, router, pass)
	corefixture.WaitDelivered(t, p, partial.MessageID, "topic", second)
	corefixture.RoleCall(t, p, secondToken, "decline_message", core.DeclineMessageRequest{
		EventID: dispatched.Targets[1].EventIDs[partial.MessageID], Reason: "值班安排待澄清",
	})
	pass.OperationID, pass.Reason, pass.Rounds[partial.MessageID] = "path-second-pass", "值班安排已明确", 2
	pass.Targets = []core.RouteTarget{{TopicID: second, MessageIDs: partialIDs}}
	corefixture.Decide(t, p, router, pass)
	corefixture.WaitDelivered(t, p, partial.MessageID, "topic", second)
	// Simulate incomplete retained history for a separate Message after Core has
	// validated its Ticket material. The surviving records are served by Core.
	gap := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("observer-path-material-only"))
	gapIDs := []string{gap.MessageID}
	gapDecision := corefixture.Decide(t, p, router, core.RouteRequest{
		OperationID: "path-material-only", Kind: "route",
		MessageIDs: gapIDs, Rounds: map[string]int{gap.MessageID: 1}, Reason: "历史投递",
		Targets: []core.RouteTarget{{TopicID: second, MessageIDs: gapIDs}},
	})
	corefixture.WaitDelivered(t, p, gap.MessageID, "topic", second)
	material := corefixture.TicketInput(f.Dir, "path-history-gap")
	material.Title = "留存材料核对"
	material.Materials = []core.Material{{MessageID: gap.MessageID}}
	corefixture.RoleWork[core.WorkReceipt](t, p, secondToken, "create_ticket", material)
	db, err := sql.Open("sqlite", filepath.Join(f.Data, "core.sqlite")+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	result, err := db.ExecContext(t.Context(), "DELETE FROM internal_events WHERE event_id=?", gapDecision.Targets[0].EventIDs[gap.MessageID])
	require.NoError(t, err)
	deleted, err := result.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, deleted)
	return p.Endpoint
}
