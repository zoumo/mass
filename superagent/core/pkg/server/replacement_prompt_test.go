package server

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

func TestReplacementPromptBudget(t *testing.T) {
	text := (&replacementPrompt{
		Role: "ticket", ObjectID: "mass-i1-t1", Revision: 7,
		Title: strings.Repeat("长标题\n", 500), Status: "active", Unverified: []string{"evt-check"},
		Pending: []string{"evt-first", "evt-second"},
	}).render(true)
	require.True(t, fitsReplacementPrompt(text))
	require.True(t, utf8.ValidString(text))
	require.Contains(t, text, "你正在接替前一个 Session 继续处理 Ticket mass-i1-t1。")
	require.Contains(t, text, "revision 7")
	require.Less(t, strings.Index(text, "evt-first"), strings.Index(text, "evt-second"))
	require.NotContains(t, text, "长标题\n")
	batch := newMarkdownInputBatch(sessionpkg.SessionBinding{Role: "ticket"})
	batch.handoff, batch.size = text, batch.size+len(text)
	accepted := 0
	for index := range batchLimit {
		event := internalEvent{
			ID: fmt.Sprintf("event-%d", index), Kind: ticketSessionUpdateKind,
			Content: &model.StructuredContent{
				Type: "markdown",
				Data: json.RawMessage(`{"text":"` + strings.Repeat("大", 1500) + `"}`),
			},
		}
		added, err := batch.appendEvent(event, event)
		require.NoError(t, err)
		if !added {
			break
		}
		accepted++
	}
	require.Positive(t, accepted)
	require.Less(t, accepted, batchLimit)
	input, err := batch.input()
	require.NoError(t, err)
	require.Len(t, input.Content, 1)
	require.NotNil(t, input.Content[0].Text)
	require.Len(t, input.Content[0].Text.Text, batch.size)
	require.LessOrEqual(t, batch.size, batchBytes)
}
