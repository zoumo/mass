// Package agentrelay adapts one SDK Session event stream to the MASS envelope.
// It is the session's only SDK Events consumer; ordering, retries and prompt
// admission belong to higher layers.
package agentrelay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

type Sink func(context.Context, events.SessionEvent) error

type Config struct {
	Session      agent.Session
	Address      runtime.Address
	Source       events.Source
	Sink         Sink
	Interactions *Interactions
	Replay       *ReplayConfig
	// ExpectedEOF identifies a transport EOF requested by the Session owner.
	// A nil predicate treats EOF as a normal end of observation.
	ExpectedEOF func() bool
}

// ReplayConfig binds the prefix to a load. Complete enqueues the internal
// marker before the relay forwards any live event.
type ReplayConfig struct {
	Context       context.Context
	LoadID        string
	KeepNativeRaw bool
	Complete      func(context.Context) error
}

type Relay struct {
	cancel     context.CancelFunc
	done       chan struct{}
	replayDone chan struct{}
	replayErr  error // Set before replayDone closes.

	mu          sync.Mutex
	err         error
	deliveryErr error
}

// Start claims the Session's one SDK event stream and forwards validated
// events to sink. It does not create another queue or alter SDK identities.
func Start(ctx context.Context, config Config) (*Relay, error) {
	if config.Session == nil ||
		config.Address.Namespace == "" ||
		config.Address.SessionName == "" ||
		config.Sink == nil {
		return nil, runtime.InvalidArgument("invalid agent relay configuration")
	}
	if replay := config.Replay; replay != nil && (replay.Context == nil || replay.LoadID == "" || replay.Complete == nil) {
		return nil, runtime.InvalidArgument("invalid agent replay configuration")
	}
	stream, err := config.Session.Events()
	if err != nil {
		return nil, MapError(err)
	}
	if stream == nil {
		return nil, runtime.FailedPrecondition("agent event stream unavailable")
	}
	relayCtx, cancel := context.WithCancel(ctx)
	relay := &Relay{cancel: cancel, done: make(chan struct{})}
	if config.Replay != nil {
		relay.replayDone = make(chan struct{})
	}
	go relay.consume(relayCtx, config, stream)
	return relay, nil
}

func (r *Relay) consume(ctx context.Context, config Config, stream agent.EventStream) {
	defer close(r.done)
	defer r.cancel()
	if config.Replay != nil {
		verifyEmptyTail := r.consumeReplay(ctx, config, stream)
		r.replayErr = r.Err()
		close(r.replayDone)
		if verifyEmptyTail {
			r.verifyCanceledReplayTail(ctx, stream)
		}
		if r.replayErr != nil {
			return
		}
	}
	for {
		event, err := stream.Next(ctx)
		if err != nil {
			if ctx.Err() != nil {
				r.setDeliveryErr(ctx.Err(), false)
				return
			}
			if errors.Is(err, io.EOF) {
				if config.ExpectedEOF == nil || config.ExpectedEOF() {
					return
				}
				r.setErr(&runtime.OperationError{
					Code:    string(agent.ErrorOutcomeUnknown),
					Reason:  "session_observation_eof",
					Message: "Agent event stream ended unexpectedly",
				})
				return
			}
			r.setErr(MapError(err))
			return
		}
		if event.SessionID != config.Session.ID() {
			r.setDeliveryErr(runtime.FailedPrecondition("agent event session identity mismatch"), true)
			return
		}
		mapped, err := MapEvent(config.Address, config.Source, event)
		if err != nil {
			r.setDeliveryErr(err, true)
			return
		}
		if config.Interactions != nil {
			if err := config.Interactions.observe(mapped); err != nil {
				r.setDeliveryErr(err, true)
				return
			}
		}
		if err := config.Sink(ctx, mapped); err != nil {
			r.setDeliveryErr(err, ctx.Err() == nil)
			return
		}
	}
}

