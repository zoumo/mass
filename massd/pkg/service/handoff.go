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

func (s *Service) HandoffSession(ctx context.Context, ref resource.SessionRef, options resource.SessionHandoff) (resource.SessionTransition, error) {
	return s.startHandoff(ctx, ref, options, false)
}

func (s *Service) HandoffSessionV7(ctx context.Context, ref resource.SessionRef, target resource.SessionHandoffTarget) (resource.SessionTransition, error) {
	if ref.SessionID != "" {
		return resource.SessionTransition{}, runtime.InvalidArgument("internal Session ID is not a v7 reference")
	}
	return s.startHandoff(ctx, ref, resource.SessionHandoff{Target: target}, true)
}

func (s *Service) startHandoff(ctx context.Context, ref resource.SessionRef, options resource.SessionHandoff, fresh bool) (resource.SessionTransition, error) {
	if err := ctx.Err(); err != nil {
		return resource.SessionTransition{}, err
	}
	if !validName(options.Target.RuntimeRef) {
		return resource.SessionTransition{}, runtime.InvalidArgument("handoff requires a target runtimeRef")
	}
	if err := (&runtime.InitialSessionConfig{Model: options.Target.Model, Effort: options.Target.Effort}).Validate(); err != nil {
		return resource.SessionTransition{}, err
	}
	if options.Prompt != nil {
		input, err := runtime.CopyInput(*options.Prompt)
		if err != nil {
			return resource.SessionTransition{}, err
		}
		options.Prompt = new(input.WithID())
	}
	original, err := s.readSession(ref)
	if err != nil {
		return resource.SessionTransition{}, err
	}
	return awaitSessionLifecycle(ctx, func(owner context.Context) (resource.SessionTransition, error) {
		select {
		case s.resumeSlots <- struct{}{}:
		default:
			return resource.SessionTransition{}, resumeCapacityExceeded()
		}
		defer func() { <-s.resumeSlots }()
		return s.handoffSession(owner, original, options, fresh)
	})
}

