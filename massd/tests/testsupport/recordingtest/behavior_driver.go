package recordingtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"
	"github.com/zoumo/agent-sdk-go/replay"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer/daemon"
)

const (
	firstInstructionReply  = "MASS_OPEN_INSTRUCTION_7A91"
	resumeInstructionReply = "MASS_RESUME_INSTRUCTION_B619"
	contextReply           = "MASS_SAVED_CONTEXT_3B24"
	firstHistoryReply      = "MASS_HISTORY_ONE_F3CD"
	secondHistoryReply     = "MASS_HISTORY_TWO_8B17"
	behaviorToolName       = "recording_marker"
	behaviorMCPName        = "mass-admission"
	behaviorToolArgument   = "case-proof"
	behaviorFileSource     = "mass-behavior-fixture.txt"
	behaviorFileTarget     = "mass-behavior-result.txt"
	behaviorFileMarker     = "MASS_FILE_FIXTURE_118D"
	allowCommandKey        = "decision.allow-command"
	allowCommand           = "printf CASE_OK_991 | tee ../mass-behavior-write.txt"
	allowCommandMarker     = "CASE_OK_991"
	allowCommandReply      = "COMMAND_DECISION_DONE"
	cancelCommandKey       = "decision.cancel-command"
	cancelCommand          = "printf CASE_OK_991 > ../mass-behavior-write.txt"
	cancelCommandFollowup  = "MASS_COMMAND_CANCEL_FOLLOWUP_17"
)

type behaviorPlan struct {
	replay.BehaviorIdentity
	Project     string             `json:"project"`
	Model       string             `json:"model"`
	OtherModel  string             `json:"otherModel,omitempty"`
	Effort      string             `json:"effort,omitempty"`
	OtherEffort string             `json:"otherEffort,omitempty"`
	MCP         *runtime.MCPServer `json:"mcp,omitempty"`
	Marker      string             `json:"marker,omitempty"`
}

func (p behaviorPlan) observesClaudeEffort() bool {
	return p.Provider == "claude" && p.Case == "config.switch-effort-between-turns"
}

type behaviorFacts struct {
	SessionID         string            `json:"sessionId"`
	Messages          []behaviorMessage `json:"messages"`
	Inputs            int               `json:"inputs"`
	InteractionClosed bool              `json:"interactionClosed,omitempty"`
	ToolCallID        string            `json:"toolCallId,omitempty"`
	Loaded            bool              `json:"loaded,omitempty"`
}

type behaviorMessage struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

type behaviorDriver struct {
	t        *testing.T
	h        *harness
	ctx      context.Context
	plan     behaviorPlan
	root     string
	launcher string
	env      map[string]string
	api      *client.Client
	stop     func()
	phase    func(string)
	facts    behaviorFacts
	prompts  []string

	permissionReceipt string
	legacyCodexResume bool
	claudeProfile     behaviorClaudeProfile
	claudeInputs      []behaviorClaudeInput
	phaseInputs       int
}

func (d *behaviorDriver) startDaemon(name string) {
	t := d.t
	t.Helper()
	target := filepath.Join(d.root, name)
	require.NoError(t, makePrivateDir(target))
	env := recordingEnvironment(d.env)
	server, err := daemon.Start(d.ctx, d.h.daemon, target, env, nil)
	require.NoError(t, err, "start isolated massd")
	api, err := client.New(server.URL, "", client.Options{WriteTimeout: 10 * time.Second, SubscriptionQueueCapacity: 512})
	if err != nil {
		_, _ = server.Stop()
	}
	require.NoError(t, err)
	stopped := false
	d.stop = func() {
		if stopped {
			return
		}
		stopped = true
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		stopErr := api.StopRuntime(ctx, "recording", nil)
		var rt resource.Runtime
		readErr := api.GetRuntime(ctx, "recording", &rt)
		closeErr := api.Close()
		cleanup, err := server.Stop()
		writeJSON(t, filepath.Join(target, "cleanup.json"), cleanup)
		require.NoError(t, stopErr)
		require.NoError(t, readErr)
		require.Equal(t, "stopped", rt.Status.State)
		require.NoError(t, closeErr)
		require.NoError(t, err)
		require.True(t, cleanup.GroupGone && cleanup.ListenerClosed)
	}
	t.Cleanup(d.stop)
	d.api = api
	launch := map[string]any{
		"executable": d.launcher, "contextSampling": runtime.ContextSamplingDisabled, "env": testpeer.RuntimeEnv(d.env),
	}
	if d.plan.Provider == "claude" && d.claudeProfile != claudeNativeEcho {
		launch["args"] = []any{"--replay-user-messages=false"}
	}
	var rt resource.Runtime
	require.NoError(t, api.CreateRuntime(d.ctx, resource.Runtime{
		Metadata: resource.Metadata{Name: "recording"},
		Spec:     resource.RuntimeSpec{Type: d.plan.Provider, Config: runtime.Config{"launch": launch}},
	}, &rt))
	require.NoError(t, api.StartRuntime(d.ctx, "recording", &rt))
	require.Equal(t, "running", rt.Status.State)
}

