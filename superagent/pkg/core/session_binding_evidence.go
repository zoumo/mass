package core

import (
	"reflect"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func matchesSessionIdentity(session resource.Session, sessionID, sessionUID string) bool {
	return session.Status.SessionID != "" && session.Metadata.UID != "" &&
		(sessionID == "" || session.Status.SessionID == sessionID) &&
		(sessionUID == "" || session.Metadata.UID == sessionUID)
}

func bindingMatches(binding SessionBinding, spec resource.SessionSpec, session resource.Session) bool {
	if session.Metadata.Namespace != binding.Namespace || session.Metadata.Name != binding.Name ||
		!matchesSessionIdentity(session, binding.SessionID, binding.SessionUID) {
		return false
	}
	if binding.SessionUID != "" && binding.SessionID != "" {
		session.Spec.Config = configWithoutLiveValues(session.Spec.Config)
		spec.Config = configWithoutLiveValues(spec.Config)
	}
	// Archive visibility is independent of binding identity.
	session.Spec.Archived = spec.Archived
	return reflect.DeepEqual(session.Spec, spec)
}

func configWithoutLiveValues(config *runtime.InitialSessionConfig) *runtime.InitialSessionConfig {
	if config == nil {
		return nil
	}
	copied := *config
	copied.Model = ""
	copied.Effort = ""
	if copied == (runtime.InitialSessionConfig{}) {
		return nil
	}
	return &copied
}

func resumeRecoveryMissing(session resource.Session) bool {
	return !session.Spec.Archived && session.Status.State == "offline" && session.Status.Reason == resource.SessionReasonRecoveryMissing
}

func offlineSessionVersion(session resource.Session) string {
	if session.Status.State != "offline" {
		return ""
	}
	return session.Metadata.ResourceVersion
}
