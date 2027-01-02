package drivercontract_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/claude"
	"github.com/zoumo/mass/massd/pkg/runtime/codex"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

func lifecycleCore(t *testing.T, kind, control string) (runtime.Core, string) {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "lifecycle-peer")
	linkFixture(t, bin, "lifecycle-peer")
	pidFile := filepath.Join(t.TempDir(), "peer.pid")
	var factory runtime.CoreFactory = codex.Factory{}
	if kind == "claude" {
		factory = claude.Factory{}
	}
	d, err := factory.New("test", runtime.Config{"launch": map[string]any{"executable": bin, "env": testpeer.RuntimeEnv(map[string]string{"PEER_PID": pidFile, "PEER_KIND": kind, "PEER_CONTROL": control})}})
	require.NoError(t, err)
	_, err = d.Start(fixture.Context(t))
	require.NoError(t, err)
	t.Cleanup(func() {
		data, err := os.ReadFile(pidFile)
		require.NoError(t, err)
		pid, err := strconv.Atoi(string(data))
		require.NoError(t, err)
		process, err := os.FindProcess(pid)
		require.NoError(t, err)
		if err := process.Kill(); err != nil {
			require.ErrorIs(t, err, os.ErrProcessDone)
		}
		// The SDK owns Wait. Read back process disappearance rather than treating
		// a successful signal as release evidence.
		deadline, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for {
			out, err := exec.CommandContext(deadline, "ps", "-p", strconv.Itoa(pid), "-o", "pid=").Output()
			if err != nil && len(out) == 0 && deadline.Err() == nil {
				break
			}
			require.NoError(t, deadline.Err(), "owned peer was not reaped")
		}
	})
	return d, pidFile
}

func TestTicket04CodexCloseReturnsSDKFailureAndKeepsSharedClient(t *testing.T) {
	d, _ := lifecycleCore(t, "codex", "acknowledged")
	damaged := d.NewSession(runtime.Address{Namespace: "default", SessionName: "damaged"})
	healthy := d.NewSession(runtime.Address{Namespace: "default", SessionName: "healthy"})
	stream := damaged.Events()
	go drainSession(healthy.Events())
	work, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	for _, session := range []runtime.Session{healthy, damaged} {
		_, err = session.Open(fixture.Context(t), runtime.OpenRequest{Spec: runtime.SessionSpec{Cwd: work}})
		require.NoError(t, err)
	}
	_, err = damaged.SendPrompt(fixture.Context(t), runtime.Input{Content: []events.ContentBlock{events.Text("finish then queue final facts")}})
	require.NoError(t, err)
	for {
		e, err := stream.Next(fixture.Context(t))
		require.NoError(t, err)
		if state, ok := e.Event.Payload().(events.StateUpdate); ok && state.State == events.Running {
			break
		}
	}
	// This response follows all damaged-session frames on the same wire. The
	// SDK reader has admitted them even though the Driver consumer is withheld.
	receipt, err := healthy.SendPrompt(fixture.Context(t), runtime.Input{Content: []events.ContentBlock{events.Text("hello")}})
	require.NoError(t, err)
	require.Equal(t, "native-turn-healthy", receipt.Submission)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	err = damaged.Close(canceled)
	require.Error(t, err)
	require.NotErrorIs(t, err, context.Canceled, "caller cancellation must not replace the SDK close result")
	require.Contains(t, err.Error(), "close_failed", "the SDK cleanup failure is returned without native diagnostics")
	seen := make(chan int, 1)
	var reopened atomic.Int32
	var drained atomic.Int32
	receiveCtx, stopReceive := context.WithCancel(context.Background())
	received := make(chan struct{})
	t.Cleanup(func() { stopReceive(); <-received })
	go func() {
		defer close(received)
		count := 0
		notified := false
		for {
			e, err := stream.Next(receiveCtx)
			if err != nil {
				return
			}
			if _, ok := e.Event.Payload().(events.AgentMessage); ok {
				count++
				drained.Store(int32(count))
			}
			if _, ok := e.Event.Payload().(events.InteractionRequested); ok {
				reopened.Add(1)
			}
			if count == 160 && !notified {
				notified = true
				seen <- count
				// Keep consuming facts that remain in the shared event stream.
			}
		}
	}()
	closeErr := damaged.Close(fixture.Context(t))
	require.Error(t, closeErr)
	require.NotErrorIs(t, closeErr, context.Canceled)
	require.Contains(t, closeErr.Error(), "close_failed")
	require.NotContains(t, closeErr.Error(), "observation", "driver close must not probe observation health")
	require.Zero(t, reopened.Load(), "a queued request must not reopen answer authority during Close")
	select {
	case count := <-seen:
		require.Equal(t, 160, count)
	case <-fixture.Context(t).Done():
		t.Fatalf("admitted final facts did not drain: %d", drained.Load())
	}
	_, err = damaged.SendPrompt(fixture.Context(t), runtime.Input{Content: []events.ContentBlock{events.Text("rejected")}})
	require.Error(t, err)
	first, err := healthy.Cancel(fixture.Context(t))
	require.NoError(t, err)
	second, err := healthy.Cancel(fixture.Context(t))
	require.NoError(t, err, "same-work control must not be dispatched twice")
	require.Equal(t, first, second)
}

