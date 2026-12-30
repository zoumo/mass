package componentintegration_test

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/claude"
	"github.com/zoumo/mass/massd/pkg/runtime/codex"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

type ClaudeSuite struct{ suite.Suite }

type messageObservation struct {
	content  []events.ContentBlock
	message  string
	response string
	index    int
	parent   any
}

func TestExplicitEnvironmentLaunchWithoutScenarioConfig(t *testing.T) {
	for _, kind := range []string{"codex", "claude"} {
		t.Run(kind, func(t *testing.T) {
			path, work := fixture.NativeScenario(t, kind, "basic")
			bin := mock
			if kind == "claude" {
				bin = claudeMock
			}
			var observation *codexTurnObservation
			if kind == "codex" {
				observation = newCodexTurnObservation()
				defer observation.releaseFacts()
			}
			svc, _, _ := setupWithCodexObservation(t, approveFixtureToolCall, observation)
			// The executable is still strictly synthetic. Only launch configuration
			// uses the real-runtime shape: scenario is not a required config field.
			_, err := svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: kind, Config: runtime.Config{"launch": map[string]any{
				"executable": bin, "env": testpeer.RuntimeEnv(map[string]string{strings.ToUpper(kind) + "_MOCK_SCENARIO": path}),
				"contextSampling": runtime.ContextSamplingDisabled,
			}}}})
			require.NoError(t, err)
			_, err = svc.StartRuntime(fixture.Context(t), "agent")
			require.NoError(t, err)
			r, err := svc.CreateSession(fixture.Context(t), resource.Session{Metadata: resource.Metadata{Namespace: "default", Name: "demo"}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: work}}})
			require.NoError(t, err)
			ref := resource.SessionRef{SessionID: r.Status.SessionID}
			sub, err := svc.SubscribeEvents(ref)
			require.NoError(t, err)
			defer sub.Close()
			if kind == "codex" {
				before, queryErr := svc.ListHistoryEvents(ref, store.HistoryQuery{})
				require.NoError(t, queryErr)
				require.Empty(t, before.Events)
				observation.releaseFacts()
			}
			receipt, err := svc.SendPrompt(fixture.Context(t), ref, runtime.Input{Content: []events.ContentBlock{events.Text("hello")}})
			require.NoError(t, err)
			require.Equal(t, runtime.Bool(true), receipt.Acceptance.Sent)
			if kind == "codex" {
				require.Equal(t, "turn-1", receipt.Submission)
				require.Equal(t, runtime.Bool(true), receipt.Acceptance.NativeAccepted)
			} else {
				require.Nil(t, receipt.Acceptance.NativeAccepted)
				require.Nil(t, receipt.Acceptance.NativeRecorded)
			}
			claudeRunning := false
			var finalID string
			for {
				e, err := nextSubscription(sub, fixture.Context(t))
				require.NoError(t, err)
				if e.Persistent() {
					finalID = e.EventID
				}
				if state, ok := e.Payload().(events.StateUpdate); ok && state.State != events.Unknown {
					if kind == "claude" && state.State == events.Running {
						claudeRunning = true
					}
					if state.State != events.Idle {
						continue
					}
					if observation != nil {
						_, observed := observation.states.Load(e.EventID)
						require.True(t, observed, "public idle must match an observed Driver event UUID")
						if state.StopReason == "" {
							continue
						}
						require.Equal(t, "completed", state.StopReason)
					} else if !claudeRunning {
						// Wait for prompt execution before accepting Claude idle.
						continue
					}
					break
				}
			}
			_, err = svc.CloseSession(fixture.Context(t), ref)
			require.NoError(t, err)
			history, err := svc.ListHistoryEvents(ref, store.HistoryQuery{})
			require.NoError(t, err)
			require.True(t, slices.ContainsFunc(history.Events, func(event events.SessionEvent) bool { return event.EventID == finalID }))
		})
	}
}

// approveFixtureToolCall answers the synthetic peers' known option.
func approveFixtureToolCall(p events.InteractionRequested) (map[string]any, bool) {
	if p.Request.Kind != events.InteractionPermission || p.Request.ToolCallID == "" {
		return nil, false
	}
	for _, option := range p.Request.Options {
		if option.OptionID == "allow-once" {
			return map[string]any{"outcome": "selected", "optionId": option.OptionID}, true
		}
	}
	return nil, false
}

