package core_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
)

func assertSessionProfile(t *testing.T, massd *client.Client, peer *nativeSubmitPeer, binding core.SessionBinding, want core.ExecutionProfile) {
	t.Helper()
	require.Equal(t, want, binding.ExecutionProfile)
	var session resource.Session
	require.NoError(t, massd.GetSession(t.Context(), resource.SessionRef{SessionID: binding.SessionID}, &session))
	require.Equal(t, want.RuntimeRef, session.Spec.RuntimeRef)
	require.Equal(t, binding.Workspace, session.Spec.Cwd)
	require.Equal(t, binding.Namespace, session.Metadata.Namespace)
	require.Equal(t, binding.SessionUID, session.Metadata.UID)
	config := runtime.InitialSessionConfig{Model: want.Model, Effort: want.Effort, PermissionPreset: agent.PermissionPresetFullAccess}
	require.Equal(t, &config, session.Spec.Config)
	tools := &runtime.ToolOptions{Elicitation: new(false)}
	if binding.Role == "issue" {
		tools.DisableSubagents = new(true)
	}
	require.Equal(t, tools, session.Spec.Tools)
	require.Equal(t, &agent.EffectiveTools{}, session.Status.EffectiveTools)
	native, ok := peer.initialConfigs.Load(binding.SessionID)
	require.True(t, ok)
	require.Equal(t, config, native)
	nativeConfig, ok := peer.nativeConfigs.Load(binding.SessionID)
	require.True(t, ok)
	nativeTools := nativeConfig.(nativeSubmitConfig)
	require.Equal(t, new(false), nativeTools.Elicitation)
	if binding.Role == "issue" {
		require.Equal(t, new(false), nativeTools.MultiAgent)
		require.Equal(t, new(false), nativeTools.MultiAgentV2)
	} else {
		require.Nil(t, nativeTools.MultiAgent)
		require.Nil(t, nativeTools.MultiAgentV2)
	}
}

func assertTemplateAccess(t *testing.T, p *corefixture.Process, binding core.SessionBinding, f *corefixture.Fixture, mcp *roleMCPClient, permitted bool) {
	t.Helper()
	var result struct {
		Tools []struct {
			Name string
		}
	}
	require.NoError(t, json.Unmarshal(mcp.call("tools/list", struct{}{})["result"], &result))
	var tools []string
	for _, tool := range result.Tools {
		tools = append(tools, tool.Name)
	}
	if binding.Role == "router" {
		require.Contains(t, tools, "get_issue")
		mcpWorkError(t, mcp, "get_issue", "invalid_argument", map[string]any{"issueId": "other", "include": []string{"executionTemplates"}})
		return
	}
	if permitted {
		require.Contains(t, tools, "get_issue")
		return
	}
	require.NotContains(t, tools, "get_issue")
	mcpWorkError(t, mcp, "get_issue", "forbidden", struct{}{})
	code, body := corefixture.RequestMCPTool(t, p.Endpoint, "get_issue", corefixture.RoleToken(t, f, binding), struct{}{})
	errorCode(t, code, body, http.StatusForbidden, "forbidden")
}

func queryTemplates(t *testing.T, issue *roleMCPClient) []map[string]string {
	t.Helper()
	return mcpWork[struct{ ExecutionTemplates []map[string]string }](t, issue, "get_issue", map[string][]string{"include": {"executionTemplates"}}).ExecutionTemplates
}

func assertTemplateInputs(t *testing.T, issue *roleMCPClient) {
	t.Helper()
	var result struct {
		Tools []struct {
			Name        string
			InputSchema struct {
				Required   []string
				Properties map[string]json.RawMessage
			}
		}
	}
	require.NoError(t, json.Unmarshal(issue.call("tools/list", struct{}{})["result"], &result))
	checked := 0
	for _, tool := range result.Tools {
		if tool.Name != "create_ticket" && tool.Name != "start_ticket" {
			continue
		}
		checked++
		require.Contains(t, tool.InputSchema.Properties, "template")
		for _, key := range []string{"runtimeRef", "model", "effort"} {
			require.NotContains(t, tool.InputSchema.Properties, key)
		}
		if tool.Name == "create_ticket" {
			require.Contains(t, tool.InputSchema.Required, "template")
		} else {
			require.NotContains(t, tool.InputSchema.Required, "template")
		}
	}
	require.Equal(t, 2, checked)
}

