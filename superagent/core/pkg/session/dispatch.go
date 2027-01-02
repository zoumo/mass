package session

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

// Attempt records the durable outcome of one Session input dispatch.
// It belongs to the Session lifecycle because delivery, recovery and stop
// decisions all consume the same observation shape.
type Attempt struct {
	ID                        string
	PromptID                  string
	Status                    string
	ErrorCode                 string
	ErrorReason               string
	Acceptance                runtime.Acceptance
	ObservationGap            string
	ResumeRequired            bool
	ResumeFailure             *ResumeDiagnostic
	MissingMaterialGeneration uint64
}

// ClassifyAttempt converts MASS acceptance and transport observations into the
// lifecycle state persisted with an internal event.
func ClassifyAttempt(a Attempt, acceptance runtime.Acceptance, result string, isPrompt bool, err error) Attempt {
	a.Acceptance = acceptance
	a.Status = "blocked"
	var op *runtime.OperationError
	var rpc *rpcwire.RPCError
	switch {
	case WorkResponseUnconfirmed(err):
		a.Status, a.ErrorCode, a.ObservationGap = "transport_unknown", "transport_unknown", "massd_receipt_unconfirmed"
	case errors.As(err, &op):
		a.ErrorCode, a.ErrorReason = op.Code, op.Reason
		switch {
		case acceptance.Sent != nil && !*acceptance.Sent:
			a.Status = "pending"
		case op.Code == "outcome_unknown":
			a.Status, a.ObservationGap = "blocked_unknown", "native_input_outcome_unknown"
		case op.Reason == "input_in_flight" || op.Reason == "session_resume_required" || op.Reason == "session_delivery_overloaded":
			a.Status = "pending"
		case op.Code == "resource_exhausted" && op.Reason == "session_delivery_backpressure":
			a.Status = "pending"
		case op.Code == "unavailable" || op.Code == "resource_exhausted" || op.Code == "deadline_exceeded":
			if acceptance.NativeAccepted != nil && !*acceptance.NativeAccepted {
				a.Status = "pending"
			} else {
				a.Status, a.ObservationGap = "blocked_unknown", "missing_submission_evidence"
			}
		}
	case errors.As(err, &rpc):
		a.ErrorCode, a.ErrorReason = "massd_rpc_error", strconv.FormatInt(rpc.Code, 10)
		if rpc.Code == -32603 {
			a.Status, a.ObservationGap = "blocked_unknown", "massd_internal_outcome_unknown"
		}
	case err != nil:
		a.Status, a.ErrorCode, a.ObservationGap = "transport_unknown", "transport_unknown", "massd_response_missing"
	case acceptance.Sent != nil && !*acceptance.Sent:
		a.Status, a.ErrorCode = "pending", "input_not_sent"
	case result == "not_applied":
		a.ErrorCode = "not_applied"
	case acceptance.NativeAccepted != nil && !*acceptance.NativeAccepted:
		a.ErrorCode = "native_rejected"
	case acceptance.Sent != nil && *acceptance.Sent && (!isPrompt || result == "applied"):
		a.Status = "delivered"
	default:
		a.ErrorCode = "input_not_confirmed"
		a.ObservationGap = "missing_submission_evidence"
	}
	return a
}

func WorkResponseUnconfirmed(err error) bool {
	var op *runtime.OperationError
	return errors.As(err, &op) && op.Code == "outcome_unknown" && op.Reason == "operation_unconfirmed"
}

func PermanentHandshakeRejection(err error) bool {
	if err == nil {
		return false
	}
	status, ok := strings.CutPrefix(err.Error(), "WebSocket handshake failed: ")
	if !ok {
		return false
	}
	code, _, _ := strings.Cut(status, " ")
	statusCode, parseErr := strconv.Atoi(code)
	return parseErr == nil && statusCode >= http.StatusBadRequest && statusCode < http.StatusInternalServerError && statusCode != http.StatusTooManyRequests
}
