package model

import (
	"encoding/json"
	"errors"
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

func TestDecodeSubmitTriggerMessageRejectsUnknownAndTrailingFields(t *testing.T) {
	for _, raw := range []json.RawMessage{
		json.RawMessage(`{"operationId":"op","message":{"sourceMessageId":"message","threadId":"thread","content":[],"extra":true}}`),
		json.RawMessage(`{} {}`),
	} {
		var request SubmitTriggerMessageRequest
		err := DecodeSubmitTriggerMessage(raw, &request)
		if err == nil {
			t.Fatalf("expected strict decode failure for %s", raw)
		}
		var problem *Error
		if !errors.As(err, &problem) || problem.Code != "invalid_argument" {
			t.Fatalf("expected invalid_argument problem, got %T %v", err, err)
		}
	}
}

func TestStructuredContentRejectsUnknownFields(t *testing.T) {
	for _, content := range []StructuredContent{
		{Type: "markdown", Data: json.RawMessage(`{"text":"hello","unexpected":true}`)},
		{Type: "options", Data: json.RawMessage(`{"prompt":"choose","options":[{"id":"a","label":"A","unexpected":true},{"id":"b","label":"B"}],"unexpected":true}`)},
	} {
		if err := content.Normalize(); err == nil {
			t.Fatalf("expected unknown field rejection for %s", content.Type)
		}
	}
}
