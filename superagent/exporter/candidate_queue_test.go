package exporter

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func discoveryTestBinding() QueueBinding {
	return QueueBinding{
		CoreID: "source", CoreEndpoint: "http://core.example", TargetInstance: "https://multica.example",
		WorkspaceID: "workspace", ProjectID: "project",
	}
}

func openDiscoveryTestQueue(t *testing.T, binding QueueBinding) *CandidateQueue {
	t.Helper()
	queue, err := OpenCandidateQueue(t.Context(), filepath.Join(t.TempDir(), "exporter.sqlite"), binding, "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, queue.Close()) })
	return queue
}

func testCandidate(kind, id string, version time.Time) Candidate {
	key := CandidateKey{Kind: kind, ID: id}
	return Candidate{CandidateKey: key, Version: version}
}

func claimDiscoveryCandidate(t *testing.T, queue *CandidateQueue, now time.Time) *CandidateClaim {
	t.Helper()
	claim, err := queue.ClaimDue(t.Context(), now)
	require.NoError(t, err)
	require.NotNil(t, claim)
	return claim
}

func requireNoDueCandidate(t *testing.T, queue *CandidateQueue, now time.Time) {
	t.Helper()
	claim, err := queue.ClaimDue(t.Context(), now)
	require.NoError(t, err)
	require.Nil(t, claim)
}

func TestCandidateQueueVersionsAndDependencyRequeue(t *testing.T) {
	ctx := t.Context()
	queue := openDiscoveryTestQueue(t, discoveryTestBinding())
	v1 := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	v2 := v1.Add(time.Nanosecond).In(time.FixedZone("offset", 3600))
	child := testCandidate(IssueCandidate, "child", v1)
	now := time.Now().Add(time.Hour)

	require.NoError(t, queue.Enqueue(ctx, child))
	claim := claimDiscoveryCandidate(t, queue, now)
	require.Equal(t, child, claim.Candidate)
	require.NoError(t, queue.Enqueue(ctx, testCandidate(IssueCandidate, child.ID, v2)))
	require.NoError(t, queue.Enqueue(ctx, child))
	removed, err := queue.Complete(ctx, *claim, v1)
	require.NoError(t, err)
	require.False(t, removed)

	claim = claimDiscoveryCandidate(t, queue, now)
	require.True(t, claim.Version.Equal(v2))
	parent := testCandidate(TopicCandidate, "parent", time.Time{})
	require.NoError(t, queue.Enqueue(ctx, parent))
	parentClaim := claimDiscoveryCandidate(t, queue, now)
	require.Equal(t, parent, parentClaim.Candidate)
	removed, err = queue.Complete(ctx, *parentClaim, v2)
	require.NoError(t, err)
	require.True(t, removed)

	require.NoError(t, queue.Requeue(ctx, []Candidate{claim.Candidate}))
	removed, err = queue.Complete(ctx, *claim, v2)
	require.NoError(t, err)
	require.False(t, removed)
	current := claimDiscoveryCandidate(t, queue, now)
	_, err = queue.Complete(ctx, *claim, v2)
	require.ErrorIs(t, err, ErrCandidateClaimLost)
	removed, err = queue.Complete(ctx, *current, v2)
	require.NoError(t, err)
	require.True(t, removed)
	requireNoDueCandidate(t, queue, now)
}

func TestCandidateQueueRetryLetsOtherWorkProceed(t *testing.T) {
	ctx := t.Context()
	queue := openDiscoveryTestQueue(t, discoveryTestBinding())
	now := time.Now().Add(time.Hour)
	version := time.Now()
	first := testCandidate(IssueCandidate, "a", version)
	second := testCandidate(IssueCandidate, "b", version)
	require.NoError(t, queue.Requeue(ctx, []Candidate{second, first}))

	claim := claimDiscoveryCandidate(t, queue, now)
	require.Equal(t, first.ID, claim.ID)
	retryAt, err := queue.Retry(ctx, *claim, now, "update_card", "forbidden")
	require.NoError(t, err)
	require.Equal(t, now.Add(time.Second), retryAt)
	require.NoError(t, queue.Enqueue(ctx, testCandidate(first.Kind, first.ID, version.Add(time.Second))))

	claim = claimDiscoveryCandidate(t, queue, now)
	require.Equal(t, second.ID, claim.ID)
	removed, err := queue.Complete(ctx, *claim, version)
	require.NoError(t, err)
	require.True(t, removed)
	requireNoDueCandidate(t, queue, retryAt.Add(-time.Nanosecond))
	claim = claimDiscoveryCandidate(t, queue, retryAt)
	require.Equal(t, first.ID, claim.ID)
	require.Equal(t, 1, claim.Attempts)
	retryAt2, err := queue.Retry(ctx, *claim, retryAt, "update_card", "forbidden")
	require.NoError(t, err)
	require.Equal(t, retryAt.Add(2*time.Second), retryAt2)

	var stage, category string
	require.NoError(t, queue.db.QueryRowContext(ctx, "SELECT failure_stage, failure_category FROM candidate").
		Scan(&stage, &category))
	require.Equal(t, "update_card", stage)
	require.Equal(t, "forbidden", category)
}

func TestCandidateQueueConcurrentClaims(t *testing.T) {
	queue := openDiscoveryTestQueue(t, discoveryTestBinding())
	require.NoError(t, queue.Enqueue(t.Context(), testCandidate(TopicCandidate, "only", time.Now())))
	now := time.Now().Add(time.Hour)
	var wg sync.WaitGroup
	claims := make(chan *CandidateClaim, 8)
	for range cap(claims) {
		wg.Go(func() {
			claim, err := queue.ClaimDue(t.Context(), now)
			if err != nil {
				t.Errorf("claim due candidate: %v", err)
			}
			if claim != nil {
				claims <- claim
			}
		})
	}
	wg.Wait()
	close(claims)
	require.Len(t, claims, 1)
}

func TestCandidateQueueIntentRecovery(t *testing.T) {
	for _, write := range []WriteIntent{{Kind: CardWrite}, {Kind: ReportWrite, ReportID: "report-1"}} {
		t.Run(write.Kind, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "exporter.sqlite")
			binding := discoveryTestBinding()
			queue, err := OpenCandidateQueue(ctx, path, binding, "")
			require.NoError(t, err)
			t.Cleanup(func() {
				if queue != nil {
					_ = queue.Close()
				}
			})
			version := time.Now().UTC()
			require.NoError(t, queue.Enqueue(ctx, testCandidate(IssueCandidate, "source-issue", version)))
			now := time.Now().Add(time.Hour)
			claim := claimDiscoveryCandidate(t, queue, now)
			invalid := write
			invalid.Phase = IntentResultUnknown
			require.ErrorContains(t, queue.SetIntent(ctx, claim, invalid), "invalid candidate intent transition")

			for _, phase := range []string{IntentPrepared, IntentResultUnknown, IntentAcknowledged} {
				oldClaim := *claim
				write.Phase = phase
				require.NoError(t, queue.SetIntent(ctx, claim, write))
				require.NoError(t, queue.Close())
				queue, err = OpenCandidateQueue(ctx, path, binding, "")
				require.NoError(t, err)
				claim = claimDiscoveryCandidate(t, queue, now)
				require.Equal(t, write, claim.Intent)
				_, err = queue.Complete(ctx, oldClaim, version)
				require.ErrorIs(t, err, ErrCandidateClaimLost)
				_, err = queue.Complete(ctx, *claim, version)
				require.ErrorIs(t, err, ErrCandidateIntentPending)
			}

			require.NoError(t, queue.SetIntent(ctx, claim, WriteIntent{}))
			removed, err := queue.Complete(ctx, *claim, version)
			require.NoError(t, err)
			require.True(t, removed)
		})
	}
}

