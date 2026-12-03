package recordingtest

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/replay"

	"github.com/zoumo/mass/internal/massdtest/fixture"
)

func TestMassBehaviorSelection(t *testing.T) {
	catalog, err := replay.BehaviorCatalog()
	require.NoError(t, err)
	counts := map[string]int{}
	for _, item := range catalog.Admission.Items {
		if item.Provider != "codex" && item.Provider != "claude" {
			continue
		}
		selected, err := massBehavior(item.Provider, item.Case, item.Variant)
		require.NoError(t, err)
		require.Equal(t, item.BehaviorRef, selected.BehaviorRef)
		counts[item.Provider]++
	}
	require.Equal(t, map[string]int{"codex": 21, "claude": 21}, counts)
	_, err = massBehavior("codex", "decision.cancel-command", "")
	require.NoError(t, err)
	_, err = massBehavior("claude", "decision.deny-command", "")
	require.NoError(t, err)
	_, err = massBehavior("codex", "decision.deny-command", "")
	require.ErrorContains(t, err, "outside the MASS admission checklist")
	_, err = massBehavior("claude", "decision.cancel-command", "")
	require.ErrorContains(t, err, "outside the MASS admission checklist")
	_, err = massBehavior("codex", "tools.call-external-mcp", "")
	require.ErrorContains(t, err, "[stdio]")
	require.ErrorContains(t, err, "[streamable-http]")
	_, err = massBehavior("claude", "tools.call-external-mcp", "stdio-http")
	require.ErrorContains(t, err, "unknown variant")
	_, err = massBehavior("claude", "SDK-CASE-045", "")
	require.ErrorContains(t, err, "qualified selection")
	_, err = massBehavior("pi", "session.resume-with-context", "")
	require.ErrorContains(t, err, "must be codex or claude")
}

func TestBehaviorCaptureSDKProvenance(t *testing.T) {
	require.True(t, matchesBehaviorCaptureSDK("claude", replayRevision, ReplayVersion))
	require.True(t, matchesBehaviorCaptureSDK("codex", replayRevision, ReplayVersion))
	require.True(t, matchesBehaviorCaptureSDK("claude", originalBehaviorCaptureSHA, originalBehaviorCaptureModule))
	require.True(t, matchesBehaviorCaptureSDK("codex", originalBehaviorCaptureSHA, originalBehaviorCaptureModule))
	require.False(t, matchesBehaviorCaptureSDK("codex", originalBehaviorCaptureSHA, codexCancelCaptureModule))
	require.False(t, matchesBehaviorCaptureSDK("codex", codexCancelCaptureSHA, originalBehaviorCaptureModule))
	require.False(t, matchesBehaviorCaptureSDK("claude", originalBehaviorCaptureSHA, ReplayVersion))
	require.False(t, matchesBehaviorCaptureSDK("claude", replayRevision, originalBehaviorCaptureModule))
	require.True(t, matchesBehaviorCaptureSDK("claude", claudeRecaptureSHA, claudeRecaptureModule))
	require.False(t, matchesBehaviorCaptureSDK("codex", claudeRecaptureSHA, claudeRecaptureModule))
	require.False(t, matchesBehaviorCaptureSDK("claude", claudeRecaptureSHA, originalBehaviorCaptureModule))
	require.False(t, matchesBehaviorCaptureSDK("claude", originalBehaviorCaptureSHA, claudeRecaptureModule))
	require.True(t, matchesBehaviorCaptureSDK("codex", codexCancelCaptureSHA, codexCancelCaptureModule))
	require.False(t, matchesBehaviorCaptureSDK("claude", codexCancelCaptureSHA, codexCancelCaptureModule))
	require.False(t, matchesBehaviorCaptureSDK("codex", codexCancelCaptureSHA, ReplayVersion))
	require.False(t, matchesBehaviorCaptureSDK("codex", replayRevision, codexCancelCaptureModule))
	require.False(t, matchesBehaviorCaptureSDK("codex", codexCancelCaptureSHA, "v0.2.1-0.20260101000000-534bce3b24ca"))
	require.True(t, matchesBehaviorCaptureSDK("codex", codexApprovalHistoryCaptureSHA, codexApprovalHistoryCaptureModule))
	require.False(t, matchesBehaviorCaptureSDK("claude", codexApprovalHistoryCaptureSHA, codexApprovalHistoryCaptureModule))
	require.False(t, matchesBehaviorCaptureSDK("codex", codexApprovalHistoryCaptureSHA, ReplayVersion))
	require.False(t, matchesBehaviorCaptureSDK("codex", replayRevision, codexApprovalHistoryCaptureModule))
	require.False(t, matchesBehaviorCaptureSDK("codex", codexApprovalHistoryCaptureSHA, "v0.2.1-0.20260101000000-c26456290978"))
}

