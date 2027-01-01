package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/agentrelay"
	"github.com/zoumo/mass/massd/pkg/store"
)

type historyReadFailure struct{ error }

func (err *historyReadFailure) Unwrap() error { return err.error }

type dialogueState struct {
	mu      sync.Mutex
	history *dialogueHistory
}

func (s *Service) sessionDialogueLocked(id string) *dialogueState {
	for _, run := range s.runs {
		if lane := run.lanes[id]; lane != nil {
			return lane.ledger
		}
	}
	for _, run := range s.runs {
		for _, old := range run.retired {
			if old.session.Status.SessionID == id {
				return old.ledger
			}
		}
	}
	return nil
}

type dialogueHistory struct {
	inputs   map[string]events.InputJournal
	attempts map[string]string
	results  []dialogueSubmission
	rows     map[string]agent.DialogueUser
}

type dialogueSubmission struct {
	inputID string
	origin  *events.AgentOrigin
}

func (s *Service) InputEvidence(ref resource.SessionRef, id string) (runtime.InputEvidence, error) {
	if !runtime.ValidInputID(id) {
		return runtime.InputEvidence{}, runtime.InvalidArgument("invalid inputId")
	}
	session, err := s.readSession(ref)
	if err != nil {
		return runtime.InputEvidence{}, err
	}
	entry, ok, err := s.findInput(session, id)
	if err != nil {
		return runtime.InputEvidence{}, err
	}
	if !ok {
		return runtime.InputEvidence{}, store.ErrNotFound
	}
	evidence := runtime.InputEvidence{Purpose: entry.Request.Purpose, NativeID: entry.NativeID, Generation: entry.Generation}
	if entry.Result != nil {
		evidence.Receipt = agentrelay.MapInputReceipt(*entry.Result)
	}
	evidence.Receipt.InputID = id
	if entry.Request.Purpose == agent.UserInputPurposeInternal && entry.ErrorCode == "" && evidence.Receipt.Result == agent.InputApplied &&
		evidence.Receipt.Acceptance.Sent != nil && *evidence.Receipt.Acceptance.Sent {
		raw, err := json.Marshal(entry.Request.Original)
		if err != nil {
			return runtime.InputEvidence{}, err
		}
		evidence.Applied = true
		evidence.InputHash = fmt.Sprintf("%x", sha256.Sum256(raw))
	}
	return evidence, nil
}

func (s *Service) findInput(session resource.Session, id string) (events.InputJournal, bool, error) {
	s.mu.Lock()
	shared := s.sessionDialogueLocked(session.Status.SessionID)
	s.mu.Unlock()
	if shared == nil {
		shared = &dialogueState{}
	}
	shared.mu.Lock()
	defer shared.mu.Unlock()
	history, err := s.sessionDialogue(shared, session)
	if err != nil {
		return events.InputJournal{}, false, err
	}
	entry, found := history.inputs[id]
	return entry, found, nil
}

func (s *Service) readDialogue(session resource.Session) (*dialogueHistory, error) {
	if err := s.validateInputJournalHead(session); err != nil {
		return nil, err
	}
	history := &dialogueHistory{inputs: make(map[string]events.InputJournal), attempts: make(map[string]string), rows: make(map[string]agent.DialogueUser)}
	id := session.Status.SessionID
	_, end, err := s.history.CommittedBounds(id, "")
	if err != nil {
		return nil, &historyReadFailure{err}
	}
	for position := uint64(1); position <= end; position++ {
		event, err := s.history.ReadCommitted(id, position)
		if err != nil {
			return nil, &historyReadFailure{err}
		}
		switch payload := event.Payload().(type) {
		case events.InputJournal:
			if payload.Submitted != nil {
				history.results = append(history.results, dialogueSubmission{payload.Request.InputID, event.Agent})
			}
			history.recordInput(payload)
		case agent.DialogueUser:
			history.rows[payload.Key] = payload
		}
	}
	return history, nil
}

func (history *dialogueHistory) recordInput(entry events.InputJournal) {
	attempt, id := entry.Request.AttemptID, entry.Request.InputID
	if previous, found := history.attempts[attempt]; found && previous != id {
		history.attempts[attempt] = ""
	} else {
		history.attempts[attempt] = id
	}
	history.inputs[id] = entry
}