func setup(t *testing.T, policy service.InteractionPolicy) (*service.Service, string) {
	t.Helper()
	svc, dir, _ := setupWithCodexObservation(t, policy, nil)
	return svc, dir
}

func setupWithCodexObservation(t *testing.T, policy service.InteractionPolicy, observation *codexTurnObservation) (*service.Service, string, *massdtest.FileStores) {
	t.Helper()
	dir := t.TempDir()
	st, err := massdtest.OpenFileStores(dir, false)
	require.NoError(t, err)
	var codexFactory runtime.CoreFactory = codex.Factory{}
	if observation != nil {
		codexFactory = observedCodexFactory{CoreFactory: codexFactory, observation: observation}
	}
	reg := runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"claude": claude.Factory{}, "codex": codexFactory})
	svc := service.NewWithOptions(
		st.Meta, st.Events, reg,
		service.Options{
			SessionIdleTimeout: service.DefaultSessionIdleTimeout,
			InteractionPolicy:  policy,
		},
	)
	t.Cleanup(func() { require.NoError(t, svc.Shutdown(fixture.Context(t))); require.NoError(t, st.Close()) })
	return svc, dir, st
}

func openNative(t *testing.T, svc *service.Service, kind, mode, name string) resource.Session {
	t.Helper()
	path, work := fixture.NativeScenario(t, kind, mode)
	bin := mock
	launch := map[string]any{"scenario": path, "contextSampling": runtime.ContextSamplingDisabled}
	switch kind {
	case "claude":
		bin = claudeMock
		if mode == "block-item-identity" {
			launch["args"] = []any{"--replay-user-messages=false"}
		}
	case "codex":
		launch["scenario"] = fixture.ExpectCodexUserAttempts(t, path, fixture.CodexNoCatchUp, nil)
	}
	launch["executable"] = bin
	_, err := svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: name}, Spec: resource.RuntimeSpec{Type: kind, Config: runtime.Config{"launch": launch}}})
	require.NoError(t, err)
	_, err = svc.StartRuntime(fixture.Context(t), name)
	require.NoError(t, err)
	r, err := svc.CreateSession(fixture.Context(t), resource.Session{Metadata: resource.Metadata{Namespace: "default", Name: name}, Spec: resource.SessionSpec{RuntimeRef: name, SessionSpec: runtime.SessionSpec{Cwd: work}}})
	require.NoError(t, err)
	return r
}

