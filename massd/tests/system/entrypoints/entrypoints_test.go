package entrypoints_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	file "github.com/zoumo/mass/massd/pkg/eventstore/file"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

type entrypointSuite struct {
	suite.Suite
	url, data    string
	backend      string
	coldRuntime  bool
	claudeConfig string
	daemonCtx    context.Context
	config       string
	daemon       *entrypointDaemon
}

func TestEntrypointSuite(t *testing.T) { suite.Run(t, new(entrypointSuite)) }

func TestFileEntrypointSuite(t *testing.T) { suite.Run(t, &entrypointSuite{backend: "file"}) }

func (s *entrypointSuite) SetupTest() {
	config := "listen: 127.0.0.1:0\nprototypeAutoApprovePermissions: true\n"
	if s.backend != "" {
		config += "metaStore:\n  backend: " + s.backend + "\n"
	}
	s.claudeConfig = ""
	s.prepareDaemon(config, 30*time.Second)
	if s.backend == "file" {
		t := s.T()
		data := s.data
		// Establish the shared keys before introducing the legacy-path guard.
		// The daemon still has to initialize the file metadata authority.
		history, err := file.Open(data, false)
		s.Require().NoError(err)
		s.Require().NoError(history.Close())
		s.Require().NoFileExists(filepath.Join(data, ".store.json"))
		legacySQLite := filepath.Join(data, "metadata.sqlite")
		s.Require().NoError(os.Mkdir(legacySQLite, 0o700), "file authority requires no metadata SQL")
		t.Cleanup(func() {
			assert.DirExists(t, legacySQLite, "the daemon must leave the legacy SQLite path untouched")
			assert.FileExists(t, filepath.Join(data, ".store.json"), "file metadata authority")
			for _, name := range []string{".metadata-sqlite.json", "metadata-authority.sqlite", "metadata-authority.sqlite-wal", "metadata-authority.sqlite-shm"} {
				_, err := os.Lstat(filepath.Join(data, name))
				assert.ErrorIs(t, err, os.ErrNotExist, "unexpected SQLite metadata file %s", name)
			}
		})
	}
	s.startDaemon("")
}

