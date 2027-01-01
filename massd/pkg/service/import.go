package service

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

type importHistoryStore interface {
	DiscardImportHistory(namespace, name, uid string) error
}

const importCapacity = 2

func (s *Service) ImportSession(ctx context.Context, metadata resource.Metadata, spec resource.SessionSpec, nativeID string) (session resource.Session, err error) {
	ctx, span := s.telemetry.start(ctx, "mass.session.import")
	defer func() { finishOperation(span, err, "") }()
	if err := validateMetadata(metadata, true); err != nil {
		return session, err
	}
	if uuidSessionName.MatchString(metadata.Name) || metadata.UID != "" || metadata.Generation != 0 ||
		metadata.ResourceVersion != "" || !metadata.CreatedAt.IsZero() || !validName(spec.RuntimeRef) ||
		!filepath.IsAbs(spec.Cwd) || spec.Archived {
		return session, runtime.InvalidArgument("invalid import metadata, runtime or absolute cwd")
	}
	if title, exists := metadata.Annotations[resource.SessionTitleAnnotation]; exists {
		if err := resource.ValidateSessionTitle(title); err != nil {
			return session, err
		}
	}
	if err := resource.ValidateSessionID(nativeID); err != nil {
		return session, err
	}
	if err := validateSessionConfig(spec.SessionSpec); err != nil {
		return session, err
	}
	if _, ok := s.history.(importHistoryStore); !ok {
		return session, runtime.UnsupportedOption("import_store_unsupported", "History store cannot clean up an incomplete import")
	}
	s.startup.RLock()
	defer s.startup.RUnlock()
	s.mu.Lock()
	run := s.runs[spec.RuntimeRef]
	s.mu.Unlock()
	if run == nil {
		return session, runtime.FailedPrecondition("runtime not started")
	}
	run.admission.RLock()
	defer run.admission.RUnlock()
	span.SetAttributes(providerAttribute(run.provider))
	effective, err := s.resolveSessionSpec(run, spec.SessionSpec, false)
	if err != nil {
		return session, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	address := runtime.Address{Namespace: metadata.Namespace, SessionName: metadata.Name}
	key := addressKey(address)
	reservation := &opening{address: address, done: make(chan struct{}), cancel: cancel}
	s.mu.Lock()
	if s.closing || s.runs[spec.RuntimeRef] != run || !run.started || run.stopping || run.admissionError() != nil {
		s.mu.Unlock()
		return session, runtime.FailedPrecondition("runtime unavailable")
	}
	reader, supported := run.core.(runtime.HistoryImporter)
	if !supported {
		s.mu.Unlock()
		return session, runtime.UnsupportedOption("import_runtime_unsupported", "Runtime does not support read-only native import")
	}
	if run.pending[key] != nil {
		s.mu.Unlock()
		return session, store.ErrConflict
	}
	if s.imports >= importCapacity || len(run.pending)+len(run.lanes) >= queueCapacity {
		s.mu.Unlock()
		return session, runtime.Exhausted("import_capacity")
	}
	run.pending[key] = reservation
	s.imports++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(run.pending, key)
		s.imports--
		s.mu.Unlock()
		reservation.finish()
	}()
	if err := ctx.Err(); err != nil {
		return session, err
	}
	metadata.Annotations = maps.Clone(metadata.Annotations)
	metadata.Labels = maps.Clone(metadata.Labels)
	uid := uuid.NewString()
	ref := resource.SessionRef{SessionID: uid}
	candidate := resource.Session{
		Metadata: metadata, Spec: spec,
		Status:   resource.SessionStatus{SessionID: uid, NativeID: nativeID, State: "opening"},
		Recovery: resource.SessionRecovery{ImportPending: true, RuntimeUID: run.runtimeUID, RuntimeGeneration: run.generation},
	}
	pending, err := s.meta.CreateSession(candidate)
	if err != nil {
		saved, readErr := s.meta.GetSession(ref)
		if errors.Is(readErr, store.ErrNotFound) {
			return session, err
		}
		if readErr != nil || !saved.Recovery.ImportPending || saved.Metadata.UID != uid {
			return session, errors.Join(importUnconfirmed(), err, readErr)
		}
		pending = saved
	}
	defer func() {
		if err != nil {
			if cleanupErr := s.discardImport(ref); cleanupErr != nil {
				err = errors.Join(importUnconfirmed(), err, cleanupErr)
			}
		}
	}()
	history, err := reader.ReadImportHistory(ctx, nativeID, effective)
	if err != nil {
		return session, err
	}
	through, err := s.commitImportHistory(ctx, pending, run.provider, history.Facts)
	if err != nil {
		return session, err
	}
	if err := ctx.Err(); err != nil {
		return session, err
	}
	pending.Recovery.ImportPending = false
	pending.Recovery.ImportedThrough = through
	pending.Recovery.LocalCwd = history.LocalCwd
	pending.Status.State = "offline"
	saved, err := s.meta.UpdateSession(pending)
	if err == nil {
		return saved, nil
	}
	saved, readErr := s.meta.GetSession(ref)
	if readErr == nil && saved.Metadata.UID == uid && !saved.Recovery.ImportPending {
		return saved, nil
	}
	if readErr != nil {
		return session, errors.Join(importUnconfirmed(), err, readErr)
	}
	return session, err
}

