package github

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/triggers/internal/triggerdb"
)

func legacyFixture(ctx context.Context, t *testing.T, path, owner string) *sql.DB {
	t.Helper()
	db, closeDB, err := triggerdb.Open(ctx, path, triggerdb.Identity{ApplicationID: githubDatabaseApplicationID, Version: 7, Source: githubSource, AccountID: owner}, githubLegacySchema)
	require.NoError(t, err)
	t.Cleanup(closeDB)
	_, err = db.ExecContext(ctx, `INSERT INTO github_repositories(name) VALUES ('demo/project');
INSERT INTO github_pending(repository,message_id,payload) VALUES ('demo/project','one','{}'),('demo/project','two','{}');
UPDATE github_pending SET rejection_code='conflict' WHERE message_id='two';
INSERT INTO github_outbox_evidence
SELECT phase,'demo/project','issue',42,'subject',phase,123,CASE WHEN phase='sent' THEN 2 ELSE 0 END,CASE WHEN phase='sent' THEN 'link' ELSE '' END,'code','retry'
FROM (SELECT 'sent' phase UNION ALL SELECT 'unknown' UNION ALL SELECT 'uncertain' UNION ALL SELECT 'retryable' UNION ALL SELECT 'rejected');`)
	require.NoError(t, err)
	return db
}

func openTestStore(ctx context.Context, t *testing.T, config githubConfig) (githubStore, error) {
	t.Helper()
	store, closeDB, err := openGitHubStore(ctx, config)
	if closeDB != nil {
		t.Cleanup(func() { closeTestStore(t, config.DatabasePath, closeDB) })
	}
	return store, err
}

func closeTestStore(t *testing.T, path string, closeDB func()) {
	t.Helper()
	closeDB()
	_, unlock, err := triggerdb.Lock(path)
	if unlock != nil {
		unlock()
	}
	require.NoError(t, err)
}

func TestGitHubStoreEarlyReturn(t *testing.T) {
	config := githubConfig{DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"), AccountID: "1"}
	t.Run("early", func(t *testing.T) {
		_, err := openTestStore(t.Context(), t, config)
		require.NoError(t, err)
	})
	_, err := openTestStore(t.Context(), t, config)
	require.NoError(t, err)
}

func TestGitHubRejectReadableMismatch(t *testing.T) {
	for _, mode := range []string{"foreign-corrupt", "blob-v7", "blob-v8"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			source := filepath.Join(t.TempDir(), "source.sqlite")
			db := legacyFixture(ctx, t, source, "1")
			if mode == "blob-v8" {
				require.NoError(t, triggerdb.Transaction(db, func(tx *sql.Tx) error { return upgradeGitHub(ctx, tx, "1") }))
			}
			statement := "UPDATE trigger_identity SET source=CAST(source AS BLOB)"
			if mode == "foreign-corrupt" {
				statement = "CREATE TABLE foreign_table(value TEXT)"
			}
			_, err := db.ExecContext(ctx, statement)
			require.NoError(t, err)
			_, err = db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
			require.NoError(t, err)
			main, err := os.ReadFile(source)
			require.NoError(t, err)
			path := filepath.Join(t.TempDir(), "github.sqlite")
			if mode == "foreign-corrupt" {
				var pageSize, page int
				require.NoError(t, db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize))
				require.NoError(t, db.QueryRowContext(ctx, "SELECT rootpage FROM sqlite_schema WHERE name='trigger_identity'").Scan(&page))
				clear(main[(page-1)*pageSize : page*pageSize])
				_, err = db.ExecContext(ctx, "UPDATE trigger_identity SET account_id='3'")
				require.NoError(t, err)
				wal, err := os.ReadFile(source + "-wal")
				require.NoError(t, err)
				require.NotEmpty(t, wal)
				require.NoError(t, os.WriteFile(path+"-wal", wal, 0o600))
			} else {
				var storage string
				var matches bool
				require.NoError(t, db.QueryRowContext(ctx, "SELECT typeof(source),source='github' FROM trigger_identity").Scan(&storage, &matches))
				require.Equal(t, "blob", storage)
				require.False(t, matches)
			}
			require.NoError(t, os.WriteFile(path, main, 0o600))
			before := captureFiles(t, path)
			checkErr := checkGitHubDatabase(ctx, path)
			require.Error(t, checkErr)
			require.Equal(t, before, captureFiles(t, path))
			_, err = openTestStore(ctx, t, githubConfig{DatabasePath: path, AccountID: "2"})
			require.EqualError(t, err, checkErr.Error())
			after := captureFiles(t, path)
			delete(after, "github.sqlite.lock")
			require.Equal(t, before, after)
		})
	}
}