func (s *entrypointSuite) call(op string, p workflowParams, out any) {
	s.T().Helper()
	// RPC-only capabilities stay covered without exposing CLI compatibility flags.
	if op == "session.answer" || len(p.History.Types) > 0 {
		s.Require().NoError(workflowHTTP(fixture.NewRPCClient(s.T(), s.url, ""), fixture.Context(s.T()), op, p, out))
		return
	}
	parts := strings.Split(op, ".")
	action := parts[1]
	if action == "input" {
		action = "prompt"
	}
	args := []string{"--url", s.url, "-o", "json", parts[0], action}
	if parts[0] == "runtime" && action != "list" {
		name := p.Name
		if p.Runtime != nil {
			name = p.Runtime.Metadata.Name
		}
		args = append(args, name)
	}
	if parts[0] == "session" && action != "list" && action != "create" {
		if p.Session.NativeID != "" {
			args = append(args, p.Session.NativeID)
		} else {
			args = append(args, p.Session.Name, "-n", p.Session.Namespace)
		}
	}
	switch op {
	case "runtime.create":
		config, e := json.Marshal(p.Runtime.Spec.Config)
		s.Require().NoError(e)
		args = append(args, "--type", p.Runtime.Spec.Type, "--config-json", string(config))
	case "runtime.update":
		config, e := json.Marshal(p.Spec.Config)
		s.Require().NoError(e)
		args = append(args, "--config-json", string(config))
	case "session.create":
		v := p.Create
		args = append(args, v.Metadata.Name, "-n", v.Metadata.Namespace, "--runtime", v.Spec.RuntimeRef, "--cwd", v.Spec.Cwd)
	case "session.input":
		b, e := json.Marshal(p.Input.Content[0])
		s.Require().NoError(e)
		var text struct {
			Text string `json:"text"`
		}
		s.Require().NoError(json.Unmarshal(b, &text))
		args = append(args, "--text", text.Text)
	case "session.archive":
		if p.Force {
			args = append(args, "--force")
		}
	case "session.resume":
		if p.SystemPrompt != nil {
			args = append(args, "--system-prompt", *p.SystemPrompt)
		}
		if len(p.Input.Content) > 0 {
			b, e := json.Marshal(p.Input.Content[0])
			s.Require().NoError(e)
			var text struct {
				Text string `json:"text"`
			}
			s.Require().NoError(json.Unmarshal(b, &text))
			args = append(args, "--text", text.Text)
		}
	case "session.history":
		if p.History.Limit > 0 {
			args = append(args, "--limit", strconv.Itoa(p.History.Limit))
		}
		if p.History.After != "" {
			args = append(args, "--after", p.History.After)
		}
	case "session.list":
		q := p.SessionQuery
		if q.Namespace != "" {
			args = append(args, "--namespace", q.Namespace)
		}
		if q.RuntimeRef != "" {
			args = append(args, "--runtime", q.RuntimeRef)
		}
		if q.State != "" {
			args = append(args, "--state", string(q.State))
		}
		if q.Archive != "" {
			args = append(args, "--archive", string(q.Archive))
		}
		if q.Limit > 0 {
			args = append(args, "--limit", strconv.Itoa(q.Limit))
		}
		if q.After != "" {
			args = append(args, "--after", q.After)
		}
	}
	cmd := exec.CommandContext(fixture.Context(s.T()), ctl, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	v, e := cmd.Output()
	s.Require().NoError(e, "%s: %s\n%s", op, v, stderr.String())
	if page, ok := out.(*store.HistoryPage); op == "session.history" && ok {
		var observed struct {
			store.HistoryPage
			Events []rpcwire.ObservedEvent `json:"events"`
		}
		s.Require().NoError(json.Unmarshal(v, &observed))
		*page = observed.HistoryPage
		for _, event := range observed.Events {
			page.Events = append(page.Events, event.SessionEvent)
		}
		return
	}
	if out != nil {
		s.Require().NoError(json.Unmarshal(v, out))
	}
}

func (s *entrypointSuite) open(kind, mode string) (resource.SessionRef, rpcwire.SessionV7, string) {
	bin := mock
	if kind == "claude" {
		bin = claudeMock
	}
	return s.openWithExecutable(kind, mode, bin)
}

func (s *entrypointSuite) openWithExecutable(kind, mode, bin string) (resource.SessionRef, rpcwire.SessionV7, string) {
	path, work := fixture.NativeScenario(s.T(), kind, mode)
	if kind == "codex" {
		catchUp := fixture.CodexNoCatchUp
		if mode == "close-resume" {
			catchUp = fixture.CodexMissingInitialPage
		}
		path = fixture.ExpectCodexUserAttempts(s.T(), path, catchUp, nil)
	}
	if kind == "claude" && filepath.Base(bin) == "claude-linked-replay" {
		path = fixture.ReplaceClaudeScenarioSessionID(s.T(), path, "55555555-5555-4555-8555-555555555555")
	}
	if s.coldRuntime {
		path = withPromptTraceScenario(s.T(), path, kind)
	}
	return s.openPrepared(kind, bin, path, work)
}

func (s *entrypointSuite) openPrepared(kind, bin, path, work string) (resource.SessionRef, rpcwire.SessionV7, string) {
	config := runtime.Config{"launch": map[string]any{"executable": bin, "scenario": path, "contextSampling": runtime.ContextSamplingDisabled}}
	if kind == "claude" {
		s.claudeConfig = s.T().TempDir()
		config["launch"].(map[string]any)["env"] = testpeer.RuntimeEnv(map[string]string{"CLAUDE_CONFIG_DIR": s.claudeConfig})
	}
	r := resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: kind, Config: config}}
	s.call("runtime.create", workflowParams{Runtime: &r}, nil)
	if !s.coldRuntime {
		s.call("runtime.start", workflowParams{Name: "agent"}, nil)
	}
	var session rpcwire.SessionV7
	create := resource.Session{Metadata: resource.Metadata{Namespace: "demo", Name: "session"}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: work}}}
	s.call("session.create", workflowParams{Create: &create}, &session)
	s.NotEmpty(session.Status.Agent.SessionID)
	s.NotEmpty(session.Status.Agent.SessionID)
	ref := resource.SessionRef{NativeID: session.Status.Agent.SessionID}
	if kind == "claude" {
		fixture.PrepareClaudeSavedSession(s.T(), s.claudeConfig, work, session.Status.Agent.SessionID)
	}
	s.Eventually(func() bool {
		var v rpcwire.SessionV7
		s.call("session.get", workflowParams{Session: ref}, &v)
		return v.Status.State == events.Idle || v.Status.State == events.Unknown
	}, 2*time.Second, 10*time.Millisecond)
	var page store.HistoryPage
	s.call("session.history", workflowParams{Session: ref}, &page)
	for _, e := range page.Events {
		s.NotEqual(events.DialogueUserType, e.Type(), "creation must not submit input")
	}
	return ref, session, work
}

func (s *entrypointSuite) observer(ref resource.SessionRef) (*exec.Cmd, *bufio.Scanner) {
	args := []string{"--url", s.url, "-o", "json", "session", "watch"}
	if ref.NativeID != "" {
		args = append(args, ref.NativeID)
	} else {
		args = append(args, ref.Name, "-n", ref.Namespace)
	}
	cmd := exec.CommandContext(fixture.Context(s.T()), ctl, args...)
	out, e := cmd.StdoutPipe()
	s.Require().NoError(e)
	diagnostics, e := cmd.StderrPipe()
	s.Require().NoError(e)
	s.Require().NoError(cmd.Start())
	ready := bufio.NewScanner(diagnostics)
	s.Require().True(ready.Scan())
	s.Equal("subscription.ready", ready.Text())
	scan := bufio.NewScanner(out)
	scan.Buffer(make([]byte, 4096), 16<<20)
	s.T().Cleanup(func() { _ = cmd.Process.Signal(syscall.SIGTERM); _ = cmd.Wait() })
	return cmd, scan
}

