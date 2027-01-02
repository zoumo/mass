package entrypoints_test

import (
	"crypto/sha256"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

func ticket08Daemon(t *testing.T) *entrypointSuite {
	t.Helper()
	s := new(entrypointSuite)
	s.SetT(t)
	s.prepareDaemon("listen: 127.0.0.1:0\n", 40*time.Second)
	s.startDaemon("")
	return s
}

func TestTicket08CodexLoadApprovalContinuation(t *testing.T) {
	ticket08ApprovalContinuation(t, "codex")
}

func TestTicket08ClaudeLoadApprovalContinuation(t *testing.T) {
	ticket08ApprovalContinuation(t, "claude")
}

func ticket08Loaded(t *testing.T, kind, mode string) (*entrypointSuite, resource.SessionRef, string) {
	t.Helper()
	s := ticket08Daemon(t)
	// TestMain scans this owned binary root on failures as well as success.
	bin := fixtureBinary(s.T(), "ticket08-load-peer")
	for _, binary := range []string{app, ctl, bin} {
		data, err := os.ReadFile(binary)
		s.Require().NoError(err)
		t.Logf("artifact %s sha256=%x", filepath.Base(binary), sha256.Sum256(data))
	}
	cwd, err := filepath.EvalSymlinks(s.T().TempDir())
	s.Require().NoError(err)
	evidence := filepath.Join(s.T().TempDir(), "peer.jsonl")
	id := "native-thread"
	env := map[string]string{"LOAD_CWD": cwd, "LOAD_EVIDENCE": evidence, "LOAD_PROVIDER": kind, "LOAD_MODE": mode}
	if kind == "claude" {
		id = fixture.ClaudeLoadID
		config := t.TempDir()
		env["CLAUDE_CONFIG_DIR"] = config
		env["LOAD_ID"] = id
		dir := filepath.Join(config, "projects", regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(cwd, "-"))
		s.Require().NoError(os.MkdirAll(dir, 0o700))
		f, err := os.Create(filepath.Join(dir, id+".jsonl"))
		s.Require().NoError(err)
		for _, row := range fixture.ClaudeLoadRows() {
			row["sessionId"] = id
			row["cwd"] = cwd
			s.Require().NoError(json.NewEncoder(f).Encode(row))
		}
		s.Require().NoError(f.Close())
	}
	r := resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: kind, Config: runtime.Config{"launch": map[string]any{"executable": bin, "env": testpeer.RuntimeEnv(env)}}}}
	s.call("runtime.create", workflowParams{Runtime: &r}, nil)
	s.call("runtime.start", workflowParams{Name: "agent"}, nil)
	cmd := exec.CommandContext(fixture.Context(s.T()), ctl, "--url", s.url, "-o", "json", "session", "import", "imported", "-n", "demo", "--runtime", "agent", "--cwd", cwd, "--session-id", id)
	out, err := cmd.CombinedOutput()
	s.Require().NoError(err, string(out))
	var imported rpcwire.SessionV7
	s.Require().NoError(json.Unmarshal(out, &imported))
	ref := resource.SessionRef{Namespace: imported.Metadata.Namespace, Name: imported.Metadata.Name}
	s.Require().EqualValues("offline", imported.Status.State)
	s.Require().Equal(id, imported.Status.Agent.SessionID)
	s.Require().NotContains(string(out), "loadId")
	s.Require().NotContains(string(out), "historyLoad")
	page := s.history(ref)
	s.Require().Len(page.Events, 2)
	for _, event := range page.Events {
		s.Require().NotNil(event.Agent)
		s.Equal(id, event.Agent.SessionID)
		s.Contains(event.Meta, "nativeImport")
		s.Nil(event.Replay)
	}
	return s, ref, evidence
}