// Only the replay prefix uses the load context. A canceled handoff needs a
// separate check that the SDK stream ends without undispatched live events.
//
//nolint:contextcheck // Replay uses the stored load owner context for its prefix.
func (r *Relay) consumeReplay(life context.Context, config Config, stream agent.EventStream) (verifyEmptyTail bool) {
	replay := config.Replay
	ctx, cancel := context.WithCancel(replay.Context)
	defer cancel()
	stop := context.AfterFunc(life, cancel)
	defer stop()
	for {
		event, err := stream.Next(ctx)
		marker := err == nil && event.Type() == agent.EventReplayCompleted
		if canceled := ctx.Err(); canceled != nil && !marker {
			r.setErr(canceled)
			return false
		}
		if errors.Is(err, io.EOF) {
			r.setErr(runtime.FailedPrecondition("agent event stream ended before replay completion"))
			return false
		}
		if err != nil {
			r.setErr(MapError(err))
			return false
		}
		if event.SessionID != config.Session.ID() {
			r.setDeliveryErr(runtime.FailedPrecondition("agent event session identity mismatch"), true)
			return false
		}
		if marker {
			if err := event.Validate(); err != nil {
				r.setDeliveryErr(MapError(err), true)
				return false
			}
			if canceled := ctx.Err(); canceled != nil {
				return r.failReplayHandoff(life, replay.Context, canceled)
			}
			if err := replay.Complete(ctx); err != nil {
				return r.failReplayHandoff(life, replay.Context, err)
			}
			return false
		}
		if event.Replay == nil {
			r.setDeliveryErr(runtime.FailedPrecondition("agent live event arrived before replay completion"), true)
			return false
		}
		mapped, err := mapEvent(config.Address, config.Source, event, replay)
		if err != nil {
			r.setDeliveryErr(err, true)
			return false
		}
		if err := config.Sink(ctx, mapped); err != nil {
			if ctx.Err() != nil {
				r.setErr(ctx.Err())
			} else {
				r.setDeliveryErr(err, true)
			}
			return false
		}
	}
}

func (r *Relay) failReplayHandoff(life, load context.Context, err error) bool {
	if canceled := load.Err(); canceled != nil && errors.Is(err, canceled) && life.Err() == nil {
		r.setErr(err)
		return true
	}
	r.setDeliveryErr(err, true)
	return false
}

func (r *Relay) verifyCanceledReplayTail(ctx context.Context, stream agent.EventStream) {
	// WaitReplay has returned cancellation, so the owner can close the SDK
	// session and let this read settle. A live event cannot be forwarded
	// without the internal marker. EOF confirms there was nothing to deliver.
	_, err := stream.Next(ctx)
	if errors.Is(err, io.EOF) {
		return
	}
	if err == nil {
		err = runtime.FailedPrecondition("live event left undelivered after replay cancellation")
	} else {
		err = MapError(err)
	}
	r.setDeliveryErr(errors.Join(r.replayErr, err), false)
}

// WaitReplay settles when the internal marker is enqueued or replay fails.
// Once the marker is sent, cancellation of the load context cannot stop live delivery.
func (r *Relay) WaitReplay() error {
	if r.replayDone != nil {
		<-r.replayDone
		return r.replayErr
	}
	<-r.done
	if err := r.Err(); err != nil {
		return err
	}
	return runtime.FailedPrecondition("agent replay did not complete")
}

func (r *Relay) Done() <-chan struct{} { return r.done }

func (r *Relay) Err() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

func (r *Relay) StreamError() error {
	if r == nil {
		return nil
	}
	if err := r.DeliveryErr(); err != nil {
		return err
	}
	if err := r.Err(); err != nil {
		return &runtime.ObservationError{Cause: err}
	}
	return nil
}

func (r *Relay) DeliveryErr() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.deliveryErr
}

func (r *Relay) Close() {
	r.cancel()
}

func (r *Relay) setErr(err error) {
	r.mu.Lock()
	if r.err == nil {
		r.err = err
	}
	r.mu.Unlock()
}

func (r *Relay) setDeliveryErr(err error, publish bool) {
	r.mu.Lock()
	r.deliveryErr = err
	if publish && r.err == nil {
		r.err = err
	}
	r.mu.Unlock()
}

// MapEvent adds the MASS address and source to an SDK event.
func MapEvent(address runtime.Address, source events.Source, event agent.Event) (events.SessionEvent, error) {
	return mapEvent(address, source, event, nil)
}

