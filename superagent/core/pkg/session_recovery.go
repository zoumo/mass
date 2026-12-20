package core

import (
	"context"
	"database/sql"
	"errors"
	"regexp"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

func (s *Store) preparationRevision(ctx context.Context, b SessionBinding) (int, error) {
	switch b.Role {
	case "issue":
		var revision int
		err := s.database().QueryRowContext(ctx, `SELECT body->>'$.revision' FROM issues
 WHERE id=? AND `+issuepkg.IssueBindingID+`=?`, b.OwnerID, b.ID).Scan(&revision)
		return revision, err
	case "ticket":
		return s.ticketHandoffRevision(ctx, b)
	default:
		return b.Generation, nil
	}
}

// Validate the same owner and operation before a lifecycle call and again
// when publishing its result. Cancellation may commit while the RPC runs.
func (s *Store) checkPreparation(ctx context.Context, tx *sql.Tx, saved, b SessionBinding, revision int) (ticketpkg.Ticket, error) {
	if !sameBinding(saved, b) || saved.State != "pending" || saved.RetiredAt != "" ||
		saved.StartEventID != b.StartEventID || saved.SessionID != b.SessionID || saved.SessionUID != b.SessionUID ||
		saved.Name != b.Name || saved.Namespace != b.Namespace || b.Recovery == nil ||
		b.Recovery.SessionID != b.SessionID || b.Recovery.SessionUID != b.SessionUID ||
		saved.Recovery != nil && saved.Recovery.Status == "observing" && saved.Recovery.ID != b.Recovery.ID {
		return ticketpkg.Ticket{}, model.Problem("stale_binding", "Session preparation changed")
	}
	switch saved.Role {
	case "ticket":
		ticket, err := s.ticketForBinding(ctx, tx, saved)
		if err != nil {
			return ticketpkg.Ticket{}, err
		}
		return ticket, checkRevision(ticket.ID, revision, ticket.Revision)
	case "issue":
		issue, err := issuepkg.Read(ctx, tx, saved.OwnerID)
		if err != nil || issue.SessionBindingID != saved.ID {
			return ticketpkg.Ticket{}, model.Problem("stale_binding", "Issue binding changed")
		}
		return ticketpkg.Ticket{}, checkRevision(issue.ID, revision, issue.Revision)
	default:
		return ticketpkg.Ticket{}, checkRevision(saved.ID, revision, saved.Generation)
	}
}

type ResumeDiagnostic struct {
	Classification string `json:"classification"`
	Code           string `json:"code,omitempty"`
	Reason         string `json:"reason,omitempty"`
}

var diagnosticToken = regexp.MustCompile(`^[a-z][a-z0-9_]{0,79}$`)

func temporaryResumeRejection(err error) bool {
	op, ok := errors.AsType[*runtime.OperationError](err)
	return ok && op.Code == "conflict" && (op.Reason == runtime.ResumeReasonCapacity || op.Reason == runtime.ResumeReasonRuntimeUnavailable)
}

func resumeDiagnostic(err error) *ResumeDiagnostic {
	d := &ResumeDiagnostic{Classification: "failed"}
	op, ok := errors.AsType[*runtime.OperationError](err)
	if !ok {
		d.Classification = "outcome_unknown"
		return d
	}
	if diagnosticToken.MatchString(op.Code) {
		d.Code = op.Code
	}
	if diagnosticToken.MatchString(op.Reason) {
		d.Reason = op.Reason
	}
	switch d.Code {
	case "outcome_unknown":
		d.Classification = "outcome_unknown"
	case "conflict":
		switch {
		case temporaryResumeRejection(err):
			d.Classification = "temporarily_unavailable"
		case d.Reason == runtime.ResumeReasonOwnerConflict:
			d.Classification = "owner_conflict"
		case d.Reason == runtime.ResumeReasonRecoveryMaterialMissing || d.Reason == resource.SessionReasonRecoveryMissing:
			d.Classification = "recovery_material_missing"
		}
	}
	return d
}

// Missing material on an unknown Router or Issue requires a conditional
// close. The durable precondition survives a lost reply and a Core restart.
func (s *Server) settleMissingOwner(ctx, call context.Context, c *client.Client, b SessionBinding, revision int, spec resource.SessionSpec, found resource.Session) error {
	r := b.Recovery
	if b.PreviousOwnerUnknown || found.Spec.Archived || !bindingMatches(b, spec, found) ||
		found.Metadata.Generation == 0 || found.Metadata.ResourceVersion == "" {
		return model.Problem("stale_binding", "cannot verify Session before close")
	}
	if r.CloseExpectedVersion == "" {
		r.CloseExpectedVersion, r.CloseGeneration = found.Metadata.ResourceVersion, found.Metadata.Generation
	}
	if found.Metadata.Generation != r.CloseGeneration {
		return model.Problem("stale_binding", "Session generation changed during close")
	}
	if ownershipUnconfirmed(found) && found.Metadata.ResourceVersion == r.CloseExpectedVersion {
		if err := s.store.updateBindingAtRevision(ctx, b, revision); err != nil {
			return err
		}
		ref := bindingSessionRef(b)
		if err := c.CloseSessionWithPrecondition(call, ref, r.CloseExpectedVersion, nil); err != nil {
			return err
		}
		if err := c.GetSession(call, ref, &found); err != nil {
			return err
		}
	}
	version := offlineSessionVersion(found)
	if version == "" || version == r.CloseExpectedVersion || found.Spec.Archived ||
		found.Metadata.Generation != r.CloseGeneration || !bindingMatches(b, spec, found) {
		return model.Problem("conflict", "conditional Session close is unsettled")
	}
	return s.store.replaceSession(ctx, b, revision, BindingClose{At: model.Now(), Method: "conditional_close", ResourceVersion: version})
}
