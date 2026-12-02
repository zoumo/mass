package github

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"modernc.org/sqlite"

	"github.com/zoumo/mass/superagent/triggers/internal/triggerdb"
)

func TestGitHubSQLiteDueScopeOrderAndEligibility(t *testing.T) {
	for _, kind := range []struct{ name, prefix, otherKind, otherPrefix string }{
		{"discussion", githubNoticePrefix, "ci", githubTrackedPrefix},
		{"ci", githubTrackedPrefix, "discussion", githubNoticePrefix},
	} {
		t.Run(kind.name, func(t *testing.T) {
			c := githubConfig{
				AccountID: "account", DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
				Repositories: []githubRepository{{Repository: "demo/b"}, {Repository: "demo/a"}, {Repository: "demo/0"}},
			}
			store, closeDB, err := openGitHubStore(t.Context(), c)
			require.NoError(t, err)
			t.Cleanup(closeDB)
			now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
			const seed = `INSERT INTO github_streams
				(repository, scope, kind, active, enabled_at, next_attempt_at, last_success_at)
				VALUES (?, ?, ?, ?, 0, ?, ?)`
			_, err = store.db.ExecContext(t.Context(), "INSERT INTO github_repositories (name) VALUES ('demo/removed')")
			require.NoError(t, err)
			insert := func(repo, scope, streamKind string, active int, nextAttempt, lastSuccess time.Duration) {
				t.Helper()
				_, err := store.db.ExecContext(t.Context(), seed, repo, scope, streamKind, active,
					githubTimeValue(now.Add(nextAttempt)), githubTimeValue(now.Add(lastSuccess)))
				require.NoError(t, err)
			}

			insert("demo/b", kind.prefix+"21", kind.name, 1, -3*time.Second, -time.Second)
			insert("demo/b", kind.prefix+"22", kind.name, 1, -2*time.Second, -20*time.Second)
			insert("demo/0", kind.prefix+"23", kind.name, 1, -2*time.Second, -10*time.Second)
			insert("demo/b", kind.prefix+"24", kind.name, 1, -2*time.Second, -10*time.Second)
			insert("demo/removed", kind.prefix+"25", kind.name, 1, -4*time.Second, -time.Second)
			insert("demo/b", kind.prefix+"26", kind.name, 1, time.Nanosecond, -time.Second)
			insert("demo/b", kind.prefix+"27", kind.name, 0, -10*time.Second, -time.Second)
			insert("demo/b", kind.otherPrefix+"28", kind.name, 1, -10*time.Second, -time.Second)
			insert("demo/b", kind.prefix+"29", kind.otherKind, 1, -10*time.Second, -time.Second)
			want := []string{"demo/b " + kind.prefix + "21", "demo/b " + kind.prefix + "22", "demo/0 " + kind.prefix + "23"}
			for i := 20; i >= 1; i-- {
				scope := fmt.Sprintf("%s%02d", kind.prefix, i)
				insert("demo/a", scope, kind.name, 1, -2*time.Second, -10*time.Second)
			}
			for i := 1; i <= 20; i++ {
				want = append(want, fmt.Sprintf("demo/a %s%02d", kind.prefix, i))
			}
			read := func(config githubConfig, at time.Time) []string {
				t.Helper()
				due, err := store.dueScopes(config, kind.name, kind.prefix, at)
				require.NoError(t, err)
				var keys []string
				for _, item := range due {
					keys = append(keys, item.repository+" "+item.scope)
				}
				return keys
			}
			require.Equal(t, want[:16], read(c, now))
			all := c
			all.Repositories = nil
			require.Equal(t, append([]string{"demo/removed " + kind.prefix + "25"}, want[:15]...), read(all, now))

			// Clear the due work to isolate the cutoff boundary.
			_, err = store.db.ExecContext(t.Context(),
				`UPDATE github_streams SET active = 0 WHERE kind = ? AND next_attempt_at <= ?`, kind.name, githubTimeValue(now))
			require.NoError(t, err)
			require.Empty(t, read(c, now))
			require.Empty(t, read(all, now))
			require.Equal(t, []string{"demo/b " + kind.prefix + "26"}, read(c, now.Add(time.Nanosecond)))
			require.Equal(t, []string{"demo/b " + kind.prefix + "26"}, read(all, now.Add(time.Nanosecond)))
		})
	}
}