func importUnconfirmed() error {
	return unknownOutcome("import_unconfirmed", "Import result or cleanup is unconfirmed; query Session identity before retrying")
}

func (s *Service) discardImport(ref resource.SessionRef) error {
	current, err := s.meta.GetSession(ref)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if current.Metadata.UID != ref.SessionID || !current.Recovery.ImportPending {
		return nil
	}
	history, ok := s.history.(importHistoryStore)
	if !ok {
		return runtime.UnsupportedOption("import_store_unsupported", "History store cannot clean up an incomplete import")
	}
	if err := history.DiscardImportHistory(current.Metadata.Namespace, current.Metadata.Name, ref.SessionID); err != nil {
		return err
	}
	err = s.meta.DeleteSession(ref, current.Metadata.ResourceVersion)
	if err != nil {
		if _, readErr := s.meta.GetSession(ref); errors.Is(readErr, store.ErrNotFound) {
			return nil
		}
	}
	return err
}

func (s *Service) commitImportHistory(ctx context.Context, session resource.Session, provider string, facts []runtime.ImportFact) (uint64, error) {
	if len(facts) > 3*runtime.ImportRecordLimit {
		return 0, runtime.Exhausted("import_fact_limit")
	}
	id := session.Status.SessionID
	source := events.NewSource()
	records := make([]events.SessionEvent, 0, len(facts))
	keys := make(map[importFactKey]bool, len(facts))
	var totalBytes int
	for _, fact := range facts {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		event, key, err := importEvent(session, provider, source, fact)
		if err != nil {
			return 0, err
		}
		if event.EventID == "" {
			continue
		}
		if keys[key] {
			return 0, runtime.ImportSourceChanged()
		}
		keys[key] = true
		data, err := json.Marshal(event)
		if err != nil {
			return 0, err
		}
		totalBytes += len(data)
		if totalBytes > runtime.ImportByteLimit {
			return 0, runtime.Exhausted("import_byte_limit")
		}
		records = append(records, event)
	}
	for start := 0; start < len(records); start += historyBatchFacts {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if _, err := s.history.Append(id, records[start:min(start+historyBatchFacts, len(records))]); err != nil {
			return 0, errors.Join(runtime.Unavailable("import_history_delivery_unverified"), err)
		}
	}
	return uint64(len(records)), s.verifyImportHistory(ctx, id, records)
}

