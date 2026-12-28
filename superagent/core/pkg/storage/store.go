// Package storage owns Core's SQLite lifecycle, schema and generated Ent access.
package storage

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"modernc.org/sqlite"

	coreent "github.com/zoumo/mass/superagent/core/internal/ent"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

// NextUpdatedAt returns a timestamp strictly greater than every stored Issue
// and Ticket change time. Core serializes writes through one SQLite connection,
// so the indexed maxima and a nanosecond step keep change cursors monotonic.
func NextUpdatedAt(ctx context.Context, tx *sql.Tx, createdAt string) (string, error) {
	var latest sql.NullString
	if err := tx.QueryRowContext(ctx, "SELECT MAX(updated_at) FROM work_items").Scan(&latest); err != nil {
		return "", storageError()
	}
	at := time.Now().UTC()
	if created, err := time.Parse(time.RFC3339Nano, createdAt); err == nil && created.After(at) {
		at = created
	}
	if !latest.Valid || latest.String == "" {
		return at.Format(model.UTCTimestamp), nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, latest.String)
	if err != nil {
		return "", model.Problem("unavailable", "storage operation failed; acceptance is unconfirmed; check the current resource before retrying")
	}
	if at.After(parsed) {
		return at.Format(model.UTCTimestamp), nil
	}
	return parsed.Add(time.Nanosecond).UTC().Format(model.UTCTimestamp), nil
}

const (
	startupTimeout = 10 * time.Second
	indexTimeout   = 2 * time.Minute
)

// Config contains the filesystem and SQLite settings required by Core storage.
// Directory names are supplied by the composition root so storage owns the
// lifecycle without importing Core's configuration or domain packages.
type Config struct {
	DataDir           string
	StorageMaxPages   int
	RouterWorkspace   string
	CredentialsDir    string
	EmbeddedMassdDir  string
	MCPCredentialsDir string
}

// OpenOptions provides the small set of composition hooks needed during startup.
// Initialize runs inside the schema transaction before it is committed.
// AcquireDataLock, if supplied, acquires the validated directory's ownership lock
// and keeps it held until the caller has finished closing the store and its dependents.
type OpenOptions struct {
	AcquireDataLock   func(string) error
	TraceAssociations bool
	Initialize        func(context.Context, *sql.Tx) error
	AfterWorkspace    func(context.Context, *sql.Tx) error
}

// Store is the owned SQLite and Ent handle shared by Core services.
type Store struct {
	db                   *sql.DB
	boardDB              *sql.DB
	boardWriter          *boardConnector
	boardRevision        boardRevisionCache
	entities             *coreent.Client
	lock                 *os.File
	hasTraceAssociations bool
}

// Handle is the narrow persistence contract consumed by Core services.
type Handle interface {
	DB() *sql.DB
	BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
	Entities() *coreent.Client
	HasTraceAssociations() bool
	Ping(context.Context) error
	QueueDepth(context.Context) (int64, int64, error)
	Close() error
}

// FromDB wraps an already-open database. It is intended for package-local
// fixtures that create an in-memory or temporary SQLite database themselves.
func FromDB(db *sql.DB) *Store {
	store := &Store{db: db, entities: NewEntClient(db)}
	_ = db.QueryRowContext(context.Background(), `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='trace_associations')`).Scan(&store.hasTraceAssociations)
	return store
}

// NewEntClient opens an Ent client on an existing Core SQL database.
func NewEntClient(db *sql.DB) *coreent.Client {
	return coreent.NewClient(coreent.Driver(entsql.OpenDB(dialect.SQLite, db)))
}

// EntClientForTx binds generated operations to the same connection as raw SQL.
func EntClientForTx(tx *sql.Tx) *coreent.Client {
	conn := entsql.NewDriver(dialect.SQLite, entsql.Conn{ExecQuerier: tx})
	return coreent.NewClient(coreent.Driver(entTxDriver{Conn: conn.Conn}))
}

type entTxDriver struct{ entsql.Conn }