func (s *entrypointSuite) history(ref resource.SessionRef, types ...string) store.HistoryPage {
	var all store.HistoryPage
	after := ""
	for {
		var page store.HistoryPage
		s.call("session.history", workflowParams{Session: ref, History: store.HistoryQuery{Limit: 2, After: after, Types: types}}, &page)
		all.Events = append(all.Events, page.Events...)
		all.SyncedEventID = page.SyncedEventID
		if page.Next == "" {
			break
		}
		after = page.Next
	}
	return all
}

func (s *entrypointSuite) historyAt(ref resource.SessionRef, eventID string) store.HistoryPage {
	s.T().Helper()
	return fixture.AwaitHistory(s.T(), eventID, func(page *store.HistoryPage) error {
		*page = s.history(ref)
		return nil
	})
}

func (s *entrypointSuite) historyContaining(ref resource.SessionRef, id string, types ...string) store.HistoryPage {
	s.T().Helper()
	s.Require().NotEmpty(id)
	var page store.HistoryPage
	s.Require().Eventually(func() bool {
		page = s.history(ref, types...)
		return slices.ContainsFunc(page.Events, func(event events.SessionEvent) bool { return event.EventID == id })
	}, 5*time.Second, 10*time.Millisecond)
	return page
}

func (s *entrypointSuite) nativeSessionID(ref resource.SessionRef) string {
	s.T().Helper()
	var session rpcwire.SessionV7
	s.call("session.get", workflowParams{Session: ref}, &session)
	s.Require().NotEmpty(session.Status.Agent.SessionID)
	return session.Status.Agent.SessionID
}

func (s *entrypointSuite) runWork(ref resource.SessionRef, text string, question bool) []events.SessionEvent {
	_, scan := s.observer(ref)
	var receipt rpcwire.PromptReceipt
	s.call("session.input", workflowParams{Session: ref, Input: runtime.PromptInput{Content: []events.ContentBlock{events.Text(text)}}}, &receipt)
	s.NotEmpty(receipt.Submission)
	return s.readWork(ref, text, question, scan)
}

func (s *entrypointSuite) readWork(ref resource.SessionRef, text string, question bool, scan *bufio.Scanner) []events.SessionEvent {
	var session rpcwire.SessionV7
	s.call("session.get", workflowParams{Session: ref}, &session)
	var runtimeResource resource.Runtime
	s.call("runtime.get", workflowParams{Name: session.Spec.RuntimeRef.Name}, &runtimeResource)
	isClaude := runtimeResource.Spec.Type == "claude"
	seen := []events.SessionEvent{}
	var persistent []events.SessionEvent
	questions := 0
	chunks := 0
	permissions := 0
	for scan.Scan() {
		var observed rpcwire.ObservedEvent
		s.Require().NoError(json.Unmarshal(scan.Bytes(), &observed))
		e := observed.SessionEvent
		seen = append(seen, e)
		if e.Persistent() {
			persistent = append(persistent, e.WithoutNative())
		}
		switch p := e.Payload().(type) {
		case events.InteractionRequested:
			if p.Request.Kind == "form" {
				questions++
				s.Require().True(question, "questions are never permission-approved")
				answer := map[string]any{"action": "accept", "content": map[string]any{"answers": map[string]any{"format": map[string]any{"answers": []any{"json"}}}}}
				if isClaude {
					answer = map[string]any{"action": "accept", "content": map[string]any{"answers": map[string]any{"Which format?": "json"}}}
				}
				s.call("session.answer", workflowParams{Session: ref, Interaction: string(p.Interaction), Answer: answer}, nil)
			} else {
				permissions++
			}
		case events.MessageChunk:
			chunks++
		case events.StateUpdate:
			if p.State == events.Idle {
				if chunks == 0 {
					continue // Resume may publish its initial idle before input output.
				}
				if question {
					s.Equal(1, questions)
					s.T().Log("PASS synthetic explicit user question via JSON-RPC and original SDK handle")
				} else {
					if text != "continue" || isClaude {
						s.Positive(permissions)
					}
					if permissions > 0 {
						s.T().Log("PASS synthetic automatic permission replies via original SDK handles")
					}
				}
				s.Positive(chunks)
				s.Require().NotEmpty(persistent)
				var observed []events.SessionEvent
				s.Require().Eventually(func() bool {
					observed = observed[:0]
					for _, stored := range s.history(ref).Events {
						for _, live := range persistent {
							if stored.EventID == live.EventID {
								observed = append(observed, stored)
								break
							}
						}
					}
					return len(observed) == len(persistent)
				}, 5*time.Second, 10*time.Millisecond, "all facts already received live must reach history, even if its tail has advanced")
				s.Equal(persistent, observed, "projected facts must match published content and order")
				return seen
			}
		}
	}
	s.Require().NoError(scan.Err())
	s.FailNow("observer ended before work completed")
	return nil
}

