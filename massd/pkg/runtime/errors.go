package runtime

import "errors"

// These classifications originate at the known rejection site, never by parsing
// a native diagnostic. Unclassified I/O and native failures remain uncertain.
var (
	ErrInvalidArgument    = errors.New("invalid_argument")
	ErrFailedPrecondition = errors.New("failed_precondition")
	// ErrSessionUnavailable identifies a gone or closing native session, not a query failure.
	ErrSessionUnavailable = FailedPrecondition("session unavailable")
	ErrResumeCapacity     = errors.New("native resume capacity exhausted before dispatch")
	ErrResumeUnavailable  = errors.New("native resume temporarily unavailable before dispatch")
)

const (
	CreateReasonRuntimeNotFound         = "create_runtime_not_found"
	ResumeReasonCapacity                = "resume_capacity_exhausted"
	ResumeReasonRuntimeUnavailable      = "resume_runtime_temporarily_unavailable"
	ResumeReasonOwnerConflict           = "resume_owner_conflict"
	ResumeReasonRecoveryMaterialMissing = "session_recovery_material_missing"
)

func InvalidArgument(message string) error {
	return errors.Join(ErrInvalidArgument, errors.New(message))
}

func FailedPrecondition(message string) error {
	return errors.Join(ErrFailedPrecondition, errors.New(message))
}

// OperationError is the shared public error value, independent of HTTP mapping.
type OperationError struct {
	Code    string `json:"code"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

func (e *OperationError) Error() string { return e.Code + ": " + e.Reason }
func Unsupported() error {
	return &OperationError{"unsupported", "unsupported_content", "Input content is not supported by this runtime"}
}

// UnsupportedOption classifies a known Session option as unsupported by the
// selected runtime without exposing provider diagnostics.
func UnsupportedOption(reason, message string) error {
	return &OperationError{Code: "unsupported", Reason: reason, Message: message}
}

func Unavailable(reason string) error {
	return &OperationError{"unavailable", reason, "Session observation is unavailable"}
}

func Exhausted(reason string) error {
	return &OperationError{"resource_exhausted", reason, "Observation capacity exceeded"}
}
