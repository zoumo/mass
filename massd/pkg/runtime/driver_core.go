package runtime

import (
	"context"
	"errors"
	"sync"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
)

type Factory interface {
	Validate(Config) error
	New(string, Config) (Driver, error)
}

type driverFactory struct{ Factory }

func (factory driverFactory) New(name string, config Config) (Core, error) {
	driver, err := factory.Factory.New(name, config)
	if err != nil {
		return nil, err
	}
	return &driverCore{Driver: driver}, nil
}

func NewRegistry(factories map[string]Factory) *Registry {
	cores := map[string]CoreFactory{}
	for name, factory := range factories {
		cores[name] = driverFactory{factory}
	}
	return NewCoreRegistry(cores)
}

type driverCore struct {
	Driver
	pipe interface {
		BindStream(string, string) events.Stream
	}
	done chan struct{}
}

func (core *driverCore) Start(ctx context.Context) (agent.Capabilities, error) {
	core.done = make(chan struct{})
	stream, err := core.Driver.Events()
	if err != nil {
		return agent.Capabilities{}, err
	}
	var ok bool
	core.pipe, ok = stream.(interface {
		BindStream(string, string) events.Stream
	})
	if !ok {
		return agent.Capabilities{}, errors.New("session event stream unavailable")
	}
	return core.Driver.Start(ctx)
}

func (core *driverCore) Stop(ctx context.Context) error {
	if err := core.Driver.Stop(ctx); err != nil {
		return err
	}
	if core.done != nil {
		close(core.done)
	}
	return nil
}

func (core *driverCore) LocalProcess() (agent.LocalProcess, bool) {
	if owner, ok := core.Driver.(agent.LocalProcessOwner); ok {
		return owner.LocalProcess()
	}
	return nil, false
}

func (core *driverCore) Wait(ctx context.Context) error {
	if owner, ok := core.Driver.(interface{ Wait(context.Context) error }); ok {
		return owner.Wait(ctx)
	}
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

func (core *driverCore) ValidateInitialInput(input Input, resume bool) error {
	if resume {
		if driver, ok := core.Driver.(ResumptionDriver); ok {
			return driver.ValidateInitialInput(input)
		}
	} else if driver, ok := core.Driver.(CreationDriver); ok {
		return driver.ValidateInitialInput(input)
	}
	return Unsupported()
}

func (core *driverCore) NewSession(address Address) Session {
	return &driverSession{driver: core.Driver, address: address, stream: core.pipe.BindStream(address.Namespace, address.SessionName), done: make(chan struct{})}
}

type driverSession struct {
	driver     Driver
	address    Address
	stream     events.Stream
	id, loadID string
	source     events.Source
	done       chan struct{}
	once       sync.Once
	exited     bool
}

func (session *driverSession) Events() events.Stream { return session.stream }

func (session *driverSession) Open(ctx context.Context, request OpenRequest) (SessionInfo, error) {
	id, spec, input := request.ResumeID, request.Spec, request.InitialInput
	driver, address := session.driver, session.address
	if request.LoadID != "" {
		session.id, session.loadID = id, request.LoadID
		return SessionInfo{}, driver.LoadSession(ctx, id, address, spec, request.LoadID)
	}
	var info SessionInfo
	var err error
	override, ok := driver.(PromptOverrideResumptionDriver)
	switch {
	case id == "" && input == nil:
		info, err = driver.OpenSession(ctx, address, spec)
	case id == "":
		info, err = driver.(CreationDriver).OpenSessionWithInput(ctx, address, spec, *input)
	case request.OverridePrompt && ok:
		info, err = override.ResumeSessionWithPromptOverride(ctx, id, address, spec, input)
	case input == nil:
		info, err = driver.ResumeSession(ctx, id, address, spec)
	default:
		info, err = driver.(ResumptionDriver).ResumeSessionWithInput(ctx, id, address, spec, *input)
	}
	session.id, session.source = info.SessionID, info.Source
	if err != nil && info.SessionID == "" && errors.Is(err, ErrResourcesReleased) {
		session.end()
	}
	return info, err
}

func (session *driverSession) BindLoad(source events.Source) { session.source = source }

func (session *driverSession) Observation() SessionObservation {
	if owner, ok := session.driver.(interface {
		SessionObservation(string) SessionObservation
	}); ok {
		return owner.SessionObservation(session.id)
	}
	return nil
}

func (session *driverSession) Wait(ctx context.Context) error {
	if owner, ok := session.driver.(interface {
		WaitSession(context.Context, string, events.Source) error
	}); ok {
		return owner.WaitSession(ctx, session.id, session.source)
	}
	if observer, ok := session.driver.(SessionProcessLifecycle); ok {
		exited, err := observer.WaitSessionExit(ctx, session.id, session.source)
		if exited || err != nil {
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

func (session *driverSession) end() {
	session.once.Do(func() {
		close(session.done)
		if stream, ok := session.stream.(interface{ End(error) }); ok {
			stream.End(nil)
		}
	})
}

func (session *driverSession) Close(ctx context.Context) error {
	exited, _, err := CloseBoundSessionWithDelivery(ctx, session.driver, session.id, session.source)
	session.exited = session.exited || exited
	if err == nil || errors.Is(err, ErrResourcesReleased) {
		session.end()
	}
	return err
}

func (session *driverSession) Exited() bool { return session.exited }

func (session *driverSession) CancelHistoryLoad(ctx context.Context) error {
	var err error
	if driver, ok := session.driver.(HistoryLoadProcessLifecycle); ok {
		session.exited, err = driver.CancelHistoryLoadWithExit(ctx, session.id, session.loadID)
	} else {
		err = session.driver.CancelHistoryLoad(ctx, session.id, session.loadID)
	}
	if err == nil {
		session.end()
	}
	return err
}

func (session *driverSession) SendPrompt(ctx context.Context, input Input) (InputReceipt, error) {
	return session.driver.SendPrompt(ctx, session.id, input)
}

func (session *driverSession) Cancel(ctx context.Context) (CancelReceipt, error) {
	return session.driver.Cancel(ctx, session.id)
}

func (session *driverSession) AnswerInteraction(ctx context.Context, ref string, answer any) (Acceptance, error) {
	return session.driver.AnswerInteraction(ctx, session.id, ref, answer)
}

func (session *driverSession) PendingInteractions() ([]events.SessionEvent, bool, error) {
	if driver, ok := session.driver.(PendingInteractionDriver); ok {
		return driver.PendingInteractions(session.id, session.source)
	}
	return nil, false, nil
}

func (session *driverSession) Inject(ctx context.Context, input Input) (InjectReceipt, error) {
	if driver, ok := session.driver.(InjectDriver); ok {
		return driver.Inject(ctx, session.id, input)
	}
	return InjectReceipt{Acceptance: Acceptance{Sent: Bool(false)}}, UnsupportedOption("inject_unsupported", "Session does not support context injection")
}

func (session *driverSession) SetConfig(ctx context.Context, change ConfigChange) (ConfigReceipt, error) {
	if driver, ok := session.driver.(SessionConfigDriver); ok {
		return driver.SetSessionConfig(ctx, session.id, change)
	}
	return ConfigReceipt{Acceptance: Acceptance{Sent: Bool(false)}}, UnsupportedOption("session_config_unsupported", "Session does not support configuration")
}

func (session *driverSession) SetTitle(ctx context.Context, title string) error {
	if driver, ok := session.driver.(SessionTitleDriver); ok {
		return driver.SetSessionTitle(ctx, session.id, title)
	}
	return Unsupported()
}