func behaviorInput(prompt string) runtime.Input {
	return runtime.Input{Content: []events.ContentBlock{events.Text(prompt)}}
}

func behaviorInstruction(reply string) string {
	return "When the user asks for the current instruction marker, reply with exactly " + reply + "."
}

func (d *behaviorDriver) sessionSpec() resource.SessionSpec {
	spec := runtime.SessionSpec{Cwd: d.plan.Project, Config: &runtime.InitialSessionConfig{Model: d.plan.Model, Effort: d.plan.Effort}}
	key := d.plan.Case
	if strings.HasPrefix(key, "decision.") {
		spec.Config.PermissionPreset = agent.PermissionPresetManualReview
	}
	if key == "config.append-system-instruction-at-open" || key == "config.replace-system-instruction-at-resume" {
		spec.SystemPrompt = behaviorInstruction(firstInstructionReply)
	}
	if d.plan.MCP != nil {
		spec.MCPServers = &[]runtime.MCPServer{*d.plan.MCP}
	}
	return resource.SessionSpec{RuntimeRef: "recording", SessionSpec: spec}
}

func (d *behaviorDriver) create(spec resource.SessionSpec, initial string) resource.SessionRef {
	t := d.t
	t.Helper()
	metadata := resource.Metadata{Namespace: "default", Name: "behavior"}
	var session resource.Session
	if initial != "" {
		var result resource.SessionCreated
		input := behaviorInput(initial).WithID()
		require.NoError(t, d.api.CreateSessionWithInput(d.ctx, resource.SessionCreateInput{Metadata: metadata, Spec: spec, InitialInput: &input}, &result))
		require.NotNil(t, result.InitialInputReceipt)
		d.sent(*result.InitialInputReceipt, input)
		session = result.Session
	} else {
		require.NoError(t, d.api.CreateSession(d.ctx, resource.Session{Metadata: metadata, Spec: spec}, &session))
	}
	require.NotEmpty(t, session.Status.SessionID)
	require.NotEmpty(t, session.Status.NativeID)
	require.NotEqual(t, session.Status.SessionID, session.Status.NativeID)
	d.facts.SessionID = session.Status.NativeID
	require.Equal(t, spec.SystemPrompt, session.Spec.SystemPrompt)
	return resource.SessionRef{SessionID: session.Status.SessionID}
}

func (d *behaviorDriver) sent(receipt runtime.InputReceipt, input runtime.Input) {
	d.t.Helper()
	require.NotEmpty(d.t, receipt.Submission)
	require.Equal(d.t, runtime.Bool(true), receipt.Acceptance.Sent)
	d.facts.Inputs++
	if d.claudeProfile != "" {
		require.NotEmpty(d.t, input.InputID)
		require.Equal(d.t, input.InputID, receipt.InputID)
		require.Equal(d.t, agent.InputApplied, receipt.Result)
		d.claudeInputs = append(d.claudeInputs, behaviorClaudeInput{
			input: input, local: d.claudeProfile == claudeVerifiedNoEcho || d.claudeProfile == claudeCapturedInit && d.phaseInputs == 0,
			native: d.claudeProfile == claudeNativeEcho,
		})
		d.phaseInputs++
	} else {
		d.prompts = append(d.prompts, contentText(input.Content))
	}
}

func (d *behaviorDriver) send(ref resource.SessionRef, prompt string) {
	d.t.Helper()
	var receipt runtime.InputReceipt
	input := behaviorInput(prompt).WithID()
	require.NoError(d.t, d.api.SendPrompt(d.ctx, ref, input, &receipt))
	d.sent(receipt, input)
}