func (s *entrypointSuite) basic(kind string, catchUp fixture.CodexCatchUp, systemPrompt *string) {
	bin := mock
	if kind == "claude" {
		// Preserve executable identity across recovery; this synthetic peer
		// echoes the resumed caller UUID through the retained baseline frames.
		bin = filepath.Join(s.T().TempDir(), "claude-linked-replay")
		linkFixture(s.T(), bin, "claude-linked-replay")
	}
	ref, original, work := s.openWithExecutable(kind, "basic", bin)
	// Closing a registered observer does not close or cancel the native session.
	watch, e := fixture.NewRPCClient(s.T(), s.url, "").Subscribe(fixture.Context(s.T()), ref)
	s.Require().NoError(e)
	s.Require().NoError(watch.Close())
	s.runWork(ref, "hello", false)
	if kind == "claude" {
		// Unsupported input after settlement still rejects before dispatch. Actual
		// repeated text input uses the dedicated continuity peer below this suite.
		audio := events.ContentBlock{Audio: &events.ContentBlockAudio{Data: "AA==", MIMEType: "audio/wav"}}
		e = workflowHTTP(fixture.NewRPCClient(s.T(), s.url, ""), fixture.Context(s.T()), "session.input", workflowParams{Session: ref, Input: runtime.PromptInput{Content: []events.ContentBlock{audio}}}, nil)
		var public *transport.Error
		s.Require().ErrorAs(e, &public)
		s.Equal("unsupported", public.Code)
	}
	for _, q := range []store.HistoryQuery{{Types: []string{}}, {Limit: -1}, {After: "not-a-cursor"}} {
		e = workflowHTTP(fixture.NewRPCClient(s.T(), s.url, ""), fixture.Context(s.T()), "session.history", workflowParams{Session: ref, History: q}, nil)
		var public *transport.Error
		s.Require().ErrorAs(e, &public)
		s.Equal("invalid_argument", public.Code)
	}
	before := s.history(ref)
	s.NotEmpty(before.Events)
	for _, e := range before.Events {
		s.True(e.Persistent())
		s.NotContains(e.Type(), "chunk")
	}
	var filtered store.HistoryPage
	s.call("session.history", workflowParams{Session: ref, History: store.HistoryQuery{Types: []string{"agent.message"}, Limit: 1}}, &filtered)
	s.Require().Len(filtered.Events, 1)
	s.Equal("agent.message", filtered.Events[0].Type())
	s.call("session.close", workflowParams{Session: ref}, nil)
	resumePath, _ := fixture.NativeScenario(s.T(), kind, "lifecycle-resume")
	resumePath = fixture.ReplaceWorkspace(s.T(), resumePath, work)
	if kind == "claude" {
		resumePath = fixture.ReplaceClaudeScenarioSessionID(s.T(), resumePath, original.Status.Agent.SessionID)
	} else {
		resumePath = fixture.ExpectCodexUserAttempts(s.T(), resumePath, catchUp, systemPrompt)
	}
	if s.coldRuntime {
		resumePath = withPromptTraceScenario(s.T(), resumePath, kind)
	}
	spec := resource.RuntimeSpec{Type: kind, Config: runtime.Config{"launch": map[string]any{"executable": bin, "scenario": resumePath, "contextSampling": runtime.ContextSamplingDisabled}}}
	if kind == "claude" {
		spec.Config["launch"].(map[string]any)["env"] = testpeer.RuntimeEnv(map[string]string{"CLAUDE_CONFIG_DIR": s.claudeConfig})
	}
	s.call("runtime.update", workflowParams{Name: "agent", Spec: &spec}, nil)
	s.call("runtime.stop", workflowParams{Name: "agent"}, nil)
	// Durable full history readback uses the file Store, with no driver construction.
	st, e := file.Open(s.data, true)
	s.Require().NoError(e)
	disk, e := st.ListHistory(s.sessionUID(ref), store.HistoryQuery{HideSessionID: true})
	s.Require().NoError(e)
	s.Equal(expectedObservedHistory(disk), before)
	s.Require().NoError(st.Close())
	if !s.coldRuntime {
		s.call("runtime.start", workflowParams{Name: "agent"}, nil)
	}
	var resumed rpcwire.SessionV7
	resumeInput := runtime.PromptInput{}
	if kind == "claude" && !s.coldRuntime {
		resumeInput.Content = []events.ContentBlock{events.Text("continue")}
	}
	var scan *bufio.Scanner
	if len(resumeInput.Content) > 0 || kind == "codex" {
		_, scan = s.observer(ref)
	}
	s.call("session.resume", workflowParams{Session: ref, Input: resumeInput, SystemPrompt: systemPrompt}, &resumed)
	s.Equal(original.Metadata.CreatedAt, resumed.Metadata.CreatedAt)
	s.Equal(original.Status.Agent.SessionID, resumed.Status.Agent.SessionID)
	resumedHistory := s.history(ref)
	s.GreaterOrEqual(len(resumedHistory.Events), len(before.Events))
	s.Equal(before.Events, resumedHistory.Events[:len(before.Events)], "resume must not rewrite or replay prior facts")
	if scan == nil {
		s.runWork(ref, "continue", false)
	} else {
		if kind == "codex" {
			s.call("session.input", workflowParams{Session: ref, Input: runtime.PromptInput{Content: []events.ContentBlock{events.Text("continue")}}}, nil)
		}
		live := s.readWork(ref, "continue", false, scan)
		if kind == "codex" {
			var recovered int
			var gaps []events.HistoryCoverage
			for _, event := range live {
				if gap, ok := event.Payload().(events.HistoryCoverage); ok {
					gaps = append(gaps, gap)
				}
				if row, ok := event.Payload().(agent.DialogueUser); ok {
					s.False(row.TurnID == "turn-1" && row.NativeItemID == "user-1", "a recovered overlap must not republish")
					if row.NativeItemID == "user-remote" {
						recovered++
					}
				}
			}
			if catchUp == fixture.CodexMissingPage {
				s.Zero(recovered, "an unverified page must not claim the missed occurrence")
				s.Equal([]events.HistoryCoverage{{Status: agent.HistoryCoverageGap, Reason: "missing_exhaustion_evidence"}}, gaps)
			} else {
				s.Equal(1, recovered)
				s.Equal([]events.HistoryCoverage{{Status: agent.HistoryCoverageGap, Reason: "delivery_boundary_unverified"}}, gaps)
			}
		}
	}
	after := s.history(ref)
	s.Greater(len(after.Events), len(before.Events))
	s.Equal(before.Events, after.Events[:len(before.Events)])
	if kind == "codex" {
		var hello, recovered int
		for _, event := range after.Events {
			if row, ok := event.Payload().(agent.DialogueUser); ok && len(row.Content) == 1 && row.Content[0].Text != nil && row.Content[0].Text.Text == "hello" {
				hello++
				if row.NativeItemID == "user-remote" {
					recovered++
					s.Empty(row.InputID)
				}
			}
		}
		if catchUp == fixture.CodexMissingPage {
			s.Equal(1, hello, "the existing occurrence survives the incomplete catch-up")
			s.Zero(recovered)
		} else {
			s.Equal(2, hello, "the old overlap is the same event; the external same-text item is separate")
			s.Equal(1, recovered, "the missed observation is recovered without submitting another request")
		}
	}
	s.call("session.close", workflowParams{Session: ref}, nil)
	s.call("runtime.stop", workflowParams{Name: "agent"}, nil)
	persistedStore, e := file.Open(s.data, true)
	s.Require().NoError(e)
	persisted, e := persistedStore.ListHistory(s.sessionUID(ref), store.HistoryQuery{HideSessionID: true})
	s.Require().NoError(e)
	s.Equal(expectedObservedHistory(persisted), after, "received facts and the explicit gap survive native close and a fresh history reader")
	s.Require().NoError(persistedStore.Close())
	var byName rpcwire.SessionV7
	s.call("session.get", workflowParams{Session: resource.SessionRef{Namespace: "demo", Name: "session"}}, &byName)
	s.Equal(ref.NativeID, byName.Status.Agent.SessionID)
	var sessions rpcwire.SessionPageV7
	s.call("session.list", workflowParams{SessionQuery: resource.SessionQuery{Namespace: "demo", State: "offline", Limit: 1}}, &sessions)
	s.Len(sessions.Items, 1)
	s.T().Log("PASS synthetic no-input identity, independent input, live chunks, persisted complete facts, filtering/pagination, unsubscribe isolation, close/stop/same-ID resume and fresh input via product CLI/JSON-RPC subscriptions")
}