func TestGitHubMixedCheckpoint(t *testing.T) {
	ctx := t.Context()
	for _, owner := range []string{"9223372036854775807", "9223372036854775808", "18446744073709551615"} {
		t.Run(owner, func(t *testing.T) {
			source := filepath.Join(t.TempDir(), "github.sqlite")
			db := legacyFixture(ctx, t, source, owner)
			checkpoint := func() []byte {
				_, err := db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
				require.NoError(t, err)
				main, err := os.ReadFile(source)
				require.NoError(t, err)
				return main
			}
			var pageSize, page int
			require.NoError(t, db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize))
			require.NoError(t, db.QueryRowContext(ctx, "SELECT rootpage FROM sqlite_schema WHERE name='trigger_identity'").Scan(&page))
			old := checkpoint()
			require.NoError(t, triggerdb.Transaction(db, func(tx *sql.Tx) error { return upgradeGitHub(ctx, tx, owner) }))
			wal, err := os.ReadFile(source + "-wal")
			require.NoError(t, err)
			require.NotEmpty(t, wal)
			fresh := checkpoint()
			identity := func(data []byte) []byte { return data[(page-1)*pageSize : page*pageSize] }
			for _, mode := range []string{"7-empty", "8-owner", "corrupt", "7-committed"} {
				t.Run(mode, func(t *testing.T) {
					main := append([]byte(nil), old...)
					switch mode {
					case "7-empty":
						copy(identity(main), identity(fresh))
					case "8-owner":
						main = append([]byte(nil), fresh...)
						copy(identity(main), identity(old))
					case "corrupt":
						clear(identity(main))
					}
					path := filepath.Join(t.TempDir(), "github.sqlite")
					require.NoError(t, os.WriteFile(path, main, 0o600))
					if mode != "7-committed" {
						require.Error(t, checkGitHubDatabase(ctx, path))
						require.NoError(t, os.WriteFile(path+"-wal", nil, 0o600))
						require.Error(t, checkGitHubDatabase(ctx, path))
					}
					require.NoError(t, os.WriteFile(path+"-wal", wal, 0o600))
					before := captureFiles(t, path)
					require.NoError(t, checkGitHubDatabase(ctx, path))
					require.Equal(t, before, captureFiles(t, path))
					for _, account := range []string{"2", "2", owner} {
						t.Run(account, func(t *testing.T) {
							store, err := openTestStore(ctx, t, githubConfig{DatabasePath: path, AccountID: account})
							require.NoError(t, err)
							record, err := store.outboxEvidence("sent")
							require.NoError(t, err)
							if account == owner {
								require.Equal(t, githubOutboxSent, record.Phase)
							} else {
								require.Zero(t, record)
							}
						})
					}
				})
			}
		})
	}
}