func TestCandidateQueueBindingAndProcessLock(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "exporter.sqlite")
	binding := discoveryTestBinding()
	queue, err := OpenCandidateQueue(ctx, path, binding, "")
	require.NoError(t, err)
	_, err = OpenCandidateQueue(ctx, path, binding, "")
	require.ErrorContains(t, err, "lock exporter state")
	require.NoError(t, queue.Close())

	mutations := map[string]func(*QueueBinding){
		"source":          func(b *QueueBinding) { b.CoreID = "other" },
		"source endpoint": func(b *QueueBinding) { b.CoreEndpoint = "https://other-core.example" },
		"target endpoint": func(b *QueueBinding) { b.TargetInstance = "https://other-multica.example" },
		"workspace":       func(b *QueueBinding) { b.WorkspaceID = "other" },
		"project":         func(b *QueueBinding) { b.ProjectID = "other" },
		"filter":          func(b *QueueBinding) { b.TopicCreatedAtFrom = "2026-12-04T00:00:00Z" },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			different := binding
			mutate(&different)
			_, err := OpenCandidateQueue(t.Context(), path, different, "")
			require.ErrorContains(t, err, "different source, target or Topic filter")
		})
	}
}

func TestCandidateQueueImportsLegacyPendingBeforeRescan(t *testing.T) {
	for _, transition := range []struct {
		legacy string
		modern string
	}{{"create", IntentResultUnknown}, {"metadata", IntentAcknowledged}} {
		t.Run(transition.legacy, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			path := filepath.Join(dir, "exporter.sqlite")
			legacyPath := filepath.Join(dir, "original.json")
			legacy := `{"version":2,"coreId":"source","target":{"workspaceId":"workspace","projectId":"project"},
"topicSince":"2026-12-04T00:00:00Z","topicCursor":"opaque","topicUpper":"2026-12-04T00:00:02Z",
"issueSince":"2026-12-04T00:00:00Z","pending":{"key":"source/issue/a%2Fb","kind":"issue","phase":"` + transition.legacy + `"}}`
			require.NoError(t, os.WriteFile(legacyPath, []byte(legacy), 0o600))
			binding := discoveryTestBinding()
			queue, err := OpenCandidateQueue(ctx, path, binding, legacyPath)
			require.NoError(t, err)
			t.Cleanup(func() {
				if queue != nil {
					_ = queue.Close()
				}
			})
			for _, kind := range []string{TopicCandidate, IssueCandidate} {
				checkpoint, err := queue.checkpoint(ctx, kind)
				require.NoError(t, err)
				require.Equal(t, discoveryCheckpoint{since: discoveryInitialSince}, checkpoint)
			}

			original, err := os.ReadFile(legacyPath)
			require.NoError(t, err)
			require.Equal(t, legacy, string(original))
			_, err = lockQueuePath(legacyPath)
			require.Error(t, err)

			now := time.Now().Add(time.Hour)
			claim := claimDiscoveryCandidate(t, queue, now)
			require.Equal(t, CandidateKey{Kind: IssueCandidate, ID: "a/b"}, claim.CandidateKey)
			require.Equal(t, WriteIntent{Kind: CardWrite, Phase: transition.modern}, claim.Intent)
			require.NoError(t, queue.SetIntent(ctx, claim, WriteIntent{}))
			removed, err := queue.Complete(ctx, *claim, time.Time{})
			require.NoError(t, err)
			require.True(t, removed)
			require.NoError(t, queue.Close())

			queue, err = OpenCandidateQueue(ctx, path, binding, legacyPath)
			require.NoError(t, err)
			requireNoDueCandidate(t, queue, now)
			require.NoError(t, queue.Close())

			require.NoError(t, os.WriteFile(legacyPath, append(original, '\n'), 0o600))
			_, err = OpenCandidateQueue(ctx, path, binding, legacyPath)
			require.ErrorContains(t, err, "differs from the original import")
		})
	}
}

func TestCandidateQueueRejectsLegacyPendingWithWrongTarget(t *testing.T) {
	dir := t.TempDir()
	legacyPath := filepath.Join(dir, "original.json")
	require.NoError(t, os.WriteFile(legacyPath, []byte(`{"version":2,"coreId":"source",
"target":{"workspaceId":"workspace","projectId":"another"},"pending":{"key":"source/topic/t","phase":"create"}}`), 0o600))
	_, err := OpenCandidateQueue(t.Context(), filepath.Join(dir, "exporter.sqlite"), discoveryTestBinding(), legacyPath)
	require.ErrorContains(t, err, "different target")
}
