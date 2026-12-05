package exporter

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func discoveryTestBinding() QueueBinding {
	return QueueBinding{
		CoreEndpoint: "http://core.example", TargetRoute: "example-route",
		WorkspaceID: "workspace",
	}
}

func openDiscoveryTestQueue(t *testing.T, binding QueueBinding) *CandidateQueue {
	t.Helper()
	queue, err := OpenCandidateQueue(t.Context(), filepath.Join(t.TempDir(), "exporter.sqlite"), binding)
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
	child := testCandidate(TicketCandidate, "child", v1)
	now := time.Now().Add(time.Hour)

	require.NoError(t, queue.Enqueue(ctx, child))
	claim := claimDiscoveryCandidate(t, queue, now)
	require.Equal(t, child, claim.Candidate)
	require.NoError(t, queue.Enqueue(ctx, testCandidate(TicketCandidate, child.ID, v2)))
	require.NoError(t, queue.Enqueue(ctx, child))
	removed, err := queue.Complete(ctx, *claim, v1)
	require.NoError(t, err)
	require.False(t, removed)

	claim = claimDiscoveryCandidate(t, queue, now)
	require.True(t, claim.Version.Equal(v2))
	parent := testCandidate(IssueCandidate, "parent", time.Time{})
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
	first := testCandidate(TicketCandidate, "a", version)
	second := testCandidate(TicketCandidate, "b", version)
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
	require.NoError(t, queue.Enqueue(t.Context(), testCandidate(IssueCandidate, "only", time.Now())))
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
	for _, write := range []WriteIntent{{Kind: CardWrite, CreateAttempt: "attempt"}, {Kind: ReportWrite, ReportID: "report-1"}} {
		t.Run(write.Kind, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "exporter.sqlite")
			binding := discoveryTestBinding()
			queue, err := OpenCandidateQueue(ctx, path, binding)
			require.NoError(t, err)
			t.Cleanup(func() {
				if queue != nil {
					_ = queue.Close()
				}
			})
			version := time.Now().UTC()
			require.NoError(t, queue.Enqueue(ctx, testCandidate(TicketCandidate, "source-ticket", version)))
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
				queue, err = OpenCandidateQueue(ctx, path, binding)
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
	queue, err := OpenCandidateQueue(ctx, path, binding)
	require.NoError(t, err)
	_, err = OpenCandidateQueue(ctx, path, binding)
	require.ErrorContains(t, err, "lock exporter state")
	require.NoError(t, queue.Close())

	mutations := map[string]func(*QueueBinding){
		"source endpoint": func(b *QueueBinding) { b.CoreEndpoint = "https://other-core.example" },
		"target endpoint": func(b *QueueBinding) { b.TargetRoute = "other-route" },
		"workspace":       func(b *QueueBinding) { b.WorkspaceID = "other" },
		"filter":          func(b *QueueBinding) { b.IssueCreatedAtFrom = "2026-12-04T00:00:00Z" },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			different := binding
			mutate(&different)
			_, err := OpenCandidateQueue(t.Context(), path, different)
			require.ErrorIs(t, err, errQueueBinding)
		})
	}
}

func TestCandidateQueueWorkspaceMigrationRetainsCheckpointAndIntent(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state.sqlite")
	binding := discoveryTestBinding()
	queue, err := OpenCandidateQueue(ctx, path, binding)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, queue.Close()) })
	now := time.Now().Add(time.Minute)
	candidate := testCandidate(TicketCandidate, "pending-ticket", now.UTC())
	require.NoError(t, queue.Enqueue(ctx, candidate))
	claim := claimDiscoveryCandidate(t, queue, now)
	intent := WriteIntent{Kind: CardWrite, Phase: IntentPrepared, CreateAttempt: "pending-attempt"}
	require.NoError(t, queue.SetIntent(ctx, claim, intent))
	intent.Phase = IntentResultUnknown
	require.NoError(t, queue.SetIntent(ctx, claim, intent))
	_, err = queue.db.ExecContext(ctx, `
ALTER TABLE queue_binding ADD COLUMN project_id TEXT NOT NULL DEFAULT 'old-project';
PRAGMA user_version=2;
UPDATE discovery_checkpoint SET since = '2026-12-01T00:00:00.000000000Z', cursor = 'next-page', upper_at = '2026-12-02T00:00:00.000000000Z'
WHERE kind = 'ticket';`)
	require.NoError(t, err)
	require.NoError(t, queue.Close())

	old, err := os.ReadFile(path)
	require.NoError(t, err)
	different := binding
	different.WorkspaceID = "other-workspace"
	_, err = OpenCandidateQueue(ctx, path, different)
	require.ErrorIs(t, err, errQueueBinding)
	unchanged, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, old, unchanged)

	upgraded, err := OpenCandidateQueue(ctx, path, binding)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, upgraded.Close()) })
	var version int
	require.NoError(t, upgraded.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version))
	require.Equal(t, stateVersion, version)
	var oldColumns int
	require.NoError(t, upgraded.db.QueryRowContext(ctx, "SELECT count(*) FROM pragma_table_info('queue_binding') WHERE name = 'project_id'").Scan(&oldColumns))
	require.Zero(t, oldColumns)
	var since, cursor, upper string
	require.NoError(t, upgraded.db.QueryRowContext(ctx, "SELECT since, cursor, upper_at FROM discovery_checkpoint WHERE kind = 'ticket'").Scan(&since, &cursor, &upper))
	require.Equal(t, "2026-12-01T00:00:00.000000000Z", since)
	require.Equal(t, "next-page", cursor)
	require.Equal(t, "2026-12-02T00:00:00.000000000Z", upper)
	recovered := claimDiscoveryCandidate(t, upgraded, now)
	require.Equal(t, candidate, recovered.Candidate)
	require.Equal(t, intent, recovered.Intent)
}

