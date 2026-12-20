package browserfixture

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/zoumo/mass/superagent/core/pkg"
	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func seedIssueBlockObserver(t *testing.T, mux *http.ServeMux) {
	t.Helper()
	f, _ := corefixture.EventFixture(t, corefixture.NewRouteBoundary(t).URL)
	p := f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	message := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("observe-block"))
	route := corefixture.NewRoute("observe-block", f.Dir, message)
	decision := corefixture.Decide(t, p, corefixture.RoleToken(t, f, router), route)
	id := decision.Targets[0].IssueID
	binding := corefixture.WaitBinding(t, p, "issue", id, "ready")
	corefixture.WaitDelivered(t, p, message.MessageID, "issue", id)
	token := corefixture.RoleToken(t, f, binding)
	// Keep the Issue Session available for the post-completion MCP replay
	// while its channel reply awaits delivery.
	corefixture.RoleWork[delivery.OutboxItem](t, p, token, "reply_trigger_message", delivery.ReplyRequest{
		OperationID: "acknowledge", MessageID: message.MessageID, Content: corefixture.MarkdownReply("Review started"),
	})

	block := func(op string, revision int, reason any) map[string]any {
		return map[string]any{"operationId": op, "expectedRevision": revision, "reason": reason}
	}
	stages := map[string]map[string]any{
		"wait":   block("wait", 1, corefixture.MarkdownReply("Confirm design and implementation")),
		"revise": block("revise", 2, corefixture.MarkdownReply("Confirm implementation")),
		"clear":  block("clear", 3, nil),
		"again":  block("again", 4, nil),
		"finish": corefixture.CompleteIssue("finish", 5, message.MessageID),
	}
	mux.HandleFunc("POST /issue-block/{stage}", func(w http.ResponseWriter, r *http.Request) {
		stage := r.PathValue("stage")
		args, ok := stages[stage]
		if !ok {
			http.NotFound(w, r)
			return
		}
		tool := "update_issue_block"
		if stage == "finish" {
			tool = "complete_issue"
		}
		var receipt, current issuepkg.Issue
		if err := callMessagePathTool(r.Context(), p, token, tool, args, &receipt); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if err := callMessagePathTool(r.Context(), p, token, "get_issue", struct{}{}, &current); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		cmd := corefixture.Command(r.Context(), p.Cmd.Path, "observe", "--endpoint", p.Endpoint, "issues", id)
		out, err := cmd.Output()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"endpoint": p.Endpoint, "receipt": receipt, "current": current, "cli": json.RawMessage(out),
		})
	})
}
