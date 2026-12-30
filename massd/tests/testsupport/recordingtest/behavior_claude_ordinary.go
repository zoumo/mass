package recordingtest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"
	nativeclaude "github.com/zoumo/agent-sdk-go/client/claude"
	"github.com/zoumo/agent-sdk-go/replay"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
)

type behaviorClaudeWireInput struct {
	ID       string `json:"uuid"`
	NativeID string `json:"session_id"`
	Text     string `json:"text"`
}

func saveBehaviorClaudeTurns(t *testing.T, config, cwd, nativeID string, inputs []behaviorClaudeWireInput) {
	t.Helper()
	project := filepath.Join(config, "projects", regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(cwd, "-"))
	require.NoError(t, os.MkdirAll(project, 0o700))
	var data bytes.Buffer
	encoder := json.NewEncoder(&data)
	var parent any
	for index, input := range inputs {
		require.NoError(t, encoder.Encode(map[string]any{
			"type": "user", "uuid": input.ID, "parentUuid": parent, "sessionId": nativeID, "cwd": cwd,
			"message": map[string]any{"role": "user", "content": input.Text},
		}))
		replyID := fmt.Sprintf("saved-assistant-%d", index+1)
		require.NoError(t, encoder.Encode(map[string]any{
			"type": "assistant", "uuid": replyID, "parentUuid": input.ID, "sessionId": nativeID, "cwd": cwd,
			"message": map[string]any{
				"id": fmt.Sprintf("message-%d", index+1), "role": "assistant",
				"content": []any{map[string]any{"type": "text", "text": input.Text, "apiBlockIndex": 0}},
			},
		}))
		parent = replyID
	}
	require.NoError(t, os.WriteFile(filepath.Join(project, nativeID+".jsonl"), data.Bytes(), 0o600))
}

func ordinaryClaudeFacts(history []events.SessionEvent) []events.SessionEvent {
	var facts []events.SessionEvent
	for _, event := range history {
		switch row := event.Payload().(type) {
		case agent.DialogueUser:
			if row.Source == agent.DialogueUserSourceLocal || row.CountsAsMainlineHuman() {
				facts = append(facts, event)
			}
		case events.AgentMessage:
			if contentText(row.Content) != "" {
				facts = append(facts, event)
			}
		}
	}
	return facts
}

func ordinaryClaudeFactIDs(facts []events.SessionEvent) []string {
	ids := make([]string, 0, len(facts))
	for _, fact := range facts {
		ids = append(ids, fact.EventID)
	}
	return ids
}

func RunBehaviorClaudeOrdinaryHistory(t *testing.T) {
	for _, profile := range []struct {
		name    behaviorClaudeProfile
		version string
	}{
		{claudeVerifiedNoEcho, nativeclaude.MinimumCLIVersion},
		{claudeUnknownNoEcho, "2.1.358"},
		{claudeNativeEcho, "2.1.358"},
	} {
		t.Run(string(profile.name), func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			config := filepath.Join(root, "config")
			home := filepath.Join(root, "home")
			project := filepath.Join(root, "work")
			evidence := filepath.Join(root, "inputs.jsonl")
			require.NoError(t, makePrivateDir(config))
			require.NoError(t, makePrivateDir(home))
			require.NoError(t, makePrivateDir(project))
			harness := newHarness(t)
			peer := filepath.Join(root, "claude-peer")
			harness.buildFixture(peer, "mass-integration/fixtures/claude-continuity", "../massd/tests/testdata/integration/claude-continuity")
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			driver := &behaviorDriver{
				t: t, h: harness, ctx: ctx, root: root, launcher: peer, claudeProfile: profile.name,
				plan: behaviorPlan{BehaviorIdentity: replay.BehaviorIdentity{Provider: "claude"}, Project: project},
				env: map[string]string{
					"HOME": home, "CLAUDE_CONFIG_DIR": config, "PEER_EVIDENCE": evidence, "PEER_CLI_VERSION": profile.version,
				},
			}
			if profile.name == claudeNativeEcho {
				driver.env["PEER_EMIT_REPLAY"] = "1"
			}
			driver.startDaemon("original")
			ref := driver.create(driver.sessionSpec(), "")
			subscription, err := driver.api.Subscribe(ctx, ref)
			require.NoError(t, err)
			defer subscription.Close()
			prompts := []string{"first controlled ordinary input", "second controlled ordinary input"}
			for _, prompt := range prompts {
				driver.send(ref, prompt)
				driver.turn(ref, prompt)
			}
			driver.close(ref)
			before := driver.events(ref)
			var replies []behaviorMessage
			for _, prompt := range prompts {
				replies = append(replies, behaviorMessage{Role: "assistant", Text: prompt})
			}
			checkTurns := func(history []events.SessionEvent) {
				t.Helper()
				var timeline []string
				if profile.name != claudeUnknownNoEcho {
					timeline = prompts
				}
				observed, err := compareBehaviorClaudeHistory(history, driver.facts.SessionID, driver.claudeInputs, timeline)
				require.NoError(t, err)
				require.Equal(t, replies, observed)
			}
			checkTurns(before)
			beforeFacts := ordinaryClaudeFacts(before)
			var streamed []events.SessionEvent
			delivered := 0
			for delivered < len(beforeFacts) {
				event, err := subscription.Next(ctx)
				require.NoError(t, err)
				require.Equal(t, ref.SessionID, event.SessionID)
				streamed = append(streamed, event)
				delivered += len(ordinaryClaudeFacts([]events.SessionEvent{event}))
			}
			checkTurns(streamed)
			require.Equal(t, ordinaryClaudeFactIDs(beforeFacts), ordinaryClaudeFactIDs(ordinaryClaudeFacts(streamed)))
			data, err := os.ReadFile(evidence)
			require.NoError(t, err)
			rows := strings.Split(strings.TrimSpace(string(data)), "\n")
			require.Len(t, rows, len(prompts))
			var inputs []behaviorClaudeWireInput
			for index, line := range rows {
				var input behaviorClaudeWireInput
				require.NoError(t, json.Unmarshal([]byte(line), &input))
				require.Equal(t, driver.facts.SessionID, input.NativeID)
				require.Equal(t, prompts[index], input.Text)
				inputs = append(inputs, input)
			}
			saveBehaviorClaudeTurns(t, config, project, driver.facts.SessionID, inputs)
			var reopened resource.Session
			require.NoError(t, driver.api.ResumeSession(ctx, ref, &reopened))
			require.Equal(t, ref.SessionID, reopened.Status.SessionID)
			require.Equal(t, driver.facts.SessionID, reopened.Status.NativeID)
			driver.close(ref)
			after := driver.events(ref)
			checkTurns(after)
			require.Equal(t, ordinaryClaudeFactIDs(beforeFacts), ordinaryClaudeFactIDs(ordinaryClaudeFacts(after)))
			driver.stop()
			ids := driver.checkClaudeWAL(ref, after)
			afterEvidence, err := os.ReadFile(evidence)
			require.NoError(t, err)
			require.Equal(t, data, afterEvidence, "reopening must not send or regenerate any input")
			for index, input := range inputs {
				require.Equal(t, ids[index], input.ID)
			}
		})
	}
}
