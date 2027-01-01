package service

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

const handoffCatalogBudget = 3 * time.Second

func sameSessionRoute(before, after resource.Session) bool {
	return sameSessionIdentity(before.Metadata, after) &&
		before.Recovery.Route == after.Recovery.Route &&
		before.Spec.RuntimeRef == after.Spec.RuntimeRef &&
		before.Recovery.RuntimeUID == after.Recovery.RuntimeUID &&
		before.Status.NativeID == after.Status.NativeID
}

func (s *Service) HandoffSessionV7(ctx context.Context, ref resource.SessionRef, target resource.SessionHandoffTarget) (resource.SessionHandoffResult, error) {
	if ref.SessionID != "" {
		return resource.SessionHandoffResult{}, runtime.InvalidArgument("internal Session ID is not a v7 reference")
	}
	if err := ctx.Err(); err != nil {
		return resource.SessionHandoffResult{}, err
	}
	if !validName(target.RuntimeRef) {
		return resource.SessionHandoffResult{}, runtime.InvalidArgument("handoff requires a target runtimeRef")
	}
	if err := (&runtime.InitialSessionConfig{Model: target.Model, Effort: target.Effort}).Validate(); err != nil {
		return resource.SessionHandoffResult{}, err
	}
	original, err := s.readSession(ref)
	if err != nil {
		return resource.SessionHandoffResult{}, err
	}
	return awaitSessionLifecycle(ctx, func(owner context.Context) (resource.SessionHandoffResult, error) {
		select {
		case s.resumeSlots <- struct{}{}:
		default:
			return resource.SessionHandoffResult{}, resumeCapacityExceeded()
		}
		defer func() { <-s.resumeSlots }()
		return s.handoffSession(owner, original, target)
	})
}