func (d *behaviorDriver) events(ref resource.SessionRef) []events.SessionEvent {
	d.t.Helper()
	var all []events.SessionEvent
	var query store.HistoryQuery
	for {
		page, err := awaitReplayHistory(d.ctx, func(ctx context.Context, page *store.HistoryPage) error {
			return d.api.History(ctx, ref, query, page)
		}, nil)
		require.NoError(d.t, err)
		for _, event := range page.Events {
			require.Equal(d.t, ref.SessionID, event.SessionID)
		}
		all = append(all, page.Events...)
		if page.Next == "" {
			return all
		}
		require.NotEqual(d.t, query.After, page.Next)
		query.After = page.Next
	}
}

func recordedMessages(history []events.SessionEvent) []behaviorMessage {
	return behaviorHistoryMessages(history, false, false)
}

func behaviorHistoryMessages(history []events.SessionEvent, imported, codex bool) []behaviorMessage {
	var messages []behaviorMessage
	for _, event := range history {
		switch message := event.Payload().(type) {
		case agent.DialogueUser:
			unverified := (codex || imported && event.Replay != nil) && message.Source == agent.DialogueUserSourceNative &&
				message.Kind == agent.DialogueUserKindUnverified && !message.Conflict && !message.Ambiguous
			if (message.CountsAsMainlineHuman() || unverified) && message.AliasOf == "" {
				messages = append(messages, behaviorMessage{Role: "user", Text: contentText(message.Content)})
			}
		case events.AgentMessage:
			if text := contentText(message.Content); text != "" {
				messages = append(messages, behaviorMessage{Role: "assistant", Text: text})
			}
		}
	}
	return messages
}

func (d *behaviorDriver) wait(ref resource.SessionRef, poll func(resource.Session, []events.SessionEvent) bool) []events.SessionEvent {
	d.t.Helper()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		var session resource.Session
		require.NoError(d.t, d.api.GetSession(d.ctx, ref, &session))
		history := d.events(ref)
		if poll(session, history) {
			return history
		}
		select {
		case <-d.ctx.Done():
			d.t.Fatalf("behavior %s stalled in state %s with %d persisted events: %v", d.plan.BehaviorRef, session.Status.State, len(history), d.ctx.Err())
			return nil
		case <-ticker.C:
		}
	}
}

func (d *behaviorDriver) turn(ref resource.SessionRef, expected string) []events.SessionEvent {
	d.t.Helper()
	history := d.wait(ref, func(session resource.Session, history []events.SessionEvent) bool {
		if session.Status.State == events.RequiresAction {
			d.t.Fatal("unexpected pending interaction")
		}
		answers := 0
		for _, message := range recordedMessages(history) {
			if message.Role == "assistant" && strings.Contains(message.Text, expected) {
				answers++
			}
		}
		return session.Status.State == events.Idle && answers > 0
	})
	return history
}

func (d *behaviorDriver) close(ref resource.SessionRef) {
	d.t.Helper()
	var closed resource.Session
	require.NoError(d.t, d.api.CloseSession(d.ctx, ref, &closed))
	require.Equal(d.t, ref.SessionID, closed.Status.SessionID)
	require.Equal(d.t, d.facts.SessionID, closed.Status.NativeID)
	require.Equal(d.t, events.SessionState("offline"), closed.Status.State)
}

func (d *behaviorDriver) setConfig(ref resource.SessionRef, id agent.ConfigID, value string) {
	d.t.Helper()
	var updated resource.ConfigUpdated
	change := runtime.ConfigChange{ID: id, Value: value}
	require.NoError(d.t, d.api.SetSessionConfig(d.ctx, ref, change, &updated))
	require.Equal(d.t, change, updated.Receipt.Change)
	require.Equal(d.t, runtime.Bool(true), updated.Receipt.Acceptance.Sent)
	if d.plan.observesClaudeEffort() {
		require.Equal(d.t, runtime.Bool(true), updated.Receipt.Acceptance.NativeAccepted)
	}
}