func (s *entrypointSuite) TestCodexBasicRecovery() { s.basic("codex", fixture.CodexFullCatchUp, nil) }

func (s *entrypointSuite) TestCodexMissingHistoryPage() {
	s.basic("codex", fixture.CodexMissingPage, nil)
}

func (s *entrypointSuite) TestCodexRecoveryWithSystemPrompt() {
	s.basic("codex", fixture.CodexFullCatchUp, new("This attachment only"))
}

func (s *entrypointSuite) TestClaudeBasicRecovery() { s.basic("claude", fixture.CodexNoCatchUp, nil) }

func (s *entrypointSuite) question(kind string) {
	ref, _, _ := s.open(kind, "question")
	s.runWork(ref, "hello", true)
	s.call("session.close", workflowParams{Session: ref}, nil)
	s.call("runtime.stop", workflowParams{Name: "agent"}, nil)
}

func (s *entrypointSuite) TestCodexQuestion() { s.question("codex") }

func (s *entrypointSuite) TestClaudeQuestion() { s.question("claude") }

func (s *entrypointSuite) cancel(kind string) {
	ref, _, _ := s.open(kind, "cancel")
	_, scan := s.observer(ref)
	s.call("session.input", workflowParams{Session: ref, Input: runtime.PromptInput{Content: []events.ContentBlock{events.Text("hello")}}}, nil)
	for scan.Scan() {
		var observed rpcwire.ObservedEvent
		s.Require().NoError(json.Unmarshal(scan.Bytes(), &observed))
		e := observed.SessionEvent
		if p, ok := e.Payload().(events.StateUpdate); ok && p.State == events.Running {
			break
		}
	}
	// Disconnect while work remains executing, then cancel through another client.
	o, e := fixture.NewRPCClient(s.T(), s.url, "").Subscribe(fixture.Context(s.T()), ref)
	s.Require().NoError(e)
	s.Require().NoError(o.Close())
	var state rpcwire.SessionV7
	s.call("session.get", workflowParams{Session: ref}, &state)
	s.Equal(events.Running, state.Status.State)
	var ack rpcwire.CancelReceipt
	s.call("session.cancel", workflowParams{Session: ref}, &ack)
	s.Equal("controlAcknowledged", ack.Result)
	s.Eventually(func() bool {
		s.call("session.get", workflowParams{Session: ref}, &state)
		return state.Status.State == events.Idle
	}, 3*time.Second, 10*time.Millisecond)
	s.call("session.close", workflowParams{Session: ref}, nil)
	s.call("runtime.stop", workflowParams{Name: "agent"}, nil)
	s.T().Log("PASS synthetic disconnect during running work does not cancel; explicit cancellation acknowledged and later termination confirmed before closure")
}

