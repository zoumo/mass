package github

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"slices"
	"strconv"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/zoumo/mass/superagent/triggers/internal/triggerdb"
)

type databaseCandidate struct {
	version int
	owner   string
	missing bool
}

type databaseReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func validAccount(value string) bool {
	number, err := strconv.ParseUint(value, 10, 64)
	return err == nil && number != 0 && strconv.FormatUint(number, 10) == value
}

var (
	errDatabaseType = errors.New("invalid Trigger database type")
	errIdentity     = errors.New("invalid GitHub Trigger database identity")
)

func checkGitHubDatabase(ctx context.Context, path string) error {
	if err := triggerdb.CheckParent(path); err != nil {
		return err
	}
	_, err := inspectDestination(ctx, path)
	return err
}

func corruptPage(err error) bool {
	const primaryCodeMask = 0xff
	var failure *sqlite.Error
	return errors.As(err, &failure) && failure.Code()&primaryCodeMask == sqlite3.SQLITE_CORRUPT
}

func inspectDestination(ctx context.Context, path string) (databaseCandidate, error) {
	var empty databaseCandidate
	files := map[string]int64{}
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if err := triggerdb.CheckFile(path + suffix); err != nil {
			return empty, err
		}
		info, err := os.Lstat(path + suffix)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return empty, err
		}
		files[suffix] = info.Size()
	}
	if _, journal := files["-journal"]; journal {
		_, wal := files["-wal"]
		_, shm := files["-shm"]
		if wal || shm {
			return empty, errors.New("conflicting Trigger database sidecars")
		}
	}
	size, exists := files[""]
	if !exists || size == 0 {
		if len(files) > 0 && (!exists || len(files) > 1) {
			return empty, errors.New("unidentified Trigger database sidecars")
		}
		return databaseCandidate{missing: !exists}, nil
	}
	file, err := os.Open(path)
	if err != nil {
		return empty, err
	}
	defer file.Close()
	var header [100]byte
	if _, err = io.ReadFull(file, header[:]); err != nil {
		return empty, errDatabaseType
	}
	page := int(binary.BigEndian.Uint16(header[16:]))
	if page == 1 {
		page = 65536
	}
	if string(header[:16]) != "SQLite format 3\x00" || page < 512 || page&(page-1) != 0 ||
		size < int64(page) || size%int64(page) != 0 || header[18] != header[19] ||
		(header[18] != 1 && header[18] != 2) || string(header[21:24]) != "@  " {
		return empty, errDatabaseType
	}
	app := binary.BigEndian.Uint32(header[68:])
	version := int(binary.BigEndian.Uint32(header[60:]))
	if app == 0 && version == 0 {
		if len(files) != 1 {
			return empty, errors.New("cannot identify Trigger database with sidecars")
		}
	} else if app != githubDatabaseApplicationID {
		return empty, errDatabaseType
	} else if version != 7 && version != 8 {
		return empty, fmt.Errorf("unsupported Trigger database schema version %d (expected 8)", version)
	}
	uri := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&immutable=1"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return empty, err
	}
	defer db.Close()
	candidate, err := readDatabase(ctx, db)
	if err == nil && candidate.version == version && consistent(candidate) {
		return candidate, nil
	}
	if header[18] == 2 && files["-wal"] > 0 && version != 0 && (corruptPage(err) || (err == nil && candidate.version == version && !consistent(candidate))) {
		return databaseCandidate{version: 8}, nil
	}
	if err != nil {
		return empty, err
	}
	return empty, errIdentity
}

func consistent(candidate databaseCandidate) bool {
	return (candidate.version == 7) == (candidate.owner != "")
}

func readDatabase(ctx context.Context, db databaseReader) (databaseCandidate, error) {
	var result databaseCandidate
	var app int
	if err := db.QueryRowContext(ctx, "PRAGMA application_id").Scan(&app); err != nil {
		return result, err
	}
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&result.version); err != nil {
		return result, err
	}
	if app == 0 && result.version == 0 {
		var count int
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema").Scan(&count); err != nil {
			return result, err
		}
		if count != 0 {
			return result, errDatabaseType
		}
		return result, nil
	}
	if app != githubDatabaseApplicationID || (result.version != 7 && result.version != 8) {
		return result, errDatabaseType
	}
	var count, id int
	var source, sourceKind, kind string
	if err := db.QueryRowContext(ctx, "SELECT count(*) OVER (),id,typeof(source),source,typeof(account_id),account_id FROM trigger_identity LIMIT 1").Scan(&count, &id, &sourceKind, &source, &kind, &result.owner); err != nil {
		if corruptPage(err) {
			if schemaErr := checkSchema(ctx, db, result.version); schemaErr != nil {
				return result, schemaErr
			}
		}
		return result, err
	}
	if count != 1 || id != 1 || sourceKind != "text" || source != githubSource || kind != "text" || (result.owner != "" && !validAccount(result.owner)) {
		return result, errIdentity
	}
	return result, checkSchema(ctx, db, result.version)
}

