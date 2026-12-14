package massdsmoke

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	goruntime "runtime"
	"strings"
	"time"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/internal/testpeer/daemon"
	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

const (
	passed        = "passed"
	failed        = "failed"
	notExecuted   = "not_executed"
	configuration = "configuration_error"
	marker        = "MASS_SMOKE_OK"
	prompt        = "Reply with exactly MASS_SMOKE_OK. Do not use any tools."
	runtimeName   = "candidate-smoke"
)

// Options select a candidate, native CLI, and model for one bounded turn.
type Options struct {
	Candidate string
	Provider  string
	CLI       string
	Model     string
	Timeout   time.Duration
}

type Stage struct {
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// Report records the outcomes and cleanup for a candidate smoke run.
type Report struct {
	Status           string                `json:"status"`
	Mode             string                `json:"mode"`
	Provider         string                `json:"provider"`
	Candidate        string                `json:"candidate"`
	CandidateSHA256  string                `json:"candidateSHA256,omitempty"`
	CLI              string                `json:"cli"`
	CLIVersion       string                `json:"cliVersion,omitempty"`
	RequestedModel   string                `json:"requestedModel,omitempty"`
	ObservedModel    string                `json:"observedModel,omitempty"`
	Platform         string                `json:"platform"`
	Timeout          string                `json:"timeout"`
	Authentication   string                `json:"authentication,omitempty"`
	Blockers         []string              `json:"blockers,omitempty"`
	Stages           map[string]Stage      `json:"stages"`
	Input            *runtime.InputReceipt `json:"input,omitempty"`
	AssistantEventID string                `json:"assistantEventId,omitempty"`
	DaemonCleanup    *daemon.Cleanup       `json:"daemonCleanup,omitempty"`
	RuntimeStopped   bool                  `json:"runtimeStopped"`
	NativeProcesses  int                   `json:"nativeProcesses"`
	NativeGroupsGone bool                  `json:"nativeGroupsGone"`
	WorkspaceRemoved bool                  `json:"workspaceRemoved"`
}

// Run checks a candidate with the selected CLI. Controlled mode uses a test peer.
func Run(parent context.Context, opts Options, controlled bool) (result Report) {
	result = Report{
		Status: configuration, Mode: "real", Provider: opts.Provider, Candidate: opts.Candidate,
		CLI: opts.CLI, RequestedModel: strings.TrimSpace(opts.Model),
		Platform: goruntime.GOOS + "/" + goruntime.GOARCH, Timeout: opts.Timeout.String(),
		Stages: make(map[string]Stage),
	}
	if controlled {
		result.Mode = "controlled"
	}
	for _, name := range []string{"preflight", "daemon", "session", "admission", "completion", "history", "cleanup"} {
		result.Stages[name] = Stage{Status: notExecuted}
	}
	if (opts.Provider != "codex" && opts.Provider != "claude") || opts.Timeout <= 0 {
		result.set("preflight", configuration, "select codex or claude and a positive timeout")
		return result
	}
	digest, err := daemon.ExecutableSHA256(opts.Candidate)
	if err != nil {
		result.set("preflight", configuration, "candidate must be an absolute, readable executable")
		return result
	}
	result.CandidateSHA256 = digest
	if _, err := daemon.ExecutableSHA256(opts.CLI); err != nil {
		result.set("preflight", configuration, "CLI must be an absolute, readable executable")
		return result
	}

	ctx, cancel := context.WithTimeout(parent, opts.Timeout)
	defer cancel()
	root, err := os.MkdirTemp("", "massd-smoke-")
	if err != nil {
		result.set("preflight", failed, "cannot create private workspace")
		return result
	}
	defer func() {
		result.WorkspaceRemoved = os.RemoveAll(root) == nil
		if !result.WorkspaceRemoved {
			result.set("cleanup", failed, "private workspace removal failed")
		}
	}()
	layout, err := prepareWorkspace(root, opts)
	if err != nil {
		result.set("preflight", failed, "cannot prepare private workspace")
		return result
	}
	result.CLIVersion, err = readVersion(ctx, opts, layout)
	if err != nil {
		result.set("preflight", configuration, "selected CLI did not report a valid provider version")
		return result
	}
	auth := selectAuth(opts.Provider, controlled)
	if result.RequestedModel == "" {
		result.Blockers = append(result.Blockers, "explicit model required")
	}
	if auth.method == "" {
		result.Blockers = append(result.Blockers, "operator-provided provider authentication required")
	}
	if len(result.Blockers) != 0 {
		result.set("preflight", notExecuted, "missing prerequisites")
		return result
	}
	result.Authentication = auth.method
	if err := auth.configure(ctx, opts, &layout); err != nil {
		result.set("preflight", notExecuted, "isolated CLI credential setup failed")
		return result
	}
	result.set("preflight", passed, "")

	d, err := daemon.Start(ctx, opts.Candidate, layout.daemonDir, layout.environment, nil)
	if d != nil {
		defer result.finish(d, opts, layout)
	}
	if err != nil {
		result.set("daemon", failed, detail(err, "candidate failed before readiness"))
		return result
	}
	result.set("daemon", passed, "")
	api, err := client.New(d.URL, "", client.Options{WriteTimeout: 10 * time.Second, SubscriptionQueueCapacity: 128})
	if err != nil {
		result.set("session", failed, "candidate RPC client setup failed")
		return result
	}
	defer api.Close()

	runtimeSpec := resource.Runtime{
		Metadata: resource.Metadata{Name: runtimeName},
		Spec: resource.RuntimeSpec{
			Type:             opts.Provider,
			Config:           runtime.Config{"launch": map[string]any{"executable": layout.launcher}},
			MCPServers:       new([]runtime.MCPServer{}),
			PermissionPreset: agent.PermissionPresetManualReview,
		},
	}
	if err := api.CreateRuntime(ctx, runtimeSpec, nil); err != nil {
		result.set("session", failed, detail(err, "runtime creation failed"))
		return result
	}
	defer func() {
		cleanupCtx, release := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer release()
		var stopped resource.Runtime
		result.RuntimeStopped = api.StopRuntime(cleanupCtx, runtimeName, nil) == nil &&
			api.GetRuntime(cleanupCtx, runtimeName, &stopped) == nil && stopped.Status.State == "stopped"
	}()
	result.runTurn(ctx, api, layout.workDir, result.RequestedModel)
	return result
}

func (r *Report) runTurn(ctx context.Context, api *client.Client, workingDir, model string) {
	var session resource.Session
	err := api.CreateSession(ctx, resource.Session{
		Metadata: resource.Metadata{Namespace: "smoke", Name: "one-turn"},
		Spec: resource.SessionSpec{RuntimeRef: runtimeName, SessionSpec: runtime.SessionSpec{
			Cwd: workingDir, Config: &runtime.InitialSessionConfig{Model: model},
		}},
	}, &session)
	if err != nil || session.Status.SessionID == "" {
		r.set("session", failed, detail(err, "session creation did not return an identity"))
		return
	}
	ref := resource.SessionRef{SessionID: session.Status.SessionID}
	observer, err := api.Subscribe(ctx, ref)
	if err != nil {
		r.set("session", failed, detail(err, "event subscription failed"))
		return
	}
	defer observer.Close()
	r.set("session", passed, "")

	var receipt runtime.InputReceipt
	err = api.SendPrompt(ctx, ref, runtime.Input{Content: []events.ContentBlock{events.Text(prompt)}}, &receipt)
	if err != nil {
		r.set("admission", failed, detail(err, "session.input failed"))
		return
	}
	r.Input = &receipt
	if !inputAccepted(receipt, r.Provider) {
		r.set("admission", failed, "session.input did not confirm submission")
		return
	}
	r.set("admission", passed, "")
	if err := r.observeCompletion(ctx, observer, ref); err != nil {
		r.set("completion", failed, detail(err, "subscription did not confirm completion"))
		return
	}
	if err := api.GetSession(ctx, ref, &session); err != nil || session.Status.State != events.Idle {
		r.set("completion", failed, detail(err, "session.get did not confirm idle"))
		return
	}
	r.set("completion", passed, "")
	if err := readHistory(ctx, api, ref, r.AssistantEventID); err != nil {
		r.set("history", failed, detail(err, "session.history did not contain the observed marker event"))
		return
	}
	r.set("history", passed, "")
}

func inputAccepted(receipt runtime.InputReceipt, provider string) bool {
	if receipt.Submission == "" || receipt.Acceptance.Sent == nil || !*receipt.Acceptance.Sent {
		return false
	}
	switch receipt.Result {
	case agent.InputAppliedNewWork, agent.InputAppliedCurrentWork, agent.InputAppliedBestEffort:
		return provider != "codex" || receipt.Acceptance.NativeAccepted != nil && *receipt.Acceptance.NativeAccepted
	default:
		return false
	}
}

func (r *Report) observeCompletion(ctx context.Context, observation *client.Subscription, ref resource.SessionRef) error {
	running := false
	for {
		event, err := observation.Next(ctx)
		if err != nil {
			return err
		}
		if event.SessionID != ref.SessionID {
			return errors.New("subscription returned a different session")
		}
		switch payload := event.Payload().(type) {
		case events.InteractionRequested, events.ToolCall:
			return errors.New("no-tool smoke received a tool call or interaction")
		case events.SessionError:
			return errors.New("native turn returned a session error")
		case events.AgentMessage:
			if isMarker(payload) {
				r.AssistantEventID = event.EventID
			}
		case events.ConfigOptionUpdate:
			for _, option := range payload.ConfigOptions {
				if (option.ID == "model" || option.Category == "model") && option.CurrentValue != nil {
					if value, ok := option.CurrentValue.(string); ok {
						r.ObservedModel = value
					}
				}
			}
		case events.StateUpdate:
			if payload.Error != nil {
				return errors.New("native turn reported a state error")
			}
			if payload.State == events.Unknown {
				continue
			}
			if payload.State == events.Running {
				running = true
			}
			if payload.State == events.Idle && running {
				if r.AssistantEventID == "" {
					return errors.New("completed turn lacked the expected assistant marker")
				}
				return nil
			}
		}
	}
}

func isMarker(payload events.AgentMessage) bool {
	var text strings.Builder
	for _, block := range payload.Content {
		if block.Text == nil {
			return false
		}
		text.WriteString(block.Text.Text)
	}
	return strings.TrimSpace(text.String()) == marker
}

func readHistory(ctx context.Context, api *client.Client, ref resource.SessionRef, expectedID string) error {
	query := store.HistoryQuery{Types: []string{string(agent.EventAgentMessage)}}
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		var page store.HistoryPage
		if err := api.History(ctx, ref, query, &page); err != nil {
			return err
		}
		for _, event := range page.Events {
			if payload, ok := event.Payload().(events.AgentMessage); ok && event.EventID == expectedID && isMarker(payload) {
				return nil
			}
		}
		if page.Next != "" {
			if page.Next == query.After {
				return errors.New("history pagination did not advance")
			}
			query.After = page.Next
			continue
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("assistant marker was not found in durable history: %w", ctx.Err())
		case <-tick.C:
		}
	}
}

