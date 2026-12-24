package server

import (
	"context"
	"database/sql"

	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

func (s *Store) checkRoleBindingCurrent(ctx context.Context, b sessionpkg.SessionBinding) error {
	tx, err := s.beginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return storageError()
	}
	defer func() { _ = tx.Rollback() }()
	current, err := readBindingByID(ctx, tx, b.ID)
	if err != nil || !sameBinding(current, b) || current.Generation != b.Generation || current.StartEventID != b.StartEventID ||
		current.State != "ready" || current.RetiredAt != "" || current.ReplacementStarted || current.HandoffPending {
		return model.Problem("stale_binding", "binding is no longer current")
	}
	return nil
}

func replacementRevision(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding) (int, error) {
	if b.Role == "issue" {
		issue, err := issuepkg.Read(ctx, tx, b.OwnerID)
		if err != nil {
			return 0, err
		}
		if issue.SessionBindingID == b.ID {
			return issue.Revision, nil
		}
	} else {
		ticket, err := readTicket(ctx, tx, b.OwnerID)
		if err != nil {
			return 0, err
		}
		if ticket.CurrentSessionBindingID == b.ID {
			return ticket.Revision, nil
		}
	}
	return 0, model.Problem("stale_binding", "target has a newer Session binding")
}

func (s *Store) claimReplacement(ctx context.Context, b sessionpkg.SessionBinding) (sessionpkg.SessionBinding, error) {
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return b, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	current, err := readBindingByID(ctx, tx, b.ID)
	if err != nil {
		return b, err
	}
	if _, err := s.checkPreparation(ctx, tx, current, b, b.Recovery.TargetRevision); err != nil {
		return b, err
	}
	if current.Recovery == nil || current.Recovery.Status != "observing" || current.Recovery.ID != b.Recovery.ID {
		return b, model.Problem("stale_binding", "Session preparation changed before replacement")
	}
	if current.ReplacementStarted {
		return current, nil
	}
	current.ReplacementStarted = true
	if err := saveBindingBody(ctx, tx, current); err != nil {
		return b, err
	}
	return current, tx.Commit()
}

func (s *Store) releaseReplacementClaim(ctx context.Context, b sessionpkg.SessionBinding) {
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()
	current, err := readBindingByID(ctx, tx, b.ID)
	if err != nil || !sameBinding(current, b) || current.Generation != b.Generation || !current.ReplacementStarted ||
		current.Recovery == nil || current.Recovery.ID != b.Recovery.ID {
		return
	}
	current.ReplacementStarted = false
	if saveBindingBody(ctx, tx, current) == nil {
		_ = tx.Commit()
	}
}
