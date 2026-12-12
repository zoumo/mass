package claude

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"

	"github.com/zoumo/agent-sdk-go/agent"
	agentclaude "github.com/zoumo/agent-sdk-go/agent/claude"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/agentrelay"
)

type nativeLoad struct {
	id      string
	cancel  context.CancelFunc
	done    chan struct{}
	cleanup sync.Mutex
	s       *session
	unknown bool
	source  events.Source
	address runtime.Address
}

func (d *Driver) LoadSession(ctx context.Context, id string, address runtime.Address, spec runtime.SessionSpec, loadID string) (result error) {
	cwd := spec.Cwd
	read, cancel := context.WithCancel(ctx)
	h := &nativeLoad{
		id:      loadID,
		cancel:  cancel,
		done:    make(chan struct{}),
		source:  events.NewSource(),
		address: address,
	}
	d.mu.Lock()
	if !d.started || d.stopped || d.stopping || d.sessions[id] != nil || d.loads[id] != nil || len(d.sessions)+d.opening >= 128 {
		d.mu.Unlock()
		cancel()
		return runtime.FailedPrecondition("load unavailable")
	}
	if d.loads == nil {
		d.loads = map[string]*nativeLoad{}
	}
	d.loads[id] = h
	d.opening++
	d.loading++
	d.mu.Unlock()
	defer func() {
		if result != nil {
			phase := "failed"
			if errors.Is(result, context.Canceled) {
				phase = "canceled"
			}
			_ = d.sendLoadControl(context.WithoutCancel(ctx), h, id, phase, nil)
		}
		d.mu.Lock()
		d.opening--
		d.loading--
		d.mu.Unlock()
		cancel()
		close(h.done)
	}()

	if !filepath.IsAbs(cwd) {
		return runtime.InvalidArgument("absolute cwd required")
	}
	if len(spec.AdditionalDirs) > 0 {
		return runtime.UnsupportedOption("additional_dirs_unsupported", "Claude runtime does not support additional directories")
	}
	if err := spec.SDKOpenOptions().Validate(); err != nil {
		return agentrelay.MapError(err)
	}
	if err := d.vault.Check(); err != nil {
		return err
	}
	replay, ok := d.provider.(agent.ReplayCore)
	if !ok {
		return runtime.Unsupported()
	}
	mcpConfig, err := claudeMCPServers(spec.MCPServers, d.environment)
	if err != nil {
		return err
	}
	h.unknown = true
	openOptions := sessionOpenOptions(spec, mcpConfig)
	native, err := replay.ResumeWithReplay(read, agent.ResumeOptions{
		SessionID:   id,
		OpenOptions: openOptions,
	})
	if err != nil {
		h.unknown = failedNativeCleanup(err)
		return mapClaudeError(err)
	}
	if native == nil {
		return errors.New("resume returned no native session")
	}
	if native.ID() != id {
		cleanup := native.Close(context.WithoutCancel(ctx))
		h.unknown = cleanup != nil
		return errors.Join(&runtime.OperationError{
			Code:    "native_rejected",
			Reason:  "resume_identity_mismatch",
			Message: "Claude resumed a different native session",
		}, mapClaudeError(cleanup))
	}
	s := &session{native: native, process: sessionLocalProcess(native), address: address, source: h.source}
	d.mu.Lock()
	if d.sessions[id] != nil {
		d.mu.Unlock()
		cleanup := native.Close(context.WithoutCancel(ctx))
		h.unknown = cleanup != nil
		return errors.Join(errors.New("duplicate native identity"), mapClaudeError(cleanup))
	}
	d.sessions[id] = s
	h.s = s
	d.mu.Unlock()
	h.unknown = false
	source := native.ReplaySource()
	var evidence agentclaude.HistorySource
	if source.SessionID != id || source.Scope != agent.HistoryMainSession || json.Unmarshal(source.Native, &evidence) != nil ||
		evidence.ID != id || !runtime.EqualNativePath(evidence.Cwd, cwd) || !filepath.IsAbs(evidence.Path) {
		return errors.New("missing or mismatched Claude history source")
	}
	// Open and load share the same recovery record for this Session.
	if err := d.vault.Save(id, address, spec, map[string]string{"id": evidence.ID, "cwd": cwd}); err != nil {
		return err
	}

	resumed := &events.ResumedSession{
		SessionID:      id,
		Capabilities:   native.Capabilities(),
		EffectiveTools: native.EffectiveTools(),
	}
	if err := d.sendLoadControl(read, h, id, "started", resumed); err != nil {
		return err
	}
	if err := d.startRelay(s, &agentrelay.ReplayConfig{
		Context:       read,
		LoadID:        loadID,
		KeepNativeRaw: true,
		Complete: func(ctx context.Context) error {
			d.mu.Lock()
			bound := d.sessions[id] == s && !d.stopping && !d.stopped
			d.mu.Unlock()
			s.mu.Lock()
			healthy := s.err == nil && !s.closing
			s.mu.Unlock()
			if !bound || !healthy || agentrelay.SessionEnded(ctx, native) {
				return errors.New("resumed binding became unsettled")
			}
			return d.sendLoadControl(ctx, h, id, "native_completed", resumed)
		},
	}); err != nil {
		if cleanup := s.arcClose(ctx); cleanup != nil {
			return errors.Join(err, cleanup)
		}
		d.mu.Lock()
		if d.sessions[id] == s {
			delete(d.sessions, id)
		}
		d.mu.Unlock()
		h.s = nil
		h.unknown = false
		return err
	}

	return s.relay.WaitReplay()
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
	_, err := d.CancelHistoryLoadWithExit(ctx, id, loadID)
	return err
}

func (d *Driver) CancelHistoryLoadWithExit(ctx context.Context, id, loadID string) (bool, error) {
	d.mu.Lock()
	h := d.loads[id]
	d.mu.Unlock()
	if h == nil || h.id != loadID {
		return false, runtime.FailedPrecondition("original native load unavailable")
	}
	h.cancel()
	select {
	case <-h.done:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	h.cleanup.Lock()
	defer h.cleanup.Unlock()
	if h.unknown {
		return false, errors.New("native resume outcome unknown; original ownership retained")
	}
	if h.s == nil {
		return false, nil
	}
	return runtime.CloseBoundSessionWithExit(ctx, d, id, h.source)
}