func (s *Service) handoffSession(ctx context.Context, original resource.Session, target resource.SessionHandoffTarget) (result resource.SessionHandoffResult, resultErr error) {
	ctx, span := s.telemetry.start(ctx, "mass.session.handoff")
	defer func() { finishOperation(span, resultErr, "") }()
	var retired handoffSource
	var sourceUnconfirmed bool
	defer func() {
		if resultErr != nil {
			return
		}
		cleanup := s.stopHandoffSource(ctx, retired)
		if sourceUnconfirmed {
			cleanup = "unconfirmed"
		}
		result.Warnings = appendSourceCleanupWarning(result.Warnings, cleanup)
	}()
	id := original.Status.SessionID
	unlock, err := s.sessionOperation(id)
	if err != nil {
		return resource.SessionHandoffResult{}, err
	}
	defer unlock()
	ref := resource.SessionRef{SessionID: id}
	current, err := s.meta.GetSession(ref)
	if err != nil {
		return resource.SessionHandoffResult{}, err
	}
	if !sameSessionRoute(original, current) || original.Metadata.Generation != current.Metadata.Generation {
		return resource.SessionHandoffResult{}, handoffConflict()
	}
	if err := rejectIncompleteLegacyLoad(current); err != nil {
		return resource.SessionHandoffResult{}, err
	}
	if current.Spec.Archived || current.Metadata.Annotations[resource.ManagedBindingAnnotation] != "" ||
		current.Status.State == "closing" || current.Status.State == "opening" {
		return resource.SessionHandoffResult{}, runtime.FailedPrecondition("handoff requires an unmanaged, unarchived session with no unsettled lifecycle operation")
	}
	address := runtime.Address{Namespace: current.Metadata.Namespace, SessionName: current.Metadata.Name}
	key := addressKey(address)
	s.mu.Lock()
	source := s.runs[current.Spec.RuntimeRef]
	unsettled := source != nil && (source.pending[key] != nil || source.stopping)
	s.mu.Unlock()
	if unsettled {
		return resource.SessionHandoffResult{}, runtime.FailedPrecondition("source has an unsettled lifecycle operation")
	}
	targetRuntime, err := s.meta.GetRuntime(target.RuntimeRef)
	if err != nil {
		return resource.SessionHandoffResult{}, err
	}
	if targetRuntime.Spec.Type != "codex" && targetRuntime.Spec.Type != "claude" {
		return resource.SessionHandoffResult{}, runtime.Unsupported()
	}
	_, run, err := s.startRuntime(ctx, target.RuntimeRef)
	if err != nil {
		return resource.SessionHandoffResult{}, err
	}
	if run == nil || run.runtimeUID != targetRuntime.Metadata.UID || run.generation != targetRuntime.Metadata.Generation {
		return resource.SessionHandoffResult{}, handoffConflict()
	}

	run.admission.RLock()
	defer run.admission.RUnlock()
	s.mu.Lock()
	active := !s.closing && s.runs[target.RuntimeRef] == run && run.started && !run.stopping && run.admissionError() == nil
	s.mu.Unlock()
	if !active {
		return resource.SessionHandoffResult{}, handoffConflict()
	}
	spec := runtime.SessionSpec{Cwd: current.Spec.Cwd, DisableNativeEvents: current.Spec.DisableNativeEvents}
	if target.Model != "" || target.Effort != "" {
		config := runtime.InitialSessionConfig{Model: target.Model, Effort: target.Effort}
		spec.Config = &config
		if err := validateHandoffConfig(ctx, run, config); err != nil {
			return resource.SessionHandoffResult{}, err
		}
	}

	s.mu.Lock()
	existing := run.lanes[id]
	sameRuntimeSource := current.Spec.RuntimeRef == target.RuntimeRef && existing != nil &&
		!existing.parked && existing.route == current.Recovery.Route
	if s.closing || s.runs[target.RuntimeRef] != run || run.stopping || run.admissionError() != nil ||
		run.pending[key] != nil || len(run.pending)+len(run.lanes)+len(run.retired) >= queueCapacity ||
		existing != nil && !sameRuntimeSource {
		s.mu.Unlock()
		return resource.SessionHandoffResult{}, handoffConflict()
	}
	s.mu.Unlock()

	resolved, err := s.resolveSessionSpec(run, spec, true)
	if err != nil {
		return resource.SessionHandoffResult{}, err
	}
	spec.Config = resolved.Config
	nativeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	op := &opening{handoff: true, buffering: true, address: address, requested: current, done: make(chan struct{}), cancel: cancel}
	s.mu.Lock()
	if s.closing || run.stopping || run.pending[key] != nil {
		s.mu.Unlock()
		return resource.SessionHandoffResult{}, handoffConflict()
	}
	run.pending[key] = op
	s.mu.Unlock()
	defer op.finish()
	binding := s.bindOpening(nativeCtx, run, op)
	native, err := binding.Open(nativeCtx, runtime.OpenRequest{
		Spec: resolved, ExpectedLocalCwd: current.Recovery.LocalCwd, RequireLocalCwd: true,
	})
	s.mu.Lock()
	op.native = native
	s.mu.Unlock()
	if err != nil {
		return resource.SessionHandoffResult{}, errors.Join(err, s.discardHandoffOpening(ctx, run, op, errors.Is(err, runtime.ErrResourcesReleased)))
	}
	if resource.ValidateSessionID(native.SessionID) != nil || !native.Source.SameRun(native.Source) {
		return resource.SessionHandoffResult{}, errors.Join(handoffConflict(), s.discardHandoffOpening(ctx, run, op, false))
	}

	state := binding.openingState(native.Source)
	window, _, historyErr := s.handoffWindow(current, native.SessionID, 0)
	var warnings []resource.SessionWarning
	if historyErr != nil {
		warnings = append(warnings, resource.SessionWarning{
			Code: resource.SessionWarningHistoryUnavailable, Message: "Continuation history is unavailable",
		})
	}

	s.mu.Lock()
	if source := s.runs[current.Spec.RuntimeRef]; source != nil {
		if old := source.lanes[id]; old != nil {
			retired = handoffSource{run: source, lane: old, route: old.route}
		}
	}
	savedSession, activated, failure := s.commitHandoff(ref, current, target, run, existing, op, native, spec, state, window)
	if failure == nil {
		if retired.lane == nil {
			sourceUnconfirmed = !savedSession.Recovery.Retired[current.Recovery.Route].ReleaseConfirmed
		}
		s.scheduleIdleLocked(ctx, run, activated)
	}
	s.mu.Unlock()
	if failure != nil {
		readback, err := s.meta.GetSession(ref)
		if err != nil && !errors.Is(err, store.ErrNotFound) || readback.Recovery.Route > current.Recovery.Route {
			return resource.SessionHandoffResult{}, errors.Join(unknownOutcome("handoff_commit_unconfirmed", "Target commit could not be read back; inspect the Session before acting"), failure, err)
		}
		failure = errors.Join(failure, s.discardHandoffOpening(ctx, run, op, false))
		return resource.SessionHandoffResult{}, failure
	}
	go s.process(context.WithoutCancel(ctx), run, activated)
	s.watchSession(context.WithoutCancel(ctx), run, activated, id, native.Source)
	return resource.SessionHandoffResult{Session: savedSession, Warnings: warnings}, nil
}

