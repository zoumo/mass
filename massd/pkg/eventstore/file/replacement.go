package file

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/zoumo/mass/massd/pkg/internal/fileio"
)

const stagedProjection = ".history-rebuild.sqlite"

var projectionFiles = [...]string{"", "-journal", "-wal", "-shm"}

func checkProjectionPaths(path string) error {
	for _, suffix := range projectionFiles {
		if err := fileio.CheckPath(path+suffix, false); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// EventStore owns the staging name under the layout lock. Only remove
// recognized regular files, including those left by an interrupted rebuild.
func clearProjectionStage(path string) error {
	if err := checkProjectionPaths(path); err != nil {
		return err
	}
	for _, suffix := range projectionFiles {
		if err := os.Remove(path + suffix); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func (s *Store) rebuildProjection(pending *pendingAppend) (_ map[string]startupHistory, result error) {
	path := filepath.Join(s.dir, "history.sqlite")
	replacement := filepath.Join(s.dir, stagedProjection)
	if s.readOnly {
		tmp, err := os.MkdirTemp("", "mass-replicas-")
		if err != nil {
			return nil, err
		}
		defer func() {
			if tmp != "" {
				result = errors.Join(result, os.RemoveAll(tmp))
			}
		}()
		replacement = filepath.Join(tmp, "history.sqlite")
		r, histories, err := s.buildProjection(replacement, pending)
		if err != nil {
			return nil, err
		}
		r.temporary = tmp
		s.sql, tmp = r, ""
		return histories, nil
	}
	if err := checkProjectionPaths(path); err != nil {
		return nil, err
	}
	if err := clearProjectionStage(replacement); err != nil {
		return nil, err
	}
	defer func() {
		result = errors.Join(result, clearProjectionStage(replacement))
	}()
	r, histories, err := s.buildProjection(replacement, pending)
	if err != nil {
		return nil, err
	}
	if err := r.close(); err != nil {
		return nil, err
	}
	if err := s.installProjection(path, replacement); err != nil {
		return nil, err
	}
	return histories, nil
}

func (s *Store) buildProjection(replacement string, pending *pendingAppend) (_ *replicas, _ map[string]startupHistory, result error) {
	r, err := connectProjection(replacement, true)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if result != nil {
			result = errors.Join(result, r.close())
		}
	}()
	if err := r.seedProgress(s.identities); err != nil {
		return nil, nil, err
	}
	build := func(f *os.File, id identity, end int64) (historyIndex, historyIndex, error) {
		var index historyIndex
		begin := func() (*sql.Tx, error) {
			return r.conn.BeginTx(context.Background(), nil)
		}
		err := r.syncHistory(io.NewSectionReader(f, 0, end), id, &index, begin)
		return index, index, err
	}
	histories, err := s.inspectHistories(pending, build, r.conn)
	if err != nil {
		return nil, nil, err
	}
	if err := verifyStartupSchema(r.conn); err != nil {
		return nil, nil, err
	}
	return r, histories, nil
}

func (s *Store) installProjection(path, replacement string) error {
	if err := checkProjectionPaths(path); err != nil {
		return err
	}
	if err := s.sql.close(); err != nil {
		return err
	}
	s.sql = nil
	f, err := os.OpenFile(replacement, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	// A replacement in rollback-journal mode is complete on its own. Remove
	// sidecars of the closed projection before renaming it into place.
	for _, suffix := range projectionFiles[1:] {
		if err := os.Remove(path + suffix); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if err := os.Rename(replacement, path); err != nil {
		return err
	}
	if err := fileio.SyncDirectory(s.dir); err != nil {
		return err
	}
	s.sql, err = connectProjection(path, false)
	return err
}