func (entTxDriver) Dialect() string                          { return dialect.SQLite }
func (entTxDriver) Close() error                             { return nil }
func (d entTxDriver) Tx(context.Context) (dialect.Tx, error) { return dialect.NopTx(d), nil }

// Open opens Core's SQLite database, validates its identity, applies schema and
// indexes, and runs the composition hook in the same startup transaction.
func Open(ctx context.Context, c Config, options OpenOptions) (_ *Store, retErr error) {
	ctx, cancel := context.WithTimeout(ctx, startupTimeout)
	defer cancel()
	if err := os.MkdirAll(c.DataDir, 0o700); err != nil {
		return nil, model.Problem("unavailable", "cannot create data directory")
	}
	info, err := os.Lstat(c.DataDir)
	if err != nil || !info.IsDir() {
		return nil, model.Problem("failed_precondition", "Core dataDir must be a directory, without a symlink at that path")
	}
	entries, err := os.ReadDir(c.DataDir)
	if err != nil {
		return nil, model.Problem("unavailable", "cannot inspect data directory")
	}
	allowed := map[string]bool{".core.lock": true, "core.sqlite": true, "core.sqlite-wal": true, "core.sqlite-shm": true, "mcp-bridge.json": true}
	isMCPBridgeTempFile := func(name string) bool {
		return strings.HasPrefix(name, ".mcp-bridge-") && len(name) > len(".mcp-bridge-")
	}
	workspace, relativeWorkspace := c.RouterWorkspace, ""
	if rel, relErr := filepath.Rel(c.DataDir, workspace); relErr == nil && rel != "." && filepath.IsLocal(rel) {
		relativeWorkspace = rel
	}
	workspaceEntry, _, _ := strings.Cut(relativeWorkspace, string(filepath.Separator))
	if allowed[workspaceEntry] || isMCPBridgeTempFile(workspaceEntry) || workspaceEntry == c.CredentialsDir || workspaceEntry == c.EmbeddedMassdDir || workspaceEntry == c.MCPCredentialsDir {
		return nil, model.Problem("invalid_argument", "sessions.router.workspace overlaps a Core state path")
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == "router-workspace" || name == workspaceEntry {
			if err := checkSubdirectory(filepath.Join(c.DataDir, name), "sessions.router.workspace", false); err != nil {
				return nil, err
			}
			continue
		}
		if name == c.CredentialsDir || name == c.EmbeddedMassdDir {
			if err := checkSubdirectory(filepath.Join(c.DataDir, name), name, name == c.CredentialsDir); err != nil {
				return nil, err
			}
			continue
		}
		if name == c.MCPCredentialsDir {
			entryInfo, infoErr := entry.Info()
			if infoErr != nil || !entryInfo.IsDir() || entryInfo.Mode().Perm()&0o077 != 0 {
				return nil, model.Problem("failed_precondition", "Core subdirectory "+name+" must be private")
			}
			continue
		}
		if !allowed[name] && !isMCPBridgeTempFile(name) {
			return nil, model.Problem("failed_precondition", "use a new empty Superagent data directory. Existing files are preserved")
		}
		entryInfo, infoErr := entry.Info()
		if infoErr != nil || !entryInfo.Mode().IsRegular() {
			return nil, model.Problem("failed_precondition", "data directory contains a non-regular Core file")
		}
	}

	dbPath := filepath.Join(c.DataDir, "core.sqlite")
	if _, err := checkDatabaseHeader(dbPath); err != nil {
		return nil, err
	}
	s := &Store{}
	lockPath := filepath.Join(c.DataDir, ".core.lock")
	if options.AcquireDataLock != nil {
		if err := options.AcquireDataLock(lockPath); err != nil {
			return nil, err
		}
	} else {
		lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
		if err != nil {
			return nil, model.Problem("unavailable", "cannot open Core ownership lock")
		}
		if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			_ = lock.Close()
			return nil, model.Problem("conflict", "data directory is already owned by another Core")
		}
		s.lock = lock
	}
	defer func() {
		if retErr != nil {
			_ = s.Close()
		}
	}()
	hasHeader, err := checkDatabaseHeader(dbPath)
	if err != nil {
		return nil, err
	}
	dbFile, err := os.OpenFile(dbPath, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, storageError()
	}
	if err = dbFile.Close(); err != nil {
		return nil, storageError()
	}
	dbURL := url.URL{Scheme: "file", Path: dbPath}
	pragmas := url.Values{"_pragma": {"busy_timeout(5000)", "foreign_keys(ON)", "synchronous(FULL)"}}
	if c.StorageMaxPages > 0 {
		pragmas.Add("_pragma", fmt.Sprintf("max_page_count(%d)", c.StorageMaxPages))
	}
	dbURL.RawQuery = pragmas.Encode()
	connector, err := sqlite.NewConnector(dbURL.String())
	if err != nil {
		return nil, storageError()
	}
	s.boardWriter = &boardConnector{Connector: connector}
	s.db = sql.OpenDB(s.boardWriter)
	s.db.SetMaxOpenConns(1)
	s.entities = NewEntClient(s.db)

	txCtx := ctx
	buildExistingIndexes := false
	if hasHeader {
		buildExistingIndexes, err = missingQueryIndexes(ctx, s.db)
		if err != nil {
			return nil, storageError()
		}
		if buildExistingIndexes {
			var cancelIndexes context.CancelFunc
			txCtx, cancelIndexes = context.WithTimeout(context.WithoutCancel(ctx), startupTimeout+indexTimeout)
			defer cancelIndexes()
		}
	}
	tx, err := s.db.BeginTx(txCtx, nil)
	if err != nil {
		return nil, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	var version, app uint32
	if err = tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return nil, storageError()
	}
	if err = tx.QueryRowContext(ctx, "PRAGMA application_id").Scan(&app); err != nil {
		return nil, storageError()
	}
	if !hasHeader && version == 0 && app == 0 {
		if _, err = tx.ExecContext(ctx, Schema+fmt.Sprintf("PRAGMA application_id=%d; PRAGMA user_version=%d;", ApplicationID, SchemaVersion)); err != nil {
			return nil, storageError()
		}
	} else if err := checkDatabaseIdentity(version, app); err != nil {
		return nil, err
	}
	if options.TraceAssociations {
		if _, err = tx.ExecContext(ctx, TraceAssociationSchema); err != nil {
			return nil, storageError()
		}
	}
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='trace_associations')`).Scan(&s.hasTraceAssociations); err != nil {
		return nil, storageError()
	}
	if options.Initialize != nil {
		if err := options.Initialize(ctx, tx); err != nil {
			return nil, err
		}
	}
	if err := prepareRouterWorkspace(c.DataDir, c.RouterWorkspace, relativeWorkspace); err != nil {
		return nil, err
	}
	if options.AfterWorkspace != nil {
		if err := options.AfterWorkspace(ctx, tx); err != nil {
			return nil, err
		}
	}
	if ctx.Err() != nil {
		return nil, storageError()
	}
	if buildExistingIndexes || !hasHeader {
		indexCtx := ctx
		if buildExistingIndexes {
			var cancelBuild context.CancelFunc
			indexCtx, cancelBuild = context.WithTimeout(txCtx, indexTimeout)
			defer cancelBuild()
			ctx = indexCtx
		}
		if _, err := tx.ExecContext(indexCtx, QueryIndexSchema); err != nil {
			return nil, storageError()
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, storageError()
	}
	if _, err = s.db.ExecContext(ctx, "PRAGMA journal_mode=WAL"); err != nil {
		return nil, storageError()
	}
	if s.boardDB, err = openBoardReader(dbPath); err != nil {
		return nil, storageError()
	}
	return s, nil
}

func prepareRouterWorkspace(dataDir, workspace, relative string) error {
	if relative != "" {
		dir := dataDir
		for part := range strings.SplitSeq(relative, string(filepath.Separator)) {
			dir = filepath.Join(dir, part)
			if err := checkSubdirectory(dir, "sessions.router.workspace", false); err != nil {
				return err
			}
		}
	}
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		return model.Problem("unavailable", "cannot create sessions.router.workspace directory")
	}
	return nil
}

func storageError() *model.Error {
	return model.Problem("unavailable", "storage operation failed; acceptance is unconfirmed; check the current resource before retrying")
}

func missingQueryIndexes(ctx context.Context, db *sql.DB) (bool, error) {
	args := make([]any, len(queryIndexNames))
	for i, name := range queryIndexNames {
		args[i] = name
	}
	var installed int
	err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE type='index' AND name IN (`+strings.Repeat("?,", len(args)-1)+`?)`, args...).Scan(&installed)
	return installed != len(args), err
}

