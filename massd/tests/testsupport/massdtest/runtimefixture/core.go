package runtimefixture

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

type Outputs struct {
	mu       sync.Mutex
	capacity int
	sessions map[runtime.Address]*events.EventPipe
}

func NewOutputs(capacity int) *Outputs {
	return &Outputs{capacity: capacity, sessions: make(map[runtime.Address]*events.EventPipe)}
}

func (out *Outputs) Session(namespace, name string) *events.EventPipe {
	out.mu.Lock()
	defer out.mu.Unlock()
	return out.sessions[runtime.Address{Namespace: namespace, SessionName: name}]
}

func (out *Outputs) all() []*events.EventPipe {
	out.mu.Lock()
	defer out.mu.Unlock()
	var result []*events.EventPipe
	for _, pipe := range out.sessions {
		result = append(result, pipe)
	}
	return result
}

func (out *Outputs) Flush(ctx context.Context) error {
	for _, pipe := range out.all() {
		if err := pipe.Flush(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (out *Outputs) End(err error) {
	for _, pipe := range out.all() {
		pipe.End(err)
	}
}

func (out *Outputs) Send(ctx context.Context, event events.SessionEvent) error {
	pipe := out.Session(event.Namespace, event.SessionName)
	if pipe == nil {
		return errors.New("unknown fixture session")
	}
	return pipe.Send(ctx, event)
}

func (out *Outputs) SendLoadControl(ctx context.Context, control events.LoadControl) error {
	return out.Session(control.Namespace, control.SessionName).SendLoadControl(ctx, control)
}

type Scenario interface {
	Start(context.Context) (agent.Capabilities, error)
	Stop(context.Context) error
	Outputs() *Outputs
}

type Core struct {
	Scenario
	done chan struct{}
	once sync.Once
}

func New(scenario Scenario) *Core { return &Core{Scenario: scenario, done: make(chan struct{})} }

func (core *Core) Stop(ctx context.Context) error {
	err := core.Scenario.Stop(ctx)
	if err == nil {
		core.once.Do(func() { close(core.done) })
	}
	return err
}

func (core *Core) LocalProcess() (agent.LocalProcess, bool) {
	if owner, ok := core.Scenario.(agent.LocalProcessOwner); ok {
		return owner.LocalProcess()
	}
	return nil, false
}

func (core *Core) Wait(ctx context.Context) error {
	if process, ok := core.LocalProcess(); ok {
		_, err := process.WaitExit(ctx)
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-core.done:
		return nil
	}
}

func (core *Core) ValidateInitialInput(input runtime.Input) error {
	return ValidateInitialInput(core.Scenario, input)
}

// ValidateInitialInput applies the same scenario restrictions before and after startup.
func ValidateInitialInput(scenario Scenario, input runtime.Input) error {
	if check, ok := scenario.(interface{ ValidateInitialInput(runtime.Input) error }); ok {
		return check.ValidateInitialInput(input)
	}
	return runtime.Unsupported()
}

func (core *Core) NewSession(address runtime.Address) runtime.Session {
	out := core.Outputs()
	out.mu.Lock()
	pipe := events.NewEventPipe(out.capacity)
	out.sessions[address] = pipe
	session := &Session{scenario: core.Scenario, address: address, pipe: pipe, done: make(chan struct{}), stream: pipe}
	out.mu.Unlock()
	if peer, ok := core.Scenario.(interface {
		Observe(*events.EventPipe) events.Stream
	}); ok {
		session.stream = peer.Observe(pipe)
	}
	return session
}

type Session struct {
	scenario Scenario
	address  runtime.Address
	pipe     *events.EventPipe
	stream   events.Stream
	done     chan struct{}
	once     sync.Once
	id, load string
	source   events.Source
	latest   atomic.Pointer[events.SessionEvent]
}

// Event-only fixtures mirror their live state. Scenarios can independently
// control the snapshot to exercise missing or delayed notifications.
func (session *Session) Status() agent.SessionStatus {
	if peer, ok := session.scenario.(interface {
		SessionStatus(string, events.Source) agent.SessionStatus
	}); ok {
		return peer.SessionStatus(session.id, session.source)
	}
	if e := session.latest.Load(); e != nil && e.SessionID == session.id &&
		(session.source.SameRun(e.Source()) || session.load != "") {
		return e.Payload().(events.StateUpdate).SessionStatus.Clone()
	}
	return (agent.SessionStatus{}).Clone()
}

func (session *Session) Events() events.Stream {
	return session
}

func (session *Session) Next(ctx context.Context) (events.StreamItem, error) {
	item, err := session.stream.Next(ctx)
	if _, ok := item.Event.Payload().(events.StateUpdate); ok && item.Event.Replay == nil {
		session.latest.Store(&item.Event)
	}
	return item, err
}

func (session *Session) finish(err error) error {
	if err == nil || errors.Is(err, runtime.ErrResourcesReleased) {
		session.once.Do(func() { session.pipe.End(nil); close(session.done) })
	}
	return err
}

func (session *Session) Open(ctx context.Context, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	session.id, session.load = request.ResumeID, request.LoadID
	if session.load != "" {
		if peer, ok := session.scenario.(interface{ ReplaySource() events.Source }); ok {
			session.source = peer.ReplaySource()
		}
		peer, ok := session.scenario.(interface {
			Replay(context.Context, string, runtime.Address, runtime.SessionSpec, string) error
		})
		if !ok {
			return runtime.SessionInfo{}, runtime.Unsupported()
		}
		return runtime.SessionInfo{}, peer.Replay(ctx, session.id, session.address, request.Spec, session.load)
	}
	peer, ok := session.scenario.(interface {
		Open(context.Context, runtime.Address, runtime.OpenRequest) (runtime.SessionInfo, error)
	})
	if !ok {
		return runtime.SessionInfo{}, runtime.Unsupported()
	}
	info, err := peer.Open(ctx, session.address, request)
	session.id, session.source = info.SessionID, info.Source
	if err != nil && session.id == "" {
		return info, session.finish(err)
	}
	return info, err
}

func (session *Session) Wait(ctx context.Context) error {
	if peer, ok := session.scenario.(interface {
		Await(context.Context, string, events.Source) (bool, error)
	}); ok {
		if exited, err := peer.Await(ctx, session.id, session.source); exited || err != nil {
			return err
		}
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-session.done:
		return nil
	}
}

func (session *Session) Close(ctx context.Context) error {
	if peer, ok := session.scenario.(interface {
		Release(context.Context, string, events.Source) (bool, error)
	}); ok {
		if exited, err := peer.Release(ctx, session.id, session.source); exited {
			return session.finish(err)
		}
	}
	closer, ok := session.scenario.(interface {
		CloseSession(context.Context, string) error
	})
	if !ok {
		return runtime.Unsupported()
	}
	err := closer.CloseSession(ctx, session.id)
	if err != nil {
		if peer, ok := session.scenario.(interface {
			Release(context.Context, string, events.Source) (bool, error)
		}); ok {
			if exited, cause := peer.Release(ctx, session.id, session.source); exited {
				err = cause
			}
		}
	}
	return session.finish(err)
}

func (session *Session) LocalProcess() (agent.LocalProcess, bool) {
	if peer, ok := session.scenario.(interface {
		SessionProcess(events.Source) agent.LocalProcess
	}); ok {
		process := peer.SessionProcess(session.source)
		return process, process != nil
	}
	return nil, false
}

func (session *Session) CancelHistoryLoad(ctx context.Context) error {
	if _, ok := session.scenario.(interface{ ReplaySource() events.Source }); ok {
		return session.Close(ctx)
	}
	peer, ok := session.scenario.(interface {
		CancelHistoryLoad(context.Context, string, string) error
	})
	if !ok {
		return runtime.Unsupported()
	}
	return session.finish(peer.CancelHistoryLoad(ctx, session.id, session.load))
}

func (session *Session) SendPrompt(ctx context.Context, input runtime.Input) (runtime.InputReceipt, error) {
	peer, ok := session.scenario.(interface {
		SendPrompt(context.Context, string, runtime.Input) (runtime.InputReceipt, error)
	})
	if !ok {
		return runtime.InputReceipt{}, runtime.Unsupported()
	}
	return peer.SendPrompt(ctx, session.id, input)
}

func (session *Session) Cancel(ctx context.Context) (runtime.CancelReceipt, error) {
	peer, ok := session.scenario.(interface {
		Cancel(context.Context, string) (runtime.CancelReceipt, error)
	})
	if !ok {
		return runtime.CancelReceipt{}, runtime.Unsupported()
	}
	return peer.Cancel(ctx, session.id)
}

func (session *Session) AnswerInteraction(ctx context.Context, ref string, answer any) (runtime.Acceptance, error) {
	peer, ok := session.scenario.(interface {
		AnswerInteraction(context.Context, string, string, any) (runtime.Acceptance, error)
	})
	if !ok {
		return runtime.Acceptance{}, runtime.Unsupported()
	}
	return peer.AnswerInteraction(ctx, session.id, ref, answer)
}

func (session *Session) PendingInteractions() ([]events.SessionEvent, bool, error) {
	if peer, ok := session.scenario.(interface {
		PendingInteractions(string, events.Source) ([]events.SessionEvent, bool, error)
	}); ok {
		return peer.PendingInteractions(session.id, session.source)
	}
	return nil, false, nil
}

func (session *Session) SetConfig(ctx context.Context, change runtime.ConfigChange) (runtime.ConfigReceipt, error) {
	if peer, ok := session.scenario.(interface {
		SetSessionConfig(context.Context, string, runtime.ConfigChange) (runtime.ConfigReceipt, error)
	}); ok {
		return peer.SetSessionConfig(ctx, session.id, change)
	}
	return runtime.ConfigReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(false)}}, runtime.UnsupportedOption("session_config_unsupported", "Configuration unavailable")
}

func (session *Session) SetTitle(ctx context.Context, title string) error {
	if peer, ok := session.scenario.(interface {
		SetSessionTitle(context.Context, string, string) error
	}); ok {
		return peer.SetSessionTitle(ctx, session.id, title)
	}
	return runtime.Unsupported()
}

func (session *Session) Inject(ctx context.Context, input runtime.Input) (runtime.InjectReceipt, error) {
	if peer, ok := session.scenario.(interface {
		Inject(context.Context, string, runtime.Input) (runtime.InjectReceipt, error)
	}); ok {
		return peer.Inject(ctx, session.id, input)
	}
	return runtime.InjectReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(false)}}, runtime.UnsupportedOption("inject_unsupported", "Injection unavailable")
}