func (s *entrypointSuite) TestCodexCancellation() { s.cancel("codex") }

func (s *entrypointSuite) TestClaudeCancellation() { s.cancel("claude") }

func (s *entrypointSuite) TestParametersAndDirectory() {
	c := fixture.NewRPCClient(s.T(), s.url, "")
	for _, op := range []string{"unknown", "session.get", "runtime.get"} {
		e := workflowHTTP(c, fixture.Context(s.T()), op, workflowParams{}, nil)
		var public *transport.Error
		s.Require().ErrorAs(e, &public)
		s.Equal("invalid_argument", public.Code)
	}
	r := resource.Runtime{Metadata: resource.Metadata{Name: "unused"}, Spec: resource.RuntimeSpec{Type: "codex", Config: runtime.Config{"launch": map[string]any{"executable": mock, "scenario": filepath.Join(s.T().TempDir(), "absent")}}}}
	s.call("runtime.create", workflowParams{Runtime: &r}, nil)
	var rs resource.RuntimePage
	s.call("runtime.list", workflowParams{}, &rs)
	s.Require().Len(rs.Items, 1)
	s.Equal("unused", rs.Items[0].Metadata.Name)
	s.call("runtime.delete", workflowParams{Name: "unused"}, nil)
	e := workflowHTTP(c, fixture.Context(s.T()), "runtime.get", workflowParams{Name: "unused"}, nil)
	var public *transport.Error
	s.Require().ErrorAs(e, &public)
	s.Equal("not_found", public.Code)
	cmd := exec.CommandContext(fixture.Context(s.T()), ctl, "--url", s.url, "session", "get")
	cmd.Stdin = strings.NewReader(`{"unexpected":"secret"}`)
	v, e := cmd.CombinedOutput()
	s.Require().Error(e)
	s.NotContains(string(v), "secret")
	for _, params := range []string{`null`, `{}`, `{"input":{"metadata":{}}}`, `{"unexpected":"private-diagnostic"}`} {
		response := fixture.CallRawRPC(s.T(), s.url, "", "session/create", json.RawMessage(params))
		s.Require().NotNil(response.Error)
		s.Equal(int64(-32602), response.Error.Code)
		s.NotContains(response.Error.Message, "private-diagnostic")
	}

	s.T().Log("PASS invalid parameters, unknown operation, runtime list/delete, stable redacted not_found and CLI parse errors")
}

func (s *entrypointSuite) TestCodexQuestionBeforeACK() {
	ref, _, _ := s.open("codex", "question-before-ack")
	s.runWork(ref, "hello", true)
	s.call("session.close", workflowParams{Session: ref}, nil)
	s.call("runtime.stop", workflowParams{Name: "agent"}, nil)
	s.T().Log("PASS synthetic native request preceding turn ACK is bounded and retained with original handle")
}

func (s *entrypointSuite) TestFailedCreateCleanup() {
	path, work := fixture.WriteNativeScenario(s.T(), map[string]any{
		"version": 1, "provenance": "synthetic",
		"frames": []any{fixture.ScenarioFrame(1, "client", map[string]any{
			"type": "control_request", "request_id": "init", "request": map[string]any{"subtype": "unexpected-initialize"},
		})},
	})
	r := resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "claude", Config: runtime.Config{"launch": map[string]any{"executable": claudeMock, "scenario": path, "contextSampling": runtime.ContextSamplingDisabled}}}}
	s.call("runtime.create", workflowParams{Runtime: &r}, nil)
	s.call("runtime.start", workflowParams{Name: "agent"}, nil)
	create := resource.Session{Metadata: resource.Metadata{Namespace: "demo", Name: "session"}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: work}}}
	c := fixture.NewRPCClient(s.T(), s.url, "")
	e := workflowHTTP(c, fixture.Context(s.T()), "session.create", workflowParams{Create: &create}, nil)
	s.Require().Error(e)
	var public *transport.Error
	s.Require().ErrorAs(e, &public)
	s.NotContains(public.Message, work)
	s.NotContains(public.Message, "EOF")
	var page rpcwire.SessionPageV7
	s.call("session.list", workflowParams{}, &page)
	s.Empty(page.Items)
	s.call("runtime.stop", workflowParams{Name: "agent"}, nil)
	s.call("runtime.delete", workflowParams{Name: "agent"}, nil)
	ref, _, _ := s.open("claude", "basic")
	s.runWork(ref, "hello", false)
	s.call("session.close", workflowParams{Session: ref}, nil)
	s.call("runtime.stop", workflowParams{Name: "agent"}, nil)
	s.T().Log("PASS synthetic initialize failure publishes no Session; original resources settle, same name can be recreated and used")
}