func schemaObjects(ctx context.Context, db databaseReader) ([][4]string, error) {
	rows, err := db.QueryContext(ctx, "SELECT type,name,tbl_name,sql FROM sqlite_schema WHERE name NOT GLOB 'sqlite_*' ORDER BY type,name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var objects [][4]string
	for rows.Next() {
		var object [4]string
		if err := rows.Scan(&object[0], &object[1], &object[2], &object[3]); err != nil {
			return nil, err
		}
		objects = append(objects, object)
	}
	return objects, rows.Err()
}

func checkSchema(ctx context.Context, db databaseReader, version int) error {
	schema := githubSchema
	if version == 7 {
		schema = githubLegacySchema
	}
	reference, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return err
	}
	defer reference.Close()
	if _, err = reference.ExecContext(ctx, triggerdb.IdentityDDL+";"+schema); err != nil {
		return err
	}
	want, err := schemaObjects(ctx, reference)
	if err != nil {
		return err
	}
	got, err := schemaObjects(ctx, db)
	if err != nil {
		return err
	}
	if !slices.Equal(want, got) {
		return errors.New("unexpected GitHub database schema")
	}
	return nil
}

func openGitHubDatabase(ctx context.Context, config githubConfig) (*sql.DB, func(), error) {
	if !validAccount(config.AccountID) {
		return nil, nil, errIdentity
	}
	path, unlock, err := triggerdb.Lock(config.DatabasePath)
	if err != nil {
		return nil, nil, err
	}
	db, err := openLocked(ctx, path)
	if err != nil {
		unlock()
		return nil, nil, err
	}
	return db, func() {
		_ = db.Close()
		unlock()
	}, nil
}

func prepareEmptyDatabase(ctx context.Context, db *sql.DB) error {
	actual, err := readDatabase(ctx, db)
	if err != nil {
		return err
	}
	if actual.version != 0 {
		return errIdentity
	}
	var mode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode=DELETE").Scan(&mode); err != nil {
		return err
	}
	if mode != "delete" {
		return errors.New("cannot persist initial GitHub identity in the main database")
	}
	return nil
}

func verifyRecovery(ctx context.Context, tx *sql.Tx, candidate databaseCandidate) (databaseCandidate, error) {
	actual, err := readDatabase(ctx, tx)
	if err != nil {
		return actual, err
	}
	upgraded := candidate.version == 7 && actual.version == 8
	if !consistent(actual) || (actual != candidate && !upgraded) {
		return actual, errIdentity
	}
	return actual, nil
}

func inspectWAL(ctx context.Context, path string, candidate databaseCandidate) error {
	info, err := os.Lstat(path + "-wal")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || info.Size() == 0 {
		return err
	}
	uri := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return err
	}
	defer db.Close()
	return triggerdb.Transaction(db, func(tx *sql.Tx) error {
		_, err := verifyRecovery(ctx, tx, candidate)
		return err
	})
}