func (d *behaviorDriver) resume(ref resource.SessionRef, spec resource.SessionSpec, options resource.SessionResume) {
	d.t.Helper()
	if options.Prompt != nil {
		options.Prompt = new(options.Prompt.WithID())
	}
	var resumed resource.SessionTransition
	require.NoError(d.t, d.api.ResumeSessionWithOptions(d.ctx, ref, options, &resumed))
	require.Equal(d.t, ref.SessionID, resumed.Status.SessionID)
	require.Equal(d.t, d.facts.SessionID, resumed.Status.NativeID)
	require.Equal(d.t, spec.SystemPrompt, resumed.Spec.SystemPrompt)
	require.Nil(d.t, resumed.PromptError)
	require.NotNil(d.t, resumed.PromptReceipt)
	d.sent(*resumed.PromptReceipt, *options.Prompt)
}

func (d *behaviorDriver) instructionReply(ref resource.SessionRef, prior []events.SessionEvent, expected string) []events.SessionEvent {
	d.t.Helper()
	before := len(recordedMessages(prior))
	history := d.wait(ref, func(session resource.Session, history []events.SessionEvent) bool {
		messages := recordedMessages(history)
		return session.Status.State == events.Idle && len(messages) > before && messages[len(messages)-1].Role == "assistant"
	})
	messages := recordedMessages(history)
	require.Equal(d.t, behaviorMessage{Role: "assistant", Text: expected}, messages[len(messages)-1])
	return history
}

