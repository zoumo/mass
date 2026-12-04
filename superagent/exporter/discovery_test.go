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
	topics func(since, cursor string, limit int) (changePage[Topic], error)
	issues func(since, from, cursor string, limit int) (changePage[Issue], error)
}

func (c discoveryTestCore) ListTopics(_ context.Context, since, cursor string, limit int) (changePage[Topic], error) {
	if c.topics == nil {
		return changePage[Topic]{}, nil
	}
	return c.topics(since, cursor, limit)
}

func (c discoveryTestCore) ListIssues(_ context.Context, since, from, cursor string, limit int) (changePage[Issue], error) {
	if c.issues == nil {
		return changePage[Issue]{}, nil
	}
	return c.issues(since, from, cursor, limit)
}

func TestDiscoveryResumesFrozenPageAndAdvancesFilteredKinds(t *testing.T) {
	ctx := t.Context()
	binding := discoveryTestBinding()
	binding.TopicCreatedAtFrom = "2026-12-04T08:00:00+08:00"
	path := filepath.Join(t.TempDir(), "discovery.sqlite")
	queue, err := OpenCandidateQueue(ctx, path, binding, "")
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
		topics: func(since, cursor string, limit int) (changePage[Topic], error) {
			require.Equal(t, discoveryInitialSince, since)
			require.Equal(t, 2, limit)
			if cursor == "page-two" {
				return changePage[Topic]{}, failed
			}
			require.Empty(t, cursor)
			return changePage[Topic]{
				Items: []Topic{
					{ID: "outside", CreatedAt: "2026-12-03T23:59:59Z", UpdatedAt: version},
					{ID: "first", CreatedAt: "2026-12-04T00:00:00Z", UpdatedAt: version},
				},
				NextCursor: "page-two", UpdatedThrough: upper,
			}, nil
		},
		issues: func(since, from, cursor string, limit int) (changePage[Issue], error) {
			require.Equal(t, discoveryInitialSince, since)
			require.Equal(t, "2026-12-04T00:00:00Z", from)
			require.Empty(t, cursor)
			require.Equal(t, 2, limit)
			// The filtered set can be empty even when the collection has advanced.
			return changePage[Issue]{UpdatedThrough: upper}, nil
		},
	}, 2)
	require.NoError(t, err)
	require.ErrorIs(t, discoverer.Scan(ctx), failed)

	checkpoint, err := queue.checkpoint(ctx, TopicCandidate)
	require.NoError(t, err)
	require.Equal(t, discoveryCheckpoint{since: discoveryInitialSince, cursor: "page-two", upper: upper}, checkpoint)
	checkpoint, err = queue.checkpoint(ctx, IssueCandidate)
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
	queue, err = OpenCandidateQueue(ctx, path, binding, "")
	require.NoError(t, err)
	discoverer, err = NewDiscoverer(queue, discoveryTestCore{
		topics: func(since, cursor string, _ int) (changePage[Topic], error) {
			require.Equal(t, discoveryInitialSince, since)
			require.Equal(t, "page-two", cursor)
			return changePage[Topic]{
				Items:          []Topic{{ID: "second", CreatedAt: "2026-12-04T00:00:00Z", UpdatedAt: upper}},
				UpdatedThrough: upper,
			}, nil
		},
		issues: func(since, from, cursor string, _ int) (changePage[Issue], error) {
			require.Equal(t, upper, since)
			require.Equal(t, "2026-12-04T00:00:00Z", from)
			require.Empty(t, cursor)
			return changePage[Issue]{
				Items:          []Issue{{ID: "changed-issue", UpdatedAt: "2026-12-04T00:00:00.000000003Z"}},
				UpdatedThrough: "2026-12-04T00:00:00.000000003Z",
			}, nil
		},
	}, 2)
	require.NoError(t, err)
	require.NoError(t, discoverer.Scan(ctx))
	second := claimDiscoveryCandidate(t, queue, now)
	require.Equal(t, CandidateKey{Kind: TopicCandidate, ID: "second"}, second.CandidateKey)
	issue := claimDiscoveryCandidate(t, queue, now)
	require.Equal(t, CandidateKey{Kind: IssueCandidate, ID: "changed-issue"}, issue.CandidateKey)
	requireNoDueCandidate(t, queue, now)
}

func TestDiscoveryRollsBackCandidateWhenCheckpointWriteFails(t *testing.T) {
	ctx := t.Context()
	queue := openDiscoveryTestQueue(t, discoveryTestBinding())
	const upper = "2026-12-04T00:00:00.000000001Z"
	discoverer, err := NewDiscoverer(queue, discoveryTestCore{
		topics: func(since, cursor string, _ int) (changePage[Topic], error) {
			require.Equal(t, discoveryInitialSince, since)
			require.Empty(t, cursor)
			return changePage[Topic]{Items: []Topic{{ID: "topic", UpdatedAt: upper}}, UpdatedThrough: upper}, nil
		},
	}, 1)
	require.NoError(t, err)
	_, err = queue.db.ExecContext(ctx, `
CREATE TRIGGER reject_topic_checkpoint BEFORE UPDATE ON discovery_checkpoint
WHEN NEW.kind = 'topic'
BEGIN
    SELECT RAISE(ABORT, 'injected checkpoint failure');
END`)
	require.NoError(t, err)
	require.ErrorContains(t, discoverer.Scan(ctx), "injected checkpoint failure")
	now := time.Now().Add(time.Hour)
	requireNoDueCandidate(t, queue, now)
	checkpoint, err := queue.checkpoint(ctx, TopicCandidate)
	require.NoError(t, err)
	require.Equal(t, discoveryCheckpoint{since: discoveryInitialSince}, checkpoint)

	_, err = queue.db.ExecContext(ctx, "DROP TRIGGER reject_topic_checkpoint")
	require.NoError(t, err)
	require.NoError(t, discoverer.Scan(ctx))
	checkpoint, err = queue.checkpoint(ctx, TopicCandidate)
	require.NoError(t, err)
	require.Equal(t, discoveryCheckpoint{since: upper}, checkpoint)
	require.Equal(t, "topic", claimDiscoveryCandidate(t, queue, now).ID)
}

func TestDiscoveryRejectsUnsafeBounds(t *testing.T) {
	const upper = "2026-12-04T00:00:00.000000002Z"
	queue := openDiscoveryTestQueue(t, discoveryTestBinding())
	ctx := t.Context()
	pages := []changePage[Topic]{
		{NextCursor: "next", UpdatedThrough: upper},
		{UpdatedThrough: "2026-12-04T00:00:00.000000003Z"},
		{NextCursor: "next", UpdatedThrough: upper},
		{UpdatedThrough: upper},
		{UpdatedThrough: "2026-12-04T00:00:00.000000001Z"},
	}
	discoverer, err := NewDiscoverer(queue, discoveryTestCore{
		topics: func(_, _ string, _ int) (changePage[Topic], error) {
			page := pages[0]
			pages = pages[1:]
			return page, nil
		},
	}, 1)
	require.NoError(t, err)
	require.ErrorContains(t, discoverer.Scan(ctx), "upper bound moved")
	require.ErrorContains(t, discoverer.Scan(ctx), "repeated topic discovery cursor")
	require.NoError(t, discoverer.Scan(ctx))
	require.ErrorContains(t, discoverer.Scan(ctx), "precedes the saved checkpoint")
	checkpoint, err := queue.checkpoint(ctx, TopicCandidate)
	require.NoError(t, err)
	require.Equal(t, discoveryCheckpoint{since: upper}, checkpoint)
}