func (claudeSuite *ClaudeSuite) TestBothAgentsInteractions() {
	for _, kind := range []string{"claude", "codex"} {
		for _, mode := range []string{"basic", "question", "manual"} {
			claudeSuite.Run(kind+"/"+mode, func() {
				t := claudeSuite.T()
				policy := approveFixtureToolCall
				scenarioMode := mode
				if mode == "manual" {
					policy = nil
					scenarioMode = "basic"
				}
				svc, _, st := setupWithCodexObservation(t, policy, nil)
				r := openNative(t, svc, kind, scenarioMode, "demo")
				if kind == "claude" {
					_, err := uuid.Parse(r.Status.SessionID)
					require.NoError(t, err)
				} else {
					require.Equal(t, kind+"-session", r.Status.NativeID)
					require.Equal(t, r.Metadata.UID, r.Status.SessionID)
				}
				ref := resource.SessionRef{SessionID: r.Status.SessionID}
				before, err := svc.ListHistoryEvents(ref, store.HistoryQuery{})
				require.NoError(t, err)
				require.Empty(t, before.Events)
				sub, err := svc.SubscribeEvents(ref)
				require.NoError(t, err)
				defer sub.Close()
				receipt, err := svc.SendPrompt(fixture.Context(t), ref, runtime.Input{Content: []events.ContentBlock{events.Text("hello")}})
				require.NoError(t, err)
				require.Equal(t, runtime.Bool(true), receipt.Acceptance.Sent)
				requests, chunks := 0, 0
				seen := map[string]int{}
				var persistent []events.SessionEvent
				var interaction string
				for {
					e, err := nextSubscription(sub, fixture.Context(t))
					require.NoError(t, err)
					if _, ok := e.Payload().(events.SessionError); ok {
						require.Equal(t, "claude", kind)
						fixture.RequireClaudeForwardingGap(t, e)
					}
					seen[e.Type()]++
					if p, ok := e.Payload().(events.InteractionRequested); ok {
						requests++
						interaction = string(p.Interaction)
						require.False(t, e.Persistent())
						if mode == "question" {
							require.Equal(t, events.InteractionForm, p.Request.Kind)
							_, handled := approveFixtureToolCall(p)
							require.False(t, handled, "question must not be auto-approved")
							var content map[string]any
							if kind == "claude" {
								content = map[string]any{"answers": map[string]any{"Which format?": "json"}}
							} else {
								content = map[string]any{"answers": map[string]any{"format": map[string]any{"answers": []any{"json"}}}}
							}
							accepted, err := svc.AnswerInteraction(fixture.Context(t), ref, string(p.Interaction), map[string]any{"action": "accept", "content": content})
							require.NoError(t, err)
							require.Equal(t, runtime.Bool(true), accepted.Evidence.Sent)
							require.Nil(t, accepted.Evidence.NativeAccepted)
							_, err = svc.AnswerInteraction(fixture.Context(t), ref, string(p.Interaction), map[string]any{"action": "accept", "content": content})
							require.Error(t, err, "no double answer")
						} else {
							require.Equal(t, events.InteractionPermission, p.Request.Kind)
							if mode == "manual" {
								page, err := svc.ListHistoryEvents(ref, store.HistoryQuery{})
								require.NoError(t, err)
								for _, event := range page.Events {
									require.NotEqual(t, "agent.tool_result", event.Type(), "no automatic permission policy")
								}
								acceptance, err := svc.AnswerInteraction(fixture.Context(t), ref, string(p.Interaction), map[string]any{"outcome": "selected", "optionId": "allow-once"})
								require.NoError(t, err)
								require.Equal(t, runtime.Bool(true), acceptance.Evidence.Sent)
								require.Nil(t, acceptance.Evidence.NativeAccepted)
							}
						}
					}
					if e.Type() == "agent.message_chunk" {
						chunks++
					}
					if e.Persistent() {
						persistent = append(persistent, e.WithoutNative())
					}
					if p, ok := e.Payload().(events.StateUpdate); ok && p.State == events.Idle && seen["agent.message"] > 0 {
						break
					}
				}
				require.NotEmpty(t, interaction)
				require.LessOrEqual(t, seen["session.error"], 1)
				require.Positive(t, chunks)
				if kind == "codex" && mode != "question" {
					require.Equal(t, 2, requests)
				} else {
					require.Equal(t, 1, requests)
				}
				require.NotEmpty(t, persistent)
				_, err = svc.CloseSession(fixture.Context(t), ref)
				require.NoError(t, err)
				_, end, err := st.Events.CommittedBounds(ref.SessionID, "")
				require.NoError(t, err)
				tail, err := st.Events.ReadCommitted(ref.SessionID, end)
				require.NoError(t, err)
				page := awaitServiceHistory(t, svc, ref, tail.EventID)
				for len(persistent) < len(page.Events) {
					event, err := nextSubscription(sub, fixture.Context(t))
					require.NoError(t, err)
					if event.Persistent() {
						user, ok := event.Payload().(agent.DialogueUser)
						require.True(t, ok, "only the submitted user projection can arrive after native idle")
						require.Equal(t, []events.ContentBlock{events.Text("hello")}, user.Content)
						persistent = append(persistent, event.WithoutNative())
					}
				}
				for _, event := range persistent {
					requireCommittedFact(t, st.Events, event)
				}
				require.Equal(t, persistent, page.Events)
				if kind == "claude" {
					require.Equal(t, 1, seen["agent.thinking"])
					require.Equal(t, 2, seen["agent.message"])
					for _, e := range page.Events {
						require.NotEqual(t, fixture.ScopedItemID(r.Status.NativeID, "delta-only:0"), e.ItemID, "delta-only content must not enter history")
						switch p := e.Payload().(type) {
						case events.AgentMessage:
							switch p.MessageID {
							case "msg-8:2":
								require.Equal(t, []events.ContentBlock{events.Text("complete answer")}, p.Content)
							case "msg-8:4":
								require.Equal(t, []events.ContentBlock{events.Text("second block")}, p.Content)
							default:
								t.Fatalf("unexpected agent message identity %q", e.ItemID)
							}
							require.Equal(t, fixture.ScopedItemID(r.Status.NativeID, p.MessageID), e.ItemID)
						case events.AgentThinking:
							require.Equal(t, "msg-8:0", p.MessageID)
							require.Equal(t, []events.ContentBlock{events.Text("reason one")}, p.Content)
							require.Equal(t, fixture.ScopedItemID(r.Status.NativeID, p.MessageID), e.ItemID)
						case events.ToolResult:
							switch p.ToolCallID {
							case "value-0":
								require.Nil(t, p.RawOutput)
								require.Nil(t, p.Content)
								require.Equal(t, "unavailable", p.Output.Availability)
							case "value-1":
								require.Nil(t, p.RawOutput, "SDK JSON codec maps explicit null to absent raw output")
							case "value-2":
								require.Empty(t, *p.RawOutput)
								require.Equal(t, []events.ContentBlock{events.Text("")}, p.Content)
							case "value-3":
								require.Equal(t, []any{}, *p.RawOutput)
								require.Equal(t, []events.ContentBlock{}, p.Content)
							case "value-4":
								var output []struct {
									Value struct {
										Large json.Number `json:"large"`
									} `json:"value"`
								}
								raw, err := json.Marshal(p.RawOutput)
								require.NoError(t, err)
								decoder := json.NewDecoder(bytes.NewReader(raw))
								decoder.UseNumber()
								require.NoError(t, decoder.Decode(&output))
								require.Len(t, output, 1)
								require.Equal(t, json.Number("9007199254740993"), output[0].Value.Large)
							}
							if p.ToolCallID != "tool-1" || mode != "question" {
								require.Equal(t, "failed", p.Status, "approval does not make execution successful")
							}
						}
					}
				}
				require.NoError(t, svc.Shutdown(fixture.Context(t)))
				t.Log("PASS synthetic no-input identity, separate input, original handles, full facts and durable readback; question is explicit; cleanup follows")
			})
		}
	}
}

