package corefixture

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg/model"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

func RoleWork[T any](t *testing.T, p *Process, token, name string, request any) T {
	t.Helper()
	var out T
	require.NoError(t, json.Unmarshal(RoleCall(t, p, token, name, request), &out))
	return out
}

func TicketInput(workspace, id string) ticketpkg.CreateTicketRequest {
	return ticketpkg.CreateTicketRequest{OperationID: id, Title: "Validate sample output", Workspace: workspace, Template: "default"}
}

type WorkEventRecord struct {
	InternalEvent
	Status   string `json:"status"`
	SentAt   string `json:"sentAt"`
	Revision int    `json:"revision"`
}

func WorkEvents(t *testing.T, p *Process, kind string) []WorkEventRecord {
	t.Helper()
	records := ReadRecord[struct{ Items []WorkEventRecord }](t, p, "internal-events?limit=200")
	var found []WorkEventRecord
	for _, item := range records.Items {
		if item.Kind == kind {
			found = append(found, item)
		}
	}
	return found
}

func WaitWorkEvent(t *testing.T, p *Process, id, status string) WorkEventRecord {
	t.Helper()
	var found WorkEventRecord
	require.Eventually(t, func() bool {
		found = ReadRecord[WorkEventRecord](t, p, "internal-events/"+id)
		return found.Status == status
	}, 7*time.Second, 20*time.Millisecond, "%s should be %s", id, status)
	return found
}

func WorkContent(text string) *model.StructuredContent {
	content := MarkdownReply(text)
	return &content
}

func MessageRefs(ids ...string) []ticketpkg.EventReference {
	var refs []ticketpkg.EventReference
	for _, id := range ids {
		refs = append(refs, ticketpkg.EventReference{Kind: "trigger_message", ID: id})
	}
	return refs
}
