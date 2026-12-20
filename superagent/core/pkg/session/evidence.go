package session

import (
	"reflect"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func MatchesSessionIdentity(value resource.Session, sessionID, sessionUID string) bool {
	return value.Status.SessionID != "" && value.Metadata.UID != "" &&
		(sessionID == "" || value.Status.SessionID == sessionID) &&
		(sessionUID == "" || value.Metadata.UID == sessionUID)
}

func BindingMatches(binding SessionBinding, spec resource.SessionSpec, value resource.Session) bool {
	if value.Metadata.Namespace != binding.Namespace || value.Metadata.Name != binding.Name ||
		!MatchesSessionIdentity(value, binding.SessionID, binding.SessionUID) {
		return false
	}
	if binding.SessionUID != "" && binding.SessionID != "" {
		value.Spec.Config = ConfigWithoutLiveValues(value.Spec.Config)
		spec.Config = ConfigWithoutLiveValues(spec.Config)
	}
	value.Spec.Archived = spec.Archived
	return reflect.DeepEqual(value.Spec, spec)
}

func ConfigWithoutLiveValues(config *runtime.InitialSessionConfig) *runtime.InitialSessionConfig {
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

func ResumeRecoveryMissing(value resource.Session) bool {
	return value.Status.State == "offline" && value.Status.Reason == resource.SessionReasonRecoveryMissing
}

func OfflineSessionVersion(value resource.Session) string {
	if value.Status.State != "offline" {
		return ""
	}
	return value.Metadata.ResourceVersion
}