func checkSubdirectory(path, name string, private bool) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.IsDir() {
		return model.Problem("failed_precondition", "Core subdirectory "+name+" must be a directory, without a symlink at that path")
	}
	if private && info.Mode().Perm() != 0o700 {
		return model.Problem("failed_precondition", "Core credentials directory must use mode 0700")
	}
	return nil
}

// CheckSubdirectory validates a Core-owned state directory without creating it.
func CheckSubdirectory(path, name string, private bool) error {
	return checkSubdirectory(path, name, private)
}

func checkDatabaseHeader(path string) (bool, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, storageError()
	}
	defer func() { _ = f.Close() }()
	var header [100]byte
	n, err := f.ReadAt(header[:], 0)
	if n == 0 && errors.Is(err, io.EOF) {
		return false, nil
	}
	if err != nil || string(header[:16]) != "SQLite format 3\x00" {
		return false, model.Problem("failed_precondition", "invalid SQLite database; set dataDir to a new empty directory")
	}
	version := binary.BigEndian.Uint32(header[60:64])
	app := binary.BigEndian.Uint32(header[68:72])
	if err := checkDatabaseIdentity(version, app); err != nil {
		return true, err
	}
	return true, nil
}

func checkDatabaseIdentity(version, app uint32) error {
	if app != ApplicationID {
		return model.Problem("failed_precondition", "database belongs to another format; set dataDir to a new empty directory")
	}
	if version != SchemaVersion {
		return model.Problem("unsupported", fmt.Sprintf("schema version %d is unsupported; set dataDir to a new empty directory for schema %d", version, SchemaVersion))
	}
	return nil
}

