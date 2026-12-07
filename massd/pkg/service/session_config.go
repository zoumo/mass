package service

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"strings"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/agentrelay"
	"github.com/zoumo/mass/massd/pkg/store"
)

func validateSessionConfig(spec runtime.SessionSpec) error {
	if err := spec.Config.Validate(); err != nil {
		return err
	}
	if err := spec.SDKOpenOptions().Validate(); err != nil {
		return agentrelay.MapError(err)
	}
	if spec.MCPServers == nil {
		return nil
	}
	if err := runtime.ValidateMCPServers(*spec.MCPServers); err != nil {
		return runtime.InvalidArgument("invalid session mcpServers: " + err.Error())
	}
	return nil
}

func (s *Service) resolveSessionSpec(run *runBinding, spec runtime.SessionSpec, creating bool) (runtime.SessionSpec, error) {
	r, err := s.meta.GetRuntime(run.runtimeName)
	if err != nil {
		return spec, err
	}
	defaults := runtime.SessionDefaults{Tools: r.Spec.Tools, MCPServers: r.Spec.MCPServers}
	if err := defaults.Validate(); err != nil {
		return spec, runtime.InvalidArgument("invalid runtime session defaults: " + err.Error())
	}
	spec = defaults.ResolveSessionSpec(spec)
	if creating && r.Spec.PermissionPreset != "" && (spec.Config == nil || spec.Config.PermissionPreset == "") {
		if err := runtime.ValidatePermissionPreset(r.Spec.PermissionPreset); err != nil {
			return spec, err
		}
		if spec.Config == nil {
			spec.Config = &runtime.InitialSessionConfig{}
		}
		spec.Config.PermissionPreset = r.Spec.PermissionPreset
	}
	return spec, nil
}

func sameSessionOverrides(a, b runtime.SessionSpec) bool {
	return reflect.DeepEqual(a.Config, b.Config) && reflect.DeepEqual(a.Tools, b.Tools) && reflect.DeepEqual(a.MCPServers, b.MCPServers)
}

// SetSessionConfig updates the original live Session. Native acceptance and
// durable persistence are reported separately; only the original attachment
// can settle a dispatched request.
func (s *Service) SetSessionConfig(ctx context.Context, ref resource.SessionRef, change runtime.ConfigChange) (resource.ConfigUpdated, error) {
	notSent := runtime.ConfigReceipt{
		Change:      change,
		Acceptance:  runtime.Acceptance{Sent: runtime.Bool(false)},
		Persistence: runtime.ConfigPersistenceNotAttempted,
	}
	if err := runtime.ValidateConfigChange(change); err != nil {
		return resource.ConfigUpdated{Receipt: notSent}, agentrelay.MapConfigError(notSent, err)
	}
	result, err := sessionWork(ctx, s, ref, sessionWorkOptions{operation: "mass.session.set_config", rearmIdle: true}, func(owner context.Context, run *runBinding, id string) (resource.ConfigUpdated, error) {
		s.mu.Lock()
		lane := run.lanes[id]
		s.mu.Unlock()
		if lane == nil {
			return resource.ConfigUpdated{Receipt: notSent}, runtime.FailedPrecondition("original Session binding unavailable")
		}
		lane.configMu.Lock()
		defer lane.configMu.Unlock()
		if !s.originalAttachment(run, lane, id) {
			return resource.ConfigUpdated{Receipt: notSent}, runtime.FailedPrecondition("original Session binding unavailable")
		}
		current, err := s.GetSession(resource.SessionRef{SessionID: id})
		if err != nil {
			return resource.ConfigUpdated{Receipt: notSent}, err
		}
		if current.Status.SessionID != id || !sameSessionIdentity(lane.session.Metadata, current) {
			return resource.ConfigUpdated{Receipt: notSent}, runtime.FailedPrecondition("original Session identity changed")
		}
		if change.ID == runtime.ConfigTitle {
			return s.setSessionTitle(owner, run, lane, current, change)
		}
		return s.setNativeConfig(owner, run, lane, current, change)
	})
	if result.Receipt.Change.ID == "" {
		var public *runtime.OperationError
		if errors.As(err, &public) && public.Reason == "work_wait_abandoned" {
			// The native operation remains owned by its original run. No caller
			// has evidence that it was unsent or that persistence settled.
			result.Receipt = runtime.ConfigReceipt{
				Change:      change,
				Persistence: runtime.ConfigPersistenceUnknown,
			}
		} else {
			result.Receipt = notSent
			if errors.Is(err, context.DeadlineExceeded) {
				err = &runtime.OperationError{Code: "deadline_exceeded", Reason: "config_not_sent", Message: "Configuration deadline elapsed before dispatch"}
			}
		}
	}
	if result.Receipt.Persistence == "" {
		result.Receipt.Persistence = runtime.ConfigPersistenceNotAttempted
	}
	return result, err
}

