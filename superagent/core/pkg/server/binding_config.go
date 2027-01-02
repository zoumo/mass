package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/core/internal/ent/sessionbinding"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

type bindingConfigInput struct {
	ExpectedConfigRevision int     `json:"expectedConfigRevision" minimum:"1"`
	Model                  *string `json:"model,omitempty" minLength:"1"`
	Effort                 *string `json:"effort,omitempty" minLength:"1"`
}

type bindingConfigResult struct {
	BindingID      string                          `json:"bindingId"`
	Config         sessionpkg.BindingConfig        `json:"config"`
	ConfigRevision int                             `json:"configRevision"`
	ConfigChange   *sessionpkg.BindingConfigChange `json:"configChange,omitempty"`
}

const configReadbackDueSQL = `retired_at IS NULL AND state IN ('ready','pending','blocked')
 AND body->>'$.configChange.nextCheckAt'<=?1`

func decodeBindingMutation(data []byte, input any) error {
	if err := decodeStrict(data, input); err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return model.Problem("invalid_argument", "expected a JSON object")
	}
	// The typed decoder ignores null for strings, including nested config fields.
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return model.Problem("invalid_argument", "invalid JSON fields")
		}
		if token == nil {
			return model.Problem("invalid_argument", "null fields are not supported")
		}
	}
}

func (input bindingConfigInput) change() (runtime.ConfigChange, error) {
	if input.ExpectedConfigRevision < 1 || (input.Model == nil) == (input.Effort == nil) {
		return runtime.ConfigChange{}, model.Problem("invalid_argument", "expectedConfigRevision and exactly one of model or effort are required")
	}
	change := runtime.ConfigChange{ID: agent.ConfigModel}
	if input.Model != nil {
		change.Value = *input.Model
	} else {
		change.ID, change.Value = agent.ConfigEffort, *input.Effort
	}
	if strings.TrimSpace(change.Value) == "" || runtime.ValidateConfigChange(change) != nil {
		return runtime.ConfigChange{}, model.Problem("invalid_argument", "invalid model or effort")
	}
	return change, nil
}

func (s *Server) patchBindingConfig(w http.ResponseWriter, r *http.Request, id string) {
	if !s.authorizeOperator(w, r) {
		return
	}
	data, err := readRequestBody(w, r, 8192)
	if err != nil {
		s.fail(w, err)
		return
	}
	var input bindingConfigInput
	if err := decodeBindingMutation(data, &input); err != nil {
		s.fail(w, err)
		return
	}
	change, err := input.change()
	if err != nil {
		s.fail(w, err)
		return
	}
	b, err := s.changeBindingConfig(r.Context(), id, input.ExpectedConfigRevision, change)
	if err != nil {
		s.fail(w, err)
		return
	}
	status := http.StatusOK
	if b.ConfigChange != nil {
		status = http.StatusAccepted
		b.ConfigChange.SessionUID = ""
	}
	s.write(w, status, bindingConfigResult{
		BindingID: b.ID, Config: b.Config, ConfigRevision: b.ConfigRevision, ConfigChange: b.ConfigChange,
	})
}

func (s *Server) lockOperatorBinding(ctx context.Context, id string, stopRuntime bool, operation any) (sessionpkg.SessionBinding, func(), error) {
	lock, unlock := s.runtimeOperations.TryRLock, s.runtimeOperations.RUnlock
	if stopRuntime {
		lock, unlock = s.runtimeOperations.TryLock, s.runtimeOperations.Unlock
	}
	var b sessionpkg.SessionBinding
	if _, busy := s.bindingOperations.LoadOrStore(id, operation); busy {
		return b, nil, model.Problem("conflict", "binding has a Core operation in flight")
	}
	if !lock() {
		s.bindingOperations.Delete(id)
		return b, nil, model.Problem("conflict", "Core has conflicting Runtime operations")
	}
	release := func() {
		s.bindingOperations.Delete(id)
		unlock()
	}
	b, err := readBinding(ctx, s.store.entClient().SessionBinding, sessionbinding.BusinessIDEQ(id))
	if err != nil {
		release()
		return b, nil, err
	}
	unlockSession, locked := s.store.trySessionLifecycle(b.SessionUID)
	if !locked {
		release()
		return b, nil, model.Problem("conflict", "Session has input or cancellation in flight")
	}
	return b, func() {
		unlockSession()
		release()
	}, nil
}