func ticket08ApprovalContinuation(t *testing.T, kind string) {
	s, ref, evidence := ticket08Loaded(t, kind, "")
	s.call("session.resume", workflowParams{Session: ref}, nil)
	_, scan := s.observer(ref)
	var receipts []rpcwire.PromptReceipt
	var live []events.SessionEvent
	for _, text := range []string{"first", "second"} {
		var receipt rpcwire.PromptReceipt
		s.call("session.input", workflowParams{Session: ref, Input: runtime.PromptInput{Content: []events.ContentBlock{events.Text(text)}}}, &receipt)
		s.Equal(rpcwire.EvidenceYes, receipt.Evidence.Sent)
		if kind == "claude" {
			s.Equal(rpcwire.EvidenceUnknown, receipt.Evidence.Accepted)
		}
		receipts = append(receipts, receipt)
		answered, received, idle := false, false, false
		for {
			s.Require().True(scan.Scan())
			var observed rpcwire.ObservedEvent
			s.Require().NoError(json.Unmarshal(scan.Bytes(), &observed))
			e := observed.SessionEvent
			s.Nil(e.Replay)
			if _, ok := e.Payload().(events.SessionError); ok {
				s.Require().Equal("claude", kind)
				fixture.RequireClaudeForwardingGap(t, e)
			}
			if _, ok := e.Payload().(events.AgentMessage); ok {
				received = true
				live = append(live, e)
			}
			if kind == "claude" {
				if _, ok := e.Payload().(events.AgentMessage); ok {
					meta, _ := e.Meta["claude"].(map[string]any)
					s.Equal(receipt.Submission, meta["userMessageUuid"], "retain the linkage carried by the native frame")
					s.NotContains(meta, "submission")
					s.NotContains(meta, "attribution")
				}
			}
			if request, ok := e.Payload().(events.InteractionRequested); ok {
				s.False(answered)
				s.Contains(request.Request.ToolCallID, "tool-live-")
				var answer rpcwire.AnswerReceipt
				s.call("session.answer", workflowParams{Session: ref, Interaction: string(request.Interaction), Answer: map[string]any{"outcome": "selected", "optionId": "allow-once"}}, &answer)
				s.Equal(rpcwire.EvidenceYes, answer.Evidence.Sent)
				answered = true
			}
			if state, ok := e.Payload().(events.StateUpdate); ok && state.State == events.Idle {
				if kind == "codex" {
					meta, _ := e.Meta["codex"].(map[string]any)
					if !idle {
						s.Require().Equal("thread/status/changed", meta["method"])
						s.Require().True(answered && received)
						idle = true
						continue
					}
					s.Require().Equal("turn/completed", meta["method"])
					s.Equal(receipt.Submission, meta["turnId"])
					s.Equal("completed", state.StopReason)
				}
				if kind == "claude" {
					meta, _ := e.Meta["claude"].(map[string]any)
					s.Equal("idle", meta["nativeState"])
					s.NotContains(meta, "submission")
					s.NotContains(meta, "attribution")
				}
				break
			}
		}
		s.True(received, "current assistant content must arrive before settlement")
		s.True(answered, "each current request must be answered on the retained connection")
	}
	s.NotEqual(receipts[0].Submission, receipts[1].Submission)
	s.Require().Len(live, 2)
	page := s.historyAt(ref, live[len(live)-1].EventID)
	s.Require().Len(page.Events, 5, "two saved, one recovery gap, and two live facts")
	gapReason := "delivery_boundary_unverified"
	if kind == "codex" {
		gapReason = "missing_initial_turns_page"
	}
	s.Equal(events.HistoryCoverage{Status: agent.HistoryCoverageGap, Reason: gapReason}, page.Events[2].Payload())
	for i, e := range page.Events[3:] {
		s.Nil(e.Replay)
		s.Equal(live[i].EventID, e.EventID)
		s.Equal(live[i].ItemID, e.ItemID)
	}
	s.call("session.close", workflowParams{Session: ref}, nil)
	s.call("runtime.stop", workflowParams{Name: "agent"}, nil)
	ticket08Released(t, s, ref, kind, evidence, receipts)
}