func TestCandidateQueueProcessLockAliases(t *testing.T) {
	const aliasEnv = "SUPERAGENT_TEST_QUEUE_ALIAS"
	const separateEnv = "SUPERAGENT_TEST_QUEUE_SEPARATE"
	ctx := t.Context()
	binding := discoveryTestBinding()
	now := time.Now().Add(time.Hour)
	if path := os.Getenv(aliasEnv); path != "" {
		contender, err := OpenCandidateQueue(ctx, path, binding)
		if os.Getenv(separateEnv) == "true" {
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, contender.Close()) })
			requireNoDueCandidate(t, contender, now)
			independent := testCandidate(TicketCandidate, "independent", time.Now().UTC())
			require.NoError(t, contender.Enqueue(ctx, independent))
			require.Equal(t, independent, claimDiscoveryCandidate(t, contender, now).Candidate)
			return
		}
		if err == nil {
			t.Cleanup(func() { require.NoError(t, contender.Close()) })
			claim, claimErr := contender.ClaimDue(ctx, now)
			t.Fatalf("second opener took the queue: claimed=%t, err=%v", claim != nil, claimErr)
		}
		require.ErrorContains(t, err, "lock exporter state")
		return
	}

	executable, err := os.Executable()
	require.NoError(t, err)
	for _, kind := range []string{"same_path", "file_symlink", "directory_symlink", "hard_link", "case_alias"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "exporter.sqlite")
			queue, err := OpenCandidateQueue(t.Context(), path, binding)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, queue.Close()) })
			candidate := testCandidate(TicketCandidate, "only", time.Now().UTC())
			require.NoError(t, queue.Enqueue(t.Context(), candidate))
			claim := claimDiscoveryCandidate(t, queue, now)

			alias := path
			separateQueue := false
			switch kind {
			case "file_symlink":
				alias = filepath.Join(t.TempDir(), "linked.sqlite")
				require.NoError(t, os.Symlink(path, alias))
			case "directory_symlink":
				link := filepath.Join(t.TempDir(), "linked-dir")
				require.NoError(t, os.Symlink(dir, link))
				alias = filepath.Join(link, filepath.Base(path))
			case "hard_link":
				alias = filepath.Join(t.TempDir(), "linked.sqlite")
				require.NoError(t, os.Link(path, alias))
			case "case_alias":
				alias = filepath.Join(dir, strings.ToUpper(filepath.Base(path)))
				aliasInfo, err := os.Stat(alias)
				if os.IsNotExist(err) {
					separateQueue = true
					t.Log("case-sensitive filesystem: the uppercase path must open a separate queue")
				} else {
					require.NoError(t, err)
					originalInfo, err := os.Stat(path)
					require.NoError(t, err)
					require.True(t, os.SameFile(originalInfo, aliasInfo))
					t.Log("case-insensitive filesystem: the uppercase path must contend for the same queue")
				}
			}

			cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestCandidateQueueProcessLockAliases$")
			cmd.Env = append(os.Environ(), aliasEnv+"="+alias)
			if separateQueue {
				cmd.Env = append(cmd.Env, separateEnv+"=true")
			}
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", out)
			requireNoDueCandidate(t, queue, now)
			intent := WriteIntent{Kind: ReportWrite, Phase: IntentPrepared, ReportID: "r1"}
			require.NoError(t, queue.SetIntent(t.Context(), claim, intent), "the original claim still owns the candidate")
			require.NoError(t, queue.Close())

			if separateQueue {
				alias = path
			}
			if kind == "hard_link" {
				_, err := OpenCandidateQueue(t.Context(), alias, binding)
				require.ErrorContains(t, err, "hard links")
				require.NoError(t, os.Remove(alias))
				alias = path
			}
			restarted, err := OpenCandidateQueue(t.Context(), alias, binding)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, restarted.Close()) })
			recovered := claimDiscoveryCandidate(t, restarted, now)
			require.Equal(t, candidate, recovered.Candidate)
			require.Equal(t, intent, recovered.Intent)
			require.NotEqual(t, claim.token, recovered.token)
			requireNoDueCandidate(t, restarted, now)
		})
	}
}