func checkOperatorWork(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding, expected int) error {
	if !participantReplacement(b.Role) {
		return model.Problem("failed_precondition", "configuration and replacement require an Issue or Ticket binding")
	}
	if b.RetiredAt != "" {
		return model.Problem("stale_binding", "binding was replaced")
	}
	if b.ConfigRevision != expected {
		return &model.Error{Code: "conflict", Message: "binding configuration revision changed", Resource: b.ID, CurrentRevision: b.ConfigRevision}
	}
	var current, status string
	if b.Role == "issue" {
		work, err := issuepkg.Read(ctx, tx, b.OwnerID)
		if err != nil {
			return err
		}
		current, status = work.SessionBindingID, work.Status
	} else {
		work, err := ticketpkg.ReadInIssue(ctx, tx, b.IssueID, b.OwnerID)
		if err != nil {
			return err
		}
		current, status = work.CurrentSessionBindingID, work.Status
	}
	if current != b.ID || terminal(status) {
		return model.Problem("stale_binding", "binding does not own current nonterminal work")
	}
	return nil
}

func checkConfigEdit(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding, expected int) error {
	if err := checkOperatorWork(ctx, tx, b, expected); err != nil {
		return err
	}
	if b.ConfigChange != nil || b.ReplacementStarted || b.HandoffPending ||
		b.Recovery != nil && b.Recovery.Status == "reconciling" ||
		b.Stop != nil && (b.Stop.Status == "requested" || b.Stop.Status == "dispatching" || b.Stop.Status == "unknown") {
		return model.Problem("conflict", "binding has an unsettled operation")
	}
	if b.State != "unassigned" && b.State != "ready" {
		return model.Problem("failed_precondition", "binding is not ready for a configuration change; use replacement if needed")
	}
	return nil
}

func (s *Server) changeBindingConfig(ctx context.Context, id string, expected int, change runtime.ConfigChange) (sessionpkg.SessionBinding, error) {
	b, unlock, err := s.lockOperatorBinding(ctx, id, false, struct{}{})
	if err != nil {
		return b, err
	}
	defer unlock()
	if b.State != "ready" || b.ConfigRevision != expected || b.ConfigChange != nil {
		return s.store.admitConfigChange(ctx, b, expected, change, nil)
	}
	if !participantReplacement(b.Role) {
		return b, model.Problem("failed_precondition", "configuration requires an Issue or Ticket binding")
	}
	mass, err := s.massClient()
	if err != nil {
		return b, model.Problem("unavailable", "cannot connect to massd")
	}
	defer func() { _ = mass.Close() }()
	call, cancel := context.WithTimeout(ctx, 3*time.Second)
	var before resource.Session
	err = mass.GetSession(call, bindingSessionRef(b), &before)
	cancel()
	if err != nil && errorCode(err) != "not_found" {
		return b, model.Problem("unavailable", "cannot read the Session configuration from massd")
	}
	if err != nil || !sessionpkg.BindingMatches(b, before) || before.Spec.Archived || !ownedOnlineSession(before) {
		return b, model.Problem("failed_precondition", "original Session is not verified online; use replacement if needed")
	}
	actual := observedBindingConfig(before)
	b, err = s.store.admitConfigChange(ctx, b, expected, change, &actual)
	if err != nil || b.ConfigChange == nil {
		return b, err
	}
	operation := context.WithoutCancel(ctx)
	dispatch, cancel := context.WithTimeout(operation, 7*time.Second)
	var updated resource.ConfigUpdated
	err = mass.SetSessionConfig(dispatch, bindingSessionRef(b), change, &updated)
	cancel()
	check, cancel := context.WithTimeout(operation, 2*time.Second)
	defer cancel()
	if err != nil {
		acceptance := updated.Receipt.Acceptance
		if acceptance.Sent != nil && !*acceptance.Sent ||
			acceptance.NativeAccepted != nil && !*acceptance.NativeAccepted {
			current, clearErr := s.store.finishConfigChange(check, b, nil)
			if clearErr != nil {
				if errorCode(clearErr) == "unavailable" {
					return b, nil
				}
				return current, clearErr
			}
			if errorCode(err) == "unsupported" {
				return current, model.Problem("unsupported", "Runtime does not support this configuration change; use replacement")
			}
			return current, model.Problem("conflict", "Runtime did not accept the configuration change")
		}
	}
	var observed resource.Session
	if mass.GetSession(check, bindingSessionRef(b), &observed) != nil || !sessionpkg.BindingMatches(b, observed) {
		return b, nil
	}
	actual = observedBindingConfig(observed)
	confirmed := err == nil && updated.Receipt.Change == change && sessionpkg.BindingMatches(b, updated.Session) &&
		(updated.Receipt.Persistence == runtime.ConfigPersistenceCommitted || updated.Receipt.Persistence == runtime.ConfigPersistenceUnchanged)
	if !confirmed && configAt(actual, change.ID) != change.Value {
		return b, nil
	}
	current, err := s.store.finishConfigChange(check, b, &actual)
	if errorCode(err) == "unavailable" {
		return b, nil
	}
	return current, err
}

