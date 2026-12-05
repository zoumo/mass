package exporter

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	_ "modernc.org/sqlite"

	"golang.org/x/sys/unix"
)

const (
	IssueCandidate  = "issue"
	TicketCandidate = "ticket"

	discoveryInitialSince = "1970-01-01T00:00:00.000000000Z"
	queueTimestampLayout  = "2006-01-02T15:04:05.000000000Z"
)

var (
	errQueueBinding           = errors.New("candidate database belongs to a different Core endpoint, Multica CLI target or Issue filter; restore the original configuration and CLI profile")
	ErrCandidateClaimLost     = errors.New("candidate claim is no longer current")
	ErrCandidateIntentPending = errors.New("candidate has an unresolved intent")
)

// QueueBinding identifies one Core endpoint, resolved Multica target and Issue scope.
type QueueBinding struct {
	CoreEndpoint       string
	TargetRoute        string
	WorkspaceID        string
	ProjectID          string
	IssueCreatedAtFrom string
}

type CandidateKey struct {
	Kind string
	ID   string
}

// Candidate.Version is Core's monotonic business updatedAt. A zero version
// requests a detail read for work without a known version, such as a parent.
type Candidate struct {
	CandidateKey
	Version time.Time
}

type CandidateClaim struct {
	Candidate
	Intent   WriteIntent
	Attempts int
	token    string
	epoch    int64
}

type CandidateQueue struct {
	db      *sql.DB
	lock    *os.File
	binding QueueBinding
}

var candidateQueueSchema = fmt.Sprintf(`
PRAGMA application_id=%d;
PRAGMA user_version=%d;
CREATE TABLE IF NOT EXISTS queue_binding (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    core_endpoint TEXT NOT NULL,
    target_route TEXT NOT NULL,
    workspace_id TEXT NOT NULL,
    project_id TEXT NOT NULL,
    issue_created_from TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS discovery_checkpoint (
    kind TEXT PRIMARY KEY,
    since TEXT NOT NULL,
    cursor TEXT NOT NULL DEFAULT '',
    upper_at TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS candidate (
    kind TEXT NOT NULL CHECK (kind IN ('issue', 'ticket')),
    source_id TEXT NOT NULL CHECK (source_id <> ''),
    version TEXT NOT NULL,
    epoch INTEGER NOT NULL DEFAULT 0,
    ready_at INTEGER NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0,
    failure_stage TEXT NOT NULL DEFAULT '',
    failure_category TEXT NOT NULL DEFAULT '',
    claim TEXT NOT NULL DEFAULT '',
    intent_kind TEXT NOT NULL DEFAULT '',
    intent_phase TEXT NOT NULL DEFAULT '',
    report_id TEXT NOT NULL DEFAULT '',
    create_attempt TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (kind, source_id)
);
CREATE INDEX IF NOT EXISTS candidate_due ON candidate (ready_at, kind ASC, source_id)
    WHERE claim = '';
`, stateApplicationID, stateVersion)

// OpenCandidateQueue holds an exclusive lock on the database file until Close.
func OpenCandidateQueue(ctx context.Context, path string, binding QueueBinding) (*CandidateQueue, error) {
	binding, err := normalizeQueueBinding(binding)
	if err != nil {
		return nil, err
	}
	if path == "" {
		return nil, errors.New("candidate database path is required")
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := checkLegacyStatePath(path); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	lock, err := lockQueueFile(path)
	if err != nil {
		return nil, err
	}
	q := &CandidateQueue{lock: lock, binding: binding}
	if err := q.open(ctx, path); err != nil {
		return nil, errors.Join(err, q.Close())
	}
	return q, nil
}

func normalizeQueueBinding(binding QueueBinding) (QueueBinding, error) {
	binding.CoreEndpoint = strings.TrimRight(binding.CoreEndpoint, "/")
	if !validEndpoint(binding.CoreEndpoint) || binding.TargetRoute == "" || binding.WorkspaceID == "" || binding.ProjectID == "" {
		return QueueBinding{}, errors.New("candidate queue requires a Core endpoint and a resolved Multica target")
	}
	if binding.IssueCreatedAtFrom != "" {
		from, err := time.Parse(time.RFC3339Nano, binding.IssueCreatedAtFrom)
		if err != nil {
			return QueueBinding{}, errors.New("issueCreatedAtFrom must be RFC 3339")
		}
		binding.IssueCreatedAtFrom = from.UTC().Format(time.RFC3339Nano)
	}
	return binding, nil
}

func lockQueueFile(path string) (*os.File, error) {
	// Lock the inode, not a path-derived sidecar. All openers of this file
	// must serialize before any of them can reset abandoned claims.
	lock, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	// An open-file-description lock survives SQLite closing any of its own
	// file descriptors. This byte is outside SQLite's Unix locking range.
	region := unix.Flock_t{Type: unix.F_WRLCK, Whence: unix.SEEK_SET, Len: 1}
	if err := unix.FcntlFlock(lock.Fd(), queueOFDSetLock, &region); err != nil {
		_ = lock.Close()
		return nil, fmt.Errorf("lock exporter state: %w", err)
	}
	return lock, nil
}

func (q *CandidateQueue) open(ctx context.Context, path string) error {
	info, err := q.lock.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return errors.New("exporter state must be a regular file without hard links")
	}
	// SQLite must also use the resolved path so restarts find the same
	// rollback journal, even when the configured path is a symlink.
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	resolved, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !os.SameFile(info, resolved) {
		return errors.New("exporter state path changed while opening the database")
	}
	if err := checkLegacyStatePath(path); err != nil {
		return err
	}
	if err := checkStateHeader(q.lock); err != nil {
		return err
	}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: "mode=rw"}
	q.db, err = sql.Open("sqlite", dsn.String())
	if err != nil {
		return err
	}
	q.db.SetMaxOpenConns(1)
	return q.transaction(ctx, func(tx *sql.Tx) error {
		if err := migrateCandidateState(ctx, tx, q.binding); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, candidateQueueSchema); err != nil {
			return err
		}
		if err := q.bind(ctx, tx); err != nil {
			return err
		}
		// Acquiring the process lock proves that every previous claim is abandoned.
		_, err := tx.ExecContext(ctx, "UPDATE candidate SET claim = '' WHERE claim <> ''")
		return err
	})
}

