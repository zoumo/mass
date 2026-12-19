package exporter

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
)

const (
	stateVersion       = 4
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
		version != stateVersion || binary.BigEndian.Uint32(header[68:72]) != stateApplicationID {
		return errOldState
	}
	return nil
}