func TestTicket04DriverCloseWaitsForEventRouting(t *testing.T) {
	for _, kind := range []string{"codex", "claude"} {
		t.Run(kind, func(t *testing.T) {
			bin := mock
			var factory runtime.CoreFactory = codex.Factory{}
			if kind == "claude" {
				bin = claudeMock
				factory = claude.Factory{}
			}
			path, work := fixture.NativeScenario(t, kind, "ticket04-close-drain")
			d, err := factory.New("test", runtime.Config{"launch": map[string]any{"executable": bin, "scenario": path, "contextSampling": runtime.ContextSamplingDisabled}})
			require.NoError(t, err)
			session := d.NewSession(runtime.Address{Namespace: "default", SessionName: "close"})
			stream := session.Events()
			require.NoError(t, err)
			var opened runtime.SessionInfo
			drain := func() func() {
				readCtx, stop := context.WithCancel(context.Background())
				drained := make(chan struct{})
				go func() {
					defer close(drained)
					for {
						if _, receiveErr := stream.Next(readCtx); receiveErr != nil {
							return
						}
					}
				}()
				return func() {
					stop()
					<-drained
				}
			}
			t.Cleanup(func() {
				stop := drain()
				if opened.SessionID != "" {
					cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					if closeErr := session.Close(cleanup); closeErr != nil {
						t.Errorf("close owned %s session: %v", kind, closeErr)
					}
					cancel()
				}
				cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				if stopErr := d.Stop(cleanup); stopErr != nil {
					t.Errorf("stop owned %s driver: %v", kind, stopErr)
				}
				cancel()
				stop()
			})
			_, err = d.Start(fixture.Context(t))
			require.NoError(t, err)
			opened, err = session.Open(fixture.Context(t), runtime.OpenRequest{Spec: runtime.SessionSpec{Cwd: work}})
			require.NoError(t, err)

			_, err = session.SendPrompt(fixture.Context(t), runtime.Input{Content: []events.ContentBlock{events.Text("hello")}})
			require.NoError(t, err)
			_, err = stream.Next(fixture.Context(t))
			require.NoError(t, err, "one admitted event is now awaiting its Next acknowledgement")

			closeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			err = session.Close(closeCtx)
			require.ErrorIs(t, err, context.DeadlineExceeded, "close must not pass the EventPipe routing watermark")

			stop := drain()
			defer stop()
			require.NoError(t, session.Close(fixture.Context(t)))
			require.NoError(t, d.Stop(fixture.Context(t)))
		})
	}
}

