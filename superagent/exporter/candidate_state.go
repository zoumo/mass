package exporter

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/zoumo/mass/superagent/exporter/mirror"
)

const (
	stateVersion       = 3
	issueTicketStateV1 = 1
	issueTicketStateV2 = 2
	stateApplicationID = 0x53414558 // SAEX
)

var errOldState = errors.New("unsupported exporter state or old Topic/Issue configuration; keep the old files and configure a new stateFile for the Issue/Ticket source")

// The queue uses SQLite's rollback journal, so the version is committed to
// the main file with the schema. Inspect before opening SQLite for writes.
func checkStateFile(path string) error {
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if err := checkLegacyStatePath(path); err != nil {
		return err
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return checkStateHeader(f)
}

func checkLegacyStatePath(path string) error {
	defaultPath, err := filepath.Abs(expandHome(DefaultConfig().StateFile))
	if err != nil {
		return err
	}
	if path == defaultPath {
		if _, err := os.Lstat(filepath.Join(filepath.Dir(path), "state.json")); err == nil {
			return errOldState
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func checkStateHeader(f io.Reader) error {
	var header [100]byte
	n, err := io.ReadFull(f, header[:])
	if n == 0 && errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return err
	}
	version := binary.BigEndian.Uint32(header[60:64])
	if n != len(header) || string(header[:16]) != "SQLite format 3\x00" ||
		(version < issueTicketStateV1 || version > stateVersion) || binary.BigEndian.Uint32(header[68:72]) != stateApplicationID {
		return errOldState
	}
	return nil
}

// migrateCandidateState keeps checkpoints, intents and retry state. A v1 Card
// intent has no attempt token, so its result must not be inferred from a source
// marker. Reconciliation can settle it if Core already has the card UUID.
func migrateCandidateState(ctx context.Context, tx *sql.Tx, binding QueueBinding) error {
	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version == issueTicketStateV1 {
		if err := migrateIssueTicketV1(ctx, tx, binding); err != nil {
			return err
		}
	}
	if version == issueTicketStateV1 || version == issueTicketStateV2 {
		_, err := tx.ExecContext(ctx, "ALTER TABLE queue_binding DROP COLUMN project_id")
		return err
	}
	return nil
}

func migrateIssueTicketV1(ctx context.Context, tx *sql.Tx, binding QueueBinding) error {
	var old QueueBinding
	var oldServer string
	if err := tx.QueryRowContext(ctx, `
SELECT core_endpoint, target_instance, workspace_id, issue_created_from
FROM queue_binding WHERE singleton = 1`).Scan(&old.CoreEndpoint, &oldServer, &old.WorkspaceID,
		&old.IssueCreatedAtFrom); err != nil {
		return err
	}
	old.TargetRoute = mirror.RouteFingerprint(oldServer)
	if old != binding {
		return errQueueBinding
	}
	if _, err := tx.ExecContext(ctx, `
ALTER TABLE queue_binding DROP COLUMN core_id;
ALTER TABLE queue_binding RENAME COLUMN target_instance TO target_route;
ALTER TABLE candidate ADD COLUMN create_attempt TEXT NOT NULL DEFAULT '';
`); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "UPDATE queue_binding SET target_route = ? WHERE singleton = 1", binding.TargetRoute)
	return err
}