func TestGitHubRejectInvalidLegacy(t *testing.T) {
	ctx := t.Context()
	for _, statement := range []string{
		"UPDATE trigger_identity SET source='other'",
		"UPDATE trigger_identity SET account_id=x'31'",
		"UPDATE trigger_identity SET account_id='01'",
		"UPDATE trigger_identity SET account_id='18446744073709551616'",
		"PRAGMA ignore_check_constraints=ON; INSERT INTO trigger_identity VALUES(2,'github','1')",
		"DELETE FROM trigger_identity",
		"CREATE TABLE foreign_table(value TEXT)",
		"DROP INDEX github_pending_fifo",
		"PRAGMA user_version=9",
		"PRAGMA application_id=123",
	} {
		t.Run(statement, func(t *testing.T) {
			source := filepath.Join(t.TempDir(), "source.sqlite")
			db := legacyFixture(ctx, t, source, "1")
			_, err := db.ExecContext(ctx, statement)
			require.NoError(t, err)
			_, err = db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
			require.NoError(t, err)
			data, err := os.ReadFile(source)
			require.NoError(t, err)
			path := filepath.Join(t.TempDir(), "github.sqlite")
			require.NoError(t, os.WriteFile(path, data, 0o600))
			before := captureFiles(t, path)
			require.Error(t, checkGitHubDatabase(ctx, path))
			require.Equal(t, before, captureFiles(t, path))
			_, err = openTestStore(ctx, t, githubConfig{DatabasePath: path, AccountID: "2"})
			require.Error(t, err)
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, data, after)
		})
	}
}

func captureFiles(t *testing.T, path string) map[string]string {
	t.Helper()
	files, err := os.ReadDir(filepath.Dir(path))
	require.NoError(t, err)
	snapshot := map[string]string{}
	for _, entry := range files {
		info, err := entry.Info()
		require.NoError(t, err)
		data, err := os.ReadFile(filepath.Join(filepath.Dir(path), entry.Name()))
		require.NoError(t, err)
		snapshot[entry.Name()] = fmt.Sprintf("%d %x", info.ModTime().UnixNano(), sha256.Sum256(data))
	}
	return snapshot
}

func TestGitHubAccountUpgrade(t *testing.T) {
	for _, owner := range []string{"9223372036854775807", "9223372036854775808", "18446744073709551615"} {
		t.Run(owner, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "github.sqlite")
			legacyFixture(ctx, t, path, owner)
			source := filepath.Join(t.TempDir(), "copy.sqlite")
			for _, suffix := range []string{"", "-wal"} {
				data, err := os.ReadFile(path + suffix)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(source+suffix, data, 0o600))
			}
			before := captureFiles(t, source)
			require.NoError(t, checkGitHubDatabase(ctx, source))
			require.Equal(t, before, captureFiles(t, source))
			repo := githubRepository{Repository: "demo/project"}
			config := githubConfig{DatabasePath: source, Repositories: []githubRepository{repo}}
			var first githubPendingItem
			for step, account := range []string{"2", owner, "2", owner} {
				func() {
					t.Logf("step %d account %s", step, account)
					config.AccountID = account
					store, closeDB, err := openGitHubStore(ctx, config)
					if closeDB != nil {
						defer closeTestStore(t, config.DatabasePath, closeDB)
					}
					require.NoError(t, err)
					status, err := store.readStatus(ctx)
					require.NoError(t, err)
					if account == owner {
						require.Equal(t, githubOutboxStatus{Confirmed: 1, Unknown: 1, Uncertain: 1}, status.Outbox)
						for _, phase := range []githubOutboxPhase{"sent", "unknown", "uncertain", "retryable", "rejected"} {
							evidence, err := store.outboxEvidence(string(phase))
							require.NoError(t, err)
							require.Equal(t, phase, evidence.Phase)
							require.Equal(t, "demo/project", evidence.Target.Repository)
							require.Equal(t, "issue", evidence.Target.SubjectType)
							require.Equal(t, 42, evidence.Target.Number)
							require.Equal(t, "subject", evidence.Target.SubjectID)
							if phase == githubOutboxSent {
								require.Equal(t, int64(2), evidence.CommentID)
								require.Equal(t, "link", evidence.URL)
							}
							require.Equal(t, int64(123), evidence.StartedAt.UnixNano())
							require.Equal(t, "retry", evidence.RetryFrom)
							require.Equal(t, "code", evidence.ErrorCode)
						}
					} else {
						require.Zero(t, status.Outbox)
					}
					found, err := store.outboxDiscussion(repo.Repository, githubNotice{Number: 42})
					require.NoError(t, err)
					require.Equal(t, account == owner, found)
					now := time.Unix(100, 0).UTC()
					scope := githubNoticePrefix + "1"
					if step < 2 {
						require.Zero(t, status.Repositories[repo.Repository].Backlog)
						require.Zero(t, status.RateLimitedUntil)
						require.NoError(t, triggerdb.Transaction(store.db, func(tx *sql.Tx) error {
							return store.saveGitHubNotice(ctx, tx, repo.Repository, now, githubNotice{ID: "1", UpdatedAt: now})
						}))
						stream, err := store.stream(repo.Repository, scope)
						require.NoError(t, err)
						stream.NextAttemptAt = now.Add(time.Duration(step) * time.Hour)
						observations := []githubObservation{{Key: "key", Kind: "opened", Data: []byte("{}"), UpdatedAt: now}}
						queued, err := store.commitReadback(repo, scope, stream, observations, stream.NextAttemptAt, nil)
						require.NoError(t, err)
						require.Equal(t, 1, queued)
						head, err := store.pendingHead(repo.Repository)
						require.NoError(t, err)
						if step == 0 {
							first = head
						} else {
							require.Error(t, store.finishDelivery(repo.Repository, githubDeliveryState{}, first.sequence, ""))
							require.Error(t, store.finishDelivery(repo.Repository, githubDeliveryState{}, first.sequence, "conflict"))
							require.Equal(t, first.payload, head.payload)
						}
					} else {
						head, err := store.pendingHead(repo.Repository)
						require.NoError(t, err)
						require.Equal(t, account, head.accountID)
						require.Equal(t, first.payload, head.payload)
						require.Equal(t, 1, status.Repositories[repo.Repository].Backlog)
						stream, err := store.stream(repo.Repository, scope)
						require.NoError(t, err)
						require.Equal(t, 2, stream.ItemCount)
						require.Equal(t, now.Add(time.Duration(step-2)*time.Hour), stream.NextAttemptAt)
						require.Equal(t, stream.NextAttemptAt, status.RateLimitedUntil)
					}
				}()
			}
		})
	}
}