func (s *Service) verifyImportHistory(ctx context.Context, uid string, records []events.SessionEvent) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tick := time.NewTicker(historyRetryDelay)
	defer tick.Stop()
	want := ""
	if len(records) > 0 {
		want = records[len(records)-1].EventID
	}
	for {
		page, err := s.history.ListHistory(uid, store.HistoryQuery{Limit: 1})
		if err == nil && (want == "" || page.SyncedEventID != nil && *page.SyncedEventID == want) {
			break
		}
		if err != nil && !errors.Is(err, store.ErrReplicaNotReady) {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.Join(runtime.Unavailable("import_history_delivery_unverified"), ctx.Err())
		case <-tick.C:
		}
	}
	var after string
	for position := 0; ; {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := s.history.ListHistory(uid, store.HistoryQuery{After: after})
		if err != nil {
			return err
		}
		for _, event := range page.Events {
			if position >= len(records) || event.EventID != records[position].EventID {
				return runtime.Unavailable("import_history_delivery_unverified")
			}
			position++
		}
		if page.Next == "" {
			if position != len(records) {
				return runtime.Unavailable("import_history_delivery_unverified")
			}
			return nil
		}
		if page.Next == after || len(page.Events) == 0 {
			return runtime.Unavailable("import_history_delivery_unverified")
		}
		after = page.Next
	}
}

type importFactKey struct {
	parent, record, kind string
	ordinal              int
}

func importEvent(session resource.Session, provider string, source events.Source, fact runtime.ImportFact) (events.SessionEvent, importFactKey, error) {
	event := agent.Event{SessionID: session.Status.NativeID, Payload: fact.Payload, Meta: fact.Meta}
	key := importFactKey{parent: fact.ParentID, record: fact.RecordID, kind: string(event.Type()), ordinal: fact.Ordinal}
	if provider == "claude" {
		key.parent = ""
	}
	if key.record == "" || key.ordinal < 0 {
		return events.SessionEvent{}, key, runtime.ImportSourceChanged()
	}
	coordinate, err := json.Marshal([]any{key.parent, key.record, key.kind, key.ordinal})
	if err != nil {
		return events.SessionEvent{}, key, err
	}
	base := dialogueBase(session, uuid.NewString(), nativeItemKey(session.Status.NativeID, string(coordinate)))
	base.Agent = &events.AgentOrigin{RuntimeName: session.Spec.RuntimeRef, SessionID: session.Status.NativeID}
	nativeImport := map[string]any{
		"recordId": fact.RecordID, "parentId": fact.ParentID, "ordinal": fact.Ordinal,
	}
	base.Meta = map[string]any{"nativeImport": nativeImport}
	if !fact.Time.IsZero() {
		base.Time = fact.Time
	} else {
		base.Meta["timeSource"] = "import_observation"
	}
	var payload any
	switch value := fact.Payload.(type) {
	case agent.UserMessage:
		event.Replay = &agent.ReplaySource{NativeRecordID: fact.RecordID, NativeParentID: fact.ParentID}
		row, err := agent.ProjectUser(agent.UserObservation{Event: &event, NativeDomain: session.Recovery.RuntimeUID}, nil)
		if err != nil || row == nil {
			return events.SessionEvent{}, key, err
		}
		if redactUnboundHandoffContext(row) == nil {
			return events.SessionEvent{}, key, nil
		}
		origin := fact.UserSource
		if origin == "" || origin == runtime.ImportUserMainline && !row.CountsAsMainlineHuman() {
			origin = runtime.ImportUserUnverified
		}
		nativeImport["userSource"] = string(origin)
		base.ItemID = nativeItemKey(row.Root, row.Key)
		payload = *row
	case agent.AgentMessage:
		origin := fact.AssistantSource
		if origin == "" {
			origin = runtime.ImportAssistantUnverified
		}
		nativeImport["assistantSource"] = string(origin)
		payload = value
	case agent.AgentThinking, agent.ToolCallPayload, agent.ToolResultPayload:
		payload = value
	default:
		return events.SessionEvent{}, key, runtime.ImportContentUnsupported()
	}
	mapped, err := events.NewEvent(base, payload, source)
	return mapped, key, err
}
