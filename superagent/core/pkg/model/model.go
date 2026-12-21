// Package model contains dependency-light Core wire and domain values.
package model

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/zoumo/mass/massd/pkg/events"
)

type Error struct {
	Code            string `json:"code"`
	Message         string `json:"message"`
	Retryable       bool   `json:"retryable"`
	Resource        string `json:"resource,omitempty"`
	CurrentRevision int    `json:"currentRevision,omitempty"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func Problem(code, message string) *Error {
	return &Error{Code: code, Message: message, Retryable: code == "unavailable"}
}

type Message struct {
	Source                string                   `json:"source"`
	AccountID             string                   `json:"accountId"`
	SourceMessageID       string                   `json:"sourceMessageId"`
	Content               []events.ContentBlock    `json:"content"`
	TriggerMeta           json.RawMessage          `json:"_meta,omitempty"`
	ReplyTarget           json.RawMessage          `json:"replyTarget,omitempty"`
	InReplyToOutboxID     string                   `json:"inReplyToOutboxId,omitempty"`
	ID                    string                   `json:"id"`
	ThreadID              string                   `json:"threadId"`
	ReceivedAt            string                   `json:"receivedAt"`
	Acceptance            string                   `json:"acceptance"`
	EventID               string                   `json:"eventId,omitempty"`
	RoutingPolicyConflict string                   `json:"routingPolicyConflict,omitempty"`
	RoutingPolicy         string                   `json:"-"`
	Scheduled             *ScheduledTaskActivation `json:"-"`
}

func (m Message) MarshalAgentPromptJSON() ([]byte, error) {
	return json.Marshal(map[string]any{"id": m.ID, "source": m.Source, "threadId": m.ThreadID, "content": m.Content})
}

type Thread struct {
	Source        string `json:"source"`
	RoutingPolicy string `json:"routingPolicy"`
	ID            string `json:"id"`
	CreatedAt     string `json:"createdAt"`
	LastMessageAt string `json:"lastMessageAt,omitempty"`
	Label         string `json:"label,omitempty"`
}

type Receipt struct {
	Status     string `json:"status"`
	Duplicate  bool   `json:"duplicate"`
	MessageID  string `json:"messageId"`
	ThreadID   string `json:"threadId"`
	AcceptedAt string `json:"acceptedAt"`
	EventID    string `json:"eventId,omitempty"`
}

type Page struct {
	UpdatedThrough string            `json:"updatedThrough,omitempty"`
	Items          []json.RawMessage `json:"items"`
	NextCursor     string            `json:"nextCursor,omitempty"`
}

type StructuredContent struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

type markdownContentData struct {
	Text string `json:"text"`
}
type contentOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}
type optionsContentData struct {
	Prompt  string          `json:"prompt"`
	Options []contentOption `json:"options"`
}
type contentSchemaSummary struct {
	Type        string `json:"type"`
	Description string `json:"description"`
}
type contentSchema struct {
	contentSchemaSummary
	Schema   map[string]any    `json:"schema"`
	Example  StructuredContent `json:"example"`
	validate func(json.RawMessage) (any, error)
}

var contentSchemas = []contentSchema{
	{contentSchemaSummary: contentSchemaSummary{"markdown", "Send plain text or formatted Markdown."}, Schema: objectSchema(map[string]any{"text": contentStringSchema()}, "text"), Example: StructuredContent{Type: "markdown", Data: json.RawMessage(`{"text":"**Checks passed.**"}`)}, validate: validateMarkdownContent},
	{contentSchemaSummary: contentSchemaSummary{"options", "Present a Markdown prompt and a list of choices."}, Schema: objectSchema(map[string]any{"prompt": contentStringSchema(), "options": map[string]any{"type": "array", "minItems": 2, "description": "Option IDs must be unique.", "items": objectSchema(map[string]any{"id": contentStringSchema(), "label": contentStringSchema()}, "id", "label")}}, "prompt", "options"), Example: StructuredContent{Type: "options", Data: json.RawMessage(`{"prompt":"**Checks passed.** What next?","options":[{"id":"continue","label":"Continue"},{"id":"pause","label":"Pause"}]}`)}, validate: validateOptionsContent},
}

func contentStringSchema() map[string]any {
	return map[string]any{"type": "string", "minLength": 1, "description": "Must contain a non-whitespace character and no NUL characters."}
}

func objectSchema(properties map[string]any, required ...string) map[string]any {
	return map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false}
}

func StructuredContentInputSchema() map[string]any {
	variants := make([]map[string]any, 0, len(contentSchemas))
	for _, schema := range contentSchemas {
		variants = append(variants, objectSchema(map[string]any{"type": map[string]any{"type": "string", "const": schema.Type}, "data": schema.Schema}, "type", "data"))
	}
	return map[string]any{"type": "object", "oneOf": variants}
}

func (c *StructuredContent) Normalize() error {
	if c == nil || c.Type == "" {
		return Problem("invalid_argument", "content.type is required")
	}
	schema, ok := contentSchemaByType(c.Type)
	if !ok {
		return Problem("invalid_argument", "content.type is not supported")
	}
	if len(c.Data) == 0 || c.Data[0] != '{' {
		return Problem("invalid_argument", "content.data must be an object")
	}
	validated, err := schema.validate(c.Data)
	if err != nil {
		return err
	}
	c.Data, err = json.Marshal(validated)
	return err
}

func contentSchemaByType(name string) (contentSchema, bool) {
	for _, schema := range contentSchemas {
		if schema.Type == name {
			return schema, true
		}
	}
	return contentSchema{}, false
}

func ValidateContentString(value, path string) error {
	if strings.TrimSpace(value) == "" || strings.ContainsRune(value, 0) {
		return Problem("invalid_argument", path+" must be nonblank and contain no NUL characters")
	}
	return nil
}

func decodeStrict(raw json.RawMessage, dst any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(dst)
}

func validateMarkdownContent(raw json.RawMessage) (any, error) {
	var data markdownContentData
	if err := decodeStrict(raw, &data); err != nil {
		return nil, Problem("invalid_argument", "content.data for markdown must contain a text string")
	}
	return data, ValidateContentString(data.Text, "content.data.text")
}

func validateOptionsContent(raw json.RawMessage) (any, error) {
	var data optionsContentData
	if err := decodeStrict(raw, &data); err != nil {
		return nil, Problem("invalid_argument", "content.data for options must contain a prompt string and an options array of id and label strings")
	}
	if err := ValidateContentString(data.Prompt, "content.data.prompt"); err != nil {
		return nil, err
	}
	if len(data.Options) < 2 {
		return nil, Problem("invalid_argument", "content.data.options must contain at least two options")
	}
	ids := make(map[string]struct{}, len(data.Options))
	for i, option := range data.Options {
		path := fmt.Sprintf("content.data.options[%d]", i)
		if err := ValidateContentString(option.ID, path+".id"); err != nil {
			return nil, err
		}
		if err := ValidateContentString(option.Label, path+".label"); err != nil {
			return nil, err
		}
		if _, exists := ids[option.ID]; exists {
			return nil, Problem("invalid_argument", path+".id must be unique")
		}
		ids[option.ID] = struct{}{}
	}
	return data, nil
}

// ScheduledTaskActivation identifies the Issue that owns a scheduled message.
type ScheduledTaskActivation struct {
	TaskID, IssueID, Method, ScheduledFor string
	Revision                              int
}
