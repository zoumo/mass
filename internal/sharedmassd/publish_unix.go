//go:build darwin || linux

package sharedmassd

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"

	"github.com/zoumo/mass/massd/pkg/transport/unixsocket"
)

type boundSocket struct {
	net.Listener
	paths     layout
	record    receipt
	published bool
	close     func() error
}

func (paths layout) anchor(instance string) string {
	return filepath.Join(paths.run, "."+instance[:9])
}

func (d *Daemon) bindSocket() (*boundSocket, error) {
	data, err := d.paths.dataIdentity()
	if err != nil {
		return nil, err
	}
	record := receipt{Instance: randomHex(), Version: d.Version, DataRoot: d.DataRoot, Data: data, Anchored: true}
	listener, info, err := unixsocket.ListenRetained(d.paths.anchor(record.Instance))
	if err != nil {
		return nil, err
	}
	record.Socket = identity(info)
	socket := &boundSocket{Listener: listener, paths: d.paths, record: record}
	socket.close = sync.OnceValue(socket.closeSocket)
	return socket, nil
}

func (s *boundSocket) persist() ([]byte, error) {
	if err := s.paths.checkAnchor(s.record); err != nil {
		return nil, err
	}
	if err := s.paths.checkUnpublished(); err != nil {
		return nil, err
	}
	if _, err := privateInfo(s.paths.receipt, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	encoded, err := json.Marshal(s.record)
	if err != nil {
		return nil, err
	}
	if err := writePrivate(s.paths.receipt, encoded); err != nil {
		return nil, err
	}
	dir, err := os.Open(s.paths.run)
	if err != nil {
		return nil, err
	}
	if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
		return nil, err
	}
	return encoded, nil
}

func (paths layout) checkUnpublished() error {
	if _, err := os.Lstat(paths.socket); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	return fmt.Errorf("publish shared massd socket: %w", os.ErrExist)
}

func (s *boundSocket) publish() error {
	if err := s.paths.checkAnchor(s.record); err != nil {
		return err
	}
	if err := os.Link(s.paths.anchor(s.record.Instance), s.paths.socket); err != nil {
		return fmt.Errorf("publish shared massd socket: %w", err)
	}
	s.published = true
	public, err := privateInfo(s.paths.socket, os.ModeSocket|0o600)
	if err != nil {
		return err
	}
	return s.paths.checkSocketOwnership(s.record, public)
}

func (s *boundSocket) Close() error { return s.close() }

func (s *boundSocket) closeSocket() error {
	closeErr := s.Listener.Close()
	if s.published {
		if err := s.paths.removePublished(s.record); err != nil {
			return errors.Join(closeErr, err)
		}
	}
	return errors.Join(closeErr, s.paths.removeAnchor(s.record))
}

func (paths layout) checkAnchor(record receipt) error {
	anchor, err := privateInfo(paths.anchor(record.Instance), os.ModeSocket|0o600)
	if err != nil {
		return err
	}
	if !record.ownsSocket(anchor) {
		return errors.New("shared massd socket anchor has been replaced")
	}
	return nil
}

func (paths layout) checkSocketOwnership(record receipt, socket os.FileInfo) error {
	if !record.ownsSocket(socket) {
		return errors.New("shared massd instance record does not own this socket")
	}
	if record.Anchored {
		return paths.checkAnchor(record)
	}
	if record.ChangedNS != changeTimeNS(stat(socket)) {
		return errors.New("shared massd socket changed during stale socket inspection")
	}
	return nil
}

func (paths layout) removePublished(record receipt) error {
	socket, err := privateInfo(paths.socket, os.ModeSocket|0o600)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := paths.checkSocketOwnership(record, socket); err != nil {
		return err
	}
	current, err := privateInfo(paths.socket, os.ModeSocket|0o600)
	if err != nil {
		return err
	}
	if !os.SameFile(socket, current) || changeTimeNS(stat(socket)) != changeTimeNS(stat(current)) {
		return errors.New("shared massd socket changed during stale socket inspection")
	}
	return os.Remove(paths.socket)
}

func (paths layout) removeAnchor(record receipt) error {
	if !record.Anchored {
		return nil
	}
	if err := paths.checkAnchor(record); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	return os.Remove(paths.anchor(record.Instance))
}