func (s *Service) setNativeConfig(ctx context.Context, run *runBinding, lane *lane, session resource.Session, change runtime.ConfigChange) (resource.ConfigUpdated, error) {
	receipt := runtime.ConfigReceipt{
		Change:      change,
		Acceptance:  runtime.Acceptance{Sent: runtime.Bool(false)},
		Persistence: runtime.ConfigPersistenceNotAttempted,
	}
	driver, ok := run.driver.(runtime.SessionConfigDriver)
	if !ok {
		return resource.ConfigUpdated{Session: session, Receipt: receipt}, runtime.UnsupportedOption("session_config_unsupported", "Driver does not support Session configuration")
	}
	native, err := driver.SetSessionConfig(ctx, session.Status.SessionID, change)
	receipt.Acceptance = native.Acceptance
	if err != nil {
		return resource.ConfigUpdated{Session: session, Receipt: receipt}, err
	}
	if receipt.Acceptance.NativeAccepted == nil {
		return resource.ConfigUpdated{Session: session, Receipt: receipt}, &runtime.OperationError{
			Code:    "outcome_unknown",
			Reason:  "config_acceptance_unconfirmed",
			Message: "Native configuration acceptance was not confirmed; no persistent value was written",
		}
	}
	if !*receipt.Acceptance.NativeAccepted {
		return resource.ConfigUpdated{Session: session, Receipt: receipt}, &runtime.OperationError{
			Code:    "native_rejected",
			Reason:  "config_not_accepted",
			Message: "Native configuration request was not accepted; no persistent value was written",
		}
	}
	return s.commitConfig(run, lane, session.Status.SessionID, session.Metadata, receipt)
}

func (s *Service) setSessionTitle(ctx context.Context, run *runBinding, lane *lane, session resource.Session, change runtime.ConfigChange) (resource.ConfigUpdated, error) {
	receipt := runtime.ConfigReceipt{
		Change:      change,
		Acceptance:  runtime.Acceptance{Sent: runtime.Bool(false)},
		Persistence: runtime.ConfigPersistenceNotAttempted,
	}
	driver, ok := run.driver.(runtime.SessionTitleDriver)
	if !ok {
		receipt.Skipped = "unsupported"
		return resource.ConfigUpdated{Session: session, Receipt: receipt}, nil
	}
	err := driver.SetSessionTitle(ctx, session.Status.SessionID, change.Value)
	if err != nil {
		switch configErrorCode(err) {
		case "unsupported":
			receipt.Acceptance.Sent = nil
			receipt.Skipped = "unsupported"
			return resource.ConfigUpdated{Session: session, Receipt: receipt}, nil
		case "native_rejected":
			receipt.Acceptance.Sent = runtime.Bool(true)
			receipt.Acceptance.NativeAccepted = runtime.Bool(false)
		case "outcome_unknown":
			receipt.Acceptance.Sent = runtime.Bool(true)
		case "invalid_argument", "conflict", "deadline_exceeded":
		default:
			receipt.Acceptance.Sent = nil
		}
		return resource.ConfigUpdated{Session: session, Receipt: receipt}, err
	}
	receipt.Acceptance.Sent = runtime.Bool(true)
	receipt.Acceptance.NativeAccepted = runtime.Bool(true)
	return s.commitConfig(run, lane, session.Status.SessionID, session.Metadata, receipt)
}

