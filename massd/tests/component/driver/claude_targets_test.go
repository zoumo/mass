package drivercontract_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"
	agentclaude "github.com/zoumo/agent-sdk-go/agent/claude"
	"github.com/zoumo/agent-sdk-go/processenv"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/agentrelay"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
)

type delayedClaude struct {
	agent.Core
	idle              chan string
	release           chan struct{}
	target            chan string
	resume            chan struct{}
	controlRelease    chan struct{}
	inputs            int
	cancelBeforeWrite bool
}

func (core *delayedClaude) Open(ctx context.Context, options agent.OpenOptions) (agent.Session, error) {
	session, err := core.Core.Open(ctx, options)
	if err != nil {
		return nil, err
	}
	return &delayedSession{Session: session, gate: core}, nil
}

type delayedSession struct {
	agent.Session
	gate *delayedClaude
}

func (session *delayedSession) SetTitle(ctx context.Context, title string) error {
	return session.Session.(agent.TitleSetter).SetTitle(ctx, title)
}

func (session *delayedSession) Interrupt(ctx context.Context, options agent.InterruptOptions) (agent.InterruptReceipt, error) {
	if session.gate.cancelBeforeWrite {
		session.gate.cancelBeforeWrite = false
		canceled, stop := context.WithCancel(ctx)
		stop()
		return session.Session.Interrupt(canceled, options)
	}
	receipt, err := session.Session.Interrupt(ctx, options)
	if session.gate.inputs == 4 && session.gate.controlRelease != nil {
		select {
		case <-session.gate.controlRelease:
		case <-ctx.Done():
		}
	}
	return receipt, err
}

func (session *delayedSession) StartOrSteer(ctx context.Context, input agent.Input) (agent.InputReceipt, error) {
	receipt, err := session.Session.StartOrSteer(ctx, input)
	if err != nil {
		return receipt, err
	}
	session.gate.inputs++
	if session.gate.inputs == 4 {
		session.gate.target <- receipt.Submission
		select {
		case <-session.gate.resume:
		case <-ctx.Done():
			return receipt, ctx.Err()
		}
	}
	return receipt, err
}

func (session *delayedSession) Events() (agent.EventStream, error) {
	stream, err := session.Session.Events()
	if err != nil {
		return nil, err
	}
	return &delayedEvents{EventStream: stream, gate: session.gate}, nil
}

type delayedEvents struct {
	agent.EventStream
	gate        *delayedClaude
	initialIdle bool
}

func (stream *delayedEvents) Next(ctx context.Context) (agent.Event, error) {
	event, err := stream.EventStream.Next(ctx)
	if state, ok := event.Payload.(agent.StateUpdatePayload); stream.gate != nil && ok && state.State == agent.StateIdle {
		if !stream.initialIdle {
			stream.initialIdle = true
			return event, err
		}
		stream.gate.idle <- "idle"
		select {
		case <-stream.gate.release:
			stream.gate = nil
		case <-ctx.Done():
			return agent.Event{}, ctx.Err()
		}
	}
	return event, err
}

func TestClaudeCancelAfterDelayedIdle(t *testing.T) {
	for _, cached := range []bool{false, true} {
		for _, unknown := range []bool{false, true} {
			for _, order := range []string{"interrupt-first", "input-first", "after-input", "after-idle", "unsent", "idle-during-input"} {
				t.Run(fmt.Sprintf("%s/cached=%t/unknown=%t", order, cached, unknown), func(t *testing.T) {
					testClaudeTarget(t, cached, unknown, order)
				})
			}
		}
	}
}

func TestNotAppliedInputDoesNotRedispatchInterrupt(t *testing.T) {
	testClaudeTarget(t, true, false, "rejected-append")
}