func TestSingleTicketTemplateRequiresName(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	endpoint, _ := startEventTestMassd(t, peer)
	f, _ := corefixture.EventFixture(t, endpoint)
	raw, err := os.ReadFile(f.Config)
	require.NoError(t, err)
	config, _, found := strings.Cut(string(raw), "      - name: review\n")
	require.True(t, found)
	corefixture.WriteFile(t, f.Config, config)
	p := f.Start()
	router := startRoleMCP(t, f, corefixture.WaitBinding(t, p, "router", "", "ready"))
	issueBinding, _ := nativeWorkIssue(t, f, p, peer, router, "one-template")
	issue := startRoleMCP(t, f, issueBinding)
	require.Equal(t, []map[string]string{{"name": "default", "description": "Implement changes"}}, queryTemplates(t, issue))

	request := corefixture.TicketInput(f.Dir, "single-template")
	mcpWorkError(t, issue, "create_ticket", "invalid_argument", map[string]any{
		"operationId": request.OperationID, "title": request.Title, "goal": request.Goal, "start": true,
	})
	require.Empty(t, corefixture.Page(t, p, "tickets").Items)
	require.Empty(t, ticketBindings(t, p))

	work := mcpWork[core.WorkReceipt](t, issue, "create_ticket", request)
	require.Equal(t, "default", work.Ticket.Template)
}

