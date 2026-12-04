package exporter

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"
)

type queueLegacyState struct {
	digest  string
	pending CandidateKey
	phase   string
}

// Legacy watermarks cannot certify that historical Reports have been sent.
// Keep the existing file and import only the pending write. The discovery
// checkpoints start from the beginning to backfill Core meta and Reports.
func (q *CandidateQueue) readLegacyState(path string) (queueLegacyState, error) {
	if path == "" {
		return queueLegacyState{}, nil
	}
	var err error
	q.legacyLock, err = lockQueuePath(path)
	if err != nil {
		return queueLegacyState{}, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return queueLegacyState{}, err
	}
	var state struct {
		Version            int    `json:"version"`
		CoreID             string `json:"coreId"`
		TopicCreatedAtFrom string `json:"topicCreatedAtFrom"`
		Target             struct {
			WorkspaceID string `json:"workspaceId"`
			ProjectID   string `json:"projectId"`
		} `json:"target"`
		Pending *struct {
			Key   string `json:"key"`
			Kind  string `json:"kind"`
			Phase string `json:"phase"`
		} `json:"pending"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		return queueLegacyState{}, fmt.Errorf("decode legacy exporter state: %w", err)
	}
	if state.Version != 1 && state.Version != 2 {
		return queueLegacyState{}, errors.New("unsupported legacy exporter state version")
	}
	if state.CoreID != q.binding.CoreID {
		return queueLegacyState{}, errors.New("legacy exporter state belongs to a different source")
	}
	if state.TopicCreatedAtFrom != "" {
		from, err := time.Parse(time.RFC3339Nano, state.TopicCreatedAtFrom)
		if err != nil {
			return queueLegacyState{}, errors.New("invalid Topic filter in legacy exporter state")
		}
		state.TopicCreatedAtFrom = from.UTC().Format(time.RFC3339Nano)
	}
	if state.TopicCreatedAtFrom != q.binding.TopicCreatedAtFrom {
		return queueLegacyState{}, errors.New("legacy exporter state belongs to a different Topic filter")
	}
	if state.Pending != nil || state.Target.WorkspaceID != "" || state.Target.ProjectID != "" {
		if state.Target.WorkspaceID != q.binding.WorkspaceID || state.Target.ProjectID != q.binding.ProjectID {
			return queueLegacyState{}, errors.New("legacy exporter state belongs to an unknown or different target")
		}
	}

	digest := sha256.Sum256(raw)
	legacy := queueLegacyState{digest: hex.EncodeToString(digest[:])}
	if state.Pending == nil {
		return legacy, nil
	}
	key, err := legacyCandidateKey(state.CoreID, state.Pending.Key, state.Pending.Kind)
	if err != nil {
		return queueLegacyState{}, err
	}
	legacy.pending = key
	switch state.Pending.Phase {
	case "create":
		legacy.phase = IntentResultUnknown
	case "metadata":
		legacy.phase = IntentAcknowledged
	default:
		return queueLegacyState{}, errors.New("invalid pending write phase in legacy exporter state")
	}
	return legacy, nil
}

func legacyCandidateKey(coreID, key, declaredKind string) (CandidateKey, error) {
	remainder, matchingCore := strings.CutPrefix(key, url.PathEscape(coreID)+"/")
	kind, escapedID, hasID := strings.Cut(remainder, "/")
	id, err := url.PathUnescape(escapedID)
	candidate := CandidateKey{Kind: kind, ID: id}
	if !matchingCore || !hasID || err != nil || !candidate.valid() ||
		escapedID != url.PathEscape(id) || (declaredKind != "" && declaredKind != kind) {
		return CandidateKey{}, errors.New("invalid pending source key in legacy exporter state")
	}
	return candidate, nil
}