func PendingInteractions(native agent.Session, address runtime.Address, source events.Source) ([]events.SessionEvent, bool, error) {
	reader, ok := native.(agent.PendingInteractionReader)
	if !ok {
		return nil, false, nil
	}
	pending, err := reader.PendingInteractions()
	if err != nil {
		switch agent.CodeOf(err) {
		case agent.ErrorUnsupported:
			return nil, false, nil
		case agent.ErrorClosed:
			return nil, true, runtime.ErrSessionUnavailable
		}
		return nil, true, MapError(err)
	}
	result := make([]events.SessionEvent, 0, len(pending))
	for _, event := range pending {
		if event.Type() != agent.EventInteractionRequested {
			return nil, true, runtime.FailedPrecondition("pending interaction query returned a non-request event")
		}
		mapped, err := MapEvent(address, source, event)
		if err != nil {
			return nil, true, err
		}
		result = append(result, mapped)
	}
	return result, true, nil
}

func mapEvent(address runtime.Address, source events.Source, event agent.Event, replay *ReplayConfig) (events.SessionEvent, error) {
	if err := event.Validate(); err != nil {
		return events.SessionEvent{}, MapError(err)
	}
	base := events.EventBase{
		EventID:     event.EventID,
		Namespace:   address.Namespace,
		SessionName: address.SessionName,
		SessionID:   event.SessionID,
		Time:        event.Time,
		ItemID:      event.ItemID,
		Native:      event.Native,
	}
	meta := event.Meta
	if native := event.Replay; native != nil {
		if replay == nil {
			return events.SessionEvent{}, runtime.FailedPrecondition("agent history lacks a load binding")
		}
		base.Replay = &events.ReplaySource{
			LoadID:         replay.LoadID,
			NativeRecordID: native.NativeRecordID,
			NativeParentID: native.NativeParentID,
		}
	}
	if event.Type() == agent.EventUserMessage {
		base.Native = nil
		base.Meta = userSourceMetadata(event.Meta)
		if event.Replay != nil {
			if timeSource, ok := event.Meta["timeSource"].(string); ok && timeSource != "" {
				if base.Meta == nil {
					base.Meta = make(map[string]any)
				}
				base.Meta["timeSource"] = timeSource
			}
		}
		return events.NewUserObservation(base, source, event), nil
	}
	if native := event.Replay; native != nil {
		meta = make(map[string]any, len(event.Meta)+2)
		maps.Copy(meta, event.Meta)
		meta["native"] = native.Native
		if replay.KeepNativeRaw {
			// Preserve the original Claude JSONL alongside decoded evidence.
			meta["nativeRaw"] = string(native.Native)
		}
	}
	if meta != nil {
		normalized, err := normalizeJSON(meta)
		if err != nil {
			return events.SessionEvent{}, runtime.InvalidArgument("agent event metadata is not valid JSON")
		}
		base.Meta = normalized.(map[string]any)
	}
	mapped, err := events.NewEvent(base, event.Payload, source)
	if err != nil {
		return events.SessionEvent{}, runtime.InvalidArgument(err.Error())
	}
	return mapped, nil
}

func userSourceMetadata(meta map[string]any) map[string]any {
	var result map[string]any
	for provider, keys := range map[string][]string{
		"codex":  {"sourceThreadId", "parentThreadId"},
		"claude": {"agentId", "parentToolUseId"},
	} {
		source, _ := meta[provider].(map[string]any)
		filtered := make(map[string]any)
		for _, key := range keys {
			if value, ok := source[key].(string); ok && value != "" && utf8.ValidString(value) && !strings.ContainsFunc(value, unicode.IsControl) {
				filtered[key] = value
			}
		}
		if len(filtered) != 0 {
			if result == nil {
				result = make(map[string]any)
			}
			result[provider] = filtered
		}
	}
	return result
}

// normalizeJSON converts the SDK metadata to the MASS dynamic JSON value set.
// Encoding first also validates raw JSON containers; decoding with json.Number
// keeps their original numeric text instead of narrowing it through float64.
func normalizeJSON(value any) (any, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	var normalized any
	if err := decoder.Decode(&normalized); err != nil {
		return nil, err
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("multiple JSON values")
		}
		return nil, err
	}
	return normalized, nil
}

