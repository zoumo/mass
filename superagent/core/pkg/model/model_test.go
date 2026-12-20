package model

import (
	"encoding/json"
	"testing"
)

func TestStructuredContentNormalize(t *testing.T) {
	content := StructuredContent{Type: "markdown", Data: json.RawMessage(`{"text":"  hello  "}`)}
	if err := content.Normalize(); err != nil {
		t.Fatal(err)
	}
	if string(content.Data) != `{"text":"  hello  "}` {
		t.Fatalf("unexpected normalized content %s", content.Data)
	}
}

func TestStructuredContentRejectsBlankText(t *testing.T) {
	content := StructuredContent{Type: "markdown", Data: json.RawMessage(`{"text":"   "}`)}
	if err := content.Normalize(); err == nil {
		t.Fatal("expected blank text rejection")
	}
}

func TestStableWireValuesMarshal(t *testing.T) {
	receipt := Receipt{Status: "accepted", MessageID: "message_1", ThreadID: "thread_1"}
	raw, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"status":"accepted","duplicate":false,"messageId":"message_1","threadId":"thread_1","acceptedAt":""}` {
		t.Fatalf("unexpected receipt JSON %s", raw)
	}
}
