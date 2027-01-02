package core_test

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	rpcfixture "github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func TestTemplateSnapshotSurvivesRestart(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	endpoint, massd := startEventTestMassd(t, peer)
	fixture, _ := corefixture.EventFixture(t, endpoint)
	raw, err := os.ReadFile(fixture.Config)
	require.NoError(t, err)
	process := fixture.Start()
	router := startRoleMCP(t, fixture, corefixture.WaitBinding(t, process, "router", "", "ready"))
	issueBinding, _ := nativeWorkIssue(t, fixture, process, peer, router, "snapshot-across-restart")
	issue := startRoleMCP(t, fixture, issueBinding)
	request := corefixture.TicketInput(fixture.Dir, "old-template")
	old := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", request)
	frozen := corefixture.WaitBinding(t, process, "ticket", old.Ticket.CurrentSessionBindingID, "unassigned")
	require.NotNil(t, frozen.TemplateSnapshot)
	require.Equal(t, request.Template, frozen.TemplateSnapshot.Name)
	require.NotEmpty(t, frozen.TemplateSnapshot.Version)
	require.Equal(t, corefixture.TicketModel, frozen.TemplateSnapshot.Profile)

	process.Stop(t, false)
	revised := strings.Replace(string(raw), "model: ticket-model", "model: ticket-model-v2", 1)
	revised = strings.Replace(revised, "    templates:\n", "    disableNativeEvents: true\n    templates:\n", 1)
	require.NotEqual(t, string(raw), revised)
	corefixture.WriteFile(t, fixture.Config, revised)
	process = fixture.Start()
	issue = startRoleMCP(t, fixture, corefixture.WaitBinding(t, process, "issue", issueBinding.OwnerID, "ready"))
	retained := corefixture.WaitBinding(t, process, "ticket", frozen.ID, "unassigned")
	require.Equal(t, frozen.TemplateSnapshot, retained.TemplateSnapshot)
	retried := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", request)
	require.Equal(t, old.Ticket.ID, retried.Ticket.ID)
	require.Equal(t, frozen.ID, retried.Ticket.CurrentSessionBindingID)

	created := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", corefixture.TicketInput(fixture.Dir, "new-template"))
	fresh := corefixture.WaitBinding(t, process, "ticket", created.Ticket.CurrentSessionBindingID, "unassigned")
	require.NotNil(t, fresh.TemplateSnapshot)
	require.Equal(t, frozen.TemplateSnapshot.Name, fresh.TemplateSnapshot.Name)
	require.NotEqual(t, frozen.TemplateSnapshot.Version, fresh.TemplateSnapshot.Version)
	require.Equal(t, session.ExecutionProfile{RuntimeRef: "agent", Model: "ticket-model-v2", Effort: "medium", DisableNativeEvents: true}, fresh.TemplateSnapshot.Profile)
	work := mcpWork[ticketpkg.WorkReceipt](t, issue, "send_to_ticket", corefixture.StartRequest("start-old-template", old.Ticket))
	ready := verifyTemplateTicket(t, process, massd, peer, work, corefixture.TicketModel)
	require.Equal(t, frozen.TemplateSnapshot, ready.TemplateSnapshot)
	var observed rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&observed)(massd.GetSessionV7(t.Context(), resource.SessionRef{Namespace: ready.Namespace, Name: ready.Name})))
	require.False(t, observed.Spec.DisableNativeEvents)
}