func openLocked(ctx context.Context, path string) (*sql.DB, error) {
	candidate, err := inspectDestination(ctx, path)
	if err != nil {
		return nil, err
	}
	if candidate.missing {
		file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, err
		}
		if err := file.Close(); err != nil {
			return nil, err
		}
		candidate.missing = false
	}
	start := time.Now()
	if err := inspectWAL(ctx, path, candidate); err != nil {
		return nil, err
	}
	db, err := triggerdb.Connect(path)
	if err != nil {
		return nil, err
	}
	if candidate.version == 0 {
		if err := prepareEmptyDatabase(ctx, db); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	var commitStart time.Time
	err = triggerdb.Transaction(db, func(tx *sql.Tx) error {
		actual, err := verifyRecovery(ctx, tx, candidate)
		if err != nil {
			return err
		}
		if actual.version == 0 {
			return triggerdb.CreateSchema(ctx, tx, githubDatabaseIdentity(), githubSchema)
		}
		if actual.version != 7 {
			return nil
		}
		fmt.Fprintf(os.Stderr, "GitHub v7 recovery and validation took %s\n", time.Since(start))
		if err := upgradeGitHub(ctx, tx, actual.owner); err != nil {
			return errors.New("GitHub v7 upgrade failed validation or copy, preserve the database and WAL")
		}
		commitStart = time.Now()
		return nil
	})
	if err == nil && !commitStart.IsZero() {
		fmt.Fprintf(os.Stderr, "GitHub v8 upgrade committed in %s, total %s\n", time.Since(commitStart), time.Since(start))
	}
	if err == nil {
		err = triggerdb.EnableWAL(ctx, db)
	}
	if err != nil {
		if !commitStart.IsZero() {
			fmt.Fprintln(os.Stderr, "GitHub upgrade or startup failed, preserve the database and WAL")
		}
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func checkIntegrity(ctx context.Context, tx *sql.Tx) error {
	var status string
	if err := tx.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&status); err != nil {
		return err
	}
	if status != "ok" {
		return errors.New("GitHub database integrity check failed")
	}
	if err := tx.QueryRowContext(ctx, "SELECT 1 FROM pragma_foreign_key_check LIMIT 1").Scan(new(int)); !errors.Is(err, sql.ErrNoRows) {
		return errors.New("GitHub database foreign key check failed")
	}
	return nil
}

const evidenceColumns = "outbox_id,repository,subject_type,number,subject_id,phase,started_at,comment_id,comment_url,error_code,retry_from"

func upgradeGitHub(ctx context.Context, tx *sql.Tx, owner string) error {
	return upgradeGitHubWithNumberLimit(ctx, tx, owner, math.MaxInt)
}

func upgradeGitHubWithNumberLimit(ctx context.Context, tx *sql.Tx, owner string, maxNumber int) error {
	start := time.Now()
	if err := checkIntegrity(ctx, tx); err != nil {
		return err
	}
	var pendingCount, rejected, retained int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FILTER (WHERE rejection_code=''), count(*) FILTER (WHERE rejection_code<>''), (SELECT count(*) FROM github_outbox_evidence) FROM github_pending").Scan(&pendingCount, &rejected, &retained); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "GitHub v7 integrity checked in %s, will discard rate limits, repositories, backoff, streams, snapshots, pending=%d rejected=%d and retain evidence=%d\n", time.Since(start), pendingCount, rejected, retained)
	copyStart := time.Now()
	if _, err := tx.ExecContext(ctx, `DROP INDEX github_outbox_discussion;
ALTER TABLE github_outbox_evidence RENAME TO legacy_evidence;
DROP TABLE github_pending;
DROP TABLE github_snapshots;
DROP TABLE github_streams;
DROP TABLE github_repositories;
DROP TABLE github_rate_limit;`+githubSchema); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO github_outbox_evidence (account_id,"+evidenceColumns+") SELECT ?,"+evidenceColumns+" FROM legacy_evidence", owner); err != nil {
		return err
	}
	var count, matched int
	err := tx.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM github_outbox_evidence),
		count(*)
		FROM github_outbox_evidence AS copied
		JOIN legacy_evidence USING (`+evidenceColumns+`)
		WHERE copied.account_id = ?
		  AND typeof(copied.outbox_id) = 'text'
		  AND typeof(copied.repository) = 'text'
		  AND typeof(copied.subject_type) = 'text'
		  AND typeof(copied.subject_id) = 'text'
		  AND typeof(copied.phase) = 'text'
		  AND typeof(copied.comment_url) = 'text'
		  AND typeof(copied.error_code) = 'text'
		  AND typeof(copied.retry_from) = 'text'
		  AND typeof(copied.number) = 'integer'
		  AND copied.number <= ?
		  AND typeof(copied.started_at) = 'integer'
		  AND typeof(copied.comment_id) = 'integer'`, owner, maxNumber).Scan(&count, &matched)
	if err != nil {
		return err
	}
	if count != retained || matched != retained {
		return errors.New("GitHub evidence copy mismatch")
	}
	if _, err = tx.ExecContext(ctx, "DROP TABLE legacy_evidence; UPDATE trigger_identity SET account_id=''; PRAGMA user_version=8"); err != nil {
		return err
	}
	result, err := readDatabase(ctx, tx)
	if err != nil {
		return err
	}
	if result != (databaseCandidate{version: 8}) {
		return errIdentity
	}
	if err := checkIntegrity(ctx, tx); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "GitHub evidence copy and verification took %s\n", time.Since(copyStart))
	return nil
}
