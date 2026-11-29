package dws

import (
	"encoding/json"
	"testing"
)

func TestOutboxRendersStructuredReply(t *testing.T) {
	item := outboxItem{Content: outboxContent{Type: "options", Data: json.RawMessage(`{
		"prompt": "**Choose a response**",
		"options": [{"id": "later", "label": "Review later"}, {"id": "now", "label": "Start now"}]
	}`)}}
	const want = "**Choose a response**\n\n1. Review later\n2. Start now"
	if got := item.renderText(); got != want {
		t.Fatalf("rendered options = %q, want %q", got, want)
	}
	item.Content = outboxContent{Type: "markdown", Data: json.RawMessage(`{"text":"**Reply**"}`)}
	if got := item.renderText(); got != "**Reply**" {
		t.Fatalf("rendered Markdown = %q", got)
	}
}
