package core_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
)

func TestRoleSessionDefaultsThroughCLI(t *testing.T) {
	for _, entry := range []string{"serve", "compose"} {
		t.Run(entry, func(t *testing.T) {
			boundary := corefixture.NewRouteBoundaryWithRuntime(t, "fixture", "claude", "codex")
			boundary.Driver.AllowResume = true
			massd, err := client.New(boundary.URL, "", client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: 8})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, massd.Close()) })

			f := corefixture.New(t)
			f.SeedToken("triggers.token", f.Token)
			raw := fmt.Sprintf("dataDir: ./data\nlisten: 127.0.0.1:0\n%smassd:\n  endpoint: %q\n", corefixture.FixtureStableMCP, boundary.URL)
			if entry == "compose" {
				raw = "core:\n  " + strings.ReplaceAll(strings.TrimSuffix(raw, "\n"), "\n", "\n  ") + "\n"
			}
			corefixture.WriteFile(t, f.Config, raw)
			p := f.StartCommand(entry, f.Config)
			workspace := filepath.Join(f.Data, "router-workspace")
			require.DirExists(t, workspace)
			routerBinding := corefixture.WaitBinding(t, p, "router", "", "ready")
			require.Equal(t, "superagent-router", routerBinding.Namespace)
			assertDefaultSession(t, massd, routerBinding, "claude", workspace)

			message := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("defaults"))
			corefixture.WaitDelivered(t, p, message.MessageID, "router", "")
			router := startRoleMCPAt(t, f, routerBinding, p.Endpoint)
			route := corefixture.NewRoute("defaults", []string{message.MessageID}, f.Dir)
			decision := mcpWork[core.RouteDecision](t, router, "route_messages", route)
			topicID := decision.Targets[0].TopicID
			topicBinding := corefixture.WaitBinding(t, p, "topic", topicID, "ready")
			assertDefaultSession(t, massd, topicBinding, "codex", f.Dir)
			topic := startRoleMCPAt(t, f, topicBinding, p.Endpoint)
			require.Equal(t, []map[string]string{{"name": "default", "description": ""}}, queryTemplates(t, topic))
			ticketRequest := corefixture.TicketInput(f.Dir, "default-ticket")
			ticketRequest.Start = true
			work := mcpWork[core.WorkReceipt](t, topic, "create_ticket", ticketRequest)
			require.NotNil(t, work.SessionBinding)
			ticketBinding := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
			assertDefaultSession(t, massd, ticketBinding, "codex", f.Dir)
			p.Stop(t, false)

			p = f.StartCommand(entry, f.Config)
			restarted := corefixture.WaitBinding(t, p, "router", "", "ready")
			require.Equal(t, routerBinding.ID, restarted.ID)
			require.Equal(t, routerBinding.SessionUID, restarted.SessionUID)
			require.DirExists(t, workspace)
		})
	}
}

func assertDefaultSession(t *testing.T, massd *client.Client, binding core.SessionBinding, runtimeName, workspace string) {
	t.Helper()
	var session struct {
		Spec struct {
			RuntimeRef string          `json:"runtimeRef"`
			Cwd        string          `json:"cwd"`
			Config     json.RawMessage `json:"config"`
		} `json:"spec"`
	}
	require.NoError(t, massd.GetSession(t.Context(), resource.SessionRef{SessionID: binding.SessionID}, &session))
	require.Equal(t, runtimeName, session.Spec.RuntimeRef)
	require.Equal(t, workspace, session.Spec.Cwd)
	require.JSONEq(t, `{"permissionPreset":"fullAccess"}`, string(session.Spec.Config))
}

func TestRouterWorkspacePreparation(t *testing.T) {
	f := corefixture.New(t)
	base := "dataDir: ./data\nlisten: 127.0.0.1:0\n" + corefixture.FixtureStableMCP + "sessions: {router: {workspace: ./data/workspaces/router}}\n"
	corefixture.WriteFile(t, f.Config, base)
	locked := filepath.Join(f.Data, "workspaces")
	require.NoError(t, os.MkdirAll(f.Data, 0o700))
	corefixture.WriteFile(t, locked, "not a directory")
	f.Fails("sessions.router.workspace")
	require.NoFileExists(t, filepath.Join(f.Data, "core.sqlite"))
	require.NoError(t, os.Remove(locked))

	p := f.Start()
	workspace := filepath.Join(locked, "router")
	require.DirExists(t, workspace)
	p.Stop(t, false)
	p = f.Start()
	require.DirExists(t, workspace)
	p.Stop(t, false)

	external := corefixture.New(t)
	corefixture.WriteFile(t, external.Config, "dataDir: ./data\nlisten: 127.0.0.1:0\n"+corefixture.FixtureStableMCP+"sessions: {router: {workspace: ./outside/router}}\n")
	corefixture.WriteFile(t, filepath.Join(external.Dir, "outside"), "not a directory")
	external.Fails("cannot create sessions.router.workspace directory")
	require.NoError(t, os.Remove(filepath.Join(external.Dir, "outside")))
	external.Start()
	require.DirExists(t, filepath.Join(external.Dir, "outside", "router"))
}