func TestGitHubObservationVersion(t *testing.T) {
	repo := githubRepository{Repository: "demo/project"}
	item := githubObservation{Key: "key", Kind: "opened"}
	submission, err := item.submission(repo, "scope", 1)
	require.NoError(t, err)
	key := "demo/project\nscope\nkey\nopened\n1"
	require.NotEqual(t, fmt.Sprintf("github:%x", sha256.Sum256([]byte(key))), submission.OperationID)
	require.Equal(t, fmt.Sprintf("github:%x", sha256.Sum256([]byte("github:v8\n"+key))), submission.OperationID)
	require.Equal(t, submission.OperationID, submission.Message.SourceMessageID)
}

func TestGitHubObservationIdentityIsStableAcrossStreams(t *testing.T) {
	repo := githubRepository{Repository: "demo/project"}
	thread := "https://github.com/demo/project/issues/42"
	item := githubObservation{Key: "issue_comment/7", Kind: "comment_created", ThreadID: thread}
	legacyNotification, err := item.submission(repo, "notification/17", 2)
	require.NoError(t, err)
	legacyObject, err := item.submission(repo, "object/issue/42", 2)
	require.NoError(t, err)
	require.NotEqual(t, legacyNotification.OperationID, legacyObject.OperationID)

	notification, err := item.stableSubmission(repo, "notification/17", 2)
	require.NoError(t, err)
	object, err := item.stableSubmission(repo, "object/issue/42", 2)
	require.NoError(t, err)
	require.Equal(t, notification.OperationID, object.OperationID)

	item.Kind = "notification_received"
	notification, err = item.stableSubmission(repo, "notification/17", 2)
	require.NoError(t, err)
	other, err := item.stableSubmission(repo, "notification/18", 2)
	require.NoError(t, err)
	require.NotEqual(t, notification.OperationID, other.OperationID)
}