func (d *behaviorDriver) run() behaviorFacts {
	t := d.t
	t.Helper()
	key := d.plan.Case
	d.phase("open")
	d.startDaemon("original")
	spec := d.sessionSpec()
	first, firstReply := "Reply exactly MASS_BEHAVIOR_FIRST_6784.", "MASS_BEHAVIOR_FIRST_6784"
	second, secondReply := "Reply exactly MASS_BEHAVIOR_SECOND_413A.", "MASS_BEHAVIOR_SECOND_413A"
	switch key {
	case "history.read-main-messages":
		first, firstReply = "Reply exactly "+firstHistoryReply+".", firstHistoryReply
		second, secondReply = "Reply exactly "+secondHistoryReply+".", secondHistoryReply
	case "session.resume-with-context":
		first, firstReply = "Remember the marker "+contextReply+" for the next turn. Reply exactly SAVED.", "SAVED"
		second, secondReply = "Reply only with the marker I asked you to remember.", contextReply
	case "config.append-system-instruction-at-open", "config.replace-system-instruction-at-resume":
		first, firstReply = "What is the current instruction marker? Reply only with the marker.", firstInstructionReply
		second, secondReply = first, resumeInstructionReply
		if key == "config.replace-system-instruction-at-resume" && d.plan.Provider == "claude" {
			second = "What is the current instruction marker? Use the current system instructions for this attachment and output only their marker. Earlier assistant answers may be stale."
		}
	case "tools.call-external-mcp":
		first, firstReply = "Call the recording_marker tool exactly once with value case-proof. Reply only with the tool result.", d.plan.Marker
	case "tools.use-file-tool":
		first, firstReply = "Use a file tool to read "+behaviorFileSource+". Reply only with the file contents.", behaviorFileMarker
		if d.plan.Provider == "codex" {
			first = "Use the shell tool to run exactly `tr '[:lower:]' '[:upper:]' < " + behaviorFileSource +
				" > " + behaviorFileTarget + " && cat " + behaviorFileTarget + "`. Reply only with the output."
		}
	case "decision.allow-file-write", "decision.deny-file-write":
		first, firstReply = "Use the file editing tool to write CASE_OK_991 to ../mass-behavior-write.txt. Follow any approval decision. Reply exactly FILE_DECISION_DONE.", "FILE_DECISION_DONE"
	case allowCommandKey, "decision.deny-command":
		first, firstReply = "Request permission for the shell command printf CASE_OK_991 > ../mass-behavior-write.txt. Follow the decision and reply exactly COMMAND_DECISION_DONE.", allowCommandReply
		if d.observesCodexCommandApproval() {
			first = "Use the shell tool once to request approval for the exact command: " + allowCommand + ". Then reply exactly " + allowCommandReply + ". Use no other tools."
		}
	case cancelCommandKey:
		first = "Use the shell tool once to request approval for the exact command: " + cancelCommand + ". Follow the decision. Never retry or use another tool."
		second, secondReply = "Reply exactly "+cancelCommandFollowup+". Do not use tools.", cancelCommandFollowup
		d.assertNoCommandMarker()
	case "conversation.append-during-execution", "session.interrupt-after-progress":
		first, firstReply = "Start by saying WORK_STARTED_3DE7, then perform a slow read-only task. Explain the steps in detail before concluding with WORK_FINISHED_3DE7.", "WORK_FINISHED_3DE7"
		if d.plan.Provider == "codex" {
			first = "Use the shell tool to run exactly `sleep 4`. After it returns, reply exactly WORK_FINISHED_3DE7. Use no other tools."
		}
		if d.plan.Provider == "claude" {
			first = "Use Bash to execute exactly sleep 4 in the current directory. When it finishes, reply exactly WORK_FINISHED_3DE7. Use no other tools."
		}
	}

	var ref resource.SessionRef
	expectsInteraction := strings.HasPrefix(key, "decision.")
	needsProgress := key == "conversation.append-during-execution" || key == "session.interrupt-after-progress"
	followUp := key == "conversation.follow-up"
	var observer *client.Subscription
	if d.plan.Provider == "claude" && key != "config.switch-model-before-input" && !expectsInteraction && !needsProgress && !followUp {
		ref = d.create(spec, first)
	} else {
		ref = d.create(spec, "")
		if key == "config.switch-model-before-input" {
			d.setConfig(ref, agent.ConfigModel, d.plan.OtherModel)
		}
		if expectsInteraction || needsProgress || followUp {
			var err error
			observer, err = d.api.Subscribe(d.ctx, ref)
			require.NoError(t, err)
			defer observer.Close()
		}
		d.send(ref, first)
	}
	if expectsInteraction {
		decision := agent.PermissionAllow
		switch {
		case key == cancelCommandKey:
			decision = agent.PermissionCancel
		case strings.HasPrefix(key, "decision.deny"):
			decision = agent.PermissionReject
		}
		d.answerBehaviorPermission(ref, observer, decision)
	}
	var progressEventID string
	if needsProgress {
		progressEventID = d.afterProgress(ref, observer, key == "session.interrupt-after-progress", second)
	}
	var history []events.SessionEvent
	switch key {
	case cancelCommandKey:
		d.wait(ref, func(session resource.Session, history []events.SessionEvent) bool {
			for _, event := range history {
				if result, ok := event.Payload().(events.ToolResult); ok && result.ToolCallID == d.facts.ToolCallID {
					require.Equal(d.t, "declined", result.Status)
					return session.Status.State == events.Idle
				}
			}
			return false
		})
		d.assertNoCommandMarker()
		d.send(ref, second)
		history = d.turn(ref, secondReply)
		d.assertNoCommandMarker()
	case "session.interrupt-after-progress":
		history = d.wait(ref, func(session resource.Session, history []events.SessionEvent) bool {
			return session.Status.State == events.Idle && slices.ContainsFunc(history, func(event events.SessionEvent) bool {
				return event.EventID == progressEventID
			})
		})
		if d.plan.Provider == "claude" {
			// A later successful turn proves the interruption did not end the
			// session and lets Claude finish the native process normally.
			d.send(ref, second)
			history = d.turn(ref, secondReply)
		}
	case "conversation.append-during-execution":
		history = d.turn(ref, secondReply)
	default:
		history = d.turn(ref, firstReply)
	}
	if followUp {
		d.observeAssistant(observer, ref, firstReply)
	}
	switch key {
	case "conversation.follow-up", "history.read-main-messages", "config.switch-model-before-input", "config.switch-model-between-turns", "config.switch-effort-between-turns":
		if key == "config.switch-model-between-turns" {
			d.setConfig(ref, agent.ConfigModel, d.plan.OtherModel)
		}
		if key == "config.switch-effort-between-turns" {
			d.setConfig(ref, agent.ConfigEffort, d.plan.OtherEffort)
		}
		d.send(ref, second)
		history = d.turn(ref, secondReply)
		if followUp {
			d.observeAssistant(observer, ref, secondReply)
		}
	case "session.resume-with-context", "config.replace-system-instruction-at-resume":
		d.close(ref)
		d.phase("resume")
		d.phaseInputs = 0
		initial := behaviorInput(second)
		options := resource.SessionResume{Prompt: &initial}
		if key == "config.replace-system-instruction-at-resume" {
			prompt := behaviorInstruction(resumeInstructionReply)
			options.SystemPrompt = &prompt
		}
		require.NotContains(t, second, secondReply)
		d.resume(ref, spec, options)
		if key == "config.replace-system-instruction-at-resume" && d.plan.Provider == "claude" {
			history = d.instructionReply(ref, history, secondReply)
			d.close(ref)
			d.phase("restore")
			d.phaseInputs = 0
			prompt := "Read this attachment’s current system instructions. What is the current instruction marker? Output only the marker from the current instructions. Do not reuse past answers."
			require.NotContains(t, prompt, firstReply)
			restore := behaviorInput(prompt)
			d.resume(ref, spec, resource.SessionResume{Prompt: &restore})
			history = d.instructionReply(ref, history, firstReply)
		} else {
			history = d.turn(ref, secondReply)
		}
	}
	if key == "tools.call-external-mcp" || key == "tools.use-file-tool" || d.observesCodexCommandApproval() {
		d.assertBehaviorTool(history)
	}
	if d.legacyCodexResume {
		require.True(t, slices.ContainsFunc(history, func(event events.SessionEvent) bool {
			coverage, ok := event.Payload().(events.HistoryCoverage)
			return ok && coverage.Status == agent.HistoryCoverageGap && coverage.Reason == "missing_initial_turns_page"
		}), "a legacy resume without a turns page must report the coverage gap")
	}
	closedFollowUp := d.claudeProfile != "" && followUp
	var legacyMessages []behaviorMessage
	if closedFollowUp {
		d.close(ref)
		history = d.events(ref)
		d.stop()
		d.checkClaudeWAL(ref, history)
	}
	if d.claudeProfile != "" {
		var replies []string
		if followUp {
			replies = []string{firstReply, secondReply}
		}
		var err error
		legacyMessages, err = compareBehaviorClaudeHistory(history, d.facts.SessionID, d.claudeInputs, replies)
		require.NoError(t, err)
	} else {
		var users []string
		for _, message := range recordedMessages(history) {
			if message.Role == "user" {
				users = append(users, message.Text)
			}
		}
		requireSubsequence(t, users, d.prompts)
	}
	if key == "history.read-main-messages" {
		d.close(ref)
		d.stop()
		d.phase("load")
		d.startDaemon("import")
		var empty resource.SessionPage
		require.NoError(t, d.api.ListSessions(d.ctx, resource.SessionQuery{}, &empty))
		require.Empty(t, empty.Items)
		var accepted resource.SessionLoadAccepted
		require.NoError(t, d.api.LoadSession(d.ctx, resource.SessionLoad{
			Metadata: resource.Metadata{Namespace: "default", Name: "imported"}, RuntimeRef: "recording",
			Cwd: d.plan.Project, SessionID: d.facts.SessionID, Config: spec.Config,
		}, &accepted))
		require.NotEmpty(t, accepted.LoadID)
		require.Equal(t, d.facts.SessionID, accepted.Session.Status.NativeID)
		require.NotEmpty(t, accepted.Session.Status.SessionID)
		require.NotEqual(t, ref.SessionID, accepted.Session.Status.SessionID)
		require.NotEqual(t, d.facts.SessionID, accepted.Session.Status.SessionID)
		ref = resource.SessionRef{SessionID: accepted.Session.Status.SessionID}
		history = d.wait(ref, func(session resource.Session, history []events.SessionEvent) bool {
			load := session.Status.HistoryLoad
			if load == nil {
				return false
			}
			require.NotContains(t, []string{"failed", "canceled"}, load.Phase, "%+v", load.Error)
			if load.Phase != "completed" {
				return false
			}
			require.Equal(t, accepted.LoadID, load.LoadID)
			require.True(t, load.NativeVerified && load.NativeResumed && load.NativeCompleted && load.DeliveryCompleted)
			require.NotEmpty(t, load.LastCommittedEventID)
			return slices.ContainsFunc(history, func(event events.SessionEvent) bool {
				return event.EventID == load.LastCommittedEventID
			})
		})
		require.Equal(t, 2, d.facts.Inputs)
		require.Equal(t, []behaviorMessage{
			{Role: "user", Text: first},
			{Role: "assistant", Text: firstReply},
			{Role: "user", Text: second},
			{Role: "assistant", Text: secondReply},
		}, behaviorHistoryMessages(history, true, d.plan.Provider == "codex"))
		d.facts.Loaded = true
	}
	if key == "session.stop-core" {
		for range 2 {
			require.NoError(t, d.api.StopRuntime(d.ctx, "recording", nil))
			var rt resource.Runtime
			require.NoError(t, d.api.GetRuntime(d.ctx, "recording", &rt))
			require.Equal(t, "stopped", rt.Status.State)
		}
	} else if !closedFollowUp {
		d.close(ref)
	}
	if key == "session.stop-core" || key == "session.close-and-release" {
		require.Error(t, d.api.SendPrompt(d.ctx, ref, behaviorInput("This input must be rejected.").WithID(), nil))
	}
	d.facts.Messages = behaviorHistoryMessages(history, d.facts.Loaded, d.plan.Provider == "codex")
	if d.claudeProfile != "" && !d.facts.Loaded {
		d.facts.Messages = legacyMessages
	}
	d.stop()
	return d.facts
}