// MapError preserves an SDK stable classification in the MASS public error.
func MapError(err error) error {
	if err == nil {
		return nil
	}
	var native *agent.Error
	if !errors.As(err, &native) || native == nil {
		return &runtime.OperationError{
			Code:    string(agent.ErrorUnavailable),
			Reason:  "agent_operation",
			Message: "Agent operation failed",
		}
	}
	code := string(native.Code)
	switch native.Code {
	case agent.ErrorFailedPrecondition, agent.ErrorClosed:
		// MASS classifies a rejected current-state operation as a public
		// conflict so HTTP keeps its established 409 response.
		code = "conflict"
	}
	mapped := &runtime.OperationError{
		Code:    code,
		Reason:  native.Reason,
		Message: native.Message,
	}
	if native.Cause == nil {
		return mapped
	}
	return &classifiedError{operation: mapped, cause: native.Cause}
}

type classifiedError struct {
	operation *runtime.OperationError
	cause     error
}

func (e *classifiedError) Error() string { return e.operation.Error() }

func (e *classifiedError) Unwrap() []error {
	return []error{e.operation, e.cause}
}

func MapAcceptance(acceptance agent.Acceptance) runtime.Acceptance {
	return runtime.Acceptance{
		Sent:           copyBool(acceptance.Sent),
		NativeAccepted: copyBool(acceptance.NativeAccepted),
		NativeRecorded: copyBool(acceptance.NativeRecorded),
	}
}

func MapInputReceipt(receipt agent.InputReceipt) runtime.InputReceipt {
	return runtime.InputReceipt{
		Submission: receipt.Submission,
		Result:     receipt.Result,
		Acceptance: MapAcceptance(receipt.Acceptance),
	}
}

func MapInteractionReceipt(receipt agent.InteractionReceipt) runtime.InteractionReceipt {
	return runtime.InteractionReceipt{
		Interaction: string(receipt.Interaction),
		Evidence:    MapAcceptance(receipt.Acceptance),
	}
}

func SessionEnded(parent context.Context, session agent.Session) bool {
	ctx, cancel := context.WithCancel(parent)
	cancel()
	return !errors.Is(session.Wait(ctx), context.Canceled)
}

func MapCancelReceipt(receipt agent.InterruptReceipt) runtime.CancelReceipt {
	result := string(receipt.Result)
	switch receipt.Result {
	case agent.InterruptNoActiveWork:
		result = "noActiveWork"
	case agent.InterruptAcknowledged:
		result = "controlAcknowledged"
	}
	return runtime.CancelReceipt{
		Acceptance: MapAcceptance(receipt.Acceptance),
		Result:     result,
	}
}

func copyBool(value *bool) *bool {
	if value == nil {
		return nil
	}
	return runtime.Bool(*value)
}

// StopRejected reports the SDK lifecycle admission failure. Other Stop results
// are terminal and must be retained instead of retrying provider release.
func StopRejected(err error) bool {
	var native *agent.Error
	return errors.As(err, &native) && native.Reason == agent.ErrorReasonCoreHasOpenSessions
}

// MapConfigError preserves the SDK error in the Go chain while keeping unknown
// setter failures uncertain rather than classifying them as retryable.
func MapConfigError(receipt runtime.ConfigReceipt, err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*runtime.OperationError](err); ok {
		return err
	}
	var native *agent.Error
	if errors.As(err, &native) && native != nil {
		if public, ok := errors.AsType[*runtime.OperationError](MapError(err)); ok {
			// The SDK's explicit NotSent receipt and original deadline cause
			// prove this configuration request did not reach native dispatch.
			// Keep other SDK conclusions, its reason, and the original chain.
			if native.Code == agent.ErrorUnavailable && native.Reason == "set_config_failed" &&
				receipt.Acceptance.Sent != nil && !*receipt.Acceptance.Sent &&
				errors.Is(err, context.DeadlineExceeded) {
				public.Code = "deadline_exceeded"
			}
			return &classifiedError{operation: public, cause: err}
		}
	}
	return &classifiedError{operation: &runtime.OperationError{Code: "outcome_unknown", Reason: "config_operation_unconfirmed", Message: "Configuration result unconfirmed; do not resend"}, cause: err}
}