// The local peer exercises both native app-server attachments without running
// a model. RecordAgent is used only to build a throwaway strict replay fixture.
func TestBehaviorCaptureAndReplayWithControlledPeer(t *testing.T) {
	h := newHarness(t)
	bin := filepath.Join(t.TempDir(), "config-peer")
	h.buildFixture(bin, "mass-integration/fixtures/live-config-peer", "github.com/zoumo/mass/massd/tests/testdata/integration/live-config-peer")
	peer := fixture.NewConfigNativePeer(t, bin, "codex")
	defer func() {
		if t.Failed() {
			t.Logf("controlled peer trace: %v", peer.Trace())
		}
	}()
	root := t.TempDir()
	selection, err := massBehavior("codex", "config.replace-system-instruction-at-resume", "")
	require.NoError(t, err)
	plan := behaviorPlan{BehaviorIdentity: selection.BehaviorIdentity, Project: peer.CWD, Model: "synthetic"}
	session := filepath.Join(root, "record")
	planPath := filepath.Join(root, "plan.json")
	writeJSON(t, planPath, map[string]any{
		"version": 1, "agentType": "codex", "caseId": selection.Case, "driverProfile": "consumer",
		"project": plan.Project, "model": plan.Model, "cliVersion": "synthetic",
		"consumerBehavior": plan.BehaviorIdentity, "consumerPhase": "open",
	})
	recordRoute := h.prepare(replay.PrepareOptions{FixtureDir: session, Plan: planPath}, "record", "")
	native := filepath.Join(root, "native")
	script := "#!/bin/sh\nCONFIG_PEER_ADDR=" + quote(peer.Listener.Addr().String()) + " exec " + quote(bin) + " \"$@\"\n"
	require.NoError(t, os.WriteFile(native, []byte(script), 0o700))
	launcher := h.recordLauncher(filepath.Join(root, "capture"), session, native)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		for i, marker := range []string{firstInstructionReply, resumeInstructionReply} {
			select {
			case <-ctx.Done():
				finished <- ctx.Err()
				return
			case call := <-peer.Calls:
				if call.Method == "thread/inject_items" {
					call.Respond(map[string]any{})
					select {
					case call = <-peer.Calls:
					case <-ctx.Done():
						finished <- ctx.Err()
						return
					}
				}
				if call.Method != "turn/start" {
					finished <- fmt.Errorf("unexpected method %s", call.Method)
					return
				}
				id := fmt.Sprintf("controlled-turn-%d", i)
				turn := map[string]any{"id": id, "status": "inProgress", "items": []any{}}
				call.Respond(map[string]any{"turn": turn})
				call.Notify("turn/started", map[string]any{"threadId": peer.ID, "turn": turn})
				call.Notify("item/completed", map[string]any{
					"threadId": peer.ID, "turnId": id, "completedAtMs": i + 1,
					"item": map[string]any{"type": "agentMessage", "id": "message-" + id, "text": marker},
				})
				turn = map[string]any{"id": id, "status": "completed", "items": []any{}}
				call.Notify("turn/completed", map[string]any{"threadId": peer.ID, "turn": turn})
			}
		}
		finished <- nil
	}()
	driver := newBehaviorDriver(h, ctx, plan, root, recordRoute.Env, "synthetic", map[string]string{"open": launcher}, func(string) {})
	facts := driver.run()
	require.NoError(t, <-finished)
	export := filepath.Join(root, "export")
	require.NoError(t, makePrivateDir(export))
	h.export(session, filepath.Join(export, "open"))
	tool, err := replay.Open(session)
	require.NoError(t, err)
	require.NotNil(t, tool.Current)
	writeJSON(t, filepath.Join(export, "native-open.json"), map[string]string{})
	hashes, err := hashTree(export, "index.json")
	require.NoError(t, err)
	writeJSON(t, filepath.Join(export, "index.json"), behaviorExport{
		Plan: plan, SDK: replayRevision, SDKVersion: ReplayVersion,
		MASSSource: h.command("git", "rev-parse", "HEAD"), NativeVersion: "synthetic",
		ToolSHA256: map[string]string{"massd": hashFile(t, h.daemon), "replayPeer": hashFile(t, h.peer), "native": hashFile(t, bin)},
		Files:      hashes, Materials: map[string]string{"open": tool.Current.ID}, Facts: facts,
	})
	evidence := filepath.Join(root, "strict-replay")
	h.replayBehavior(export, selection, evidence)
	require.FileExists(t, filepath.Join(evidence, "open-receipt.json"))
	require.FileExists(t, filepath.Join(evidence, "original-cleanup.json"))
}

func TestBehaviorMCPServices(t *testing.T) {
	h := newHarness(t)
	for _, variant := range []string{"stdio", "streamable-http"} {
		t.Run(variant, func(t *testing.T) {
			selected, err := massBehavior("codex", "tools.call-external-mcp", variant)
			require.NoError(t, err)
			plan := behaviorPlan{BehaviorIdentity: selected.BehaviorIdentity}
			root := t.TempDir()
			seal := startBehaviorMCP(t, h, root, &plan)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			var transport mcp.Transport
			switch variant {
			case "stdio":
				transport = &mcp.CommandTransport{Command: exec.CommandContext(ctx, plan.MCP.Command)}
			case "streamable-http":
				transport = &mcp.StreamableClientTransport{Endpoint: plan.MCP.URL}
			}
			client := mcp.NewClient(&mcp.Implementation{Name: "mass-test", Version: "1.0.0"}, nil)
			session, err := client.Connect(ctx, transport, nil)
			require.NoError(t, err)
			result, err := session.CallTool(ctx, &mcp.CallToolParams{
				Name: behaviorToolName, Arguments: map[string]string{"value": behaviorToolArgument},
			})
			require.NoError(t, err)
			require.False(t, result.IsError)
			require.Len(t, result.Content, 1)
			require.Equal(t, plan.Marker, result.Content[0].(*mcp.TextContent).Text)
			require.NoError(t, session.Close())
			seal()
		})
	}
}