func appendSourceCleanupWarning(warnings []resource.SessionWarning, cleanup string) []resource.SessionWarning {
	if cleanup != "unconfirmed" {
		return warnings
	}
	return append(warnings, resource.SessionWarning{
		Code: resource.SessionWarningSourceCleanupUnconfirmed, Message: "Source cleanup could not be confirmed; the source may still be running",
	})
}

type modelEffortEvidence interface {
	ModelEffortUnsupported(context.Context, string, string) bool
}

func validateHandoffConfig(ctx context.Context, run *runBinding, config runtime.InitialSessionConfig) error {
	query, cancel := context.WithTimeout(ctx, handoffCatalogBudget)
	defer cancel()
	catalog, err := listBoundRuntimeModels(query, run, false)
	if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	if err != nil || catalog.Status != resource.RuntimeModelsAvailable {
		return err
	}
	for _, model := range catalog.Models {
		if config.Model != "" && model.ID == config.Model || config.Model == "" && model.IsDefault {
			if config.Effort == "" || config.Effort == model.DefaultReasoningEffort ||
				slices.ContainsFunc(model.ReasoningEfforts, func(effort agent.ReasoningEffort) bool { return effort.ID == config.Effort }) {
				return nil
			}
			if len(model.ReasoningEfforts) == 0 {
				evidence, ok := run.core.(modelEffortEvidence)
				if !ok || !evidence.ModelEffortUnsupported(query, model.ID, config.Effort) {
					return ctx.Err()
				}
			}
			return runtime.UnsupportedOption("handoff_effort_unsupported", "Effort is not supported by the target model")
		}
	}
	if config.Model != "" {
		return runtime.UnsupportedOption("handoff_model_unlisted", "Model is not in the target Runtime catalog")
	}
	return nil
}

func handoffConflict() error {
	return &runtime.OperationError{Code: "conflict", Reason: "handoff_target_conflict", Message: "Session generation or target ownership changed; inspect the Session before requesting another handoff"}
}

