package browserfixture

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func seedObserverOutbox(t *testing.T, p *corefixture.Process, f *corefixture.Fixture, routerToken, channel string) {
	t.Helper()
	source := corefixture.TriggerInput("outbox-observer-source")
	corefixture.SetTriggerConversation(&source, "outbox-observer-conversation")
	m := corefixture.SubmitTriggerInput(t, p, f, source)
	for _, outcome := range []string{"pending", "task", "unknown", "permanent_failure", "sent"} {
		op := "browser-outbox-" + outcome
		item := corefixture.RoleWork[delivery.OutboxItem](t, p, routerToken, "reply_trigger_message", delivery.ReplyRequest{OperationID: op, Content: corefixture.MarkdownReply("Observer reply " + outcome), MessageID: m.MessageID})
		if outcome == "pending" {
			continue
		}
		var req coreserver.OutboxCommand
		switch outcome {
		case "task":
			req = corefixture.OutboxResult(item, "pending", "")
			req.TaskID = "observer-task-42"
		case "sent":
			code, _ := corefixture.Request(t, http.MethodPost, channel, "/send", "", item)
			require.Equal(t, http.StatusOK, code)
			req = corefixture.OutboxResult(item, outcome, "")
			req.TaskID = "observer-send-task"
		default:
			req = corefixture.OutboxResult(item, outcome, "observer_"+outcome)
		}
		corefixture.ResultOutbox(t, p, f.Token, req)
	}
	corefixture.RoleWork[delivery.OutboxItem](t, p, routerToken, "reply_trigger_message", delivery.ReplyRequest{
		OperationID: "browser-outbox-markdown", MessageID: m.MessageID,
		Content: corefixture.MarkdownReply("**Formatted reply**"),
	})
	corefixture.RoleWork[delivery.OutboxItem](t, p, routerToken, "reply_trigger_message", delivery.ReplyRequest{
		OperationID: "browser-outbox-options", MessageID: m.MessageID,
		Content: model.StructuredContent{Type: "options", Data: json.RawMessage(`{"prompt":"**Choose what to do.**\n\n![Do not fetch](https://example.invalid/outbox-image.png)\n\n<span data-marker=\"outbox-raw-html\">raw HTML</span>","options":[{"id":"pause","label":"Pause"},{"id":"continue","label":"Continue"}]}`)},
	})
	corefixture.WaitDelivered(t, p, m.MessageID, "router", "")
	for _, notice := range corefixture.WorkEvents(t, p, "outbox_failed") {
		corefixture.WaitWorkEvent(t, p, notice.ID, "sent")
	}
}
