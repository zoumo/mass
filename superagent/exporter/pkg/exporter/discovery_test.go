package exporter

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type discoveryTestCore struct {
	issues  func(since, cursor string, limit int) (changePage[Issue], error)
	tickets func(since, from, cursor string, limit int) (changePage[Ticket], error)
}

func (c discoveryTestCore) ListIssues(_ context.Context, since, cursor string, limit int) (changePage[Issue], error) {
	if c.issues == nil {
		return changePage[Issue]{}, nil
	}
	return c.issues(since, cursor, limit)
}

func (c discoveryTestCore) ListTickets(_ context.Context, since, from, cursor string, limit int) (changePage[Ticket], error) {
	if c.tickets == nil {
		return changePage[Ticket]{}, nil
	}
	return c.tickets(since, from, cursor, limit)
}

func TestDiscoveryResumesFrozenPageAndAdvancesFilteredKinds(t *testing.T) {
	ctx := t.Context()
	binding := discoveryTestBinding()
	binding.IssueCreatedAtFrom = "2026-12-04T08:00:00+08:00"
	path := filepath.Join(t.TempDir(), "discovery.sqlite")
	queue, err := OpenCandidateQueue(ctx, path, binding)
	require.NoError(t, err)
	t.Cleanup(func() {
		if queue != nil {
			_ = queue.Close()
		}
	})
	const version = "2026-12-04T00:00:00.000000001Z"
	const upper = "2026-12-04T00:00:00.000000002Z"
	failed := errors.New("second page unavailable")
	discoverer, err := NewDiscoverer(queue, discoveryTestCore{
		issues: func(since, cursor string, limit int) (changePage[Issue], error) {
			require.Equal(t, discoveryInitialSince, since)
			require.Equal(t, 2, limit)
			if cursor == "page-two" {
				return changePage[Issue]{}, failed
			}
			require.Empty(t, cursor)
			return changePage[Issue]{
				Items: []Issue{
					{ID: "outside", CreatedAt: "2026-12-03T23:59:59Z", UpdatedAt: version},
					{ID: "first", CreatedAt: "2026-12-04T00:00:00Z", UpdatedAt: version},
				},
				NextCursor: "page-two", UpdatedThrough: upper,
			}, nil
		},
		tickets: func(since, from, cursor string, limit int) (changePage[Ticket], error) {
			require.Equal(t, discoveryInitialSince, since)
			require.Equal(t, "2026-12-04T00:00:00Z", from)
			require.Empty(t, cursor)
			require.Equal(t, 2, limit)
			// The filtered set can be empty even when the collection has advanced.
			return changePage[Ticket]{UpdatedThrough: upper}, nil
		},
	}, 2)
	require.NoError(t, err)
	require.ErrorIs(t, discoverer.Scan(ctx), failed)

	checkpoint, err := queue.checkpoint(ctx, IssueCandidate)
	require.NoError(t, err)
	require.Equal(t, discoveryCheckpoint{since: discoveryInitialSince, cursor: "page-two", upper: upper}, checkpoint)
	checkpoint, err = queue.checkpoint(ctx, TicketCandidate)
	require.NoError(t, err)
	require.Equal(t, discoveryCheckpoint{since: upper}, checkpoint)
	// Candidates from committed pages can be processed even while the scan is incomplete.
	now := time.Now().Add(time.Hour)
	first := claimDiscoveryCandidate(t, queue, now)
	require.Equal(t, "first", first.ID)
	require.Equal(t, version, queueVersion(first.Version))
	removed, err := queue.Complete(ctx, *first, first.Version)
	require.NoError(t, err)
	require.True(t, removed)
	requireNoDueCandidate(t, queue, now)

	require.NoError(t, queue.Close())
	queue, err = OpenCandidateQueue(ctx, path, binding)
	require.NoError(t, err)
	discoverer, err = NewDiscoverer(queue, discoveryTestCore{
		issues: func(since, cursor string, _ int) (changePage[Issue], error) {
			require.Equal(t, discoveryInitialSince, since)
			require.Equal(t, "page-two", cursor)
			return changePage[Issue]{
				Items:          []Issue{{ID: "second", CreatedAt: "2026-12-04T00:00:00Z", UpdatedAt: upper}},
				UpdatedThrough: upper,
			}, nil
		},
		tickets: func(since, from, cursor string, _ int) (changePage[Ticket], error) {
			require.Equal(t, upper, since)
			require.Equal(t, "2026-12-04T00:00:00Z", from)
			require.Empty(t, cursor)
			return changePage[Ticket]{
				Items:          []Ticket{{ID: "changed-ticket", UpdatedAt: "2026-12-04T00:00:00.000000003Z"}},
				UpdatedThrough: "2026-12-04T00:00:00.000000003Z",
			}, nil
		},
	}, 2)
	require.NoError(t, err)
	require.NoError(t, discoverer.Scan(ctx))
	second := claimDiscoveryCandidate(t, queue, now)
	require.Equal(t, CandidateKey{Kind: IssueCandidate, ID: "second"}, second.CandidateKey)
	ticket := claimDiscoveryCandidate(t, queue, now)
	require.Equal(t, CandidateKey{Kind: TicketCandidate, ID: "changed-ticket"}, ticket.CandidateKey)
	requireNoDueCandidate(t, queue, now)
}

