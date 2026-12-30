package agentrelay

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/zoumo/agent-sdk-go/agent"
	"go.opentelemetry.io/otel/attribute"

	"github.com/zoumo/mass/massd/internal/closetrace"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

type Session struct {
	core               *Core
	address            runtime.Address
	source             events.Source
	pipe               *events.EventPipe
	interactions       Interactions
	started            atomic.Bool
	closing            atomic.Bool
	nativeCloseStarted atomic.Bool
	opened, ready      chan struct{}
	native             agent.Session
	relay              *Relay
	unknown, owned     bool
	closeMu            sync.Mutex
	closeOnce          sync.Once
	closeErr           error
	submitMu           sync.Mutex
}

func (session *Session) Events() events.Stream { return session.pipe }

func (session *Session) Status() agent.SessionStatus {
	select {
	case <-session.ready:
		if session.native != nil {
			return session.native.Status()
		}
	default:
	}
	return (agent.SessionStatus{}).Clone()
}

func (session *Session) LocalProcess() (agent.LocalProcess, bool) {
	select {
	case <-session.ready:
		return localProcess(session.native)
	default:
		return nil, false
	}
}

func await(ctx context.Context, done <-chan struct{}) error {
	select {
	case <-done:
		return nil
	default:
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (session *Session) Wait(ctx context.Context) error {
	if err := await(ctx, session.ready); err != nil {
		return err
	}
	if session.native == nil {
		return runtime.ErrSessionUnavailable
	}
	return session.native.Wait(ctx)
}

func (session *Session) Open(ctx context.Context, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	if !session.started.CompareAndSwap(false, true) {
		return runtime.SessionInfo{}, runtime.FailedPrecondition("session already opened")
	}
	defer close(session.opened)
	info, err := session.open(ctx, request)
	if session.native == nil {
		close(session.ready)
	}
	if err != nil && session.native == nil {
		if !session.unknown {
			session.release()
			err = errors.Join(runtime.ErrResourcesReleased, err)
		} else if session.core.options.SharedConnection {
			session.release()
		}
	}
	return info, err
}

func (session *Session) open(ctx context.Context, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	var info runtime.SessionInfo
	spec, core := request.Spec, session.core
	if request.LoadID != "" && (request.ResumeID == "" || request.InitialInput != nil || request.OverridePrompt) {
		return info, runtime.InvalidArgument("invalid replay request")
	}
	if request.ResumeID != "" && request.InitialInput != nil {
		return info, runtime.InvalidArgument("resume input requires a committed session")
	}
	if request.OverridePrompt && request.ResumeID == "" {
		return info, runtime.InvalidArgument("missing resume identity")
	}
	if err := ctx.Err(); err != nil {
		return info, err
	}
	if request.InitialInput != nil {
		if err := core.options.Validate(*request.InitialInput); err != nil {
			return info, err
		}
	}
	options := spec.SDKOpenOptions()
	if err := options.Validate(); err != nil {
		return info, MapError(err)
	}
	if !filepath.IsAbs(spec.Cwd) {
		return info, runtime.InvalidArgument("absolute cwd required")
	}
	if len(spec.AdditionalDirs) > 0 {
		return info, runtime.UnsupportedOption("additional_dirs_unsupported", "Additional directories are not supported by this runtime")
	}
	if err := core.options.Prepare(spec, &options); err != nil {
		return info, err
	}
	if err := core.acquire(); err != nil {
		return info, err
	}
	session.owned = true
	var localCwd string
	if workspace := core.options.LocalWorkspace; workspace != nil {
		var err error
		localCwd, err = workspace.prepare(request, &options)
		if err != nil {
			return info, err
		}
	}
	if prepare := core.options.PrepareAttachment; prepare != nil {
		if err := prepare(ctx, request, &options); err != nil {
			return info, err
		}
	}
	resume := agent.ResumeOptions{
		SessionID:   request.ResumeID,
		OpenOptions: options,
	}
	var native agent.Session
	var err error
	dispatch := ctx
	if core.options.SharedConnection && request.LoadID == "" {
		dispatch = context.WithoutCancel(ctx)
	}
	switch {
	case request.LoadID != "":
		provider, ok := core.provider.(agent.ReplayCore)
		if !ok {
			return info, runtime.Unsupported()
		}
		native, err = provider.ResumeWithReplay(ctx, resume)
	case request.ResumeID == "":
		native, err = core.provider.Open(dispatch, options)
	case request.OverridePrompt && core.options.Override != nil:
		native, err = core.options.Override(dispatch, resume)
	case request.RecoverHistory:
		if provider, ok := core.provider.(agent.CoverageCore); ok {
			native, err = provider.ResumeWithCoverage(dispatch, agent.RecoveryOptions{ResumeOptions: resume, Anchor: request.HistoryAnchor})
		} else {
			native, err = core.provider.Resume(dispatch, resume)
		}
	default:
		native, err = core.provider.Resume(dispatch, resume)
	}
	if err != nil {
		failure, recorded := errors.AsType[*agent.OpenFailure](err)
		session.unknown = !recorded || !failure.Released
		mapped := MapError(err)
		if recorded && failure.RecoveryMaterialMissing {
			mapped = errors.Join(runtime.ErrRecoveryMaterialMissing, mapped)
		}
		return info, mapped
	}
	if native == nil {
		session.unknown = true
		return info, runtime.Unavailable("missing_session")
	}
	session.native = native
	close(session.ready)
	id := native.ID()
	if id == "" || request.ResumeID != "" && id != request.ResumeID {
		cause := &runtime.OperationError{Code: "native_rejected", Reason: "resume_identity_mismatch", Message: "Agent returned a different session"}
		if cleanup := session.closeNative(ctx); cleanup != nil {
			return info, errors.Join(cause, cleanup)
		}
		session.release()
		return info, errors.Join(runtime.ErrResourcesReleased, cause)
	}
	info = runtime.SessionInfo{SessionID: id, LocalCwd: localCwd, Source: session.source, Capabilities: native.Capabilities(), EffectiveTools: native.EffectiveTools()}
	if recovered, ok := native.(agent.RecoverableSession); ok {
		report := recovered.Coverage()
		info.HistoryCoverage = &report
	} else if request.ResumeID != "" && request.RecoverHistory && request.LoadID == "" {
		info.HistoryCoverage = &agent.HistoryCoverageReport{
			Status: agent.HistoryCoverageUnknown, GapReason: "delivery_boundary_unverified",
		}
	}
	var replay *ReplayConfig
	if request.LoadID != "" {
		source := native.(agent.ReplaySession).ReplaySource()
		if source.SessionID != id || source.Scope != agent.HistoryMainSession {
			return info, runtime.FailedPrecondition("history source mismatch")
		}
		route := events.StreamRoute{Namespace: session.address.Namespace, SessionName: session.address.SessionName, SessionID: id, Source: session.source}
		control := events.LoadControl{StreamRoute: route, LoadID: request.LoadID, Phase: "started", ResumedSession: &events.ResumedSession{
			SessionID: id, LocalCwd: info.LocalCwd, Capabilities: info.Capabilities, EffectiveTools: info.EffectiveTools,
		}}
		if err := session.pipe.SendLoadControl(ctx, control); err != nil {
			return info, err
		}
		replay = &ReplayConfig{Context: ctx, LoadID: request.LoadID, KeepNativeRaw: core.options.KeepNativeRaw, Complete: func(ctx context.Context) error {
			if SessionEnded(ctx, native) {
				return runtime.FailedPrecondition("resumed session ended")
			}
			control.Phase = "native_completed"
			return session.pipe.SendLoadControl(ctx, control)
		}}
	}
	relay, err := Start(context.WithoutCancel(ctx), Config{Session: native, Address: session.address, Source: session.source, Interactions: &session.interactions, Replay: replay, ExpectedEOF: session.closing.Load, Sink: session.pipe.Send})
	if err != nil {
		return info, err
	}
	session.relay = relay
	go func() { <-relay.Done(); session.pipe.End(relay.StreamError()) }()
	if replay != nil {
		return info, relay.WaitReplay()
	}
	if request.InitialInput == nil {
		return info, nil
	}
	if err := ctx.Err(); err != nil {
		return info, err
	}
	receipt, err := session.submit(context.WithoutCancel(ctx), *request.InitialInput)
	if err != nil {
		return info, err
	}
	if receipt.Result == agent.InputNotApplied {
		return info, errors.Join(runtime.ErrFailedPrecondition, runtime.ErrWorkUnsettled)
	}
	info.InitialInputReceipt = &receipt
	return info, nil
}

func (session *Session) release() {
	session.pipe.End(session.relay.StreamError())
	if session.owned {
		session.core.release()
		session.owned = false
	}
}

func (session *Session) CancelHistoryLoad(ctx context.Context) error { return session.Close(ctx) }

// NativeCloseInitiated reports whether native close/release succeeded and
// subsequent stream EOF or Wait completion belongs to that shutdown.
func (session *Session) NativeCloseInitiated() bool {
	return session.nativeCloseStarted.Load()
}

type nativeCloseInitiatedError struct {
	cause error
}

func (e nativeCloseInitiatedError) Error() string { return e.cause.Error() }
func (e nativeCloseInitiatedError) Unwrap() []error {
	return []error{runtime.ErrNativeCloseInitiated, e.cause}
}

func (session *Session) markCloseStage(err error) error {
	if err != nil && session.nativeCloseStarted.Load() {
		return nativeCloseInitiatedError{cause: err}
	}
	return err
}

func (session *Session) closeNative(ctx context.Context) error {
	session.closing.Store(true)
	process := runtime.ExitedRuntimeProcess(ctx, session.core)
	local, _ := localProcess(session.native)
	if local != nil && runtime.ProcessExitedUnexpectedly(ctx, local) {
		process = local
	}
	if process == nil && session.native != nil {
		session.closeOnce.Do(func() {
			session.closeErr = MapError(session.native.Close(context.WithoutCancel(ctx)))
			if session.closeErr == nil {
				session.nativeCloseStarted.Store(true)
			}
		})
		process = local
		if process == nil && session.closeErr != nil {
			process = runtime.ExitedRuntimeProcess(ctx, session.core)
		}
	}
	if process != nil {
		if err := process.WaitRelease(ctx); err != nil {
			return errors.Join(session.closeErr, err)
		}
		if local == nil {
			session.closeErr = nil
		}
		session.nativeCloseStarted.Store(true)
		return nil
	}
	if session.unknown {
		return runtime.Unavailable("session_release_unconfirmed")
	}
	if session.closeErr == nil {
		session.nativeCloseStarted.Store(true)
	}
	return session.closeErr
}

func (session *Session) Close(ctx context.Context) error {
	if err := await(ctx, session.opened); err != nil {
		return err
	}
	session.closeMu.Lock()
	defer session.closeMu.Unlock()
	if session.owned || session.unknown {
		finish := closetrace.Start(ctx, "native_release")
		err := session.closeNative(ctx)
		closetrace.NativeReleased(ctx, err == nil)
		finish(err, attribute.Bool("native_released", err == nil))
		if err != nil {
			return session.markCloseStage(err)
		}
		if session.relay != nil {
			finish = closetrace.Start(ctx, "session_relay")
			if err := await(ctx, session.relay.Done()); err != nil {
				finish(err, attribute.String("relay_result", "unknown"))
				return session.markCloseStage(err)
			}
			result := "no_error_reported"
			if session.relay.Err() != nil {
				result = "error_reported"
			}
			finish(session.relay.Err(), attribute.String("relay_result", result))
			if err := session.relay.DeliveryErr(); err != nil {
				return session.markCloseStage(err)
			}
		}
		finish = closetrace.Start(ctx, "session_route_ack")
		err = session.pipe.Flush(ctx)
		finish(err)
		if err != nil {
			return session.markCloseStage(err)
		}
		session.unknown = false
		session.release()
	}
	if session.closeErr != nil {
		return errors.Join(runtime.ErrResourcesReleased, session.closeErr)
	}
	return nil
}