func (s *Service) handoffSession(ctx context.Context, original resource.Session, options resource.SessionHandoff, fresh bool) (result resource.SessionTransition, resultErr error) {
	ctx, span := s.telemetry.start(ctx, "mass.session.handoff")
	defer func() { finishOperation(span, resultErr, "") }()
	var retired handoffSource
	var sourceUnconfirmed bool
	var inputLane *lane
	defer func() {
		if resultErr != nil {
			return
		}
		if options.Prompt == nil || inputLane == nil {
			cleanup := s.stopHandoffSource(ctx, retired)
			if sourceUnconfirmed {
				cleanup = "unconfirmed"
			}
			result.Warnings = appendSourceCleanupWarning(result.Warnings, cleanup)
			return
		}
		cleanup := make(chan string, 1)
		go func() { cleanup <- s.stopHandoffSource(ctx, retired) }()
		receipt, err := s.sendPrompt(ctx, result.Session, *options.Prompt, promptAttachment{lane: inputLane, requireConfirmedConfig: true})
		result.PromptReceipt, result.PromptError = initialInputOutcome("handoff", receipt, err)
		result.Warnings = appendSourceCleanupWarning(result.Warnings, <-cleanup)
	}()
	id := original.Status.SessionID
	unlock, err := s.sessionOperation(id)
	if err != nil {
		return resource.SessionTransition{}, err
	}
	defer unlock()
	ref := resource.SessionRef{SessionID: id}
	current, err := s.meta.GetSession(ref)
	if err != nil {
		return resource.SessionTransition{}, err
	}
	if !sameSessionRoute(original, current) || original.Metadata.Generation != current.Metadata.Generation {
		return resource.SessionTransition{}, handoffConflict()
	}
	if current.Spec.Archived || current.Metadata.Annotations[resource.ManagedBindingAnnotation] != "" ||
		current.Status.State == "closing" || current.Status.State == "opening" || unresolvedHistoryLoad(current) {
		return resource.SessionTransition{}, runtime.FailedPrecondition("handoff requires an unmanaged, unarchived session with no unsettled lifecycle operation")
	}
	if !fresh && current.Spec.RuntimeRef == options.Target.RuntimeRef {
		result := resource.SessionTransition{Session: current}
		if !handoffConfigMatches(current.Spec.Config, options) {
			return resource.SessionTransition{}, &runtime.OperationError{
				Code: "conflict", Reason: "handoff_target_is_current", Message: "Handoff cannot reconfigure the current target; use session/setConfig",
			}
		}
		if options.Prompt != nil {
			receipt, known, err := s.knownInitialInput(current, options.Prompt)
			if !known {
				if err != nil {
					return resource.SessionTransition{}, err
				}
				return resource.SessionTransition{}, &runtime.OperationError{
					Code: "conflict", Reason: "handoff_target_is_current", Message: "Handoff cannot send new input to the current target; use session/prompt",
				}
			}
			result.PromptReceipt, result.PromptError = initialInputOutcome("handoff", receipt, err)
		}
		return result, nil
	}
	address := runtime.Address{Namespace: current.Metadata.Namespace, SessionName: current.Metadata.Name}
	key := addressKey(address)
	s.mu.Lock()
	source := s.runs[current.Spec.RuntimeRef]
	unsettled := source != nil && (source.pending[key] != nil || fresh && source.stopping)
	s.mu.Unlock()
	if unsettled {
		return resource.SessionTransition{}, runtime.FailedPrecondition("source has an unsettled lifecycle operation")
	}
	target, err := s.meta.GetRuntime(options.Target.RuntimeRef)
	if err != nil {
		return resource.SessionTransition{}, err
	}
	if target.Spec.Type != "codex" && target.Spec.Type != "claude" {
		return resource.SessionTransition{}, runtime.Unsupported()
	}
	if options.Prompt != nil {
		if _, found, err := s.findInput(current, options.Prompt.InputID); err != nil {
			return resource.SessionTransition{}, err
		} else if found {
			return resource.SessionTransition{}, &runtime.OperationError{Code: "conflict", Reason: "input_identity_conflict", Message: "Input ID belongs to an existing request; do not send it to a different target"}
		}
		if err := s.registry.ValidateInitialInput(target.Spec.Type, options.Target.RuntimeRef, *options.Prompt); err != nil {
			return resource.SessionTransition{}, err
		}
	}
	var saved resource.SessionTarget
	var returning bool
	if !fresh {
		saved, returning = current.Recovery.Previous[options.Target.RuntimeRef]
	}
	if returning && (saved.RuntimeUID != target.Metadata.UID || saved.RuntimeGeneration != target.Metadata.Generation) {
		return resource.SessionTransition{}, runtime.FailedPrecondition("saved target runtime identity or configuration changed")
	}
	_, run, err := s.startRuntime(ctx, options.Target.RuntimeRef)
	if err != nil {
		return resource.SessionTransition{}, err
	}
	if run == nil || run.runtimeUID != target.Metadata.UID || run.generation != target.Metadata.Generation {
		return resource.SessionTransition{}, handoffConflict()
	}

	run.admission.RLock()
	defer run.admission.RUnlock()
	s.mu.Lock()
	active := !s.closing && s.runs[options.Target.RuntimeRef] == run && run.started && !run.stopping && run.admissionError() == nil
	s.mu.Unlock()
	if !active {
		return resource.SessionTransition{}, handoffConflict()
	}
	spec := runtime.SessionSpec{Cwd: current.Spec.Cwd}
	if fresh {
		spec.DisableNativeEvents = current.Spec.DisableNativeEvents
	}
	if returning {
		spec = saved.Spec
	}
	configChanged := !handoffConfigMatches(spec.Config, options)
	if options.Target.Model != "" || options.Target.Effort != "" {
		config := runtime.InitialSessionConfig{}
		if spec.Config != nil {
			config = *spec.Config
		}
		if options.Target.Model != "" {
			config.Model = options.Target.Model
		}
		if options.Target.Effort != "" {
			config.Effort = options.Target.Effort
		}
		spec.Config = &config
		if err := validateHandoffConfig(ctx, run, config, returning, options.Target.Model != ""); err != nil {
			return resource.SessionTransition{}, err
		}
	}

	if returning {
		s.mu.Lock()
		var exited handoffSource
		if old := run.lanes[id]; old != nil && old.parked && (old.processExited || old.releasing) && old.session.Status.NativeID == saved.NativeID {
			exited = handoffSource{run: run, lane: old, route: old.route}
		}
		s.mu.Unlock()
		s.stopHandoffSource(ctx, exited)
	}

	s.mu.Lock()
	existing := run.lanes[id]
	sameRuntimeSource := fresh && current.Spec.RuntimeRef == options.Target.RuntimeRef && existing != nil &&
		!existing.parked && existing.route == current.Recovery.Route
	if s.closing || s.runs[options.Target.RuntimeRef] != run || run.stopping || run.admissionError() != nil ||
		run.pending[key] != nil || (existing == nil || fresh) && len(run.pending)+len(run.lanes)+len(run.retired) >= queueCapacity ||
		existing != nil && !sameRuntimeSource && (!returning || !canReactivateHandoffLane(existing, saved.NativeID)) {
		s.mu.Unlock()
		return resource.SessionTransition{}, handoffConflict()
	}
	s.mu.Unlock()

	if existing != nil && !fresh && configChanged {
		return resource.SessionTransition{}, &runtime.OperationError{
			Code: "conflict", Reason: "handoff_target_still_attached", Message: "Target attachment is still open; wait for it to release before changing its configuration",
		}
	}
	resolved, err := s.resolveSessionSpec(run, spec, !returning)
	if err != nil {
		return resource.SessionTransition{}, err
	}
	spec.Config = resolved.Config
	var op *opening
	var binding *sessionBinding
	var native runtime.SessionInfo
	if existing != nil && !fresh {
		binding = existing.binding
		native = runtime.SessionInfo{SessionID: saved.NativeID, Source: existing.source}
		if caps := existing.session.Status.Capabilities; caps != nil {
			native.Capabilities = *caps
		}
		if tools := existing.session.Status.EffectiveTools; tools != nil {
			native.EffectiveTools = *tools
		}
	} else {
		nativeCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		op = &opening{handoff: true, buffering: true, address: address, requested: current, done: make(chan struct{}), cancel: cancel}
		s.mu.Lock()
		if s.closing || run.stopping || run.pending[key] != nil {
			s.mu.Unlock()
			return resource.SessionTransition{}, handoffConflict()
		}
		run.pending[key] = op
		s.mu.Unlock()
		defer op.finish()
		binding = s.bindOpening(nativeCtx, run, op)
		native, err = binding.Open(nativeCtx, runtime.OpenRequest{
			Spec: resolved, ResumeID: saved.NativeID, ExpectedLocalCwd: current.Recovery.LocalCwd, RequireLocalCwd: !returning,
		})
		s.mu.Lock()
		op.native = native
		s.mu.Unlock()
		if err != nil {
			return resource.SessionTransition{}, errors.Join(err, s.discardHandoffOpening(ctx, run, op, errors.Is(err, runtime.ErrResourcesReleased)))
		}
	}
	if resource.ValidateSessionID(native.SessionID) != nil || !native.Source.SameRun(native.Source) ||
		returning && native.SessionID != saved.NativeID {
		if op != nil {
			return resource.SessionTransition{}, errors.Join(handoffConflict(), s.discardHandoffOpening(ctx, run, op, false))
		}
		return resource.SessionTransition{}, handoffConflict()
	}

	state := binding.openingState(native.Source)
	window, tail, historyErr := s.handoffWindow(current, native.SessionID, saved.Through)
	var warnings []resource.SessionWarning
	if options.WithoutHistory {
		window = resource.HandoffHistory{After: tail, Through: tail}
	} else if historyErr != nil || !fresh && window.EndEventID == "" {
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
	savedSession, activated, failure := s.commitHandoff(ref, current, options, run, existing, op, native, spec, state, window, tail, fresh)
	if failure == nil {
		if fresh && retired.lane == nil {
			sourceUnconfirmed = !savedSession.Recovery.Retired[current.Recovery.Route].ReleaseConfirmed
		}
		s.scheduleIdleLocked(ctx, run, activated)
	}
	s.mu.Unlock()
	if failure != nil {
		if op != nil {
			readback, err := s.meta.GetSession(ref)
			if err != nil && !errors.Is(err, store.ErrNotFound) || readback.Recovery.Route > current.Recovery.Route {
				return resource.SessionTransition{}, errors.Join(unknownOutcome("handoff_commit_unconfirmed", "Target commit could not be read back; inspect the Session before acting"), failure, err)
			}
			failure = errors.Join(failure, s.discardHandoffOpening(ctx, run, op, false))
		}
		return resource.SessionTransition{}, failure
	}
	if op != nil {
		go s.process(context.WithoutCancel(ctx), run, activated)
		s.watchSession(context.WithoutCancel(ctx), run, activated, id, native.Source)
	}
	inputLane = activated
	return resource.SessionTransition{Session: savedSession, Warnings: warnings}, nil
}

func appendSourceCleanupWarning(warnings []resource.SessionWarning, cleanup string) []resource.SessionWarning {
	if cleanup != "unconfirmed" {
		return warnings
	}
	return append(warnings, resource.SessionWarning{
		Code: resource.SessionWarningSourceCleanupUnconfirmed, Message: "Source cleanup could not be confirmed; the source may still be running",
	})
}

func handoffConfigMatches(config *runtime.InitialSessionConfig, options resource.SessionHandoff) bool {
	saved := config.SDKConfig()
	return (options.Target.Model == "" || options.Target.Model == saved.Model) && (options.Target.Effort == "" || options.Target.Effort == saved.Effort)
}

type modelEffortEvidence interface {
	ModelEffortUnsupported(context.Context, string, string) bool
}

func validateHandoffConfig(ctx context.Context, run *runBinding, config runtime.InitialSessionConfig, returning, explicitModel bool) error {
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
		if config.Model != "" && model.ID == config.Model || config.Model == "" && !returning && model.IsDefault {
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
	if explicitModel {
		return runtime.UnsupportedOption("handoff_model_unlisted", "Model is not in the target Runtime catalog")
	}
	return nil
}

func handoffConflict() error {
	return &runtime.OperationError{Code: "conflict", Reason: "handoff_target_conflict", Message: "Session generation or target ownership changed; inspect the Session before requesting another handoff"}
}

func canReactivateHandoffLane(l *lane, nativeID string) bool {
	return l.parked && l.session.Status.NativeID == nativeID && l.err == nil && !l.releasing && !l.closing && !l.processExited
}

func (s *Service) commitHandoff(ref resource.SessionRef, original resource.Session, options resource.SessionHandoff, run *runBinding,
	existing *lane, op *opening, native runtime.SessionInfo, spec runtime.SessionSpec, state events.SessionState,
	window resource.HandoffHistory, tail uint64, fresh bool,
) (resource.Session, *lane, error) {
	id := ref.SessionID
	source := s.runs[original.Spec.RuntimeRef]
	if s.closing || s.runs[options.Target.RuntimeRef] != run || run.stopping || run.admissionError() != nil ||
		run.lanes[id] != existing || !fresh && existing != nil && !canReactivateHandoffLane(existing, native.SessionID) ||
		fresh && source != nil && source.stopping {
		return resource.Session{}, nil, handoffConflict()
	}
	var buffered []events.StreamItem
	if op != nil {
		if !s.openingCurrentLocked(run, op) || op.err != nil || op.abandoned {
			return resource.Session{}, nil, errors.Join(handoffConflict(), op.err)
		}
		buffered = op.events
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
		next.Spec.RuntimeRef, next.Spec.SessionSpec = options.Target.RuntimeRef, spec
		next.Recovery.HandoffHistory = window
		if fresh {
			next.Recovery.Retired = maps.Clone(current.Recovery.Retired)
			if next.Recovery.Retired == nil {
				next.Recovery.Retired = make(map[uint64]resource.RetiredSessionTarget)
			}
			next.Recovery.Retired[current.Recovery.Route] = resource.RetiredSessionTarget{
				NativeID: current.Status.NativeID, RuntimeUID: current.Recovery.RuntimeUID, RuntimeRef: current.Spec.RuntimeRef,
				ReleaseConfirmed: current.Status.State == "offline" && (source == nil || source.lanes[id] == nil),
			}
			next.Recovery.Anchor = nil
		} else {
			next.Recovery.Previous = maps.Clone(current.Recovery.Previous)
			if next.Recovery.Previous == nil {
				next.Recovery.Previous = make(map[string]resource.SessionTarget)
			}
			previous := next.Recovery.Previous[options.Target.RuntimeRef]
			delete(next.Recovery.Previous, options.Target.RuntimeRef)
			through := tail
			if current.Recovery.Route != 0 {
				through = current.Recovery.HandoffHistory.After
			}
			next.Recovery.Previous[current.Spec.RuntimeRef] = resource.SessionTarget{
				NativeID: current.Status.NativeID, RuntimeUID: current.Recovery.RuntimeUID, Spec: current.Spec.SessionSpec,
				RuntimeGeneration: max(current.Recovery.RuntimeGeneration, current.Status.RuntimeGeneration),
				Anchor:            current.Recovery.Anchor, Through: through,
			}
			next.Recovery.Anchor = previous.Anchor
		}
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

		active := existing
		if op != nil {
			active = op.binding.openedLane(saved, native.Source)
			if shared := s.sessionDialogueLocked(id); shared != nil {
				active.ledger = shared
			}
			delete(run.pending, addressKey(op.address))
			if retained := op.retainedTail(); retained != nil {
				retained.resumeLocked()
			}
		}
		if source != nil && source.lanes[id] != nil {
			old := source.lanes[id]
			old.parked = true
			stopIdleTimerLocked(old)
			s.clearContextBindingLocked(old)
			if fresh {
				if source.retired == nil {
					source.retired = make(map[*sessionBinding]*lane)
				}
				source.retired[old.binding] = old
				delete(source.lanes, id)
			}
		}
		run.lanes[id] = active
		active.parked = false
		active.route = saved.Recovery.Route
		s.bindContextLocked(run, active)
		for _, item := range buffered {
			active.queue.push(s.admitDeliveryLocked(active, item))
		}
		if broadcast := s.broadcasts[id]; broadcast != nil {
			broadcast.runtimeName = options.Target.RuntimeRef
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
