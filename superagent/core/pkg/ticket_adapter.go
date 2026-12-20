package core

import (
	"context"
	"database/sql"

	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

func internalEventFromDelivery(event delivery.Event) internalEvent {
	refs := make([]ticketpkg.EventReference, 0, len(event.Refs))
	for _, ref := range event.Refs {
		refs = append(refs, ticketpkg.EventReference{Kind: ref.Kind, ID: ref.ID, Inline: ref.Inline})
	}
	return internalEvent{
		ID: event.ID, Kind: event.Kind,
		Sender:    eventIdentity{Kind: event.Sender.Kind, IssueID: event.Sender.IssueID, TicketID: event.Sender.TicketID},
		Recipient: eventIdentity{Kind: event.Recipient.Kind, IssueID: event.Recipient.IssueID, TicketID: event.Recipient.TicketID},
		Content:   event.Content, InternalInfo: event.InternalInfo, Refs: refs,
	}
}

func ticketProfileFromCore(profile ExecutionProfile) ticketpkg.ExecutionProfile {
	return ticketpkg.ExecutionProfile{
		RuntimeRef: profile.RuntimeRef, Model: profile.Model, Effort: profile.Effort,
		DisableNativeEvents: profile.DisableNativeEvents,
	}
}

func coreProfileFromTicket(profile ticketpkg.ExecutionProfile) ExecutionProfile {
	return ExecutionProfile{RuntimeRef: profile.RuntimeRef, Model: profile.Model, Effort: profile.Effort, DisableNativeEvents: profile.DisableNativeEvents}
}

func coreBindingFromTicket(binding ticketpkg.Binding) SessionBinding {
	result := SessionBinding{
		ID: binding.ID, Role: binding.Role, OwnerID: binding.OwnerID, Generation: binding.Generation,
		Workspace: binding.Workspace, Namespace: binding.Namespace, Name: binding.Name,
		ExecutionProfile: coreProfileFromTicket(binding.ExecutionProfile), RuntimeType: binding.RuntimeType,
		RuntimeUID: binding.RuntimeUID, RuntimeVersion: binding.RuntimeVersion, PreviousOwnerUnknown: binding.PreviousOwnerUnknown,
		State: binding.State, CreatedAt: binding.CreatedAt, SessionID: binding.SessionID, SessionUID: binding.SessionUID,
		LastError: binding.LastError, NextAttemptAt: binding.NextAttemptAt, IssueID: binding.IssueID, TicketID: binding.TicketID,
		PreparationStarted: binding.PreparationStarted, HandoffPending: binding.HandoffPending, RetiredAt: binding.RetiredAt,
		ReminderEventID: binding.ReminderEventID, PreviousSessionBindingID: binding.PreviousSessionBindingID,
		StartEventID: binding.StartEventID, RetiredReason: binding.RetiredReason,
	}
	if binding.Close != nil {
		result.Close = &BindingClose{At: binding.Close.At, ResourceVersion: binding.Close.ResourceVersion, Method: binding.Close.Method, Reusable: binding.Close.Reusable}
	}
	if binding.Archive != nil {
		result.Archive = &BindingArchive{OperationID: binding.Archive.OperationID, ExpectedRevision: binding.Archive.ExpectedRevision, NextAttemptAt: binding.Archive.NextAttemptAt, LastError: binding.Archive.LastError}
	}
	if binding.Stop != nil {
		result.Stop = &StopRequest{Status: binding.Stop.Status, RequestedAt: binding.Stop.RequestedAt, DispatchedAt: binding.Stop.DispatchedAt, ObservedAt: binding.Stop.ObservedAt, Receipt: binding.Stop.Receipt, ErrorCode: binding.Stop.ErrorCode, SessionState: binding.Stop.SessionState, ObservationGap: binding.Stop.ObservationGap}
		if binding.Stop.Observation != nil {
			result.Stop.Observation = &StopObservation{EventID: binding.Stop.Observation.EventID, At: binding.Stop.Observation.At, State: binding.Stop.Observation.State, StopReason: binding.Stop.Observation.StopReason}
		}
	}
	if binding.Recovery != nil {
		r := binding.Recovery
		result.Recovery = &Recovery{RecoveryRequest: RecoveryRequest{OperationID: r.OperationID, SessionBindingID: r.SessionBindingID, Mode: r.Mode, Reconciliation: r.Reconciliation, AcceptPossibleDuplicate: r.AcceptPossibleDuplicate, StopRuntime: r.StopRuntime}, ResumeStartedAt: r.ResumeStartedAt, ID: r.ID, CreatedAt: r.CreatedAt, CompletedAt: r.CompletedAt, Status: r.Status, LastError: r.LastError, SessionID: r.SessionID, SessionUID: r.SessionUID, ReplacementSessionBindingID: r.ReplacementSessionBindingID, ReplacementGeneration: r.ReplacementGeneration, ReplacementName: r.ReplacementName, CloseExpectedVersion: r.CloseExpectedVersion, CloseGeneration: r.CloseGeneration, ClosedResource: r.ClosedResource, ResumedResource: r.ResumedResource}
		if r.Resume != nil {
			result.Recovery.Resume = &ResumeDiagnostic{Classification: r.Resume.Classification, Code: r.Resume.Code, Reason: r.Resume.Reason}
		}
		if r.Close != nil {
			result.Recovery.Close = &BindingClose{At: r.Close.At, ResourceVersion: r.Close.ResourceVersion, Method: r.Close.Method, Reusable: r.Close.Reusable}
		}
		for _, release := range r.RelatedReleases {
			result.Recovery.RelatedReleases = append(result.Recovery.RelatedReleases, RuntimeBindingRelease{SessionBindingID: release.SessionBindingID, SessionID: release.SessionID, SessionUID: release.SessionUID, Close: BindingClose{At: release.Close.At, ResourceVersion: release.Close.ResourceVersion, Method: release.Close.Method, Reusable: release.Close.Reusable}})
		}
	}
	return result
}

func ticketBindingFromCore(binding SessionBinding) ticketpkg.Binding {
	result := ticketpkg.Binding{
		ID: binding.ID, Role: binding.Role, OwnerID: binding.OwnerID, Generation: binding.Generation,
		Workspace: binding.Workspace, Namespace: binding.Namespace, Name: binding.Name,
		ExecutionProfile: ticketProfileFromCore(binding.ExecutionProfile), RuntimeType: binding.RuntimeType,
		RuntimeUID: binding.RuntimeUID, RuntimeVersion: binding.RuntimeVersion, PreviousOwnerUnknown: binding.PreviousOwnerUnknown,
		State: binding.State, CreatedAt: binding.CreatedAt, SessionID: binding.SessionID, SessionUID: binding.SessionUID,
		LastError: binding.LastError, NextAttemptAt: binding.NextAttemptAt, IssueID: binding.IssueID, TicketID: binding.TicketID,
		PreparationStarted: binding.PreparationStarted, HandoffPending: binding.HandoffPending, RetiredAt: binding.RetiredAt,
		ReminderEventID: binding.ReminderEventID, PreviousSessionBindingID: binding.PreviousSessionBindingID,
		StartEventID: binding.StartEventID, RetiredReason: binding.RetiredReason,
	}
	if binding.Close != nil {
		result.Close = &ticketpkg.BindingClose{At: binding.Close.At, ResourceVersion: binding.Close.ResourceVersion, Method: binding.Close.Method, Reusable: binding.Close.Reusable}
	}
	if binding.Archive != nil {
		result.Archive = &ticketpkg.BindingArchive{OperationID: binding.Archive.OperationID, ExpectedRevision: binding.Archive.ExpectedRevision, NextAttemptAt: binding.Archive.NextAttemptAt, LastError: binding.Archive.LastError}
	}
	if binding.Stop != nil {
		result.Stop = &ticketpkg.StopRequest{Status: binding.Stop.Status, RequestedAt: binding.Stop.RequestedAt, DispatchedAt: binding.Stop.DispatchedAt, ObservedAt: binding.Stop.ObservedAt, Receipt: binding.Stop.Receipt, ErrorCode: binding.Stop.ErrorCode, SessionState: binding.Stop.SessionState, ObservationGap: binding.Stop.ObservationGap}
		if binding.Stop.Observation != nil {
			result.Stop.Observation = &ticketpkg.StopObservation{EventID: binding.Stop.Observation.EventID, At: binding.Stop.Observation.At, State: binding.Stop.Observation.State, StopReason: binding.Stop.Observation.StopReason}
		}
	}
	if binding.Recovery != nil {
		r := binding.Recovery
		result.Recovery = &ticketpkg.Recovery{RecoveryRequest: ticketpkg.RecoveryRequest{OperationID: r.OperationID, SessionBindingID: r.SessionBindingID, Mode: r.Mode, Reconciliation: r.Reconciliation, AcceptPossibleDuplicate: r.AcceptPossibleDuplicate, StopRuntime: r.StopRuntime}, ResumeStartedAt: r.ResumeStartedAt, ID: r.ID, CreatedAt: r.CreatedAt, CompletedAt: r.CompletedAt, Status: r.Status, LastError: r.LastError, SessionID: r.SessionID, SessionUID: r.SessionUID, ReplacementSessionBindingID: r.ReplacementSessionBindingID, ReplacementGeneration: r.ReplacementGeneration, ReplacementName: r.ReplacementName, CloseExpectedVersion: r.CloseExpectedVersion, CloseGeneration: r.CloseGeneration, ClosedResource: r.ClosedResource, ResumedResource: r.ResumedResource}
		if r.Resume != nil {
			result.Recovery.Resume = &ticketpkg.ResumeDiagnostic{Classification: r.Resume.Classification, Code: r.Resume.Code, Reason: r.Resume.Reason}
		}
		if r.Close != nil {
			result.Recovery.Close = &ticketpkg.BindingClose{At: r.Close.At, ResourceVersion: r.Close.ResourceVersion, Method: r.Close.Method, Reusable: r.Close.Reusable}
		}
		for _, release := range r.RelatedReleases {
			result.Recovery.RelatedReleases = append(result.Recovery.RelatedReleases, ticketpkg.RuntimeBindingRelease{SessionBindingID: release.SessionBindingID, SessionID: release.SessionID, SessionUID: release.SessionUID, Close: ticketpkg.BindingClose{At: release.Close.At, ResourceVersion: release.Close.ResourceVersion, Method: release.Close.Method, Reusable: release.Close.Reusable}})
		}
	}
	return result
}

func (s *Store) currentBoundTicket(ctx context.Context, tx *sql.Tx, b SessionBinding) (ticketpkg.Ticket, SessionBinding, error) {
	t, binding, err := s.ticket.CurrentBound(ctx, tx, ticketBindingFromCore(b))
	return t, coreBindingFromTicket(binding), err
}

func (s *Store) ticketForBinding(ctx context.Context, tx *sql.Tx, b SessionBinding) (ticketpkg.Ticket, error) {
	return s.ticket.TicketForBinding(ctx, tx, ticketBindingFromCore(b))
}

func ticketEventCurrent(ctx context.Context, tx *sql.Tx, b SessionBinding, d internalEvent) (bool, error) {
	if b.Role != "ticket" {
		return false, nil
	}
	t, err := ticketpkg.ReadInIssue(ctx, tx, b.IssueID, b.OwnerID)
	if err != nil {
		if code := errorCode(err); code == "not_found" || code == "stale_binding" {
			return false, nil
		}
		return false, err
	}
	if b.State == "revoked" || t.CurrentSessionBindingID != b.ID || ticketpkg.Terminal(t.Status) {
		return false, nil
	}
	if d.Kind == ticketpkg.ReplyReminderKind {
		return t.Status == "active" && d.ID != "", nil
	}
	return d.Kind == ticketpkg.ContextSupplementKind || t.Status == "active", nil
}
