package agentrelay

import (
	"context"
	"errors"
	"sync"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

type Options struct {
	SharedConnection  bool
	Validate          func(runtime.Input) error
	Prepare           func(runtime.SessionSpec, *agent.OpenOptions) error
	PrepareAttachment func(context.Context, runtime.OpenRequest, *agent.OpenOptions) error
	LocalWorkspace    *LocalWorkspace
	Override          func(context.Context, agent.ResumeOptions) (agent.Session, error)
	KeepNativeRaw     bool
	ClaudeReceipts    bool
}

type Core struct {
	provider         agent.Core
	options          Options
	mu               sync.Mutex
	started, stopped bool
	stopErr          error
	caps             agent.Capabilities
	owners           int
}

func NewCore(provider agent.Core, options Options) *Core {
	return &Core{provider: provider, options: options}
}

func (core *Core) Start(ctx context.Context) (agent.Capabilities, error) {
	core.mu.Lock()
	defer core.mu.Unlock()
	if core.stopped {
		return agent.Capabilities{}, errors.New("core stopped")
	}
	if !core.started {
		caps, err := core.provider.Start(ctx)
		if err != nil {
			return agent.Capabilities{}, MapError(err)
		}
		core.started = true
		core.caps = caps
	}
	return core.caps.Clone(), nil
}

func (core *Core) SetSessionArchived(ctx context.Context, id string, archived bool) error {
	archiver, ok := core.provider.(agent.SessionArchiver)
	if !ok {
		return nil
	}
	if archived {
		_, err := archiver.ArchiveSession(ctx, id)
		return MapError(err)
	}
	_, err := archiver.UnarchiveSession(ctx, id)
	return MapError(err)
}

func (core *Core) ListModels(ctx context.Context, options agent.ListModelsOptions) (agent.ModelCatalog, error) {
	if err := ctx.Err(); err != nil {
		return agent.ModelCatalog{}, err
	}
	lister, ok := core.provider.(agent.ModelLister)
	if !ok {
		return agent.ModelCatalog{}, runtime.UnsupportedOption(agent.ErrorReasonListModelsUnsupported, "Runtime does not support listing models")
	}
	catalog, err := lister.ListModels(ctx, options)
	if _, classified := errors.AsType[*agent.Error](err); !classified &&
		(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return agent.ModelCatalog{}, err
	}
	return catalog, MapError(err)
}

func (core *Core) Wait(ctx context.Context) error { return core.provider.Wait(ctx) }

func localProcess(value any) (agent.LocalProcess, bool) {
	if owner, ok := value.(agent.LocalProcessOwner); ok {
		return owner.LocalProcess()
	}
	return nil, false
}

func (core *Core) LocalProcess() (agent.LocalProcess, bool) { return localProcess(core.provider) }

func (core *Core) ValidateInitialInput(input runtime.Input) error {
	return core.options.Validate(input)
}

func (core *Core) NewSession(address runtime.Address) runtime.Session {
	return &Session{core: core, address: address, source: events.NewSource(), pipe: events.NewEventPipe(64), opened: make(chan struct{}), ready: make(chan struct{})}
}

func (core *Core) acquire() error {
	core.mu.Lock()
	defer core.mu.Unlock()
	if core.stopped || !core.started {
		return runtime.ErrResumeUnavailable
	}
	if core.owners >= 128 {
		return runtime.ErrResumeCapacity
	}
	core.owners++
	return nil
}

func (core *Core) release() { core.mu.Lock(); core.owners--; core.mu.Unlock() }

func (core *Core) Stop(ctx context.Context) error {
	core.mu.Lock()
	defer core.mu.Unlock()
	if core.stopped {
		return core.stopErr
	}
	if core.owners != 0 {
		return errors.New("close sessions before stopping")
	}
	err := core.provider.Stop(context.WithoutCancel(ctx))
	if StopRejected(err) {
		return MapError(err)
	}
	core.stopped = true
	core.stopErr = MapError(err)
	return core.stopErr
}