func testClaudeTarget(t *testing.T, cached, unknown bool, order string) {
	ctx := fixture.Context(t)
	bin := filepath.Join(t.TempDir(), "lifecycle-peer")
	linkFixture(t, bin, "lifecycle-peer")
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	admitted := filepath.Join(cwd, "admitted")
	provider := &delayedClaude{
		Core: agentclaude.New(agentclaude.Config{Launch: &agentclaude.LaunchOptions{
			Executable: bin,
			Env: processenv.Complete([]string{
				"HOME=" + cwd, "PEER_PID=" + filepath.Join(cwd, "pid"), "PEER_KIND=claude", "PEER_CONTROL=targets",
				"PEER_ADMITTED=" + admitted, fmt.Sprintf("PEER_CANCEL_A=%t", cached), fmt.Sprintf("PEER_UNKNOWN=%t", unknown),
			}),
		}}),
		idle: make(chan string, 1), release: make(chan struct{}),
		target: make(chan string, 1), resume: make(chan struct{}),
	}
	if order == "input-first" {
		provider.controlRelease = make(chan struct{})
	}
	core := agentrelay.NewCore(provider, agentrelay.Options{
		Prepare: func(runtime.SessionSpec, *agent.OpenOptions) error { return nil },
	})
	_, err = core.Start(ctx)
	require.NoError(t, err)
	defer func() { require.NoError(t, core.Stop(fixture.Context(t))) }()
	session := core.NewSession(runtime.Address{Namespace: "default", SessionName: "targets"})
	stream := session.Events()
	_, err = session.Open(ctx, runtime.OpenRequest{Spec: runtime.SessionSpec{Cwd: cwd}})
	require.NoError(t, err)
	defer func() {
		go drainSession(stream)
		require.NoError(t, session.Close(fixture.Context(t)))
	}()
	release := sync.OnceFunc(func() { close(provider.release) })
	defer release()
	waitIdle := func() {
		t.Helper()
		for {
			item, err := stream.Next(ctx)
			require.NoError(t, err)
			if state, ok := item.Event.Payload().(events.StateUpdate); ok && state.State == events.Idle {
				return
			}
		}
	}
	submit := func(text string) runtime.InputReceipt {
		t.Helper()
		got, err := session.SendPrompt(ctx, runtime.Input{Content: []events.ContentBlock{events.Text(text)}})
		require.NoError(t, err)
		require.Equal(t, agent.InputApplied, got.Result)
		return got
	}
	waitIdle()
	first := submit("A")
	if cached {
		control, err := session.Cancel(ctx)
		require.NoError(t, err)
		require.Equal(t, "controlAcknowledged", control.Result)
	}
	appendReceipt := submit("append")
	require.NotEqual(t, first.Submission, appendReceipt.Submission)
	if order == "rejected-append" {
		rejected, err := session.SendPrompt(ctx, runtime.Input{Content: []events.ContentBlock{events.Text(strings.Repeat("<", 1<<20))}})
		require.Error(t, err)
		require.Equal(t, agent.InputNotApplied, rejected.Result)
		require.Equal(t, new(false), rejected.Acceptance.Sent)
	}
	if cached {
		repeated, err := session.Cancel(ctx)
		require.NoError(t, err)
		require.Equal(t, "controlAcknowledged", repeated.Result)
	}
	submit("finish A")
	select {
	case <-provider.idle:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	type submission struct {
		receipt runtime.InputReceipt
		err     error
	}
	done := make(chan submission, 1)
	resume := sync.OnceFunc(func() { close(provider.resume) })
	defer resume()
	go func() {
		got, err := session.SendPrompt(ctx, runtime.Input{Content: []events.ContentBlock{events.Text("B")}})
		done <- submission{got, err}
	}()
	var target string
	select {
	case target = <-provider.target:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.NotEmpty(t, target)
	finishInput := sync.OnceFunc(func() {
		resume()
		second := <-done
		require.NoError(t, second.err)
	})
	deliverIdle := sync.OnceFunc(func() {
		release()
		waitIdle()
	})
	if order == "after-input" || order == "after-idle" {
		finishInput()
	}
	if order == "after-idle" || order == "idle-during-input" {
		deliverIdle()
	}
	if order == "unsent" {
		provider.cancelBeforeWrite = true
		unsent, err := session.Cancel(ctx)
		require.ErrorContains(t, err, "not_sent")
		require.Equal(t, new(false), unsent.Acceptance.Sent)
	}
	type outcome struct {
		receipt runtime.CancelReceipt
		err     error
	}
	results := make(chan outcome, 1)
	controlCtx, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		got, err := session.Cancel(controlCtx)
		results <- outcome{got, err}
	}()
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(admitted)
		return err == nil && string(data) == "B"
	}, 3*time.Second, time.Millisecond)
	if order == "input-first" {
		finishInput()
		close(provider.controlRelease)
	}
	if unknown {
		// Serialize through the SDK write gate so the interrupt write has
		// deregistered its cancellation AfterFunc before controlCtx cancels.
		titleEvidence, titleErr := session.SetTitle(ctx, "interrupt-write-barrier")
		require.NoError(t, titleErr)
		require.Equal(t, runtime.Acceptance{Sent: new(true), NativeAccepted: new(true)}, titleEvidence)
		stop()
	}
	control := <-results
	require.Equal(t, runtime.Bool(true), control.receipt.Acceptance.Sent)
	if unknown {
		require.ErrorContains(t, control.err, "outcome_unknown")
		require.Nil(t, control.receipt.Acceptance.NativeAccepted)
	} else {
		require.NoError(t, control.err)
		require.Equal(t, "controlAcknowledged", control.receipt.Result)
	}
	repeat := func() {
		t.Helper()
		got, err := session.Cancel(ctx)
		require.Equal(t, control.err, err)
		require.Equal(t, control.receipt, got)
	}
	repeat()
	finishInput()
	deliverIdle()
	repeat()
	submit("finish B")
	waitIdle()
	idle, err := session.Cancel(ctx)
	require.NoError(t, err)
	require.Equal(t, "noActiveWork", idle.Result)
	require.Equal(t, runtime.Bool(false), idle.Acceptance.Sent)
}

func (*delayedSession) Status() agent.SessionStatus { return (agent.SessionStatus{}).Clone() }