// DB returns the owned SQL handle for narrow service interfaces and read-only
// projections.
func (s *Store) DB() *sql.DB { return s.db }

// BeginTx starts a transaction on the single owned SQLite connection.
func (s *Store) BeginTx(ctx context.Context, options *sql.TxOptions) (*sql.Tx, error) {
	return s.db.BeginTx(ctx, options)
}

// Entities returns the generated Ent client owned by Core storage.
func (s *Store) Entities() *coreent.Client { return s.entities }

// SetEntitiesForTesting replaces the generated client for query instrumentation
// in package-local tests. Production code receives the client created by Open.
func (s *Store) SetEntitiesForTesting(client *coreent.Client) { s.entities = client }

// HasTraceAssociations reports whether the optional trace table exists.
func (s *Store) HasTraceAssociations() bool { return s.hasTraceAssociations }

// Ping checks the underlying database connection.
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// QueueDepth reads both durable queue counts in one SQLite snapshot.
func (s *Store) QueueDepth(ctx context.Context) (int64, int64, error) {
	var internalEvents, outbox int64
	err := s.db.QueryRowContext(ctx, `SELECT
 (SELECT count(*) FROM internal_events WHERE delivery_status IN ('pending','dispatching')),
 (SELECT count(*) FROM outbox WHERE status='pending')`).Scan(&internalEvents, &outbox)
	return internalEvents, outbox, err
}

// Close releases the database and ownership lock.
func (s *Store) Close() error {
	var err error
	if s.boardDB != nil {
		err = s.boardDB.Close()
	}
	if s.db != nil {
		err = errors.Join(err, s.db.Close())
	}
	if s.lock != nil {
		_ = syscall.Flock(int(s.lock.Fd()), syscall.LOCK_UN)
		err = errors.Join(err, s.lock.Close())
	}
	return err
}
