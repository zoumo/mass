package core

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
)

func TestMarkdownInputBudgetBoundaries(t *testing.T) {
	message := func(size int) json.RawMessage {
		const prefix = `[{"type":"text","text":"`
		const suffix = `"}]`
		return json.RawMessage(prefix + strings.Repeat("a", size-len(prefix)-len(suffix)) + suffix)
	}
	view := internalEvent{ID: "first", Kind: routeRequestKind, replyInstruction: dwsReplyInstructionPrefix}
	require.NoError(t, view.attachMessageContent("message-id", message(inlineMessageBytes)))
	require.Len(t, view.messageContent, 1)
	require.NoError(t, view.attachMessageContent("omitted-id", message(inlineMessageBytes+1)))
	require.Len(t, view.messageContent, 1)

	batch := newMarkdownInputBatch(SessionBinding{Role: "router", RuntimeType: "codex"})
	view.messageContent[0].Blocks = append(view.messageContent[0].Blocks,
		events.ContentBlock{Image: &events.ContentBlockImage{Data: "aA==", MIMEType: "image/png"}},
		events.ContentBlock{Audio: &events.ContentBlockAudio{Data: "aA==", MIMEType: "audio/wav"}},
		events.ContentBlock{ResourceLink: &events.ContentBlockResourceLink{
			URI: "https://media.example.invalid/only-read-by-reference.pdf", Name: "PDF", MIMEType: new("application/pdf"),
		}},
	)
	added, enriched, err := batch.appendEvent(view, internalEvent{ID: view.ID, Kind: view.Kind})
	require.NoError(t, err)
	require.True(t, added && enriched)
	input, err := batch.input()
	require.NoError(t, err)
	require.Len(t, input.Content, 3)
	require.Contains(t, input.Content[0].Text.Text, `"attachments":[{"inputIndex":1,"type":"image"},{"inputIndex":2,"type":"audio"}]`)
	require.NotContains(t, input.Content[0].Text.Text, "only-read-by-reference")

	size := len(input.Content[0].Text.Text)
	for _, block := range input.Content[1:] {
		raw, err := json.Marshal(block)
		require.NoError(t, err)
		size += 1 + len(raw)
	}
	require.Equal(t, size, batch.size)

	minimal := internalEvent{ID: "second", Kind: contextSupplement}
	exact := minimal
	content := StructuredContent{Type: "markdown", Data: json.RawMessage(`{"text":""}`)}
	exact.Content = &content
	candidate, err := batch.renderEvent(exact)
	require.NoError(t, err)
	exactBodySize := previewBytes - candidate.size
	content.Data = json.RawMessage(`{"text":"` + strings.Repeat("x", exactBodySize) + `"}`)
	candidate, err = batch.renderEvent(exact)
	require.NoError(t, err)
	require.Equal(t, previewBytes, candidate.size)
	batch.size = batchBytes - candidate.size
	require.True(t, batch.fits(candidate))
	batch.size++
	require.False(t, batch.fits(candidate))
	batch.size = 0
	content.Data = json.RawMessage(`{"text":"` + strings.Repeat("x", exactBodySize+1) + `"}`)
	over, err := batch.renderEvent(exact)
	require.NoError(t, err)
	require.Equal(t, previewBytes+1, over.size)
	require.False(t, batch.fits(over))
}
