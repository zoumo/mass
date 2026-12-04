package exporter

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	stateVersion = 2
	initialSince = "1970-01-01T00:00:00.000000000Z"

	pendingPhaseCreate   = "create"
	pendingPhaseMetadata = "metadata"
)

type PendingWrite struct {
	Key   string `json:"key"`
	Kind  string `json:"kind"`
	Phase string `json:"phase"`
}

type State struct {
	Version            int           `json:"version"`
	CoreID             string        `json:"coreId"`
	Target             MirrorTarget  `json:"target"`
	TopicCreatedAtFrom string        `json:"topicCreatedAtFrom,omitempty"`
	IncludeSummaries   bool          `json:"includeSummaries,omitempty"`
	TopicSince         string        `json:"topicSince"`
	TopicCursor        string        `json:"topicCursor,omitempty"`
	TopicUpper         string        `json:"topicUpper,omitempty"`
	IssueSince         string        `json:"issueSince"`
	IssueCursor        string        `json:"issueCursor,omitempty"`
	IssueUpper         string        `json:"issueUpper,omitempty"`
	Pending            *PendingWrite `json:"pending,omitempty"`
}

type StateStore struct {
	path string
	lock *os.File
	State
}

func OpenState(path string, config Config) (*StateStore, error) {
	var topicCreatedAtFrom string
	if config.TopicCreatedAtFrom != "" {
		filter, err := time.Parse(time.RFC3339Nano, config.TopicCreatedAtFrom)
		if err != nil {
			return nil, errors.New("topicCreatedAtFrom must be RFC 3339")
		}
		topicCreatedAtFrom = filter.UTC().Format(time.RFC3339Nano)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lock.Close()
		return nil, errors.New("another exporter owns the state file")
	}
	store := &StateStore{path: path, lock: lock}
	if err := store.load(config, topicCreatedAtFrom); err != nil {
		_ = store.Close()
		return nil, err
	}
	return store, nil
}

func (s *StateStore) load(config Config, topicCreatedAtFrom string) error {
	raw, err := os.ReadFile(s.path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		s.State = State{
			Version: stateVersion, CoreID: config.CoreID, TopicCreatedAtFrom: topicCreatedAtFrom,
			IncludeSummaries: config.IncludeSummaries, TopicSince: initialSince, IssueSince: initialSince,
		}
		return nil
	case err != nil:
		return err
	}
	if err := json.Unmarshal(raw, &s.State); err != nil {
		return fmt.Errorf("decode state file: %w", err)
	}
	switch {
	case s.Version == 1:
		s.Version = stateVersion
	case s.Version != stateVersion:
		return errors.New("unsupported state file version")
	}
	switch {
	case s.CoreID != config.CoreID:
		return errors.New("state file belongs to a different Core")
	case s.TopicCreatedAtFrom != topicCreatedAtFrom:
		return errors.New("state file belongs to a different Topic filter")
	case s.IncludeSummaries != config.IncludeSummaries:
		return errors.New("state file belongs to a different summary setting")
	}
	if s.TopicSince == "" {
		return errors.New("invalid Topic cursor in state file")
	}
	if s.IssueSince == "" {
		s.IssueSince = initialSince
	}
	if (s.TopicCursor == "") != (s.TopicUpper == "") {
		return errors.New("invalid Topic cursor in state file")
	}
	if (s.IssueCursor == "") != (s.IssueUpper == "") {
		return errors.New("invalid Issue cursor in state file")
	}
	if s.Pending != nil {
		if s.Pending.Phase != pendingPhaseCreate && s.Pending.Phase != pendingPhaseMetadata {
			return errors.New("invalid pending write phase in state file")
		}
		kind, id, err := sourceKindFromKey(s.CoreID, s.Pending.Key)
		if err != nil {
			return errors.New("invalid pending source key in state file")
		}
		switch {
		case s.Pending.Kind == "":
			s.Pending.Kind = kind
		case s.Pending.Kind != kind:
			return errors.New("pending write kind does not match its source key")
		case id == "":
			return errors.New("invalid pending source key in state file")
		}
	}
	return nil
}

func (s *StateStore) bindTarget(target MirrorTarget) error {
	if target.WorkspaceID == "" || target.ProjectID == "" {
		return errors.New("missing workspace or project ID for the Multica target")
	}
	if s.Target == target {
		return nil
	}
	if s.Target != (MirrorTarget{}) {
		return errors.New("state file belongs to a different Multica target")
	}
	next := s.State
	next.Target = target
	return s.save(next)
}

func (s *StateStore) save(next State) error {
	raw, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Dir(s.path)
	temp, err := os.CreateTemp(path, ".state-*")
	if err != nil {
		return err
	}
	tempName := temp.Name()
	defer func() { _ = os.Remove(tempName) }()
	if _, err := temp.Write(append(raw, '\n')); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tempName, s.path); err != nil {
		return err
	}
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
		return err
	}
	s.State = next
	return nil
}

func (s *StateStore) Close() error {
	if s.lock == nil {
		return nil
	}
	lock := s.lock
	s.lock = nil
	err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	return errors.Join(err, lock.Close())
}

func sourceKindFromKey(coreID, key string) (string, string, error) {
	for _, kind := range []string{"topic", "issue"} {
		prefix := url.PathEscape(coreID) + "/" + kind + "/"
		escapedID, ok := strings.CutPrefix(key, prefix)
		if !ok {
			continue
		}
		id, err := url.PathUnescape(escapedID)
		if err != nil || id == "" {
			return "", "", errors.New("invalid source key")
		}
		return kind, id, nil
	}
	return "", "", errors.New("invalid source key")
}