func (s *Service) laneDialogue(lane *lane) (*dialogueHistory, error) {
	return s.sessionDialogue(lane.ledger, lane.session)
}

func (s *Service) sessionDialogue(state *dialogueState, session resource.Session) (*dialogueHistory, error) {
	if state.history == nil {
		history, err := s.readDialogue(session)
		if err != nil {
			return nil, err
		}
		state.history = history
	}
	return state.history, nil
}

func dialogueBase(session resource.Session, eventID, itemID string) events.EventBase {
	return events.EventBase{
		EventID: eventID, ItemID: itemID, Time: time.Now().UTC(),
		Namespace: session.Metadata.Namespace, SessionName: session.Metadata.Name, SessionID: session.Status.SessionID,
	}
}

func (s *Service) writeInputJournal(session resource.Session, entry events.InputJournal) (string, error) {
	base := dialogueBase(session, uuid.NewString(), entry.Request.InputID)
	if entry.Submitted != nil {
		base.Agent = &events.AgentOrigin{RuntimeName: session.Spec.RuntimeRef, SessionID: entry.NativeID}
	}
	event, err := events.NewEvent(base, entry, events.Source{})
	if err != nil {
		return "", err
	}
	return event.EventID, s.commitHistory(event)
}

func (s *Service) validateInputJournalHead(session resource.Session) error {
	if session.Recovery.InputJournalHead == "" {
		return nil
	}
	id := session.Status.SessionID
	position, err := s.history.CommittedPosition(id, session.Recovery.InputJournalHead)
	if err == nil {
		var event events.SessionEvent
		event, err = s.history.ReadCommitted(id, position)
		if entry, ok := event.Payload().(events.InputJournal); err == nil && ok &&
			entry.Result == nil && event.SessionID == id &&
			event.Namespace == session.Metadata.Namespace && event.SessionName == session.Metadata.Name {
			return nil
		}
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return &historyReadFailure{err}
	}
	return errors.Join(runtime.FailedPrecondition("durable input intent missing or invalid"), err)
}

func sameContent(left, right []agent.ContentBlock) bool {
	first, firstErr := json.Marshal(left)
	second, secondErr := json.Marshal(right)
	return firstErr == nil && secondErr == nil && bytes.Equal(first, second)
}