func TestTicket04CodexCloseAndStopAfterUnsupportedItem(t *testing.T) {
	path, work := fixture.NativeScenario(t, "codex", "native-unknown")
	tracer := sdktrace.NewTracerProvider()
	t.Cleanup(func() { require.NoError(t, tracer.Shutdown(context.Background())) })
	d, err := (codex.Factory{TracerProvider: tracer}).New("test", runtime.Config{"launch": map[string]any{"executable": mock, "scenario": path}})
	require.NoError(t, err)
	session := d.NewSession(runtime.Address{Namespace: "default", SessionName: "unsupported-item"})
	stream := session.Events()
	require.NoError(t, err)
	readCtx, stopRead := context.WithCancel(context.Background())
	readDone := make(chan struct{})
	var opened runtime.SessionInfo
	t.Cleanup(func() {
		if opened.SessionID != "" {
			cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			if closeErr := session.Close(cleanup); closeErr != nil {
				t.Errorf("close owned Codex session: %v", closeErr)
			}
			cancel()
		}
		cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if stopErr := d.Stop(cleanup); stopErr != nil {
			t.Errorf("stop owned Codex driver: %v", stopErr)
		}
		cancel()
		stopRead()
		<-readDone
	})
	fallback := make(chan *agent.NativeEvent, 1)
	completed := make(chan struct{}, 1)
	go func() {
		defer close(readDone)
		for {
			event, nextErr := stream.Next(readCtx)
			if nextErr != nil {
				return
			}
			if native, ok := event.Event.Payload().(events.NativeEventPayload); ok && native.Reason == agent.NativeEventUnsupported {
				select {
				case fallback <- event.Event.Native:
				default:
				}
			}
			if state, ok := event.Event.Payload().(events.StateUpdate); ok && state.State == events.Idle && state.StopReason != "" {
				select {
				case completed <- struct{}{}:
				default:
				}
			}
		}
	}()
	_, err = d.Start(fixture.Context(t))
	require.NoError(t, err)
	opened, err = session.Open(fixture.Context(t), runtime.OpenRequest{Spec: runtime.SessionSpec{Cwd: work}})
	require.NoError(t, err)

	_, err = session.SendPrompt(fixture.Context(t), runtime.Input{Content: []events.ContentBlock{events.Text("hello")}})
	require.NoError(t, err)
	select {
	case native := <-fallback:
		require.NotNil(t, native)
		require.Equal(t, "codex", native.AgentType)
	case <-fixture.Context(t).Done():
		t.Fatal("unsupported native item diagnostic was not surfaced")
	}
	select {
	case <-completed:

	case <-fixture.Context(t).Done():
		t.Fatal("Turn completion was not surfaced")
	}

	closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	require.NoError(t, session.Close(closeCtx))
	require.NoError(t, d.Stop(closeCtx), "a settled session must not block provider stop")
}

func TestTicket04CancelDispatchEvidence(t *testing.T) {
	for _, kind := range []string{"codex", "claude"} {
		for _, control := range []string{"acknowledged", "unknown", "rejected", "write-failure"} {
			t.Run(kind+"/"+control, func(t *testing.T) {
				d, _ := lifecycleCore(t, kind, control)
				session := d.NewSession(runtime.Address{Namespace: "default", SessionName: "healthy"})
				stream := session.Events()
				work, err := filepath.EvalSymlinks(t.TempDir())
				require.NoError(t, err)
				_, err = session.Open(fixture.Context(t), runtime.OpenRequest{Spec: runtime.SessionSpec{Cwd: work}})
				require.NoError(t, err)
				readyCtx := fixture.Context(t)
				for {
					item, err := stream.Next(readyCtx)
					require.NoError(t, err, "the startup idle event must precede the active submission")
					if state, ok := item.Event.Payload().(events.StateUpdate); ok && state.State == events.Idle {
						break
					}
				}
				submitted, err := session.SendPrompt(fixture.Context(t), runtime.Input{Content: []events.ContentBlock{events.Text("hello")}})
				require.NoError(t, err)
				require.NotEmpty(t, submitted.Submission)
				require.Equal(t, runtime.Bool(true), submitted.Acceptance.Sent)
				// Known non-dispatch must allow an explicit, fresh attempt.
				canceled, stop := context.WithCancel(context.Background())
				stop()
				unsent, err := session.Cancel(canceled)
				require.ErrorContains(t, err, "not_sent")
				require.Equal(t, runtime.Acceptance{Sent: runtime.Bool(false)}, unsent.Acceptance)
				if control == "write-failure" {
					for {
						e, err := stream.Next(fixture.Context(t))
						require.NoError(t, err)
						if _, ok := e.Event.Payload().(events.AgentMessage); ok {
							break
						}
					}
				}
				cancelCtx, cancel := context.WithCancel(fixture.Context(t))
				defer cancel()
				type result struct {
					receipt runtime.CancelReceipt
					err     error
				}
				done := make(chan result, 1)
				go func() { r, e := session.Cancel(cancelCtx); done <- result{r, e} }()
				if control == "unknown" {
					for {
						e, err := stream.Next(fixture.Context(t))
						require.NoError(t, err)
						if _, ok := e.Event.Payload().(events.AgentMessage); ok {
							break
						}
					}
					if kind == "claude" {
						titleEvidence, titleErr := session.SetTitle(fixture.Context(t), "interrupt-write-barrier")
						require.NoError(t, titleErr)
						require.Equal(t, runtime.Acceptance{Sent: new(true), NativeAccepted: new(true)}, titleEvidence)
					}
					cancel() // Native evidence, not elapsed time, triggers abandonment.
				}
				var first result
				select {
				case first = <-done:
				case <-fixture.Context(t).Done():
					t.Fatal("cancel did not settle")
				}
				second, secondErr := session.Cancel(fixture.Context(t))
				require.Equal(t, first.receipt, second, "repeated cancel error %v", secondErr)
				switch control {
				case "acknowledged":
					require.NoError(t, first.err)
					require.NoError(t, secondErr)
					require.Equal(t, "controlAcknowledged", first.receipt.Result)
					require.Equal(t, runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(true)}, first.receipt.Acceptance)
				case "unknown":
					require.Equal(t, runtime.Acceptance{Sent: runtime.Bool(true)}, first.receipt.Acceptance)
					require.ErrorContains(t, first.err, "outcome_unknown")
					require.ErrorIs(t, first.err, context.Canceled)
					require.Equal(t, first.err, secondErr, "unknown controls must never be replayed")
				case "rejected":
					require.Equal(t, runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(false)}, first.receipt.Acceptance)
					require.ErrorContains(t, first.err, "native_rejected")
					require.Equal(t, first.err, secondErr)
				case "write-failure":
					require.Equal(t, runtime.Acceptance{}, first.receipt.Acceptance)
					require.ErrorContains(t, first.err, "outcome_unknown")
					require.Equal(t, first.err, secondErr, "failed writes must not be replayed")
				}
				receipt, err := session.SendPrompt(fixture.Context(t), runtime.Input{Content: []events.ContentBlock{events.Text("steer current work")}})
				if control == "write-failure" {
					require.Error(t, err)
				} else {
					require.NoError(t, err, "the SDK decides whether a new input may join current work")
					expected := agent.InputApplied
					if kind == "claude" {
						expected = agent.InputApplied
					}
					require.Equal(t, expected, receipt.Result)
					if kind == "claude" {
						again, retryErr := session.Cancel(fixture.Context(t))
						require.Equal(t, first.receipt, again)
						require.Equal(t, first.err, retryErr)
					}
				}
			})
		}
	}
}