func (s *Service) commitConfig(run *runBinding, lane *lane, sessionID string, identity resource.Metadata, receipt runtime.ConfigReceipt) (resource.ConfigUpdated, error) {
	if !s.originalAttachment(run, lane, sessionID) {
		return resource.ConfigUpdated{Receipt: receipt}, &runtime.OperationError{
			Code:    "conflict",
			Reason:  "session_attachment_changed",
			Message: "Native configuration was accepted but the original Session attachment changed; inspect the Session before another explicit request",
		}
	}
	session, changed, err := s.persistConfig(sessionID, identity, receipt.Change)
	if err != nil {
		receipt.Persistence = persistenceFailure(err)
		public := &runtime.OperationError{
			Code:    "unavailable",
			Reason:  "config_persistence_failed",
			Message: "Native configuration was accepted but persistence failed; inspect the Session before another explicit request",
		}
		if receipt.Persistence == runtime.ConfigPersistenceUnknown {
			public.Code = "outcome_unknown"
			public.Reason = "config_persistence_unknown"
		}
		return resource.ConfigUpdated{Receipt: receipt}, errors.Join(public, err)
	}
	if changed {
		receipt.Persistence = runtime.ConfigPersistenceCommitted
	} else {
		receipt.Persistence = runtime.ConfigPersistenceUnchanged
	}
	return resource.ConfigUpdated{Session: session, Receipt: receipt}, nil
}

func (s *Service) persistConfig(sessionID string, identity resource.Metadata, change runtime.ConfigChange) (resource.Session, bool, error) {
	for {
		session, err := s.GetSession(resource.SessionRef{SessionID: sessionID})
		if err != nil {
			return session, false, err
		}
		if session.Status.SessionID != sessionID || !sameSessionIdentity(identity, session) {
			return session, false, runtime.FailedPrecondition("original Session identity changed")
		}
		if !applyConfigChange(&session, change) {
			return session, false, nil
		}
		updated, err := s.meta.UpdateSession(session)
		if errors.Is(err, store.ErrConflict) {
			continue
		}
		return updated, true, err
	}
}

func (s *Service) originalAttachment(run *runBinding, lane *lane, sessionID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runs[run.runtimeName] == run && run.lanes[sessionID] == lane
}

func sameSessionIdentity(expected resource.Metadata, session resource.Session) bool {
	return session.Metadata.UID == expected.UID &&
		session.Metadata.Namespace == expected.Namespace &&
		session.Metadata.Name == expected.Name
}

func applyConfigChange(session *resource.Session, change runtime.ConfigChange) bool {
	if change.ID == runtime.ConfigTitle {
		previous := session.Metadata.Annotations[resource.SessionTitleAnnotation]
		if previous == change.Value {
			return false
		}
		annotations := maps.Clone(session.Metadata.Annotations)
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[resource.SessionTitleAnnotation] = change.Value
		session.Metadata.Annotations = annotations
		return true
	}
	if session.Spec.Config == nil {
		session.Spec.Config = &runtime.InitialSessionConfig{}
	}
	if change.ID == agent.ConfigModel {
		if session.Spec.Config.Model == change.Value {
			return false
		}
		session.Spec.Config.Model = change.Value
		return true
	}
	if session.Spec.Config.Effort == change.Value {
		return false
	}
	session.Spec.Config.Effort = change.Value
	return true
}

func persistenceFailure(err error) runtime.ConfigPersistence {
	if strings.Contains(err.Error(), "outcome_unknown") {
		return runtime.ConfigPersistenceUnknown
	}
	return runtime.ConfigPersistenceFailed
}

func configErrorCode(err error) string {
	if public, ok := errors.AsType[*runtime.OperationError](err); ok {
		return public.Code
	}
	return ""
}