func (s *Service) commitHandoff(ref resource.SessionRef, original resource.Session, target resource.SessionHandoffTarget, run *runBinding,
	existing *lane, op *opening, native runtime.SessionInfo, spec runtime.SessionSpec, state events.SessionState,
	window resource.HandoffHistory,
) (resource.Session, *lane, error) {
	id := ref.SessionID
	source := s.runs[original.Spec.RuntimeRef]
	if s.closing || s.runs[target.RuntimeRef] != run || run.stopping || run.admissionError() != nil ||
		run.lanes[id] != existing ||
		source != nil && source.stopping {
		return resource.Session{}, nil, handoffConflict()
	}

	if !s.openingCurrentLocked(run, op) || op.err != nil || op.abandoned {
		return resource.Session{}, nil, errors.Join(handoffConflict(), op.err)
	}
	buffered := op.events
	if retained := op.retainedTail(); retained != nil {
		buffered = append(buffered, retained.entry.item)
	}
	for _, item := range buffered {
		route := item.Route()
		if route.SessionID != native.SessionID || route.Namespace != op.address.Namespace ||
			route.SessionName != op.address.SessionName || !native.Source.SameRun(route.Source) {
			return resource.Session{}, nil, handoffConflict()
		}
	}

	for range 8 {
		current, err := s.meta.GetSession(ref)
		if err != nil {
			return current, nil, err
		}
		if !sameSessionRoute(original, current) || current.Metadata.Generation != original.Metadata.Generation ||
			current.Spec.Archived || current.Status.State == "closing" || current.Status.State == "opening" {
			return resource.Session{}, nil, handoffConflict()
		}
		next := current
		next.Spec.RuntimeRef, next.Spec.SessionSpec = target.RuntimeRef, spec
		next.Recovery.HandoffHistory = window
		next.Recovery.Retired = maps.Clone(current.Recovery.Retired)
		if next.Recovery.Retired == nil {
			next.Recovery.Retired = make(map[uint64]resource.RetiredSessionTarget)
		}
		next.Recovery.Retired[current.Recovery.Route] = resource.RetiredSessionTarget{
			NativeID: current.Status.NativeID, RuntimeUID: current.Recovery.RuntimeUID, RuntimeRef: current.Spec.RuntimeRef,
			ReleaseConfirmed: current.Status.State == "offline" && (source == nil || source.lanes[id] == nil),
		}
		next.Recovery.Anchor = nil
		next.Recovery.Route++
		next.Recovery.RuntimeUID, next.Recovery.RuntimeGeneration = run.runtimeUID, run.generation
		if current.Recovery.LocalCwd == "" {
			next.Recovery.LocalCwd = native.LocalCwd
		}
		next.Status = resource.SessionStatus{
			SessionID: id, NativeID: native.SessionID, State: state,
			AppliedGeneration: current.Metadata.Generation + 1, RuntimeGeneration: run.generation,
			Capabilities: new(native.Capabilities.Clone()), EffectiveTools: new(native.EffectiveTools),
		}
		saved, err := s.meta.UpdateSession(next)
		if err != nil {
			readback, readErr := s.meta.GetSession(ref)
			if readErr == nil && sameSessionRoute(next, readback) {
				saved = readback
			} else if errors.Is(err, store.ErrConflict) && readErr == nil && readback.Metadata.ResourceVersion != current.Metadata.ResourceVersion {
				continue
			} else {
				return resource.Session{}, nil, errors.Join(err, readErr)
			}
		}

		active := op.binding.openedLane(saved, native.Source)
		if shared := s.sessionDialogueLocked(id); shared != nil {
			active.ledger = shared
		}
		delete(run.pending, addressKey(op.address))
		if retained := op.retainedTail(); retained != nil {
			retained.resumeLocked()
		}
		if source != nil && source.lanes[id] != nil {
			old := source.lanes[id]
			old.parked = true
			stopIdleTimerLocked(old)
			s.clearContextBindingLocked(old)
			if source.retired == nil {
				source.retired = make(map[*sessionBinding]*lane)
			}
			source.retired[old.binding] = old
			delete(source.lanes, id)
		}
		run.lanes[id] = active
		active.parked = false
		active.route = saved.Recovery.Route
		s.bindContextLocked(run, active)
		for _, item := range buffered {
			active.queue.push(s.admitDeliveryLocked(active, item))
		}
		if broadcast := s.broadcasts[id]; broadcast != nil {
			broadcast.runtimeName = target.RuntimeRef
		}
		return saved, active, nil
	}
	return resource.Session{}, nil, handoffConflict()
}

func (s *Service) discardHandoffOpening(ctx context.Context, run *runBinding, op *opening, released bool) error {
	s.mu.Lock()
	op.discard = true
	op.events = nil
	if retained := op.retainedTail(); retained != nil {
		retained.resumeLocked()
	}
	s.mu.Unlock()
	if !released {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
		defer cancel()
		if err := op.binding.release(cleanupCtx, false); err != nil && !errors.Is(err, runtime.ErrResourcesReleased) {
			return errors.Join(unknownOutcome("handoff_target_release_unconfirmed", "Target cleanup has not been confirmed"), err)
		}
	}
	s.mu.Lock()
	op.released = true
	if s.openingCurrentLocked(run, op) {
		delete(run.pending, addressKey(op.address))
	}
	s.mu.Unlock()
	return nil
}