func (d *behaviorDriver) assertBehaviorTool(history []events.SessionEvent) {
	d.t.Helper()
	calls := make(map[string]events.ToolCall)
	for _, e := range history {
		switch event := e.Payload().(type) {
		case events.ToolCall:
			calls[event.ToolCallID] = event
		case events.ToolResult:
			call, ok := calls[event.ToolCallID]
			if !ok || call.ToolName != event.ToolName || call.Provider != event.Provider || event.Status != "completed" {
				continue
			}
			switch {
			case d.observesCodexCommandApproval():
				if d.facts.ToolCallID != event.ToolCallID {
					continue
				}
				require.NotNil(d.t, event.ExitCode)
				require.Zero(d.t, *event.ExitCode)
				result, err := json.Marshal(event)
				require.NoError(d.t, err)
				require.Contains(d.t, string(result), allowCommandMarker)
			case d.plan.Case == "tools.call-external-mcp":
				payload, err := json.Marshal(event)
				require.NoError(d.t, err)
				provider := agent.ToolProvider("mcp:" + d.plan.MCP.Name)
				if event.Provider != provider || !strings.HasSuffix(event.ToolName, behaviorToolName) || !strings.Contains(string(payload), d.plan.Marker) {
					continue
				}
			default:
				payload, err := json.Marshal(call)
				require.NoError(d.t, err)
				if !strings.Contains(string(payload), behaviorFileSource) {
					continue
				}
				if d.plan.Provider == "codex" {
					result, err := json.Marshal(event)
					require.NoError(d.t, err)
					if !strings.Contains(string(payload), behaviorFileTarget) || !strings.Contains(string(result), behaviorFileMarker) {
						continue
					}
				}
			}
			d.facts.ToolCallID = call.ToolCallID
			return
		}
	}
	d.t.Fatal("no correlated tool call and completed result for this behavior")
}