func (s *entrypointSuite) TestDualAgentDirectory() {
	refs := map[string]resource.SessionRef{}
	for _, kind := range []string{"codex", "claude"} {
		path, work := fixture.NativeScenario(s.T(), kind, "basic")
		if kind == "codex" {
			path = fixture.ExpectCodexUserAttempts(s.T(), path, fixture.CodexNoCatchUp, nil)
		}
		bin := mock
		if kind == "claude" {
			bin = claudeMock
		}
		name := kind + "-fixture"
		r := resource.Runtime{Metadata: resource.Metadata{Name: name}, Spec: resource.RuntimeSpec{Type: kind, Config: runtime.Config{"launch": map[string]any{"executable": bin, "scenario": path, "contextSampling": runtime.ContextSamplingDisabled}}}}
		s.call("runtime.create", workflowParams{Runtime: &r}, nil)
		s.call("runtime.start", workflowParams{Name: name}, nil)
		create := resource.Session{Metadata: resource.Metadata{Namespace: "demo", Name: kind}, Spec: resource.SessionSpec{RuntimeRef: name, SessionSpec: runtime.SessionSpec{Cwd: work}}}
		var session rpcwire.SessionV7
		s.call("session.create", workflowParams{Create: &create}, &session)
		refs[kind] = resource.SessionRef{NativeID: session.Status.Agent.SessionID}
	}
	var first, second rpcwire.SessionPageV7
	s.call("session.list", workflowParams{SessionQuery: resource.SessionQuery{Namespace: "demo", Limit: 1}}, &first)
	s.Require().Len(first.Items, 1)
	s.Require().NotEmpty(first.Next)
	s.call("session.list", workflowParams{SessionQuery: resource.SessionQuery{Namespace: "demo", After: first.Next, Limit: 2}}, &second)
	s.Require().Len(second.Items, 1)
	s.Empty(second.Next)
	s.NotEqual(first.Items[0].Status.Agent.SessionID, second.Items[0].Status.Agent.SessionID)
	e := workflowHTTP(fixture.NewRPCClient(s.T(), s.url, ""), fixture.Context(s.T()), "session.list", workflowParams{SessionQuery: resource.SessionQuery{Namespace: "other", After: first.Next, Limit: 1}}, nil)
	var public *transport.Error
	s.Require().ErrorAs(e, &public)
	s.Equal("invalid_argument", public.Code)
	var rs resource.RuntimePage
	s.call("runtime.list", workflowParams{}, &rs)
	var runtimeNames []string
	for _, item := range rs.Items {
		runtimeNames = append(runtimeNames, item.Metadata.Name)
	}
	s.ElementsMatch([]string{"codex-fixture", "claude-fixture"}, runtimeNames)
	for _, kind := range []string{"codex", "claude"} {
		s.runWork(refs[kind], "hello", false)
		s.call("session.close", workflowParams{Session: refs[kind]}, nil)
		s.call("runtime.stop", workflowParams{Name: kind + "-fixture"}, nil)
	}
	s.T().Log("PASS synthetic two SDK peers on one daemon; cross-Runtime Session pages preserve both IDs, exclusive next and filter binding; each input/live/history path stays independent")
}

func (s *entrypointSuite) unsupportedMedia(kind string) {
	ref, _, _ := s.open(kind, "basic")
	var input runtime.PromptInput
	err := json.Unmarshal([]byte(`{"content":[{"type":"resource_link","uri":"https://example.test/archive.zip","name":"archive.zip","mimeType":"application/zip"}]}`), &input)
	s.Require().NoError(err)
	_, err = fixture.NewRPCClient(s.T(), s.url, "").SendPromptV7(fixture.Context(s.T()), ref, input.WithID(), nil)
	var public *transport.Error
	s.Require().ErrorAs(err, &public)
	s.Equal("unsupported", public.Code)
	// Unsupported content must fail before native submission, leaving the first text input usable.
	s.runWork(ref, "hello", false)
	var canceled rpcwire.CancelReceipt
	s.call("session.cancel", workflowParams{Session: ref}, &canceled)
	s.Equal("noActiveWork", canceled.Result)
	s.call("session.close", workflowParams{Session: ref}, nil)
	err = workflowHTTP(fixture.NewRPCClient(s.T(), s.url, ""), fixture.Context(s.T()), "session.get", workflowParams{Session: ref}, nil)
	s.Require().NoError(err)
	observation, err := fixture.NewRPCClient(s.T(), s.url, "").Subscribe(fixture.Context(s.T()), ref)
	s.Require().NoError(err)
	s.Require().NoError(observation.Close())
	s.call("runtime.stop", workflowParams{Name: "agent"}, nil)
	s.T().Log("PASS valid unsupported media rejected before native input; text still works; idle cancellation has no target; offline observation remains available")
}