func TestTicket04ClaudeWaitReportsFailureWithBackloggedEOF(t *testing.T) {
	d, pidFile := lifecycleCore(t, "claude", "eof")
	session := d.NewSession(runtime.Address{Namespace: "default", SessionName: "healthy"})
	stream := session.Events()
	work, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	_, err = session.Open(fixture.Context(t), runtime.OpenRequest{Spec: runtime.SessionSpec{Cwd: work}})
	require.NoError(t, err)
	_, err = session.SendPrompt(fixture.Context(t), runtime.Input{Content: []events.ContentBlock{events.Text("finish then EOF")}})
	require.NoError(t, err)
	for {
		e, err := stream.Next(fixture.Context(t))
		require.NoError(t, err)
		if state, ok := e.Event.Payload().(events.StateUpdate); ok && state.State == events.Idle {
			break
		}
	}
	pid, err := os.ReadFile(pidFile)
	require.NoError(t, err)
	deadline := fixture.Context(t)
	for {
		out, err := exec.CommandContext(deadline, "ps", "-p", string(pid), "-o", "pid=").Output()
		if err != nil && len(out) == 0 && deadline.Err() == nil {
			break
		}
		require.NoError(t, deadline.Err(), "controlled EOF peer did not exit")
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	require.Error(t, session.Wait(deadline))
	err = session.Close(canceled)
	require.ErrorIs(t, err, context.Canceled)

	require.NotErrorIs(t, err, runtime.ErrResourcesReleased)
	require.Error(t, d.Stop(fixture.Context(t)), "backlogged events still belong to this runtime")

	// Keep the stream consumer active through the final routing acknowledgement.
	drain := fixture.Context(t)
	stopped := make(chan error, 1)
	closed := make(chan error, 1)
	go func() {
		closed <- session.Close(drain)
		stopped <- d.Stop(drain)
	}()
	count := 0
	for {
		e, nextErr := stream.Next(drain)
		if nextErr != nil {
			var observation *runtime.ObservationError
			require.ErrorAs(t, nextErr, &observation)
			var operation *runtime.OperationError
			require.ErrorAs(t, nextErr, &operation)
			require.Equal(t, "session_terminated", operation.Reason)
			break
		}
		require.NoError(t, nextErr)
		if _, ok := e.Event.Payload().(events.AgentMessage); ok {
			count++
		}
	}
	require.Equal(t, 160, count, "SDK close must not discard admitted facts")

	require.NoError(t, <-closed)
	require.NoError(t, <-stopped)
}