func (q *CandidateQueue) bind(ctx context.Context, tx *sql.Tx) error {
	var saved QueueBinding
	err := tx.QueryRowContext(ctx, `
SELECT core_endpoint, target_route, workspace_id, project_id, issue_created_from
FROM queue_binding WHERE singleton = 1`).Scan(&saved.CoreEndpoint, &saved.TargetRoute,
		&saved.WorkspaceID, &saved.ProjectID, &saved.IssueCreatedAtFrom)
	if err == nil {
		if saved != q.binding {
			return errQueueBinding
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	b := q.binding
	if _, err := tx.ExecContext(ctx, "INSERT INTO queue_binding (singleton, core_endpoint, target_route, workspace_id, project_id, issue_created_from) VALUES (1, ?, ?, ?, ?, ?)",
		b.CoreEndpoint, b.TargetRoute, b.WorkspaceID, b.ProjectID, b.IssueCreatedAtFrom); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO discovery_checkpoint (kind, since) VALUES (?, ?), (?, ?)",
		IssueCandidate, discoveryInitialSince, TicketCandidate, discoveryInitialSince); err != nil {
		return err
	}
	return nil
}

func (q *CandidateQueue) Close() error {
	if q.lock == nil {
		return nil
	}
	lock := q.lock
	q.lock = nil
	var err error
	if q.db != nil {
		err = q.db.Close()
	}
	return errors.Join(err, lock.Close())
}

func (q *CandidateQueue) transaction(ctx context.Context, run func(*sql.Tx) error) error {
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := run(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func validCandidateKind(kind string) bool {
	return kind == IssueCandidate || kind == TicketCandidate
}

func (c CandidateKey) valid() bool {
	return validCandidateKind(c.Kind) && c.ID != ""
}

func queueVersion(version time.Time) string {
	if version.IsZero() {
		return ""
	}
	return version.UTC().Format(queueTimestampLayout)
}

const upsertCandidateSQL = `
INSERT INTO candidate (kind, source_id, version, ready_at)
VALUES (?, ?, ?, ?)
ON CONFLICT (kind, source_id) DO UPDATE SET
    version = MAX(candidate.version, excluded.version),
    epoch = candidate.epoch + ?
WHERE excluded.version > candidate.version OR ? = 1`

func enqueueCandidate(ctx context.Context, tx *sql.Tx, c Candidate, now time.Time, force int) error {
	if !c.CandidateKey.valid() {
		return errors.New("invalid candidate key")
	}
	_, err := tx.ExecContext(ctx, upsertCandidateSQL, c.Kind, c.ID, queueVersion(c.Version), now.UnixNano(), force, force)
	return err
}

// Enqueue ensures that work exists, including a parent required by a child.
// A duplicate or newer discovery preserves an existing candidate's retry time.
func (q *CandidateQueue) Enqueue(ctx context.Context, candidate Candidate) error {
	return q.enqueue(ctx, candidate, time.Now())
}

func (q *CandidateQueue) enqueue(ctx context.Context, candidate Candidate, readyAt time.Time) error {
	return q.transaction(ctx, func(tx *sql.Tx) error {
		return enqueueCandidate(ctx, tx, candidate, readyAt, 0)
	})
}

// Requeue schedules a bounded set again even at the same business version,
// such as children of a rebuilt parent. A running claim cannot consume it.
func (q *CandidateQueue) Requeue(ctx context.Context, candidates []Candidate) error {
	return q.requeue(ctx, candidates, time.Now())
}

func (q *CandidateQueue) requeue(ctx context.Context, candidates []Candidate, readyAt time.Time) error {
	return q.transaction(ctx, func(tx *sql.Tx) error {
		for _, candidate := range candidates {
			if err := enqueueCandidate(ctx, tx, candidate, readyAt, 1); err != nil {
				return err
			}
		}
		return nil
	})
}

// ClaimDue takes the oldest eligible candidate. It returns nil when all work
// is claimed or delayed. Resolve each claim with Complete or Retry.
func (q *CandidateQueue) ClaimDue(ctx context.Context, now time.Time) (*CandidateClaim, error) {
	var claim *CandidateClaim
	err := q.transaction(ctx, func(tx *sql.Tx) error {
		c := CandidateClaim{token: rand.Text()}
		var version string
		err := tx.QueryRowContext(ctx, `
UPDATE candidate SET claim = ?
WHERE (kind, source_id) = (
    SELECT kind, source_id FROM candidate
    WHERE claim = '' AND ready_at <= ?
    ORDER BY ready_at, kind ASC, source_id LIMIT 1
)
RETURNING kind, source_id, version, epoch, attempts, intent_kind, intent_phase, report_id, create_attempt`, c.token, now.UnixNano()).
			Scan(&c.Kind, &c.ID, &version, &c.epoch, &c.Attempts, &c.Intent.Kind, &c.Intent.Phase, &c.Intent.ReportID, &c.Intent.CreateAttempt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if version != "" {
			c.Version, err = time.Parse(queueTimestampLayout, version)
			if err != nil {
				return err
			}
		}
		claim = &c
		return nil
	})
	if err != nil {
		return nil, err
	}
	return claim, nil
}

// Complete releases the claim and deletes the row if the confirmed version and
// claim epoch cover the queued work. Its bool reports whether a row was removed.
func (q *CandidateQueue) Complete(ctx context.Context, claim CandidateClaim, processedVersion time.Time) (bool, error) {
	if processedVersion.Before(claim.Version) {
		return false, errors.New("processed version is older than the claimed candidate")
	}
	var removed bool
	err := q.transaction(ctx, func(tx *sql.Tx) error {
		var version, intent string
		var epoch int64
		err := tx.QueryRowContext(ctx, `
SELECT version, epoch, intent_kind FROM candidate WHERE kind = ? AND source_id = ? AND claim = ? AND claim <> ''`,
			claim.Kind, claim.ID, claim.token).Scan(&version, &epoch, &intent)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrCandidateClaimLost
		}
		if err != nil {
			return err
		}
		if intent != "" {
			return ErrCandidateIntentPending
		}
		if version <= queueVersion(processedVersion) && epoch == claim.epoch {
			_, err := tx.ExecContext(ctx, "DELETE FROM candidate WHERE kind = ? AND source_id = ?", claim.Kind, claim.ID)
			removed = err == nil
			return err
		}
		_, err = tx.ExecContext(ctx, `
UPDATE candidate SET claim = '', attempts = 0, failure_stage = '', failure_category = '', ready_at = ?
WHERE kind = ? AND source_id = ?`, time.Now().UnixNano(), claim.Kind, claim.ID)
		return err
	})
	return removed && err == nil, err
}

// Retry releases a claim with bounded exponential backoff. Stage and category
// are short, non-sensitive codes owned by the caller, never raw errors.
func (q *CandidateQueue) Retry(ctx context.Context, claim CandidateClaim, now time.Time, stage, category string) (time.Time, error) {
	if !queueFailureCode(stage) || !queueFailureCode(category) {
		return time.Time{}, errors.New("invalid candidate failure stage or category")
	}
	delay := min(time.Second<<min(max(claim.Attempts, 0), 9), 5*time.Minute)
	next := now.Add(delay)
	result, err := q.db.ExecContext(ctx, `
UPDATE candidate SET claim = '', attempts = MIN(attempts + 1, 10), failure_stage = ?, failure_category = ?, ready_at = ?
WHERE kind = ? AND source_id = ? AND claim = ? AND claim <> ''`,
		stage, category, next.UnixNano(), claim.Kind, claim.ID, claim.token)
	if err := requireCandidateClaim(result, err); err != nil {
		return time.Time{}, err
	}
	return next, nil
}

func queueFailureCode(code string) bool {
	if len(code) == 0 || len(code) > 48 {
		return false
	}
	for _, character := range code {
		if (character < 'a' || character > 'z') && (character < '0' || character > '9') && character != '_' && character != '-' {
			return false
		}
	}
	return true
}

func requireCandidateClaim(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count == 0 {
		return ErrCandidateClaimLost
	}
	return err
}