func observedBindingConfig(value resource.Session) sessionpkg.BindingConfig {
	if value.Spec.Config == nil {
		return sessionpkg.BindingConfig{}
	}
	return sessionpkg.BindingConfig{Model: value.Spec.Config.Model, Effort: value.Spec.Config.Effort}
}

func configAt(config sessionpkg.BindingConfig, field agent.ConfigID) string {
	if field == agent.ConfigModel {
		return config.Model
	}
	return config.Effort
}

func setConfirmedConfig(b *sessionpkg.SessionBinding, config sessionpkg.BindingConfig) {
	if b.Config != config {
		b.Config, b.ConfigRevision = config, b.ConfigRevision+1
	}
}

func (s *Store) admitConfigChange(ctx context.Context, snapshot sessionpkg.SessionBinding, expected int, change runtime.ConfigChange, actual *sessionpkg.BindingConfig) (sessionpkg.SessionBinding, error) {
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return snapshot, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	b, err := readBindingByID(ctx, tx, snapshot.ID)
	if err != nil {
		return b, err
	}
	if err := checkConfigEdit(ctx, tx, b, expected); err != nil {
		return b, err
	}
	if !sameBinding(snapshot, b) || b.State != snapshot.State || b.Generation != snapshot.Generation {
		return b, model.Problem("stale_binding", "binding changed during configuration admission")
	}
	switch {
	case b.State == "unassigned":
		config := b.Config
		if change.ID == agent.ConfigModel {
			config.Model = change.Value
		} else {
			config.Effort = change.Value
		}
		if b.Config == config {
			return b, nil
		}
		setConfirmedConfig(&b, config)
	case actual == nil:
		return b, model.Problem("conflict", "Session configuration changed during admission")
	case configAt(*actual, change.ID) == change.Value:
		if b.Config == *actual {
			return b, nil
		}
		setConfirmedConfig(&b, *actual)
	default:
		b.ConfigChange = &sessionpkg.BindingConfigChange{
			ID: model.NewID("config-change"), Status: "outcome_unknown", Field: change.ID, Value: change.Value,
			ExpectedRevision: expected, SessionUID: b.SessionUID, NextCheckAt: after(2 * time.Second),
		}
	}
	if err := saveBindingBody(ctx, tx, b); err != nil {
		return b, err
	}
	return b, tx.Commit()
}

func (s *Store) finishConfigChange(ctx context.Context, snapshot sessionpkg.SessionBinding, actual *sessionpkg.BindingConfig) (sessionpkg.SessionBinding, error) {
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return snapshot, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	b, err := readBindingByID(ctx, tx, snapshot.ID)
	if err != nil {
		return b, err
	}
	change := b.ConfigChange
	if change == nil || snapshot.ConfigChange == nil || change.ID != snapshot.ConfigChange.ID ||
		!sameBinding(b, snapshot) || b.Generation != snapshot.Generation || change.SessionUID != b.SessionUID ||
		b.ConfigRevision != change.ExpectedRevision || b.Recovery != nil && b.Recovery.Status == "reconciling" {
		return b, model.Problem("stale_binding", "binding configuration operation changed before confirmation")
	}
	if err := checkOperatorWork(ctx, tx, b, change.ExpectedRevision); err != nil {
		return b, err
	}
	if actual != nil {
		setConfirmedConfig(&b, *actual)
	}
	b.ConfigChange = nil
	if err := saveBindingBody(ctx, tx, b); err != nil {
		return b, err
	}
	return b, tx.Commit()
}

func (s *Server) reconcileBindingConfig(ctx, call context.Context, b sessionpkg.SessionBinding) {
	change := b.ConfigChange
	if _, err := s.store.database().ExecContext(ctx, `UPDATE session_bindings SET body=json_set(body,'$.configChange.nextCheckAt',?)
 WHERE id=? AND retired_at IS NULL AND body->>'$.configChange.id'=?`, after(2*time.Second), b.ID, change.ID); err != nil {
		return
	}
	mass, err := s.massClient()
	if err != nil {
		return
	}
	defer func() { _ = mass.Close() }()
	var observed resource.Session
	if mass.GetSession(call, bindingSessionRef(b), &observed) != nil || !sessionpkg.BindingMatches(b, observed) {
		return
	}
	actual := observedBindingConfig(observed)
	if configAt(actual, change.Field) == change.Value {
		_, _ = s.store.finishConfigChange(ctx, b, &actual)
	}
}
