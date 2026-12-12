package file

import (
	"errors"
	"os"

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

// replaceProjection installs a private empty database under the layout lock.
// Its WAL authority has already passed validation. Catch-up starts separately.
func (s *Store) replaceProjection(path, stage string) (result error) {
	defer func() { result = errors.Join(result, clearProjectionStage(stage)) }()
	if err := createProjection(stage); err != nil {
		return err
	}
	f, err := os.OpenFile(stage, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := s.sql.close(); err != nil {
		return err
	}
	s.sql = nil
	for _, suffix := range projectionFiles[1:] {
		if err := os.Remove(path + suffix); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if err := os.Rename(stage, path); err != nil {
		return err
	}
	return fileio.SyncDirectory(s.dir)
}
