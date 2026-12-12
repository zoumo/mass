package codex

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"

	"github.com/zoumo/agent-sdk-go/agent"
	agentcodex "github.com/zoumo/agent-sdk-go/agent/codex"
	sdk "github.com/zoumo/agent-sdk-go/client/codex"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/agentrelay"
)

// The read lifetime is separate from the retained SDK Session lifetime.
// Neither a read completion nor ending its context closes a successful resume.
type nativeLoad struct {
	id            string
	cancel        context.CancelFunc
	done          chan struct{}
	cleanup       sync.Mutex
	source        events.Source
	address       runtime.Address
	s             *session
	native        agent.Session
	resumeUnknown bool
}

func (d *Driver) LoadSession(ctx context.Context, id string, a runtime.Address, spec runtime.SessionSpec, loadID string) (result error) {
	cwd := spec.Cwd
	readCtx, cancel := context.WithCancel(ctx)
	h := &nativeLoad{id: loadID, cancel: cancel, done: make(chan struct{}), source: events.NewSource(), address: a}
	d.mu.Lock()
	if !d.providerReady || d.stopped || d.stopping || d.sessions[id] != nil || d.loads[id] != nil || len(d.sessions)+d.opening >= 128 {
		d.mu.Unlock()
		cancel()
		return runtime.FailedPrecondition("load unavailable")
	}
	if d.loads == nil {
		d.loads = map[string]*nativeLoad{}
	}
	d.loads[id] = h
	d.opening++
	provider := d.provider
	d.mu.Unlock()
	defer func() {
		if result != nil {
			phase := "failed"
			if errors.Is(result, context.Canceled) {
				phase = "canceled"
			}
			_ = d.sendLoadControl(d.life, h, id, phase, nil)
		}
		d.mu.Lock()
		d.opening--
		d.mu.Unlock()
		cancel()
		close(h.done)
	}()

	replay, ok := provider.(agent.ReplayCore)
	if !ok {
		return runtime.Unsupported()
	}
	if !filepath.IsAbs(cwd) {
		return runtime.InvalidArgument("absolute cwd required")
	}
	if err := readCtx.Err(); err != nil {
		return err
	}
	openOptions := spec.SDKOpenOptions()
	if err := openOptions.Validate(); err != nil {
		return agentrelay.MapError(err)
	}
	if err := d.vault.Check(); err != nil {
		return err
	}
	if len(spec.AdditionalDirs) > 0 {
		return runtime.UnsupportedOption("additional_dirs_unsupported", "Additional directories are not supported by this Codex runtime")
	}
	mcpServers, err := codexMCPServers(spec.MCPServers, d.environment)
	if err != nil {
		return err
	}
	if err := readCtx.Err(); err != nil {
		return err
	}
	// Once dispatched, a missing resume response cannot prove native release.
	h.resumeUnknown = true
	openOptions.Cwd = cwd
	openOptions.MCPServers = mcpServers
	native, err := replay.ResumeWithReplay(readCtx, agent.ResumeOptions{
		SessionID:   id,
		OpenOptions: openOptions,
	})
	if err != nil {
		h.resumeUnknown = resumeOutcomeUnknown(err)
		if agent.CodeOf(err) == "" && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return err
		}
		return agentrelay.MapError(err)
	}
	if native == nil {
		return errors.New("resume returned no native session")
	}
	h.native = native
	h.resumeUnknown = false

	if native.ID() != id {
		return errors.New("missing or mismatched resumed history binding")
	}
	source := native.ReplaySource()
	var evidence agentcodex.HistorySource
	if source.SessionID != id || source.Scope != agent.HistoryMainSession || json.Unmarshal(source.Native, &evidence) != nil {
		return errors.New("missing or mismatched Codex history source")
	}
	if err := validateOpenedThread(evidence.Thread, id, cwd); err != nil {
		return err
	}
	if err := d.vault.Save(id, a, spec, evidence.Thread); err != nil {
		return err
	}
	resumed := &events.ResumedSession{
		SessionID:      id,
		Capabilities:   native.Capabilities(),
		EffectiveTools: native.EffectiveTools(),
	}
	if err := d.sendLoadControl(readCtx, h, id, "started", resumed); err != nil {
		return err
	}

	s, err := d.bindSession(native, a, h.source, &agentrelay.ReplayConfig{
		Context: readCtx,
		LoadID:  loadID,
		Complete: func(ctx context.Context) error {
			d.mu.Lock()
			s := d.sessions[id]
			healthy := s != nil && s.source.SameRun(h.source) && !s.closing.Load() && !d.stopping && !d.stopped
			d.mu.Unlock()
			if !healthy || agentrelay.SessionEnded(ctx, native) {
				return errors.New("resumed binding became unsettled")
			}
			return d.sendLoadControl(ctx, h, id, "native_completed", resumed)
		},
	})
	if err != nil {
		return err
	}
	h.s = s
	return s.relay.WaitReplay()
}

func resumeOutcomeUnknown(err error) bool {
	if agent.CodeOf(err) == agent.ErrorOutcomeUnknown {
		return true
	}
	var call *sdk.CallError
	return errors.As(err, &call) && call.Dispatch == sdk.OutcomeUnknown
}

func (h *nativeLoad) route(id string) events.StreamRoute {
	return events.StreamRoute{Namespace: h.address.Namespace, SessionName: h.address.SessionName, SessionID: id, Source: h.source}
}

func (d *Driver) sendLoadControl(ctx context.Context, h *nativeLoad, id, phase string, resumed *events.ResumedSession) error {
	return d.pipe.SendLoadControl(ctx, events.LoadControl{
		StreamRoute: h.route(id),
		LoadID:      h.id, Phase: phase, ResumedSession: resumed,
	})
}

func (d *Driver) CancelHistoryLoad(ctx context.Context, id, loadID string) error {
	d.mu.Lock()
	h := d.loads[id]
	d.mu.Unlock()
	if h == nil || h.id != loadID {
		return runtime.FailedPrecondition("original native load unavailable")
	}
	h.cancel()
	select {
	case <-h.done:
	case <-ctx.Done():
		return ctx.Err()
	}
	h.cleanup.Lock()
	defer h.cleanup.Unlock()
	d.mu.Lock()
	unknown := h.resumeUnknown
	s := h.s
	native := h.native
	d.mu.Unlock()
	if process := runtime.ExitedRuntimeProcess(ctx, d); process != nil {
		if err := process.WaitRelease(ctx); err != nil {
			return err
		}
		if s != nil {
			return d.CloseSession(ctx, id)
		}
		return d.pipe.FlushSession(ctx, h.address.Namespace, h.address.SessionName)
	}
	if unknown {
		return errors.New("native resume outcome unknown; original ownership retained")
	}
	if s != nil {
		return d.CloseSession(ctx, id)
	}
	if native == nil {
		return nil
	}
	if err := native.Close(context.WithoutCancel(ctx)); err != nil {
		return agentrelay.MapError(err)
	}
	return nil
}