func TestGitHubSQLiteDueScopeQueryPlansAndReads(t *testing.T) {
	var smallAll, smallSubset int
	for _, size := range []int{0, 5_000} {
		t.Run(fmt.Sprintf("future_and_removed_%d_each", size), func(t *testing.T) {
			c := githubConfig{
				AccountID: "account", DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
				Repositories: []githubRepository{{Repository: "demo/kept"}, {Repository: "demo/only-future"}},
			}
			ctx := t.Context()
			legacyIdentity := githubDatabaseIdentity(c)
			legacyIdentity.Version = 4
			legacyIdentity.UpgradePrevious = ""
			db, closeV4, err := triggerdb.Open(t.Context(), c.DatabasePath, legacyIdentity, githubBootstrapSchema)
			require.NoError(t, err)
			t.Cleanup(closeV4)
			const seed = `INSERT INTO github_streams (repository, scope, kind, active, enabled_at, next_attempt_at, last_success_at)
				SELECT ?, printf('notification/%06d', n), 'discussion', 1, 0, ?, ? FROM
				(WITH RECURSIVE fixture(n) AS (SELECT 1 WHERE ? > 0 UNION ALL SELECT n + 1 FROM fixture WHERE n < ?) SELECT n FROM fixture)`
			_, err = db.ExecContext(ctx, "INSERT INTO github_repositories (name) VALUES ('demo/kept'), ('demo/removed'), ('demo/only-future')")
			require.NoError(t, err)
			for _, group := range []struct {
				repo                        string
				nextAttempt, lastSuccess, n int
			}{
				{"demo/kept", 10, 9, 32},
				{"demo/removed", 20, 0, size},
				{"demo/only-future", 21, 0, size},
			} {
				_, err = db.ExecContext(ctx, seed, group.repo, group.nextAttempt, group.lastSuccess, group.n, group.n)
				require.NoError(t, err)
			}

			const legacy = `SELECT repository, scope FROM github_streams
				WHERE kind = ? AND scope GLOB ? AND active = 1 AND next_attempt_at <= ?
				ORDER BY last_success_at, next_attempt_at, repository, scope`
			legacyPlan := githubQueryPlan(t, db, legacy, "discussion", githubNoticePrefix+"*", 20)
			before := githubSchedulePageLookups(t, db)
			rows, err := db.QueryContext(ctx, legacy, "discussion", githubNoticePrefix+"*", 20)
			require.NoError(t, err)
			accepted, candidates := 0, 0
			for rows.Next() && accepted < 16 {
				var repo, scope string
				require.NoError(t, rows.Scan(&repo, &scope))
				candidates++
				if _, ok := c.repository(repo); ok {
					accepted++
				}
			}
			require.NoError(t, rows.Err())
			require.NoError(t, rows.Close())
			require.Equal(t, 16, accepted)
			legacyReads := githubSchedulePageLookups(t, db) - before
			t.Logf("v4 legacy subset plan=%v candidates=%d SQLite page lookups=%d", legacyPlan, candidates, legacyReads)
			closeV4()

			store, closeDB, err := openGitHubStore(t.Context(), c)
			require.NoError(t, err)
			t.Cleanup(closeDB)
			_, err = store.db.ExecContext(ctx, "ANALYZE github_streams")
			require.NoError(t, err)
			allPlan := githubQueryPlan(t, store.db, githubDueScopesAll, "discussion", githubNoticePrefix+"*", 20, 16)
			require.Equal(t, []string{"SEARCH github_streams USING COVERING INDEX github_due_streams_by_kind (kind=? AND next_attempt_at<?)"}, allPlan)
			subsetPlan := githubQueryPlan(t, store.db, githubDueScopesByRepository, "demo/kept", "discussion", githubNoticePrefix+"*", 20, 16)
			require.Equal(t, []string{"SEARCH github_streams USING COVERING INDEX github_due_streams_by_repository (repository=? AND kind=? AND next_attempt_at<?)"}, subsetPlan)

			all := c
			all.Repositories = nil
			now := time.Unix(0, 20)
			before = githubSchedulePageLookups(t, store.db)
			globalDue, err := store.dueScopes(all, "discussion", githubNoticePrefix, now)
			require.NoError(t, err)
			allReads := githubSchedulePageLookups(t, store.db) - before
			require.Len(t, globalDue, 16)
			before = githubSchedulePageLookups(t, store.db)
			subsetDue, err := store.dueScopes(c, "discussion", githubNoticePrefix, now)
			require.NoError(t, err)
			subsetReads := githubSchedulePageLookups(t, store.db) - before
			require.Equal(t, globalDue, subsetDue)
			t.Logf("all plan=%v candidates=%d SQLite page lookups=%d", allPlan, len(globalDue), allReads)
			t.Logf("subset plan=%v candidates=%d SQLite page lookups=%d", subsetPlan, len(subsetDue), subsetReads)
			if size == 0 {
				smallAll, smallSubset = allReads, subsetReads
			} else {
				// A deeper B-tree can add a few page lookups per seek.
				require.LessOrEqual(t, allReads, smallAll+12)
				require.LessOrEqual(t, subsetReads, smallSubset+12)
				require.Greater(t, legacyReads, 100)
			}
		})
	}
}

func githubQueryPlan(t *testing.T, db *sql.DB, query string, args ...any) []string {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	require.NoError(t, err)
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, auxiliary int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &auxiliary, &detail))
		plan = append(plan, detail)
	}
	require.NoError(t, rows.Err())
	return plan
}

func githubSchedulePageLookups(t *testing.T, db *sql.DB) int {
	t.Helper()
	conn, err := db.Conn(t.Context())
	require.NoError(t, err)
	defer conn.Close()
	var hits, misses int
	require.NoError(t, conn.Raw(func(driverConn any) error {
		status := driverConn.(sqlite.DBStatus)
		var err error
		hits, _, err = status.Status(sqlite.DBStatusCacheHit, false)
		if err != nil {
			return err
		}
		misses, _, err = status.Status(sqlite.DBStatusCacheMiss, false)
		return err
	}))
	return hits + misses
}