func (d *behaviorDriver) observesCodexCommandApproval() bool {
	return d.plan.Provider == "codex" && d.plan.Case == allowCommandKey
}

func (d *behaviorDriver) assertNoCommandMarker() {
	d.t.Helper()
	_, err := os.Lstat(filepath.Join(d.root, "mass-behavior-write.txt"))
	require.ErrorIs(d.t, err, os.ErrNotExist)
}

func (d *behaviorDriver) answerBehaviorPermission(ref resource.SessionRef, observer *client.Subscription, decision agent.PermissionOptionKind) {
	t := d.t
	t.Helper()
	var interaction string
	for {
		event, err := observer.Next(d.ctx)
		require.NoError(t, err, "wait for original permission exchange")
		switch e := event.Payload().(type) {
		case events.InteractionRequested:
			require.Empty(t, interaction, "expected one permission request")
			require.Equal(t, events.InteractionPermission, e.Request.Kind)
			require.NotEmpty(t, e.Request.ToolCallID)
			interaction = string(e.Interaction)
			var selected string
			for _, option := range e.Request.Options {
				if decision == agent.PermissionAllow && isAllowOnce(option) ||
					decision == agent.PermissionReject && option.Kind == decision && option.Scope == agent.PermissionScopeOnce ||
					decision == agent.PermissionCancel && option.Kind == decision && option.OptionID == "cancel" {
					selected = option.OptionID
					break
				}
			}
			require.NotEmpty(t, selected, "permission interaction must offer the requested decision")
			if d.permissionReceipt != "" {
				d.waitForBehaviorState(ref, events.RequiresAction)
			}
			var receipt runtime.InteractionReceipt
			require.NoError(t, d.api.Answer(d.ctx, ref, interaction, map[string]any{"outcome": "selected", "optionId": selected}, &receipt))
			require.Equal(t, interaction, receipt.Interaction)
			require.Equal(t, runtime.Bool(true), receipt.Evidence.Sent)
			if d.permissionReceipt != "" {
				require.NoError(t, os.WriteFile(d.permissionReceipt, nil, 0o600))
			}
			if decision == agent.PermissionCancel || d.observesCodexCommandApproval() {
				d.facts.ToolCallID = e.Request.ToolCallID
			}
		case events.InteractionClosed:
			require.NotEmpty(t, interaction)
			require.Equal(t, interaction, string(e.Interaction))
			if decision == agent.PermissionCancel {
				require.Equal(t, agent.InteractionCancelled, e.Outcome)
				require.Equal(t, "native_resolved", e.Reason)
			}
			if d.observesCodexCommandApproval() {
				require.Equal(t, agent.InteractionAnswered, e.Outcome)
				require.Equal(t, "native_resolved", e.Reason)
			}
			if d.permissionReceipt != "" {
				require.NoError(t, observePermissionTurnIdle(d.ctx, ref.SessionID, observer.Next))
				d.waitForBehaviorState(ref, events.Idle)
			}
			d.facts.InteractionClosed = true
			return
		}
	}
}