func (claudeSuite *ClaudeSuite) TestClaudeAssignedSessionsAndEarlyExitIsolation() {
	t := claudeSuite.T()
	svc, _ := setup(t, approveFixtureToolCall)
	healthy := openNative(t, svc, "claude", "question", "healthy")
	second, err := svc.CreateSession(fixture.Context(t), resource.Session{Metadata: resource.Metadata{Namespace: "default", Name: "second"}, Spec: resource.SessionSpec{RuntimeRef: "healthy", SessionSpec: runtime.SessionSpec{Cwd: healthy.Spec.Cwd}}})
	require.NoError(t, err)
	require.NotEqual(t, healthy.Status.SessionID, second.Status.SessionID)
	_, err = uuid.Parse(second.Status.SessionID)
	require.NoError(t, err)
	_, err = svc.CloseSession(fixture.Context(t), resource.SessionRef{SessionID: second.Status.SessionID})
	require.NoError(t, err)
	path, work := fixture.NativeScenario(t, "claude", "missing-disconnect")
	missingStore, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	missingReg := runtime.NewCoreRegistry(map[string]runtime.CoreFactory{
		"claude": claude.Factory{},
	})
	missing := service.NewWithOptions(
		missingStore.Meta, missingStore.Events, missingReg,
		service.Options{
			SessionIdleTimeout: service.DefaultSessionIdleTimeout,
			InteractionPolicy:  approveFixtureToolCall,
		},
	)
	t.Cleanup(func() {
		assert.NoError(t, missing.Shutdown(fixture.Context(t)))
		assert.NoError(t, missingStore.Close())
	})
	_, err = missing.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "missing"}, Spec: resource.RuntimeSpec{Type: "claude", Config: runtime.Config{"launch": map[string]any{"executable": claudeMock, "scenario": path, "contextSampling": runtime.ContextSamplingDisabled}}}})
	require.NoError(t, err)
	_, err = missing.StartRuntime(fixture.Context(t), "missing")
	require.NoError(t, err)
	opened, err := missing.CreateSession(fixture.Context(t), resource.Session{Metadata: resource.Metadata{Namespace: "default", Name: "missing"}, Spec: resource.SessionSpec{RuntimeRef: "missing", SessionSpec: runtime.SessionSpec{Cwd: work}}})
	require.NoError(t, err)
	_, err = uuid.Parse(opened.Status.SessionID)
	require.NoError(t, err)
	requireReleasedAfterExit(t, missing, resource.SessionRef{SessionID: opened.Status.SessionID}, "missing", "running")
	// Unsupported SDK options reject without starting a replacement process.
	_, err = svc.CreateSession(fixture.Context(t), resource.Session{Metadata: resource.Metadata{Namespace: "default", Name: "bad"}, Spec: resource.SessionSpec{RuntimeRef: "healthy", SessionSpec: runtime.SessionSpec{Cwd: work, AdditionalDirs: []string{"/extra"}}}})
	var rejected *runtime.OperationError
	require.ErrorAs(t, err, &rejected)
	require.Equal(t, "unsupported", rejected.Code)
	require.Equal(t, "additional_dirs_unsupported", rejected.Reason)
	ref := resource.SessionRef{SessionID: healthy.Status.SessionID}
	sub, err := svc.SubscribeEvents(ref)
	require.NoError(t, err)
	defer sub.Close()
	_, err = svc.SendPrompt(fixture.Context(t), ref, runtime.Input{Content: []events.ContentBlock{events.Text("hello")}})
	require.NoError(t, err)
	for {
		e, err := nextSubscription(sub, fixture.Context(t))
		require.NoError(t, err)
		if p, ok := e.Payload().(events.InteractionRequested); ok {
			_, err = svc.AnswerInteraction(fixture.Context(t), ref, string(p.Interaction), map[string]any{"action": "accept", "content": map[string]any{"answers": map[string]any{"Which format?": "json"}}})
			require.NoError(t, err)
		}
		if p, ok := e.Payload().(events.StateUpdate); ok && p.State == events.Idle {
			break
		}
	}
	require.NoError(t, svc.Shutdown(fixture.Context(t)))
	t.Log("PASS distinct assigned identities and native exit before init leave healthy Session usable")
}