func TestDiscoveryRollsBackCandidateWhenCheckpointWriteFails(t *testing.T) {
	ctx := t.Context()
	queue := openDiscoveryTestQueue(t, discoveryTestBinding())
	const upper = "2026-12-04T00:00:00.000000001Z"
	discoverer, err := NewDiscoverer(queue, discoveryTestCore{
		issues: func(since, cursor string, _ int) (changePage[Issue], error) {
			require.Equal(t, discoveryInitialSince, since)
			require.Empty(t, cursor)
			return changePage[Issue]{Items: []Issue{{ID: "issue", UpdatedAt: upper}}, UpdatedThrough: upper}, nil
		},
	}, 1)
	require.NoError(t, err)
	_, err = queue.db.ExecContext(ctx, `
CREATE TRIGGER reject_issue_checkpoint BEFORE UPDATE ON discovery_checkpoint
WHEN NEW.kind = 'issue'
BEGIN
    SELECT RAISE(ABORT, 'injected checkpoint failure');
END`)
	require.NoError(t, err)
	require.ErrorContains(t, discoverer.Scan(ctx), "injected checkpoint failure")
	now := time.Now().Add(time.Hour)
	requireNoDueCandidate(t, queue, now)
	checkpoint, err := queue.checkpoint(ctx, IssueCandidate)
	require.NoError(t, err)
	require.Equal(t, discoveryCheckpoint{since: discoveryInitialSince}, checkpoint)

	_, err = queue.db.ExecContext(ctx, "DROP TRIGGER reject_issue_checkpoint")
	require.NoError(t, err)
	require.NoError(t, discoverer.Scan(ctx))
	checkpoint, err = queue.checkpoint(ctx, IssueCandidate)
	require.NoError(t, err)
	require.Equal(t, discoveryCheckpoint{since: upper}, checkpoint)
	require.Equal(t, "issue", claimDiscoveryCandidate(t, queue, now).ID)
}

func TestDiscoveryRejectsUnsafeBounds(t *testing.T) {
	const upper = "2026-12-04T00:00:00.000000002Z"
	queue := openDiscoveryTestQueue(t, discoveryTestBinding())
	ctx := t.Context()
	pages := []changePage[Issue]{
		{NextCursor: "next", UpdatedThrough: upper},
		{UpdatedThrough: "2026-12-04T00:00:00.000000003Z"},
		{NextCursor: "next", UpdatedThrough: upper},
		{UpdatedThrough: upper},
		{UpdatedThrough: "2026-12-04T00:00:00.000000001Z"},
	}
	discoverer, err := NewDiscoverer(queue, discoveryTestCore{
		issues: func(_, _ string, _ int) (changePage[Issue], error) {
			page := pages[0]
			pages = pages[1:]
			return page, nil
		},
	}, 1)
	require.NoError(t, err)
	require.ErrorContains(t, discoverer.Scan(ctx), "upper bound moved")
	require.ErrorContains(t, discoverer.Scan(ctx), "repeated issue discovery cursor")
	require.NoError(t, discoverer.Scan(ctx))
	require.ErrorContains(t, discoverer.Scan(ctx), "precedes the saved checkpoint")
	checkpoint, err := queue.checkpoint(ctx, IssueCandidate)
	require.NoError(t, err)
	require.Equal(t, discoveryCheckpoint{since: upper}, checkpoint)
}