func dialogueContentDigest(content []agent.ContentBlock) string {
	raw, err := json.Marshal(content)
	if err != nil {
		return ""
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

func inputResult(entry events.InputJournal, session resource.Session, input runtime.Input) (runtime.InputReceipt, error) {
	receipt := runtime.InputReceipt{InputID: input.InputID}
	if entry.NativeID != session.Status.NativeID || entry.Generation != session.Metadata.Generation ||
		entry.Request.Purpose != input.Purpose || !sameContent(entry.Request.Original, input.Content) {
		return receipt, &runtime.OperationError{Code: "conflict", Reason: "input_identity_conflict", Message: "Input ID belongs to a different request"}
	}
	if entry.Result == nil {
		return receipt, unknownOutcome("input_unverified", "Original input result is unconfirmed; do not resend")
	}
	receipt = agentrelay.MapInputReceipt(*entry.Result)
	receipt.InputID = input.InputID
	if entry.ErrorCode != "" {
		return receipt, &runtime.OperationError{Code: entry.ErrorCode, Reason: entry.ErrorReason, Message: "Original input did not complete successfully"}
	}
	return receipt, nil
}

func (s *Service) submitDialogue(ctx context.Context, lane *lane, session resource.Session, input runtime.Input) (runtime.InputReceipt, error) {
	unsent := runtime.InputReceipt{InputID: input.InputID, Acceptance: runtime.Acceptance{Sent: new(false)}}
	lane.ledger.mu.Lock()
	if err := s.validateInputJournalHead(session); err != nil {
		lane.ledger.mu.Unlock()
		return unsent, err
	}
	history, err := s.laneDialogue(lane)
	if err != nil {
		lane.ledger.mu.Unlock()
		return unsent, err
	}
	if entry, exists := history.inputs[input.InputID]; exists {
		lane.ledger.mu.Unlock()
		return inputResult(entry, session, input)
	}
	sdk, projects := lane.binding.Session.(runtime.UserInputSession)
	var provider string
	var submitted *events.InputJournal
	if projects {
		reporter, reports := sdk.(agent.UserCapabilityReporter)
		noEcho := reports && input.Purpose == agent.UserInputPurposeUser &&
			reporter.UserCapabilities(agent.UserInputOperationSubmit).Echo.Status == agent.UserCapabilityUnsupported
		s.mu.Lock()
		run := s.runs[session.Spec.RuntimeRef]
		if run != nil {
			provider = run.provider
		}
		reserved := !lane.closing && !lane.submissionReserved && lane.binding.blocked == nil &&
			lane.occupiedDelivery() < min(queueCapacity, cap(lane.queue.items))
		if reserved {
			lane.submissionReserved = true
			lane.orderSubmitted = provider == "claude" && noEcho
		}
		s.mu.Unlock()
		if !reserved {
			lane.ledger.mu.Unlock()
			return unsent, runtime.Exhausted("session_delivery_backpressure")
		}
		defer func() { s.finishDialogueReservation(ctx, lane, submitted) }()
	}
	entry := events.InputJournal{
		Request:  agent.UserSubmitRequest{InputID: input.InputID, AttemptID: uuid.NewString(), Purpose: input.Purpose, Original: input.Content},
		NativeID: session.Status.NativeID, Generation: session.Metadata.Generation,
	}
	window := session.Recovery.HandoffHistory
	freshHandoff := len(session.Recovery.Retired) != 0
	available := window.AttemptID == "" || history.handoffAttemptNotDelivered(window.AttemptID)
	var prefix string
	if available && input.Purpose == agent.UserInputPurposeUser && window.Through > window.After &&
		(input.Content[0].Text == nil || handoffUserText(input.Content[:1]) != "") {
		prefix, err = s.handoffPrefixFor(session, session.Status.NativeID, window)
		if err != nil && freshHandoff {
			lane.ledger.mu.Unlock()
			return unsent, runtime.FailedPrecondition("handoff history could not be read")
		}
	}
	if provider == "codex" && prefix != "" {
		prefix = handoffHeader + codexHandoffMarker + entry.Request.AttemptID + "\n" + strings.TrimPrefix(prefix, handoffHeader)
	}
	var encoded []events.ContentBlock
	if prefix != "" || provider == "claude" {
		encoded, err = agent.EncodeUserSubmitContent(entry.Request.Original, prefix)
		if err != nil {
			lane.ledger.mu.Unlock()
			return unsent, agentrelay.MapError(err)
		}
		switch provider {
		case "claude":
			entry.WireDigest = dialogueContentDigest(encoded)
		case "codex":
			entry.CodexHandoffDigest = codexHandoffDigest(encoded)
		}
	}
	head, err := s.writeInputJournal(session, entry)
	if err != nil {
		lane.ledger.mu.Unlock()
		return unsent, err
	}
	history.recordInput(entry)
	updated, err := s.updateSession(resource.SessionRef{SessionID: session.Status.SessionID}, func(current *resource.Session) bool {
		if !sameSessionRoute(session, *current) {
			return false
		}
		current.Recovery.InputJournalHead = head
		if prefix != "" {
			if freshHandoff {
				current.Recovery.HandoffHistory.AttemptID = entry.Request.AttemptID
			} else {
				current.Recovery.HandoffHistory.After = window.Through
			}
		}
		return true
	})
	lane.ledger.mu.Unlock()
	if err != nil {
		return unsent, err
	}
	if updated.Recovery.InputJournalHead != head {
		return unsent, runtime.FailedPrecondition("input target changed before dispatch")
	}

	var result agent.UserSubmitResult
	var dispatchErr error
	if projects {
		request := entry.Request
		request.Prefix = prefix
		result, dispatchErr = sdk.SubmitUserInput(ctx, request)
	} else {
		if prefix != "" {
			input.Content = encoded
		}
		receipt, err := lane.binding.SendPrompt(ctx, input)
		result.Receipt = agent.InputReceipt{
			Submission: receipt.Submission, Result: receipt.Result,
			Acceptance: agent.Acceptance(receipt.Acceptance),
		}
		dispatchErr = err
	}
	entry.Result = &result.Receipt
	if dispatchErr == nil && result.Receipt.Result == agent.InputApplied &&
		result.Receipt.Acceptance.Sent != nil && *result.Receipt.Acceptance.Sent {
		entry.Submitted = result.Submitted
	}
	if dispatchErr != nil {
		entry.ErrorCode = "outcome_unknown"
		entry.ErrorReason = "input_unverified"
		if classified, ok := errors.AsType[*runtime.OperationError](dispatchErr); ok {
			entry.ErrorCode, entry.ErrorReason = classified.Code, classified.Reason
		}
	}
	receipt := agentrelay.MapInputReceipt(result.Receipt)
	receipt.InputID = input.InputID
	lane.ledger.mu.Lock()
	defer lane.ledger.mu.Unlock()
	if _, err := s.writeInputJournal(session, entry); err != nil {
		s.fail(lane, err)
		return receipt, unknownOutcome("input_result_not_committed", "Input result was not durably committed; do not resend")
	}
	history.recordInput(entry)
	if entry.Submitted != nil {
		submitted = &entry
	}
	return receipt, dispatchErr
}

func (history *dialogueHistory) handoffAttemptNotDelivered(attemptID string) bool {
	entry := history.inputs[history.attempts[attemptID]]
	if entry.Request.AttemptID != attemptID || entry.Result == nil || entry.Result.Result == agent.InputApplied {
		return false
	}
	evidence := entry.Result.Acceptance
	return (evidence.NativeAccepted == nil || !*evidence.NativeAccepted) &&
		(evidence.Sent != nil && !*evidence.Sent ||
			entry.Result.Result == agent.InputNotApplied && evidence.NativeAccepted != nil && !*evidence.NativeAccepted)
}

func (s *Service) finishDialogueReservation(ctx context.Context, lane *lane, submitted *events.InputJournal) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if submitted != nil {
		entry := delivery{submitted: submitted, business: true}
		lane.queue.adjustBusiness(1)
		select {
		case lane.queue.items <- entry:
			lane.queue.wake()
		default:
			s.mu.Unlock()
			lane.queue.push(entry)
			s.mu.Lock()
		}
	}
	lane.submissionReserved = false
	lane.orderSubmitted = false
	retained := lane.binding.blocked
	run := s.runs[lane.session.Spec.RuntimeRef]
	if run == nil || retained == nil || !retained.ownedBy(run, lane) {
		return
	}
	if submitted != nil && retained.diagnostic == nil {
		_, retained.diagnostic = s.checkDeliveryBudgetLocked(context.WithoutCancel(ctx), run, lane, retained.entry)
	}
	retained.tryHandoffLocked(lane)
}

func (s *Service) prepareSubmitted(lane *lane, entry events.InputJournal) (*events.SessionEvent, *dialogueHistory, error) {
	lane.ledger.mu.Lock()
	defer lane.ledger.mu.Unlock()
	history, err := s.laneDialogue(lane)
	if err != nil {
		return nil, nil, err
	}
	origin := &events.AgentOrigin{RuntimeName: lane.session.Spec.RuntimeRef, SessionID: entry.NativeID}
	event, err := s.projectSubmitted(lane.session, history, entry, origin)
	return event, history, err
}

func (s *Service) projectSubmitted(session resource.Session, history *dialogueHistory, entry events.InputJournal, origin *events.AgentOrigin) (*events.SessionEvent, error) {
	fact := entry.Submitted
	if fact == nil {
		return nil, nil
	}
	if fact.Root != entry.NativeID || fact.AttemptID != entry.Request.AttemptID || fact.InputID != entry.Request.InputID || fact.Purpose != entry.Request.Purpose {
		return nil, errors.New("SDK submission fact does not match the persisted intent")
	}
	if _, err := s.history.CommittedPosition(session.Status.SessionID, fact.EventID); !errors.Is(err, store.ErrNotFound) {
		if err != nil {
			return nil, &historyReadFailure{err}
		}
		return nil, nil
	}
	row, err := agent.ProjectUser(agent.UserObservation{Submitted: fact, Original: entry.Request.Original, NativeDomain: session.Recovery.RuntimeUID}, nil)
	if err != nil {
		return nil, err
	}
	base := dialogueBase(session, fact.EventID, "")
	base.Agent = origin
	return s.projectDialogue(session, history, base, events.Source{}, *row)
}

func (s *Service) projectDialogue(session resource.Session, history *dialogueHistory, base events.EventBase, source events.Source, row agent.DialogueUser) (*events.SessionEvent, error) {
	if row.Root != session.Status.NativeID {
		return nil, errors.New("SDK user observation root does not match the active native session")
	}
	if prev, seen := history.rows[row.Key]; seen {
		if sameContent(prev.Content, row.Content) && prev.Source == row.Source && prev.Kind == row.Kind &&
			prev.Evidence == row.Evidence && prev.Author == row.Author && prev.AliasOf == row.AliasOf &&
			prev.Link == row.Link && prev.InputID == row.InputID &&
			prev.Ambiguous == row.Ambiguous && prev.Conflict == row.Conflict {
			return nil, nil
		}
		row.Revision = true
	}
	if _, err := s.history.CommittedPosition(session.Status.SessionID, base.EventID); !errors.Is(err, store.ErrNotFound) {
		if err != nil {
			return nil, &historyReadFailure{err}
		}
		return nil, nil
	}
	base.ItemID = nativeItemKey(row.Root, row.Key)
	event, err := events.NewEvent(base, row, source)
	if err != nil {
		return nil, err
	}
	return &event, nil
}

func (s *Service) prepareUserObservation(lane *lane, event events.SessionEvent, provider string) (*events.SessionEvent, *dialogueHistory, error) {
	lane.ledger.mu.Lock()
	defer lane.ledger.mu.Unlock()
	history, err := s.laneDialogue(lane)
	if err != nil {
		return nil, nil, err
	}
	native := event.NativeUser()
	if native == nil {
		payload, ok := event.Payload().(events.UserMessage)
		if !ok {
			return nil, nil, errors.New("invalid runtime user observation")
		}
		native = &agent.Event{SessionID: lane.session.Status.NativeID, Payload: payload, Meta: event.Meta}
	}
	row, err := agent.ProjectUser(agent.UserObservation{Event: native, NativeDomain: lane.session.Recovery.RuntimeUID}, nil)
	if err != nil || row == nil {
		return nil, nil, err
	}
	switch provider {
	case "claude":
		row, err = projectClaudeUser(lane.session, history, native, row)
	case "codex":
		row = projectCodexUser(lane.session, history, &event.EventBase, row)
		if row != nil && lane.session.Recovery.ImportedThrough != 0 {
			row = redactUnboundHandoffContext(row)
		}
	}
	if err != nil || row == nil {
		return nil, nil, err
	}
	base := event.EventBase
	if base.Agent == nil {
		base.Agent = &events.AgentOrigin{RuntimeName: lane.session.Spec.RuntimeRef, SessionID: row.Root}
	}
	projected, err := s.projectDialogue(lane.session, history, base, event.Source(), *row)
	return projected, history, err
}

func (s *Service) recoverDialogue(session resource.Session) error {
	history, err := s.readDialogue(session)
	if err != nil {
		return err
	}
	for _, submission := range history.results {
		entry := history.inputs[submission.inputID]
		original := session
		if entry.NativeID != session.Status.NativeID {
			for _, target := range session.Recovery.Retired {
				if target.NativeID == entry.NativeID {
					original.Status.NativeID = target.NativeID
					original.Recovery.RuntimeUID = target.RuntimeUID
					break
				}
			}
			for _, target := range session.Recovery.Previous {
				if target.NativeID == entry.NativeID {
					original.Status.NativeID = target.NativeID
					original.Recovery.RuntimeUID = target.RuntimeUID
					break
				}
			}
		}
		event, err := s.projectSubmitted(original, history, entry, submission.origin)
		if err != nil {
			return err
		}
		if event != nil {
			if err := s.commitHistory(*event); err != nil {
				return err
			}
			row := event.Payload().(agent.DialogueUser)
			history.rows[row.Key] = row
		}
	}
	return nil
}