func observedMessage(t *testing.T, e events.SessionEvent, content []events.ContentBlock, message string) messageObservation {
	t.Helper()
	var observation messageObservation
	observation.content = content
	observation.message = message
	meta := decodeClaudeMeta(t, e)
	observation.response = meta.ResponseID
	observation.index = meta.BlockIndex
	if meta.ParentToolUseID != nil {
		observation.parent = *meta.ParentToolUseID
	}
	return observation
}

type decodedClaudeMeta struct {
	ResponseID      string  `json:"responseId"`
	BlockIndex      int     `json:"blockIndex"`
	ParentToolUseID *string `json:"parentToolUseId"`
	Submission      string  `json:"submission"`
	Attribution     string  `json:"attribution"`
}

func decodeClaudeMeta(t *testing.T, event events.SessionEvent) decodedClaudeMeta {
	t.Helper()
	raw, err := json.Marshal(event.Meta["claude"])
	require.NoError(t, err)
	var meta decodedClaudeMeta
	require.NoError(t, json.Unmarshal(raw, &meta))
	return meta
}

func TestClaudeSuite(t *testing.T) { suite.Run(t, new(ClaudeSuite)) }

func (claudeSuite *ClaudeSuite) TestClaudeLiveBlockItemIdentity() {
	t := claudeSuite.T()
	svc, _ := setup(t, approveFixtureToolCall)
	r := openNative(t, svc, "claude", "block-item-identity", "blocks")
	ref := resource.SessionRef{SessionID: r.Status.SessionID}
	sub, err := svc.SubscribeEvents(ref)
	require.NoError(t, err)
	defer sub.Close()
	_, err = svc.SendPrompt(fixture.Context(t), ref, runtime.Input{Content: []events.ContentBlock{events.Text("hello")}})
	require.NoError(t, err)

	chunkItems := map[string]bool{}
	chunks := map[string][]messageObservation{}
	full := map[string]messageObservation{}
	fullCount := map[string]int{}
	tools := map[string][]string{}
	gaps := map[string]int{}
	forwardingGaps := 0
	workObserved := false
	var lastPersistedID string
	for {
		e, err := nextSubscription(sub, fixture.Context(t))
		require.NoError(t, err)
		if e.Persistent() {
			lastPersistedID = e.EventID
		}
		switch p := e.Payload().(type) {
		case events.SessionError:
			require.False(t, e.Persistent())
			if p.Reason == "native_relationship_gap" {
				fixture.RequireClaudeForwardingGap(t, e)
				forwardingGaps++
			} else {
				gaps[p.Reason]++
				workObserved = true
			}

		case events.ThinkingChunk:
			workObserved = true
			require.NotEmpty(t, e.ItemID)
			require.False(t, chunkItems[e.ItemID])
			chunkItems[e.ItemID] = true
			chunks[p.MessageID] = append(chunks[p.MessageID], observedMessage(t, e, p.Content, p.MessageID))
		case events.MessageChunk:
			workObserved = true
			require.NotEmpty(t, e.ItemID)
			require.False(t, chunkItems[e.ItemID])
			chunkItems[e.ItemID] = true
			chunks[p.MessageID] = append(chunks[p.MessageID], observedMessage(t, e, p.Content, p.MessageID))
		case events.AgentThinking:
			workObserved = true
			require.Equal(t, fixture.ScopedItemID(r.Status.NativeID, p.MessageID), e.ItemID)
			full[p.MessageID] = observedMessage(t, e, p.Content, p.MessageID)
			fullCount[p.MessageID]++
		case events.AgentMessage:
			workObserved = true
			require.Equal(t, fixture.ScopedItemID(r.Status.NativeID, p.MessageID), e.ItemID)
			full[p.MessageID] = observedMessage(t, e, p.Content, p.MessageID)
			fullCount[p.MessageID]++
		case events.ToolCall:
			workObserved = true
			tools[p.ToolCallID] = append(tools[p.ToolCallID], e.EventID)
		case events.ToolResult:
			workObserved = true
			tools[p.ToolCallID] = append(tools[p.ToolCallID], e.EventID)
		case events.StateUpdate:
			if workObserved && p.State == events.Idle {
				goto observed
			}
		}
	}

observed:
	require.LessOrEqual(t, forwardingGaps, 1)
	require.Equal(t, map[string]int{
		"assistant_aborted":                   1,
		"assistant_block_content_invalid":     3,
		"assistant_block_coordinate_missing":  5,
		"assistant_block_type_conflict":       1,
		"assistant_response_identity_missing": 1,
		"stream_block_type_conflict":          1,
	}, gaps)
	require.Equal(t, []messageObservation{{
		content:  []events.ContentBlock{events.Text("think ")},
		message:  "msg-block:0",
		response: "msg-block",
		index:    0,
		parent:   nil,
	}}, chunks["msg-block:0"])
	require.Equal(t, []messageObservation{{
		content:  []events.ContentBlock{events.Text("hello ")},
		message:  "msg-block:3",
		response: "msg-block",
		index:    3,
		parent:   nil,
	}}, chunks["msg-block:3"])
	require.Equal(t, []messageObservation{{
		content:  []events.ContentBlock{events.Text("\n\n")},
		message:  "msg-block:6",
		response: "msg-block",
		index:    6,
		parent:   nil,
	}}, chunks["msg-block:6"])
	require.Equal(t, []messageObservation{
		{
			content:  []events.ContentBlock{events.Text("open ")},
			message:  "msg-block:8",
			response: "msg-block",
			index:    8,
			parent:   nil,
		},
		{
			content:  []events.ContentBlock{events.Text("still-open")},
			message:  "msg-block:8",
			response: "msg-block",
			index:    8,
			parent:   nil,
		},
	}, chunks["msg-block:8"])
	require.Equal(t, []messageObservation{{
		content:  []events.ContentBlock{events.Text("child thought preview")},
		message:  "parent-tool:msg-block:0",
		response: "msg-block",
		index:    0,
		parent:   "parent-tool",
	}}, chunks["parent-tool:msg-block:0"])

	require.Equal(t, map[string]messageObservation{
		"msg-block:0": {
			content:  []events.ContentBlock{events.Text("think complete")},
			message:  "msg-block:0",
			response: "msg-block",
			index:    0,
			parent:   nil,
		},
		"msg-block:3": {
			content:  []events.ContentBlock{events.Text("hello complete")},
			message:  "msg-block:3",
			response: "msg-block",
			index:    3,
			parent:   nil,
		},
		"msg-block:6": {
			content:  []events.ContentBlock{events.Text("\n\n")},
			message:  "msg-block:6",
			response: "msg-block",
			index:    6,
			parent:   nil,
		},
		"msg-block:12": {
			content: []events.ContentBlock{events.Text("visible after signature")},
			message: "msg-block:12", response: "msg-block", index: 12,
		},
		"msg-invalid:0": {
			content: []events.ContentBlock{events.Text("invalid envelope coordinate")},
			message: "msg-invalid:0", response: "msg-invalid", index: 0,
		},
		"parent-tool:msg-block:0": {
			content:  []events.ContentBlock{events.Text("child complete")},
			message:  "parent-tool:msg-block:0",
			response: "msg-block",
			index:    0,
			parent:   "parent-tool",
		},
	}, full)
	for item, count := range fullCount {
		require.Equal(t, 1, count, "duplicate full for %s", item)
	}
	for _, item := range []string{"msg-block:1", "msg-block:4", "msg-block:5", "msg-block:7", "msg-block:9", "msg-block:10", "msg-block:11"} {
		require.NotContains(t, full, item)
	}
	for _, item := range []string{"msg-block:2", "msg-block:5", "msg-block:7", "msg-block:9", "msg-block:10", "msg-block:11", "msg-invalid:0", "unstarted-parent:msg-block:0"} {
		require.NotContains(t, chunks, item)
	}
	require.NotContains(t, tools, "parent-tool")
	require.Len(t, tools["tool-shared"], 2)
	require.NotEqual(t, tools["tool-shared"][0], tools["tool-shared"][1])

	history := awaitServiceHistory(t, svc, ref, lastPersistedID)
	persisted := map[string]events.MessagePayload{}
	persistedCount := map[string]int{}
	persistedTools := map[string]int{}
	var prompts int
	for _, e := range history.Events {
		switch p := e.Payload().(type) {
		case events.AgentThinking:
			require.Equal(t, fixture.ScopedItemID(r.Status.NativeID, p.MessageID), e.ItemID)
			persisted[p.MessageID] = events.MessagePayload(p)
			persistedCount[p.MessageID]++
		case events.AgentMessage:
			require.Equal(t, fixture.ScopedItemID(r.Status.NativeID, p.MessageID), e.ItemID)
			persisted[p.MessageID] = events.MessagePayload(p)
			persistedCount[p.MessageID]++
		case events.ToolCall:
			persistedTools[p.ToolCallID]++
		case events.ToolResult:
			persistedTools[p.ToolCallID]++
		case agent.DialogueUser:
			prompts++
			require.Equal(t, []events.ContentBlock{events.Text("hello")}, p.Content)
		default:
			t.Fatalf("unexpected persisted event %s for item %q", e.Type(), e.ItemID)
		}
	}
	require.Equal(t, 1, prompts)
	require.Len(t, persisted, len(full))
	for item, observation := range full {
		require.Equal(t, 1, persistedCount[item], "duplicate persisted full for %s", item)
		require.Equal(t, observation.content, persisted[item].Content)
		require.Equal(t, item, persisted[item].MessageID)
	}
	require.Equal(t, 2, persistedTools["tool-shared"])
	for _, forbidden := range []string{"aborted answer", "ambiguous", "guess one", "guess two", "invalid coordinate", "invalid null coordinate", "missing child response", "conflicting preview", "conflicting complete"} {
		for _, payload := range persisted {
			for _, block := range payload.Content {
				if block.Text != nil {
					require.NotEqual(t, forbidden, block.Text.Text)
				}
			}
		}
	}
	require.NoError(t, svc.Shutdown(fixture.Context(t)))
	t.Log("PASS block item identity, lane separation, closure suppression, empty filtering, ambiguous fail-close and tool identity through subscriptions and history")
}