func TestTicket08ClaudeLoadUnlinkedResultUsesNativeState(t *testing.T) {
	s, ref, evidence := ticket08Loaded(t, "claude", "unlinked")
	s.call("session.resume", workflowParams{Session: ref}, nil)
	_, scan := s.observer(ref)
	var receipt rpcwire.PromptReceipt
	s.call("session.input", workflowParams{Session: ref, Input: runtime.PromptInput{Content: []events.ContentBlock{events.Text("unlinked after approval")}}}, &receipt)
	answered, unknownMessage := false, false
	var unknown events.SessionEvent
	for {
		s.Require().True(scan.Scan())
		var observed rpcwire.ObservedEvent
		s.Require().NoError(json.Unmarshal(scan.Bytes(), &observed))
		e := observed.SessionEvent
		s.Nil(e.Replay)
		if request, ok := e.Payload().(events.InteractionRequested); ok {
			s.call("session.answer", workflowParams{Session: ref, Interaction: string(request.Interaction), Answer: map[string]any{"outcome": "selected", "optionId": "allow-once"}}, nil)
			answered = true
		}
		if _, ok := e.Payload().(events.AgentMessage); ok {
			meta, _ := e.Meta["claude"].(map[string]any)
			s.NotContains(meta, "attribution")
			s.NotContains(meta, "submission")
			s.NotContains(meta, "userMessageUuid")
			unknownMessage = true
			unknown = e
		}
		if state, ok := e.Payload().(events.StateUpdate); ok {
			if !unknownMessage {
				continue
			}
			s.Require().NotNil(state.State, "the peer supplies explicit native state after the result")
			s.Equal(events.Running, state.State, "an unlinked result cannot override native running state")
			s.NotEqual("work_attribution_unknown", state.StopReason)
			meta := e.Meta["claude"].(map[string]any)
			s.Equal("running", meta["nativeState"])
			break
		}
	}
	s.True(answered)
	s.True(unknownMessage)
	var current rpcwire.SessionV7
	s.Require().Eventually(func() bool {
		s.call("session.get", workflowParams{Session: ref}, &current)
		return current.Status.State == events.Running
	}, 5*time.Second, time.Millisecond, "only the native state observation establishes running")
	page := s.historyAt(ref, unknown.EventID)
	s.Require().Len(page.Events, 4)
	s.Equal(events.HistoryCoverage{Status: agent.HistoryCoverageGap, Reason: "delivery_boundary_unverified"}, page.Events[2].Payload())
	s.Equal(unknown.EventID, page.Events[3].EventID)
	s.Nil(page.Events[3].Replay)
	meta, _ := page.Events[3].Meta["claude"].(map[string]any)
	s.NotContains(meta, "attribution")
	s.NotContains(meta, "submission")
	s.call("session.cancel", workflowParams{Session: ref}, nil)
	for {
		s.Require().True(scan.Scan())
		var observed rpcwire.ObservedEvent
		s.Require().NoError(json.Unmarshal(scan.Bytes(), &observed))
		e := observed.SessionEvent
		if state, ok := e.Payload().(events.StateUpdate); ok && state.State == events.Idle {
			s.Equal("idle", e.Meta["claude"].(map[string]any)["nativeState"])
			break
		}
	}
	s.call("session.close", workflowParams{Session: ref}, nil)
	s.call("runtime.stop", workflowParams{Name: "agent"}, nil)
	ticket08Released(t, s, ref, "claude", evidence, []rpcwire.PromptReceipt{receipt})
}

func ticket08Released(t *testing.T, s *entrypointSuite, ref resource.SessionRef, kind, evidence string, receipts []rpcwire.PromptReceipt) {
	t.Helper()
	var current rpcwire.SessionV7
	s.call("session.get", workflowParams{Session: ref}, &current)
	require.Equal(t, events.SessionState("offline"), current.Status.State)
	b, err := os.ReadFile(evidence)
	require.NoError(t, err)
	t.Logf("synthetic native lifecycle: %s", b)
	type record struct {
		Event   string   `json:"event"`
		PID     int      `json:"pid"`
		UUID    string   `json:"uuid"`
		Turn    string   `json:"turn"`
		Args    []string `json:"args"`
		Input   int      `json:"input"`
		Content string   `json:"content"`
	}
	var records []record
	for line := range strings.SplitSeq(strings.TrimSpace(string(b)), "\n") {
		var r record
		require.NoError(t, json.Unmarshal([]byte(line), &r))
		records = append(records, r)
	}

	expected := []string{"opened", "resumed"}
	for range receipts {
		expected = append(expected, "input", "answer")
	}
	if kind == "codex" {
		expected = append(expected, "unsubscribed")
	}
	expected = append(expected, "released")
	require.Len(t, records, len(expected))
	for i, r := range records {
		require.Equal(t, expected[i], r.Event)
		require.Equal(t, records[0].PID, r.PID, "all facts belong to the retained resume process")
	}
	for i, r := range receipts {
		input, answer := records[2+i*2], records[3+i*2]
		if kind == "claude" {
			require.NoError(t, uuid.Validate(r.Submission))
			require.Equal(t, r.Submission, input.UUID, "native input carries the receipt UUID")
			require.Equal(t, input.UUID, answer.UUID)
			require.Equal(t, i+1, input.Input)
			require.Equal(t, input.Input, answer.Input)
			require.NotEmpty(t, input.Content)
		} else {
			require.Equal(t, r.Submission, input.Turn)
			require.Equal(t, input.Turn, answer.Turn)
		}
	}
	if kind == "claude" {
		require.Contains(t, records[0].Args, "--resume="+fixture.ClaudeLoadID)
	}
	require.ErrorIs(t, syscall.Kill(records[0].PID, 0), syscall.ESRCH, "owned native process must be released and reaped")
}