func (s *entrypointSuite) TestCodexUnsupportedMedia() { s.unsupportedMedia("codex") }

func (s *entrypointSuite) TestClaudeUnsupportedMedia() { s.unsupportedMedia("claude") }

// The first CLI release has the same command workflow for both supported drivers.
// Keep this explicit name-addressed path alongside the existing raw-ID scenarios.
func (s *entrypointSuite) TestNamedSessionCommandWorkflow() {
	for _, kind := range []string{"codex", "claude"} {
		s.Run(kind, func() {
			path, work := fixture.NativeScenario(s.T(), kind, "basic")
			if kind == "codex" {
				path = fixture.ExpectCodexUserAttempts(s.T(), path, fixture.CodexNoCatchUp, nil)
			}
			bin := mock
			if kind == "claude" {
				bin = claudeMock
			}
			name := "named-" + kind
			r := resource.Runtime{Metadata: resource.Metadata{Name: name}, Spec: resource.RuntimeSpec{Type: kind, Config: runtime.Config{"launch": map[string]any{"executable": bin, "scenario": path, "contextSampling": runtime.ContextSamplingDisabled}}}}
			s.call("runtime.create", workflowParams{Runtime: &r}, nil)
			s.call("runtime.start", workflowParams{Name: name}, nil)
			create := resource.Session{Metadata: resource.Metadata{Namespace: "cli", Name: kind}, Spec: resource.SessionSpec{RuntimeRef: name, SessionSpec: runtime.SessionSpec{Cwd: work}}}
			var created rpcwire.SessionV7
			s.call("session.create", workflowParams{Create: &create}, &created)
			s.NotEmpty(created.Status.Agent.SessionID)
			ref := resource.SessionRef{Namespace: "cli", Name: kind}
			s.Eventually(func() bool {
				var current rpcwire.SessionV7
				s.call("session.get", workflowParams{Session: ref}, &current)
				return current.Status.State == events.Idle || (kind == "claude" && current.Status.State == events.Unknown)
			}, 2*time.Second, 10*time.Millisecond)
			var before store.HistoryPage
			s.call("session.history", workflowParams{Session: ref}, &before)
			for _, event := range before.Events {
				s.NotEqual("user.message", event.Type())
			}
			s.runWork(ref, "hello", false)
			s.call("session.close", workflowParams{Session: ref}, nil)
			s.call("runtime.stop", workflowParams{Name: name}, nil)
		})
	}
}

func (s *entrypointSuite) TestOpaqueIDCommandRoundTrip() {
	for i, id := range []string{"a/b", "a%2Fb", "a b?#", "空间/会话"} {
		path, work := fixture.CodexIdentityScenario(s.T(), id)
		name := fmt.Sprintf("opaque-%d", i)
		v := resource.Runtime{Metadata: resource.Metadata{Name: name}, Spec: resource.RuntimeSpec{Type: "codex", Config: runtime.Config{"launch": map[string]any{"executable": mock, "scenario": path}}}}
		s.call("runtime.create", workflowParams{Runtime: &v}, nil)
		s.call("runtime.start", workflowParams{Name: name}, nil)
		create := resource.Session{Metadata: resource.Metadata{Namespace: "demo", Name: name}, Spec: resource.SessionSpec{RuntimeRef: name, SessionSpec: runtime.SessionSpec{Cwd: work}}}
		var created rpcwire.SessionV7
		s.call("session.create", workflowParams{Create: &create}, &created)
		s.Equal(id, created.Status.Agent.SessionID)
		s.NotEmpty(created.Metadata.CreatedAt)
		s.Equal(name, created.Metadata.Name)
		ref := resource.SessionRef{NativeID: created.Status.Agent.SessionID}
		var got rpcwire.SessionV7
		s.call("session.get", workflowParams{Session: ref}, &got)
		s.Equal(ref.NativeID, got.Status.Agent.SessionID)
		s.Equal(id, got.Status.Agent.SessionID)
		var history store.HistoryPage
		s.call("session.history", workflowParams{Session: ref}, &history)
		s.call("session.close", workflowParams{Session: ref}, nil)
		s.call("runtime.stop", workflowParams{Name: name}, nil)
	}
	s.T().Log("PASS raw slash/percent/space/Unicode IDs through the pinned test peer, daemon, generated client and CLI")
}

func expectedObservedHistory(page store.HistoryPage) store.HistoryPage {
	for index := range page.Events {
		event := &page.Events[index]
		event.SessionID = event.Namespace + "/" + event.SessionName
		event.Replay = nil
	}
	return page
}

func (s *entrypointSuite) sessionUID(ref resource.SessionRef) string {
	s.T().Helper()
	st, err := backend.Open(s.data, metastore.Config{Backend: s.backend}, true)
	s.Require().NoError(err)
	defer st.Close()
	record, err := st.GetSession(ref)
	s.Require().NoError(err)
	return record.Metadata.UID
}