func TestGitHubAccountInput(t *testing.T) {
	for _, value := range []string{"0", "01", "+1", "-1", " ", " 1", "1 ", "18446744073709551616"} {
		require.False(t, validAccount(value))
	}
	for _, value := range []string{"9223372036854775807", "9223372036854775808", "18446744073709551615", "0", "-1", "18446744073709551616", `"1"`, "01", "1.2"} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprintf(w, `{"id":%s}`, value) }))
		id, err := newGitHubAPI(server.URL, "fixture", time.Second).accountID(t.Context(), "")
		server.Close()
		if validAccount(value) {
			require.NoError(t, err)
			require.Equal(t, value, id)
		} else {
			require.Error(t, err)
		}
	}
}

func TestGitHubRejectOrphanSidecars(t *testing.T) {
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		path := filepath.Join(t.TempDir(), "github.sqlite")
		require.NoError(t, os.WriteFile(path+suffix, []byte("test"), 0o600))
		before := captureFiles(t, path)
		require.Error(t, checkGitHubDatabase(t.Context(), path))
		require.Equal(t, before, captureFiles(t, path))
		_, err := openTestStore(t.Context(), t, githubConfig{DatabasePath: path, AccountID: "1"})
		require.Error(t, err)
		require.NoFileExists(t, path)
	}
}

func TestGitHubRecoveryMustMatchCandidate(t *testing.T) {
	ctx := t.Context()
	for _, mode := range []string{"changed-owner", "mixed-to-seven", "downgrade", "invalid-wal", "empty-evidence"} {
		t.Run(mode, func(t *testing.T) {
			source := filepath.Join(t.TempDir(), "source.sqlite")
			db := legacyFixture(ctx, t, source, "1")
			exec := func(statement string) {
				_, err := db.ExecContext(ctx, statement)
				require.NoError(t, err)
			}
			exec("PRAGMA wal_checkpoint(TRUNCATE)")
			read := func(suffix string) []byte {
				data, err := os.ReadFile(source + suffix)
				require.NoError(t, err)
				return data
			}
			main := read("")
			switch mode {
			case "changed-owner":
				exec("UPDATE trigger_identity SET account_id='2'")
			case "mixed-to-seven", "invalid-wal":
				exec("UPDATE trigger_identity SET account_id=''; PRAGMA wal_checkpoint(TRUNCATE)")
				main = read("")
				exec("UPDATE trigger_identity SET account_id='1'")
			case "downgrade":
				require.NoError(t, triggerdb.Transaction(db, func(tx *sql.Tx) error { return upgradeGitHub(ctx, tx, "1") }))
				exec("PRAGMA wal_checkpoint(TRUNCATE)")
				main = read("")
				exec("DROP TABLE github_pending;DROP TABLE github_snapshots;DROP TABLE github_streams;DROP TABLE github_repositories;DROP TABLE github_rate_limit;DROP TABLE github_outbox_evidence;" + githubLegacySchema + "UPDATE trigger_identity SET account_id='1'; PRAGMA user_version=7")
			case "empty-evidence":
				exec("DELETE FROM github_outbox_evidence")
			}
			wal := read("-wal")
			if mode == "invalid-wal" {
				wal = []byte("invalid")
			}
			path := filepath.Join(t.TempDir(), "github.sqlite")
			require.NoError(t, os.WriteFile(path, main, 0o600))
			require.NoError(t, os.WriteFile(path+"-wal", wal, 0o600))
			require.NoError(t, checkGitHubDatabase(ctx, path))
			if mode == "empty-evidence" {
				store, err := openTestStore(ctx, t, githubConfig{AccountID: "2", DatabasePath: path})
				require.NoError(t, err)
				status, err := store.readStatus(ctx)
				require.NoError(t, err)
				require.Zero(t, status.Outbox)
				return
			}
			for _, account := range []string{"2", "2", "1"} {
				_, err := openTestStore(ctx, t, githubConfig{AccountID: account, DatabasePath: path})
				require.Error(t, err)
				for suffix, expected := range map[string][]byte{"": main, "-wal": wal} {
					actual, err := os.ReadFile(path + suffix)
					require.NoError(t, err)
					require.Equal(t, expected, actual)
				}
			}
		})
	}
}

