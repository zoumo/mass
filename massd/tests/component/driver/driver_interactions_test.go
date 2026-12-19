package drivercontract_test

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/integration/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/claude"
	"github.com/zoumo/mass/massd/pkg/runtime/codex"
)

type questionDriver struct {
	runtime.Core
	cwd      string
	sessions []runtime.Session
}

func startQuestionDriver(t *testing.T, kind string) *questionDriver {
	t.Helper()
	path, work := fixture.NativeScenario(t, kind, "question")

	var factory runtime.CoreFactory = codex.Factory{}
	bin := mock
	if kind == "claude" {
		factory = claude.Factory{}
		bin = claudeMock
	}
	driver, err := factory.New("questions", runtime.Config{"launch": map[string]any{"executable": bin, "scenario": path, "contextSampling": runtime.ContextSamplingDisabled}})
	require.NoError(t, err)
	d := &questionDriver{Core: driver, cwd: work}
	t.Cleanup(func() {
		cleanup := fixture.Context(t)
		for _, session := range d.sessions {
			assert.NoError(t, session.Close(cleanup))
		}
		assert.NoError(t, driver.Stop(cleanup))
	})
	_, err = driver.Start(fixture.Context(t))
	require.NoError(t, err)
	return d
}

func (d *questionDriver) openQuestion(t *testing.T, name string) (runtime.Session, string) {
	t.Helper()
	ctx := fixture.Context(t)
	session := d.NewSession(runtime.Address{Namespace: "default", SessionName: name})
	stream := session.Events()
	require.Same(t, stream, session.Events())
	s, err := session.Open(ctx, runtime.OpenRequest{Spec: runtime.SessionSpec{Cwd: d.cwd}})
	require.NoError(t, err)
	d.sessions = append(d.sessions, session)
	_, err = session.SendPrompt(ctx, runtime.Input{Content: []events.ContentBlock{events.Text("hello")}})
	require.NoError(t, err)
	for {
		item, err := stream.Next(ctx)
		e := item.Event
		require.NoError(t, err)
		if request, ok := e.Payload().(events.InteractionRequested); ok {
			require.Equal(t, s.SessionID, e.SessionID)
			go drainSession(stream)
			return session, string(request.Interaction)
		}
	}
}

func TestDriverAnswerCanceledBeforeWrite(t *testing.T) {
	for _, kind := range []string{"claude", "codex"} {
		t.Run(kind, func(t *testing.T) {
			d := startQuestionDriver(t, kind)
			id, ref := d.openQuestion(t, "one")
			answer := fixture.QuestionAnswer(kind)
			canceled, cancel := context.WithCancel(t.Context())
			cancel()
			evidence, err := id.AnswerInteraction(canceled, ref, answer)
			require.ErrorIs(t, err, context.Canceled)
			require.Equal(t, runtime.Bool(false), evidence.Sent)
			evidence, err = id.AnswerInteraction(fixture.Context(t), ref, answer)
			require.NoError(t, err)
			require.Equal(t, runtime.Bool(true), evidence.Sent)
			_, err = id.AnswerInteraction(fixture.Context(t), ref, answer)
			require.ErrorIs(t, err, runtime.ErrFailedPrecondition)
		})
	}
}

// Hold the caller at the SDK's pre-write cancellation check. The peer can
// finish the request immediately after release.
type answerWriteGate struct {
	context.Context
	once             sync.Once
	entered, release chan struct{}
}

func (g *answerWriteGate) Err() error {
	g.once.Do(func() {
		close(g.entered)
		select {
		case <-g.release:
		case <-g.Context.Done():
		}
	})
	return g.Context.Err()
}

func TestDriverAnswerIsolatedAcrossSessions(t *testing.T) {
	d := startQuestionDriver(t, "claude")
	a, refA := d.openQuestion(t, "a")
	b, refB := d.openQuestion(t, "b")
	require.NotEqual(t, a, b)
	require.NotEqual(t, refA, refB)
	answer := fixture.QuestionAnswer("claude")
	_, err := b.AnswerInteraction(fixture.Context(t), refA, answer)
	require.ErrorIs(t, err, runtime.ErrFailedPrecondition)

	deadline := fixture.Context(t)
	gate := &answerWriteGate{Context: deadline, entered: make(chan struct{}), release: make(chan struct{})}
	var receiptA runtime.Acceptance
	var errA error
	done := make(chan struct{})
	go func() {
		defer close(done)
		receiptA, errA = a.AnswerInteraction(gate, refA, answer)
	}()
	release := sync.OnceFunc(func() { close(gate.release) })
	defer func() { release(); <-done }()
	select {
	case <-gate.entered:
	case <-done:
		t.Fatalf("session A returned before reaching its write: %v", errA)
	case <-deadline.Done():
		t.Fatal("session A did not enter SDK Answer")
	}

	receiptB, err := b.AnswerInteraction(deadline, refB, answer)
	require.NoError(t, err, "session B must finish while session A is answering")
	require.Equal(t, runtime.Bool(true), receiptB.Sent)
	select {
	case <-done:
		t.Fatalf("session A returned before release: %v", errA)
	default:
	}
	release()
	<-done
	require.NoError(t, errA)
	require.Equal(t, runtime.Bool(true), receiptA.Sent)
}
