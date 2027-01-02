package componentintegration_test

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

func TestClaudeResumeSystemPromptChangesOnlyOneAttachment(t *testing.T) {
	const saved, override, query = "saved marker", "override marker", "read-attachment-prompt"
	dir := t.TempDir()
	config := t.TempDir()
	work, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	bin, trace := filepath.Join(dir, "claude-prompt-peer"), filepath.Join(dir, "inputs.jsonl")
	linkFixture(t, bin, "claude-continuity")
	svc, _ := setup(t, nil)
	_, err = svc.CreateRuntime(resource.Runtime{
		Metadata: resource.Metadata{Name: "agent"},
		Spec: resource.RuntimeSpec{Type: "claude", Config: runtime.Config{"launch": map[string]any{
			"executable": bin,
			"env":        testpeer.RuntimeEnv(map[string]string{"CLAUDE_CONFIG_DIR": config, "PEER_EVIDENCE": trace}),
		}}},
	})
	require.NoError(t, err)
	handler, err := transport.New(svc, withTestWriteTimeout(transport.Options{}))
	require.NoError(t, err)
	t.Cleanup(handler.Shutdown)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	c := fixture.NewRPCClient(t, server.URL, "")
	ctx := fixture.Context(t)
	input := runtime.PromptInput{Content: []events.ContentBlock{events.Text(query)}}
	runtimeSpec := runtime.SessionSpec{Cwd: work, SystemPrompt: saved}
	spec := resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtimeSpec}
	created, firstReceipt, err := fixture.CreateThenPrompt(ctx, c, resource.Session{
		Metadata: resource.Metadata{Namespace: "default", Name: "prompt"}, Spec: spec,
	}, input)
	require.NoError(t, err)
	ref := resource.SessionRef{NativeID: created.Status.Agent.SessionID}
	fixture.PrepareClaudeSavedSession(t, config, work, created.Status.Agent.SessionID)

	checkReply := func(wantCount, wantRecovered int, prompt string) {
		t.Helper()
		var messages []string
		var recovered int
		require.Eventually(t, func() bool {
			var session rpcwire.SessionV7
			require.NoError(t, fixture.SaveResult(&session)(c.GetSessionV7(ctx, ref)))
			require.Equal(t, rpcwire.NewSessionV7(resource.Session{Spec: spec}).Spec, session.Spec)
			var history store.HistoryPage
			require.NoError(t, fixture.SaveResult(&history)(c.HistoryV7(ctx, ref, store.HistoryQuery{})))
			messages = messages[:0]
			recovered = 0
			for _, e := range history.Events {
				if message, ok := e.Payload().(events.AgentMessage); ok {
					text := message.Content[0].Text.Text
					if text == "last retained" {
						recovered++
					} else {
						messages = append(messages, text)
					}
				}
			}
			return session.Status.State == events.Idle && len(messages) >= wantCount && recovered >= wantRecovered
		}, 5*time.Second, 10*time.Millisecond)
		require.Len(t, messages, wantCount)
		require.Equal(t, wantRecovered, recovered)
		require.Equal(t, "configured prompt: "+prompt, messages[wantCount-1])
		require.NoError(t, fixture.DiscardResult(c.CloseSessionV7(ctx, ref, nil)))
	}
	submissions := []string{firstReceipt.Submission}
	checkReply(1, 0, saved)
	for i, step := range []struct {
		prompt  *string
		initial *runtime.PromptInput
		want    string
	}{
		{prompt: new(override), initial: new(input.WithID()), want: override},
		{initial: new(input.WithID()), want: saved},
		{prompt: new("")},
	} {
		resumed, err := c.ResumeSessionV7(ctx, ref, resource.SessionResumeV7{SystemPrompt: step.prompt})
		require.NoError(t, err)
		require.Equal(t, ref.NativeID, resumed.Status.Agent.SessionID)
		require.Equal(t, created.Spec, resumed.Spec)
		if step.prompt != nil {
			require.Eventually(t, func() bool {
				var history store.HistoryPage
				if fixture.SaveResult(&history)(c.HistoryV7(ctx, ref, store.HistoryQuery{Types: []string{events.HistoryCoverageType}})) != nil || len(history.Events) != 1 {
					return false
				}
				return history.Events[0].Payload() == (events.HistoryCoverage{Status: agent.HistoryCoverageGap, Reason: "delivery_boundary_unverified"})
			}, 5*time.Second, 10*time.Millisecond)
		}
		nextInput := input.WithID()
		if step.initial != nil {
			nextInput = *step.initial
		}
		receipt, err := c.SendPromptV7(ctx, ref, nextInput, nil)
		require.NoError(t, err)
		require.Equal(t, rpcwire.EvidenceYes, receipt.Evidence.Sent)
		submissions = append(submissions, receipt.Submission)
		wantRecovered := 0
		if i > 0 {
			wantRecovered = 1
		}
		checkReply(i+2, wantRecovered, step.want)
	}

	data, err := os.ReadFile(trace)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	require.Len(t, lines, 4, "each attachment receives exactly one user input")
	for i, want := range []struct {
		prompt   string
		snapshot *bool
		arg      string
	}{{saved, nil, ""}, {override, new(false), "off"}, {saved, nil, ""}, {"", new(false), "off"}} {
		var frame struct {
			SessionID string `json:"session_id"`
			Prompt    string `json:"append_prompt"`
			Snapshot  *bool  `json:"prompt_snapshot"`
			Arg       string `json:"snapshot_arg"`
			Text      string `json:"text"`
			UUID      string `json:"uuid"`
		}
		require.NoError(t, json.Unmarshal([]byte(lines[i]), &frame))
		require.Equal(t, created.Status.Agent.SessionID, frame.SessionID)
		require.Equal(t, want.prompt, frame.Prompt)
		require.Equal(t, want.snapshot, frame.Snapshot)
		require.Equal(t, want.arg, frame.Arg)
		require.Equal(t, query, frame.Text)
		require.Equal(t, submissions[i], frame.UUID)
	}
}