func TestExecutionTemplateSelectionAndRestart(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	endpoint, massd := startEventTestMassd(t, peer)
	var baseRuntime resource.Runtime
	require.NoError(t, massd.GetRuntime(t.Context(), "agent", &baseRuntime))
	for _, name := range []string{"router-agent", "issue-agent"} {
		require.NoError(t, massd.CreateRuntime(t.Context(), resource.Runtime{
			Metadata: resource.Metadata{Name: name}, Spec: baseRuntime.Spec,
		}, nil))
	}

	f, _ := corefixture.EventFixture(t, endpoint)
	raw, err := os.ReadFile(f.Config)
	require.NoError(t, err)
	cwd, err := filepath.EvalSymlinks(f.Dir)
	require.NoError(t, err)
	routerWorkspace := filepath.Join(cwd, "router-workspace")
	require.NoError(t, os.Mkdir(routerWorkspace, 0o700))
	config := strings.Replace(string(raw), fmt.Sprintf("workspace: %q", cwd), fmt.Sprintf("workspace: %q", routerWorkspace), 1)
	config = strings.Replace(config, "runtimeRef: agent\n    model: router-model", "runtimeRef: router-agent\n    model: router-model", 1)
	config = strings.Replace(config, "runtimeRef: agent\n    model: issue-model", "runtimeRef: issue-agent\n    model: issue-model\n    effort: medium", 1)
	const additionalTemplates = `      - name: unavailable
        runtimeRef: missing-agent
        model: missing-model
        description: Missing Runtime fixture
      - name: careful
        runtimeRef: agent
        model: ticket-model
        effort: high
        description: Work in depth
      - name: native
        runtimeRef: agent
`
	corefixture.WriteFile(t, f.Config, config+additionalTemplates)
	p := f.Start()
	routerBinding := corefixture.WaitBinding(t, p, "router", "", "ready")
	router := startRoleMCP(t, f, routerBinding)
	routerProfile := core.ExecutionProfile{RuntimeRef: "router-agent", Model: "router-model", Effort: "low"}
	require.Equal(t, routerWorkspace, routerBinding.Workspace)
	assertSessionProfile(t, massd, peer, routerBinding, routerProfile)
	routerRef := resource.SessionRef{SessionID: routerBinding.SessionID}
	var savedRouter resource.Session
	require.NoError(t, massd.GetSession(t.Context(), routerRef, &savedRouter))
	require.NotEmpty(t, savedRouter.Spec.SystemPrompt)
	require.NoError(t, massd.CloseSession(t.Context(), routerRef, nil))
	require.NoError(t, massd.ResumeSession(t.Context(), routerRef, nil))
	resumedPrompt, ok := peer.resumePrompts.Load(routerBinding.SessionID)
	require.True(t, ok && resumedPrompt == savedRouter.Spec.SystemPrompt, "resume must apply the saved developer instructions to the original thread")
	resumedConfig, ok := peer.resumeConfigs.Load(routerBinding.SessionID)
	require.True(t, ok)
	require.Equal(t, agent.PermissionPresetFullAccess, resumedConfig.(runtime.InitialSessionConfig).PermissionPreset)
	assertTemplateAccess(t, p, routerBinding, f, router, false)

	issueBinding, _ := nativeWorkIssue(t, f, p, peer, router, "execution-templates")
	issue := startRoleMCP(t, f, issueBinding)
	issueProfile := core.ExecutionProfile{RuntimeRef: "issue-agent", Model: "issue-model", Effort: "medium"}
	require.Equal(t, f.Dir, issueBinding.Workspace)
	assertSessionProfile(t, massd, peer, issueBinding, issueProfile)
	var issueSession resource.Session
	require.NoError(t, massd.GetSession(t.Context(), resource.SessionRef{SessionID: issueBinding.SessionID}, &issueSession))
	_, templateJSON, found := strings.Cut(issueSession.Spec.SystemPrompt, "\nConfigured Ticket Agent templates\n")
	require.True(t, found)
	var promptTemplates []map[string]string
	require.NoError(t, json.Unmarshal([]byte(templateJSON), &promptTemplates))
	wantTemplates := []map[string]string{
		{"name": "default", "description": "Implement changes"},
		{"name": "review", "description": "Review results"},
		{"name": "unavailable", "description": "Missing Runtime fixture"},
		{"name": "careful", "description": "Work in depth"},
		{"name": "native", "description": ""},
	}
	require.Equal(t, wantTemplates, promptTemplates)
	for _, instruction := range []string{"zero Tickets", "template by its description", "independent acceptance Ticket", "End your turn", "reopen_issue", "update_issue_summary"} {
		require.Contains(t, issueSession.Spec.SystemPrompt, instruction)
	}
	require.NotContains(t, issueSession.Spec.SystemPrompt, "submit_report")
	require.Equal(t, wantTemplates, queryTemplates(t, issue))
	assertTemplateAccess(t, p, issueBinding, f, issue, true)
	assertTemplateInputs(t, issue)
	missing := core.ExecutionProfile{RuntimeRef: "missing-agent", Model: "missing-model"}
	mcpWorkError(t, issue, "get_issue", "invalid_argument", map[string]string{"runtimeRef": "agent"})

	started := corefixture.TicketInput(f.Dir, "start-with-create")
	started.Start = true
	invalid := map[string]any{
		"operationId": started.OperationID, "title": started.Title, "goal": started.Goal, "start": true,
	}
	mcpWorkError(t, issue, "create_ticket", "invalid_argument", invalid)
	for _, value := range []any{nil, "", "  ", "unknown", 123} {
		invalid["template"] = value
		mcpWorkError(t, issue, "create_ticket", "invalid_argument", invalid)
	}
	invalid["template"] = "default"
	for _, key := range []string{"runtimeRef", "model", "effort"} {
		invalid[key] = "obsolete"
		mcpWorkError(t, issue, "create_ticket", "invalid_argument", invalid)
		delete(invalid, key)
	}
	require.Empty(t, corefixture.Page(t, p, "tickets").Items)
	require.Empty(t, ticketBindings(t, p))
	require.Len(t, corefixture.Bindings(t, p), 2)
	require.Empty(t, corefixture.WorkEvents(t, p, "ticket_session_started"))

	work := mcpWork[core.WorkReceipt](t, issue, "create_ticket", started)
	initialRetry := mcpWork[core.WorkReceipt](t, issue, "create_ticket", started)
	require.Equal(t, work.Ticket, initialRetry.Ticket)
	require.Equal(t, work.SessionBinding.ID, initialRetry.SessionBinding.ID)
	require.Equal(t, "default", work.Ticket.Template)
	require.Equal(t, corefixture.TicketModel, work.Ticket.ExecutionProfile)
	first := verifyTemplateTicket(t, p, massd, peer, work, corefixture.TicketModel)
	ticket := startRoleMCP(t, f, first)
	assertTemplateAccess(t, p, first, f, ticket, false)
	require.Equal(t, corefixture.TicketModel, mcpWork[core.WorkReceipt](t, ticket, "get_ticket", struct{}{}).Ticket.ExecutionProfile)
	changedRetry := started
	changedRetry.Template = "review"
	mcpWorkError(t, issue, "create_ticket", "conflict", changedRetry)

	keep := mcpWork[core.WorkReceipt](t, issue, "create_ticket", corefixture.TicketInput(f.Dir, "use-removed-template")).Ticket
	switchTicket := mcpWork[core.WorkReceipt](t, issue, "create_ticket", corefixture.TicketInput(f.Dir, "switch-template")).Ticket
	switchTicket = blockers(t, issue, switchTicket, "pending-approval", corefixture.Human("Wait for evidence"))
	baseStart := corefixture.StartRequest("replace-profile", switchTicket)
	for _, invalid := range []map[string]any{{"template": nil}, {"model": "review-model"}, {"runtimeRef": "agent"}, {"effort": "high"}} {
		invalid["operationId"] = "invalid-selection"
		invalid["ticketId"] = switchTicket.ID
		invalid["expectedRevision"] = switchTicket.Revision
		mcpWorkError(t, issue, "start_ticket", "invalid_argument", invalid)
	}
	override := baseStart
	override.Template = new("review")
	stale := override
	stale.ExpectedRevision--
	mcpWorkError(t, issue, "start_ticket", "conflict", stale)
	mcpWorkError(t, issue, "start_ticket", "failed_precondition", override)
	current := corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+switchTicket.ID)
	require.Equal(t, switchTicket, current)
	require.Len(t, ticketBindings(t, p), 1)
	require.Len(t, corefixture.Bindings(t, p), 3)
	require.Len(t, corefixture.WorkEvents(t, p, "ticket_session_started"), 1)

	originalBindings := []core.SessionBinding{routerBinding, issueBinding, first}
	originalSpecs := make([]resource.SessionSpec, 0, len(originalBindings))
	for _, binding := range originalBindings {
		var session resource.Session
		require.NoError(t, massd.GetSession(t.Context(), resource.SessionRef{SessionID: binding.SessionID}, &session))
		originalSpecs = append(originalSpecs, session.Spec)
	}

	p.Stop(t, false)
	equivalent := strings.Replace(config, "sessions:\n", "sessions:\n  namespace: superagent\n", 1)
	corefixture.WriteFile(t, f.Config, equivalent+additionalTemplates)
	p = f.Start()
	for i, binding := range originalBindings {
		identity := binding.OwnerID
		if binding.Role == "ticket" {
			identity = binding.ID
		}
		restored := corefixture.WaitBinding(t, p, binding.Role, identity, "ready")
		require.Equal(t, binding.ID, restored.ID)
		require.Equal(t, binding.Name, restored.Name)
		require.Equal(t, binding.Namespace, restored.Namespace)
		require.Equal(t, binding.SessionID, restored.SessionID)
		require.Equal(t, binding.SessionUID, restored.SessionUID)
		var session resource.Session
		require.NoError(t, massd.GetSession(t.Context(), resource.SessionRef{SessionID: restored.SessionID}, &session))
		require.Equal(t, originalSpecs[i], session.Spec)
		assertSessionProfile(t, massd, peer, restored, binding.ExecutionProfile)
	}

	p.Stop(t, false)
	updated := strings.Replace(equivalent, "      - name: default\n        runtimeRef: agent\n        model: ticket-model\n        effort: medium\n        description: Implement changes\n", "", 1)
	updated = strings.Replace(updated, "description: Review results", "description: Review results with new guidance", 1)
	corefixture.WriteFile(t, f.Config, strings.Replace(updated, "effort: low", "effort: high", 1)+additionalTemplates)
	f.Fails("failed_precondition")
	corefixture.WriteFile(t, f.Config, updated+additionalTemplates)
	p = f.Start()
	require.Equal(t, routerBinding.SessionUID, corefixture.WaitBinding(t, p, "router", "", "ready").SessionUID)
	require.Equal(t, issueBinding.SessionUID, corefixture.WaitBinding(t, p, "issue", issueBinding.OwnerID, "ready").SessionUID)
	recovered := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
	require.Equal(t, first.ID, recovered.ID)
	require.Equal(t, first.SessionID, recovered.SessionID)
	require.Equal(t, first.SessionUID, recovered.SessionUID)
	assertSessionProfile(t, massd, peer, recovered, corefixture.TicketModel)
	retry := mcpWork[core.WorkReceipt](t, issue, "create_ticket", started)
	require.Equal(t, work.Ticket, retry.Ticket)
	require.Equal(t, work.SessionBinding.ID, retry.SessionBinding.ID)
	require.Equal(t, keep, corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+keep.ID))
	wantTemplates[1]["description"] = "Review results with new guidance"
	require.Equal(t, wantTemplates[1:], queryTemplates(t, issue))

	removed := corefixture.StartRequest("explicit-removed", keep)
	removed.Template = new("default")
	mcpWorkError(t, issue, "start_ticket", "invalid_argument", removed)
	require.Equal(t, keep, corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+keep.ID))
	verifyTemplateTicket(t, p, massd, peer, mcpWork[core.WorkReceipt](t, issue, "start_ticket", corefixture.StartRequest("keep-profile", keep)), corefixture.TicketModel)

	override.Resolve = []core.BlockerResolution{{BlockerID: switchTicket.Blockers[0].ID, Reason: "Verified evidence"}}
	replacement := mcpWork[core.WorkReceipt](t, issue, "start_ticket", override)
	require.Empty(t, replacement.Ticket.Blockers)
	require.Equal(t, "review", replacement.Ticket.Template)
	require.Equal(t, corefixture.ReviewModel, replacement.Ticket.ExecutionProfile)
	verifyTemplateTicket(t, p, massd, peer, replacement, corefixture.ReviewModel)

	badRuntime := corefixture.TicketInput(f.Dir, "missing-runtime")
	badRuntime.Template, badRuntime.Start = "unavailable", true
	unavailable := mcpWork[core.WorkReceipt](t, issue, "create_ticket", badRuntime)
	require.Equal(t, missing, unavailable.Ticket.ExecutionProfile)
	var pending core.SessionBinding
	require.Eventually(t, func() bool {
		pending = corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+unavailable.SessionBinding.ID)
		return pending.LastError != ""
	}, 5*time.Second, 50*time.Millisecond)
	require.Equal(t, missing, pending.ExecutionProfile)
	require.Equal(t, "pending", pending.State)
	require.Contains(t, pending.LastError, "session_prepare_not_found")
	require.Empty(t, pending.SessionID)
	for _, selection := range []struct {
		name string
		want core.ExecutionProfile
	}{
		{"careful", core.ExecutionProfile{RuntimeRef: corefixture.TicketModel.RuntimeRef, Model: corefixture.TicketModel.Model, Effort: "high"}},
		{"native", core.ExecutionProfile{RuntimeRef: "agent"}},
	} {
		req := corefixture.TicketInput(f.Dir, "select-"+selection.name)
		req.Template, req.Start = selection.name, true
		selected := mcpWork[core.WorkReceipt](t, issue, "create_ticket", req)
		require.Equal(t, selection.name, selected.Ticket.Template)
		binding := verifyTemplateTicket(t, p, massd, peer, selected, selection.want)
		if selection.name == "native" {
			var session resource.Session
			require.NoError(t, massd.GetSession(t.Context(), resource.SessionRef{SessionID: binding.SessionID}, &session))
			rawConfig, err := json.Marshal(session.Spec.Config)
			require.NoError(t, err)
			require.JSONEq(t, `{"permissionPreset":"fullAccess"}`, string(rawConfig))
		}
	}
}

func verifyTemplateTicket(t *testing.T, p *corefixture.Process, massd *client.Client, peer *nativeSubmitPeer, work core.WorkReceipt, profile core.ExecutionProfile) core.SessionBinding {
	t.Helper()
	require.NotNil(t, work.SessionBinding)
	binding := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
	assertSessionProfile(t, massd, peer, binding, profile)
	call := peer.next(t, "turn/start")
	require.Equal(t, binding.SessionID, call.session)
	require.Equal(t, "ticket_session_started", decodeInternalBatch(t, call, work.SessionBinding.StartEventID)[0].Kind)
	call.accept()
	corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "sent")
	return binding
}