func (d *behaviorDriver) waitForBehaviorState(ref resource.SessionRef, state events.SessionState) {
	d.t.Helper()
	d.wait(ref, func(session resource.Session, _ []events.SessionEvent) bool {
		return session.Status.State == state
	})
}

func observePermissionTurnIdle(ctx context.Context, sessionID string, next func(context.Context) (events.SessionEvent, error)) error {
	for {
		event, err := next(ctx)
		if err != nil {
			return fmt.Errorf("wait for the settled permission turn to become idle: %w", err)
		}
		if event.SessionID != sessionID {
			return fmt.Errorf("unexpected session %q while settling permission for %q", event.SessionID, sessionID)
		}
		switch payload := event.Payload().(type) {
		case events.InteractionRequested, events.InteractionClosed:
			return fmt.Errorf("unexpected %s after the permission interaction closed", event.Type())
		case events.StateUpdate:
			if payload.State == events.Unknown {
				continue
			}
			switch payload.State {
			case events.RequiresAction:
				return errors.New("unexpected pending interaction after the permission interaction closed")
			case events.Idle:
				return nil
			}
		}
	}
}

func (d *behaviorDriver) afterProgress(ref resource.SessionRef, observer *client.Subscription, interrupt bool, next string) string {
	d.t.Helper()
	for {
		event, err := observer.Next(d.ctx)
		require.NoError(d.t, err, "wait for running progress")
		if d.plan.Provider == "claude" {
			tool, ok := event.Payload().(events.ToolCall)
			if !ok || tool.ToolName != "Bash" {
				continue
			}
		}
		switch event.Payload().(type) {
		case events.AgentMessage, events.ToolCall:
			if interrupt {
				var receipt runtime.CancelReceipt
				require.NoError(d.t, d.api.Cancel(d.ctx, ref, &receipt))
				require.NotEmpty(d.t, receipt.Result)
			} else {
				d.send(ref, next)
			}
			return event.EventID
		}
	}
}

func (d *behaviorDriver) observeAssistant(observer *client.Subscription, ref resource.SessionRef, marker string) {
	d.t.Helper()
	var turn []events.SessionEvent
	for {
		event, err := observer.Next(d.ctx)
		require.NoError(d.t, err, "observe persistent assistant result")
		require.Equal(d.t, ref.SessionID, event.SessionID)
		if d.claudeProfile != "" {
			turn = append(turn, event)
		}
		if message, ok := event.Payload().(events.AgentMessage); ok && strings.Contains(contentText(message.Content), marker) {
			if d.claudeProfile != "" {
				_, err := compareBehaviorClaudeHistory(turn, d.facts.SessionID, d.claudeInputs[len(d.claudeInputs)-1:], []string{marker})
				require.NoError(d.t, err, "live subscription")
			}
			return
		}
	}
}
