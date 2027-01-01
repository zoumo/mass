package session

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func StableSessionKey(value resource.Session) string {
	if value.Metadata.Namespace == "" || value.Metadata.Name == "" {
		return ""
	}
	return value.Metadata.Namespace + "/" + value.Metadata.Name
}

func MatchesSessionIdentity(value resource.Session, sessionID, stableKey string) bool {
	key := StableSessionKey(value)
	return value.Status.NativeID != "" && key != "" &&
		(sessionID == "" || value.Status.NativeID == sessionID) &&
		(stableKey == "" || key == stableKey)
}

const (
	bindingIDAnnotation         = resource.ManagedBindingAnnotation
	bindingGenerationAnnotation = "superagent.mass/binding-generation"
)

func BindingAnnotations(binding SessionBinding) map[string]string {
	return map[string]string{
		bindingIDAnnotation:         binding.ID,
		bindingGenerationAnnotation: strconv.Itoa(binding.Generation),
	}
}

func SpecDigest(spec resource.SessionSpec, ignoreLiveValues bool) string {
	spec.Archived = false
	if ignoreLiveValues {
		spec.Config = ConfigWithoutLiveValues(spec.Config)
	}
	if spec.Config != nil && *spec.Config == (runtime.InitialSessionConfig{}) {
		spec.Config = nil
	}
	if spec.MCPServers != nil && len(*spec.MCPServers) == 0 {
		spec.MCPServers = nil
	}
	payload, err := json.Marshal(spec)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(payload)
	return "v1:" + hex.EncodeToString(sum[:])
}

func MatchesCreationSpec(binding SessionBinding, spec resource.SessionSpec) bool {
	return binding.PreparationStarted && binding.CreationDigest != "" && binding.IdentityDigest != "" &&
		binding.CreationDigest == SpecDigest(spec, false) && binding.IdentityDigest == SpecDigest(spec, true)
}

func BindingMatches(binding SessionBinding, value resource.Session) bool {
	if value.Metadata.Namespace != binding.Namespace || value.Metadata.Name != binding.Name ||
		value.Spec.RuntimeRef != binding.RuntimeRef ||
		(binding.SessionID == "") != (binding.SessionUID == "") ||
		!MatchesSessionIdentity(value, binding.SessionID, binding.SessionUID) {
		return false
	}
	if binding.SessionUID != "" && binding.SessionID != "" {
		return binding.IdentityDigest != "" && binding.IdentityDigest == SpecDigest(value.Spec, true)
	}
	return value.Metadata.Annotations[bindingIDAnnotation] == binding.ID &&
		value.Metadata.Annotations[bindingGenerationAnnotation] == strconv.Itoa(binding.Generation) &&
		MatchesCreationSpec(binding, value.Spec)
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
