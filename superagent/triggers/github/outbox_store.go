package github

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type githubOutboxPhase string

const (
	githubOutboxUnknown   githubOutboxPhase = "unknown"
	githubOutboxSent      githubOutboxPhase = "sent"
	githubOutboxRetryable githubOutboxPhase = "retryable"
	githubOutboxUncertain githubOutboxPhase = "uncertain"
	githubOutboxRejected  githubOutboxPhase = "rejected"
)

type githubOutboxEvidence struct {
	Target    githubReplyTarget
	Phase     githubOutboxPhase
	StartedAt time.Time
	CommentID int64
	URL       string
	ErrorCode string
	RetryFrom string
}

func (s githubStore) outboxEvidence(id string) (githubOutboxEvidence, error) {
	var evidence githubOutboxEvidence
	var started int64
	err := s.db.QueryRowContext(s.ctx, `SELECT repository, subject_type, number, subject_id, phase,
		started_at, comment_id, comment_url, error_code, retry_from FROM github_outbox_evidence WHERE account_id = ? AND outbox_id = ?`, s.accountID, id).
		Scan(&evidence.Target.Repository, &evidence.Target.SubjectType, &evidence.Target.Number, &evidence.Target.SubjectID,
			&evidence.Phase, &started, &evidence.CommentID, &evidence.URL, &evidence.ErrorCode, &evidence.RetryFrom)
	if errors.Is(err, sql.ErrNoRows) {
		return githubOutboxEvidence{}, nil
	}
	evidence.Target.Version, evidence.Target.Kind = 1, "discussion_comment"
	evidence.StartedAt = githubTimeFromValue(started)
	return evidence, err
}

func (s githubStore) saveOutboxEvidence(id string, evidence githubOutboxEvidence) error {
	target := evidence.Target
	_, err := s.db.ExecContext(s.ctx, `INSERT INTO github_outbox_evidence
		(account_id, outbox_id, repository, subject_type, number, subject_id, phase, started_at, comment_id, comment_url, error_code, retry_from)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (account_id, outbox_id) DO UPDATE SET phase = excluded.phase, started_at = excluded.started_at,
		comment_id = excluded.comment_id, comment_url = excluded.comment_url, error_code = excluded.error_code, retry_from = excluded.retry_from`,
		s.accountID, id, target.Repository, target.SubjectType, target.Number, target.SubjectID, evidence.Phase,
		githubTimeValue(evidence.StartedAt), evidence.CommentID, evidence.URL, evidence.ErrorCode, evidence.RetryFrom)
	if err != nil {
		return errors.New("cannot persist GitHub Outbox evidence")
	}
	return nil
}

func (s githubStore) outboxDiscussion(repo string, notice githubNotice) (bool, error) {
	subject := "issue"
	if notice.Pull {
		subject = "pull_request"
	}
	var found bool
	err := s.db.QueryRowContext(s.ctx, `SELECT EXISTS (SELECT 1 FROM github_outbox_evidence
		WHERE account_id = ? AND repository = ? AND subject_type = ? AND number = ? AND phase IN (?, ?, ?))`,
		s.accountID, repo, subject, notice.Number, githubOutboxSent, githubOutboxUnknown, githubOutboxUncertain).Scan(&found)
	return found, err
}

type githubOutboxStatus struct {
	Confirmed int `json:"confirmed"`
	Unknown   int `json:"unknown"`
	Uncertain int `json:"uncertain"`
}

func (s githubStore) readGitHubOutboxStatus(ctx context.Context, tx *sql.Tx) (githubOutboxStatus, error) {
	var status githubOutboxStatus
	err := tx.QueryRowContext(ctx, `SELECT count(CASE WHEN phase = 'sent' THEN 1 END),
		count(CASE WHEN phase = 'unknown' THEN 1 END), count(CASE WHEN phase = 'uncertain' THEN 1 END)
		FROM github_outbox_evidence WHERE account_id = ?`, s.accountID).Scan(&status.Confirmed, &status.Unknown, &status.Uncertain)
	return status, err
}
