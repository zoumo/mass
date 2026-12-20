package ticket

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

func TestTicketReferenceSelection(t *testing.T) {
	const legacy = `{"operationId":"op","ticketId":"t","expectedRevision":1,"refs":[{"kind":"trigger_message","id":"m"}]}`
	decode := func(raw string) TicketRequest {
		t.Helper()
		var req TicketRequest
		require.NoError(t, DecodeInput([]byte(raw), "send_to_ticket", &req))
		return req
	}
	original := decode(legacy)
	plain := decode(`{"operationId":"op","ticketId":"t","expectedRevision":1,"refs":[{"kind":"trigger_message","id":"m","inline":false}]}`)
	require.Equal(t, model.CreationDigest(json.RawMessage(legacy)), model.CreationDigest(plain))
	require.Equal(t, model.CreationDigest(original), model.CreationDigest(plain))
	selected := decode(`{"operationId":"op","ticketId":"t","expectedRevision":1,"refs":[{"kind":"trigger_message","id":"m","inline":true}]}`)
	require.NotEqual(t, model.CreationDigest(original), model.CreationDigest(selected))
	for _, value := range []string{"true", "false", "null", "42", `"true"`, "{}", "[]"} {
		input := []byte(`{"refs":[{"kind":"trigger_message","id":"m","inline":` + value + `}]}`)
		for _, tool := range []string{"block_ticket", "complete_ticket", "cancel_ticket"} {
			require.Equal(t, "invalid_argument", errorCode(DecodeInput(input, tool, &TicketRequest{})), tool, value)
		}
		err := issuepkg.ValidateMutation("complete_issue", input)
		require.Equal(t, "invalid_argument", errorCode(err))
		internal := []byte(`{"refs":[{"kind":"internal_event","id":"e","inline":` + value + `}]}`)
		for _, tool := range []string{"create_ticket", "reopen_ticket", "send_to_ticket", "supplement_ticket", "reply_issue"} {
			require.Equal(t, "invalid_argument", errorCode(DecodeInput(internal, tool, &TicketRequest{})), tool, value)
			err := DecodeInput(input, tool, &TicketRequest{})
			if value == "true" || value == "false" {
				require.NoError(t, err)
			} else {
				require.Equal(t, "invalid_argument", errorCode(err), tool, value)
			}
		}
	}
}
