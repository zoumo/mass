package drivercontract_test

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"
	agentclaude "github.com/zoumo/agent-sdk-go/agent/claude"
	"github.com/zoumo/agent-sdk-go/processenv"

	"github.com/zoumo/mass/internal/massdtest/fixture"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/agentrelay"
)

type delayedClaude struct {
	agent.Core
	idle    chan string
	release chan struct{}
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

func (session *delayedSession) Events() (agent.EventStream, error) {
	stream, err := session.Session.Events()
	if err != nil {
		return nil, err
	}
	return &delayedEvents{EventStream: stream, gate: session.gate}, nil
}

type delayedEvents struct {
	agent.EventStream
	gate *delayedClaude
}

func (stream *delayedEvents) Next(ctx context.Context) (agent.Event, error) {
	event, err := stream.EventStream.Next(ctx)
	if work := event.Work; stream.gate != nil && work != nil && work.Status == agent.WorkInactive && work.ID != "" {
		stream.gate.idle <- work.ID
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
	ctx := fixture.Context(t)
	bin := filepath.Join(t.TempDir(), "lifecycle-peer")
	linkFixture(t, bin, "lifecycle-peer")
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	provider := &delayedClaude{
		Core: agentclaude.New(agentclaude.Config{Launch: &agentclaude.LaunchOptions{
			Executable: bin,
			Env:        processenv.Complete([]string{"HOME=" + cwd, "PEER_PID=" + filepath.Join(cwd, "pid"), "PEER_KIND=claude", "PEER_CONTROL=targets"}),
		}}),
		idle: make(chan string, 1), release: make(chan struct{}),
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
	waitIdle := func(id string) {
		t.Helper()
		for {
			item, err := stream.Next(ctx)
			require.NoError(t, err)
			if work := item.Event.Work; work != nil && work.Status == agent.WorkInactive {
				require.Equal(t, id, work.ID)
				return
			}
		}
	}
	submit := func(text string) runtime.InputReceipt {
		t.Helper()
		got, err := session.SendPrompt(ctx, runtime.Input{Content: []events.ContentBlock{events.Text(text)}})
		require.NoError(t, err)
		require.Equal(t, agent.InputAppliedBestEffort, got.Result)
		return got
	}
	waitIdle("")
	first := submit("A")
	require.NotEmpty(t, first.WorkID)
	control, err := session.Cancel(ctx)
	require.NoError(t, err)
	require.Equal(t, first.WorkID, control.Target)
	appendReceipt := submit("append")
	require.NotEqual(t, first.Submission, appendReceipt.Submission)
	require.Equal(t, first.WorkID, appendReceipt.WorkID)
	repeated, err := session.Cancel(ctx)
	require.NoError(t, err)
	require.Equal(t, control, repeated)
	submit("finish A")
	select {
	case id := <-provider.idle:
		require.Equal(t, first.WorkID, id)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	second := submit("B")
	release()
	require.NotEmpty(t, second.WorkID)
	require.NotEqual(t, first.WorkID, second.WorkID)
	waitIdle(first.WorkID)
	control, err = session.Cancel(ctx)
	require.NoError(t, err)
	require.Equal(t, "controlAcknowledged", control.Result)
	require.Equal(t, second.WorkID, control.Target)
	waitIdle(second.WorkID)
	idle, err := session.Cancel(ctx)
	require.NoError(t, err)
	require.Equal(t, "noActiveWork", idle.Result)
	require.Equal(t, runtime.Bool(false), idle.Acceptance.Sent)
}
