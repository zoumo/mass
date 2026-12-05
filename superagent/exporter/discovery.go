package exporter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// DiscoveryCore is the indexed Core change-list interface used by discovery.
type DiscoveryCore interface {
	ListIssues(context.Context, string, string, int) (changePage[Issue], error)
	ListTickets(context.Context, string, string, string, int) (changePage[Ticket], error)
}

type Discoverer struct {
	queue    *CandidateQueue
	core     DiscoveryCore
	pageSize int
	from     time.Time
}

func NewDiscoverer(queue *CandidateQueue, core DiscoveryCore, pageSize int) (*Discoverer, error) {
	if queue == nil || core == nil || pageSize < 1 || pageSize > 200 {
		return nil, errors.New("discovery requires a queue, a Core reader and a page size between 1 and 200")
	}
	d := &Discoverer{queue: queue, core: core, pageSize: pageSize}
	if queue.binding.IssueCreatedAtFrom != "" {
		d.from, _ = time.Parse(time.RFC3339Nano, queue.binding.IssueCreatedAtFrom)
	}
	return d, nil
}

type discoveryCheckpoint struct {
	since  string
	cursor string
	upper  string
}

type discoveryItem struct {
	id        string
	updatedAt string
	createdAt string
}

// Scan completes one bounded scan per kind. An error in one kind leaves its
// previous page committed and does not prevent scanning the other kind.
func (d *Discoverer) Scan(ctx context.Context) error {
	issueErr := d.scanKind(ctx, IssueCandidate)
	if ctx.Err() != nil {
		return errors.Join(issueErr, ctx.Err())
	}
	return errors.Join(issueErr, d.scanKind(ctx, TicketCandidate))
}

func (d *Discoverer) scanKind(ctx context.Context, kind string) error {
	checkpoint, err := d.queue.checkpoint(ctx, kind)
	if err != nil {
		return fmt.Errorf("read %s discovery checkpoint: %w", kind, err)
	}
	seen := map[string]bool{}
	for {
		if checkpoint.cursor != "" {
			seen[checkpoint.cursor] = true
		}
		next, candidates, err := d.readPage(ctx, kind, checkpoint)
		if err != nil {
			return fmt.Errorf("scan %s candidates: %w", kind, err)
		}
		if seen[next.cursor] {
			return fmt.Errorf("repeated %s discovery cursor", kind)
		}
		if err := d.queue.commitPage(ctx, kind, checkpoint, next, candidates); err != nil {
			return fmt.Errorf("commit %s discovery page: %w", kind, err)
		}
		if next.cursor == "" {
			return nil
		}
		checkpoint = next
	}
}

func (d *Discoverer) readPage(ctx context.Context, kind string, checkpoint discoveryCheckpoint) (discoveryCheckpoint, []Candidate, error) {
	var items []discoveryItem
	var upper, cursor string
	if kind == IssueCandidate {
		page, err := d.core.ListIssues(ctx, checkpoint.since, checkpoint.cursor, d.pageSize)
		if err != nil {
			return checkpoint, nil, err
		}
		upper, cursor = page.UpdatedThrough, page.NextCursor
		items = make([]discoveryItem, 0, len(page.Items))
		for _, item := range page.Items {
			items = append(items, discoveryItem{id: item.ID, updatedAt: item.UpdatedAt, createdAt: item.CreatedAt})
		}
	} else {
		page, err := d.core.ListTickets(ctx, checkpoint.since, d.queue.binding.IssueCreatedAtFrom, checkpoint.cursor, d.pageSize)
		if err != nil {
			return checkpoint, nil, err
		}
		upper, cursor = page.UpdatedThrough, page.NextCursor
		items = make([]discoveryItem, 0, len(page.Items))
		for _, item := range page.Items {
			items = append(items, discoveryItem{id: item.ID, updatedAt: item.UpdatedAt})
		}
	}
	next, limit, err := nextDiscoveryCheckpoint(checkpoint, upper, cursor, len(items))
	if err != nil {
		return checkpoint, nil, err
	}
	since, err := time.Parse(time.RFC3339Nano, checkpoint.since)
	if err != nil {
		return checkpoint, nil, err
	}
	candidates := make([]Candidate, 0, len(items))
	for _, item := range items {
		version, err := time.Parse(time.RFC3339Nano, item.updatedAt)
		if err != nil || !version.After(since) || version.After(limit) || item.id == "" {
			return checkpoint, nil, errors.New("invalid candidate ID or version outside Core change bounds")
		}
		if kind == IssueCandidate && !d.from.IsZero() {
			created, err := time.Parse(time.RFC3339Nano, item.createdAt)
			if err != nil {
				return checkpoint, nil, errors.New("invalid Issue creation timestamp from Core")
			}
			if created.Before(d.from) {
				continue
			}
		}
		key := CandidateKey{Kind: kind, ID: item.id}
		candidates = append(candidates, Candidate{CandidateKey: key, Version: version})
	}
	return next, candidates, nil
}

func nextDiscoveryCheckpoint(previous discoveryCheckpoint, upper, cursor string, count int) (discoveryCheckpoint, time.Time, error) {
	if upper == "" {
		if count == 0 && cursor == "" && previous.since == discoveryInitialSince && previous.upper == "" {
			return previous, time.Time{}, nil
		}
		return previous, time.Time{}, errors.New("missing high-water timestamp in Core change page")
	}
	limit, err := time.Parse(time.RFC3339Nano, upper)
	if err != nil {
		return previous, time.Time{}, errors.New("invalid Core change upper bound")
	}
	since, err := time.Parse(time.RFC3339Nano, previous.since)
	if err != nil {
		return previous, time.Time{}, err
	}
	if limit.Before(since) {
		return previous, time.Time{}, errors.New("change data from Core precedes the saved checkpoint")
	}
	normalizedUpper := queueVersion(limit)
	if previous.upper != "" && previous.upper != normalizedUpper {
		return previous, time.Time{}, errors.New("change upper bound moved during pagination")
	}
	if cursor != "" {
		return discoveryCheckpoint{since: previous.since, cursor: cursor, upper: normalizedUpper}, limit, nil
	}
	return discoveryCheckpoint{since: normalizedUpper}, limit, nil
}

func (q *CandidateQueue) checkpoint(ctx context.Context, kind string) (discoveryCheckpoint, error) {
	var checkpoint discoveryCheckpoint
	err := q.db.QueryRowContext(ctx, "SELECT since, cursor, upper_at FROM discovery_checkpoint WHERE kind = ?", kind).
		Scan(&checkpoint.since, &checkpoint.cursor, &checkpoint.upper)
	return checkpoint, err
}

func (q *CandidateQueue) commitPage(ctx context.Context, kind string, previous, next discoveryCheckpoint, candidates []Candidate) error {
	return q.transaction(ctx, func(tx *sql.Tx) error {
		now := time.Now()
		for _, candidate := range candidates {
			if err := enqueueCandidate(ctx, tx, candidate, now, 0); err != nil {
				return err
			}
		}
		result, err := tx.ExecContext(ctx, `
UPDATE discovery_checkpoint SET since = ?, cursor = ?, upper_at = ?
WHERE kind = ? AND since = ? AND cursor = ? AND upper_at = ?`,
			next.since, next.cursor, next.upper, kind, previous.since, previous.cursor, previous.upper)
		if err != nil {
			return err
		}
		updated, err := result.RowsAffected()
		if err == nil && updated != 1 {
			return errors.New("discovery checkpoint changed while reading a Core page")
		}
		return err
	})
}