func TestGitHubUpgradeNumberLimit(t *testing.T) {
	const owner = "18446744073709551615"
	for _, limit := range []struct {
		name    string
		maximum int
		upgrade func(context.Context, *sql.Tx, string) error
	}{
		{"native", math.MaxInt, upgradeGitHub},
		{"int32", math.MaxInt32, func(ctx context.Context, tx *sql.Tx, owner string) error {
			return upgradeGitHubWithNumberLimit(ctx, tx, owner, math.MaxInt32)
		}},
	} {
		for _, number := range []int64{2147483647, 2147483648} {
			t.Run(fmt.Sprintf("%s/%d", limit.name, number), func(t *testing.T) {
				ctx := t.Context()
				db := legacyFixture(ctx, t, filepath.Join(t.TempDir(), "github.sqlite"), owner)
				_, err := db.ExecContext(ctx, "UPDATE github_outbox_evidence SET number=? WHERE phase='sent'", number)
				require.NoError(t, err)
				err = triggerdb.Transaction(db, func(tx *sql.Tx) error { return limit.upgrade(ctx, tx, owner) })
				if number > int64(limit.maximum) {
					require.ErrorContains(t, err, "GitHub evidence copy mismatch")
					state, err := readDatabase(ctx, db)
					require.NoError(t, err)
					require.Equal(t, databaseCandidate{version: 7, owner: owner}, state)
					var pending, rejected int
					require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*), count(*) FILTER (WHERE rejection_code<>'') FROM github_pending").Scan(&pending, &rejected))
					require.Equal(t, 2, pending)
					require.Equal(t, 1, rejected)
					var original int64
					require.NoError(t, db.QueryRowContext(ctx, "SELECT number FROM github_outbox_evidence WHERE phase='sent'").Scan(&original))
					require.Equal(t, number, original)
					return
				}
				require.NoError(t, err)
				store := githubStore{ctx: ctx, db: db, accountID: owner}
				evidence, err := store.outboxEvidence("sent")
				require.NoError(t, err)
				require.Equal(t, number, int64(evidence.Target.Number))
			})
		}
	}
}

func TestGitHubCopyFailureRollsBack(t *testing.T) {
	mutations := map[string]string{
		"started_at": "UPDATE github_outbox_evidence SET started_at='invalid' WHERE phase='unknown'",
		"number":     "UPDATE github_outbox_evidence SET number=1.5 WHERE phase='retryable'",
		"comment_id": "UPDATE github_outbox_evidence SET comment_id=1.5 WHERE phase='sent'",
	}
	for _, column := range []string{"outbox_id", "repository", "subject_type", "subject_id", "phase", "comment_url", "error_code", "retry_from"} {
		mutations[column] = fmt.Sprintf("PRAGMA ignore_check_constraints=ON; UPDATE github_outbox_evidence SET %[1]s=CAST(%[1]s AS BLOB) WHERE phase='sent'; PRAGMA ignore_check_constraints=OFF", column)
	}
	for name, statement := range mutations {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "github.sqlite")
			db := legacyFixture(t.Context(), t, path, "1")
			_, err := db.ExecContext(t.Context(), statement)
			require.NoError(t, err)
			require.Error(t, triggerdb.Transaction(db, func(tx *sql.Tx) error { return upgradeGitHub(t.Context(), tx, "1") }))
			state, err := readDatabase(t.Context(), db)
			require.NoError(t, err)
			require.Equal(t, databaseCandidate{version: 7, owner: "1"}, state)
			var pending, rejected int
			require.NoError(t, db.QueryRowContext(t.Context(), "SELECT count(*) FILTER (WHERE rejection_code=''), count(*) FILTER (WHERE rejection_code='conflict') FROM github_pending").Scan(&pending, &rejected))
			require.Equal(t, 1, pending)
			require.Equal(t, 1, rejected)
			var phases string
			require.NoError(t, db.QueryRowContext(t.Context(), "SELECT group_concat(CAST(phase AS TEXT) ORDER BY CAST(phase AS TEXT)) FROM github_outbox_evidence").Scan(&phases))
			require.Equal(t, "rejected,retryable,sent,uncertain,unknown", phases)
		})
	}
}