func (r *Report) finish(d *daemon.Daemon, opts Options, layout workspace) {
	cleanup, err := d.Stop()
	r.DaemonCleanup = &cleanup
	r.NativeProcesses, r.NativeGroupsGone = nativeProcessesGone(layout.tracker)
	digest, hashErr := daemon.ExecutableSHA256(opts.Candidate)
	switch {
	case !cleanup.ProcessGone || !cleanup.GroupGone:
		r.set("cleanup", failed, "candidate exit or daemon group release was unconfirmed")
	case cleanup.ListenerChecked && !cleanup.ListenerClosed:
		r.set("cleanup", failed, "candidate listener release was unconfirmed")
	case !r.NativeGroupsGone:
		r.set("cleanup", failed, "recorded Agent process or group release was unconfirmed")
	case r.Stages["history"].Status == passed && (err != nil || !cleanup.Graceful || !r.RuntimeStopped || r.NativeProcesses == 0):
		r.set("cleanup", failed, "runtime stop or native process ownership was unconfirmed")
	case hashErr != nil || digest != r.CandidateSHA256:
		r.set("cleanup", failed, "candidate changed during verification")
	default:
		r.set("cleanup", passed, "")
		if r.Stages["history"].Status == passed {
			r.Status = passed
		}
	}
}

func (r *Report) set(name, status, reason string) {
	r.Stages[name] = Stage{Status: status, Reason: reason}
	if status != passed {
		r.Status = status
	}
}

var errorTag = regexp.MustCompile(`^[a-z][a-z0-9_]{0,79}$`)

// Keep native errors and model content out of failure evidence.
func detail(err error, fallback string) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return fallback + " (deadline exceeded)"
	case errors.Is(err, context.Canceled):
		return fallback + " (canceled)"
	default:
		var operation *runtime.OperationError
		if errors.As(err, &operation) && errorTag.MatchString(operation.Code) && errorTag.MatchString(operation.Reason) {
			return fallback + " (" + operation.Code + "/" + operation.Reason + ")"
		}
		return fallback
	}
}
