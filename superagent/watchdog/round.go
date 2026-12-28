package watchdog

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

const (
	namespace      = "superagent-watchdog"
	roundLabel     = "superagent.mass/watchdog-round"
	releaseTimeout = 5 * time.Second
)

type Result struct {
	sessionpkg.WatchdogResult
	RoundID        string `json:"roundId,omitempty"`
	SessionID      string `json:"sessionId,omitempty"`
	OutcomeUnknown bool   `json:"outcomeUnknown,omitempty"`
}

type pendingRound struct {
	ID           string `json:"id"`
	Runtime      string `json:"runtime"`
	MassEndpoint string `json:"massEndpoint"`
	MassSocket   string `json:"massSocket,omitempty"`
	Dispatched   bool   `json:"dispatched"`
	Result       Result `json:"result"`
}

type journal struct {
	Pending *pendingRound `json:"pending,omitempty"`
	Latest  *Result       `json:"latest,omitempty"`
}

func (round pendingRound) name() string { return "check-" + round.ID }

func (round pendingRound) matches(session resource.Session, workspace string) bool {
	return session.Metadata.Namespace == namespace && session.Metadata.Name == round.name() &&
		session.Metadata.Labels[roundLabel] == round.ID && session.Spec.RuntimeRef == round.Runtime &&
		session.Spec.Cwd == workspace && resource.ValidateSessionID(session.Status.SessionID) == nil &&
		(round.Result.SessionID == "" || round.Result.SessionID == session.Status.SessionID)
}

func (service *service) workspace(round pendingRound) string {
	return filepath.Join(service.store.dir, round.name())
}

func (service *service) runRound(ctx context.Context, timeout time.Duration) Result {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	service.mu.RLock()
	current, failed := service.journal, service.storageFailure
	service.mu.RUnlock()
	if failed {
		return incomplete("state_unavailable")
	}
	if current.Pending != nil {
		return service.recover(ctx, *current.Pending)
	}
	result := incomplete("evidence_unavailable")
	evidence, err := service.evidence(ctx)
	if err != nil {
		return service.finish(result, nil)
	}
	if evidence == nil {
		result.Status, result.Reason = "no_finding", "no_candidate"
		return service.finish(result, nil)
	}
	result.WatchdogDelivery = &evidence.Delivery
	data, err := json.Marshal(evidence)
	if err != nil {
		return service.finish(result, nil)
	}
	result.Reason = "massd_unavailable"
	mass, err := service.massClient()
	if err != nil {
		return service.finish(result, nil)
	}
	defer mass.Close()
	if err := mass.Initialize(ctx, nil, nil); err != nil {
		result.Reason = failureReason(ctx.Err(), result.Reason)
		return service.finish(result, nil)
	}
	var declaration resource.Runtime
	if err := mass.GetRuntime(ctx, service.settings.Runtime, &declaration); err != nil {
		result.Reason = failureReason(ctx.Err(), "runtime_unavailable")
		return service.finish(result, nil)
	}
	if declaration.Spec.Type != "claude" {
		result.Reason = "unsupported_runtime"
		return service.finish(result, nil)
	}

	result.RoundID = uuid.NewString()
	result.Reason = "state_unavailable"
	round := pendingRound{
		ID: result.RoundID, Runtime: service.settings.Runtime, MassEndpoint: service.options.MassEndpoint,
		MassSocket: service.options.MassSocket, Result: result,
	}
	if !service.persist(journal{Pending: &round, Latest: current.Latest}) {
		return result
	}
	workspace := service.workspace(round)
	if err := os.Mkdir(workspace, 0o700); err != nil {
		return service.finish(result, nil)
	}
	if ctx.Err() != nil {
		result.Reason = failureReason(ctx.Err(), "canceled")
		return service.cleanup(ctx, mass, result, round)
	}
	round.Dispatched = true
	if !service.persist(journal{Pending: &round, Latest: current.Latest}) {
		return result
	}
	if ctx.Err() != nil {
		round.Dispatched = false
		result.Reason = failureReason(ctx.Err(), "canceled")
		return service.cleanup(ctx, mass, result, round)
	}
	var session resource.Session
	err = mass.CreateSession(ctx, resource.Session{
		Metadata: resource.Metadata{
			Namespace: namespace, Name: round.name(), Labels: map[string]string{roundLabel: round.ID},
		},
		Spec: resource.SessionSpec{
			RuntimeRef: round.Runtime,
			SessionSpec: runtime.SessionSpec{
				Cwd: workspace, SystemPrompt: sessionpkg.WatchdogInstructions,
				Tools: &runtime.ToolOptions{RestrictLocal: runtime.Bool(true), DisableSubagents: runtime.Bool(true), Elicitation: runtime.Bool(false)},
			},
		},
	}, &session)
	if rejection, ok := errors.AsType[*runtime.OperationError](err); ok &&
		rejection.Code == "not_found" && rejection.Reason == runtime.CreateReasonRuntimeNotFound {
		round.Dispatched = false
		result.Reason = "runtime_unavailable"
		return service.cleanup(ctx, mass, result, round)
	}
	if err != nil || !round.matches(session, workspace) {
		result.Reason, result.OutcomeUnknown = "create_outcome_unknown", true
		return service.cleanup(ctx, mass, result, round)
	}
	result.SessionID = session.Status.SessionID
	round.Result = result
	if !service.persist(journal{Pending: &round, Latest: current.Latest}) {
		return service.cleanup(ctx, mass, result, round)
	}

	assessment, err := Assess(ctx, mass, result.SessionID, sessionpkg.WatchdogAssessmentPrompt+string(data))
	var operation *runtime.OperationError
	switch {
	case errors.Is(err, sessionpkg.ErrInvalidWatchdogOutput):
		result.Reason = "invalid_output"
	case errors.As(err, &operation) && operation.Code == "outcome_unknown":
		result.Reason, result.OutcomeUnknown = failureReason(ctx.Err(), "assessment_outcome_unknown"), true
	case err != nil:
		result.Reason = failureReason(errors.Join(ctx.Err(), err), "agent_failed")
		result.OutcomeUnknown = ctx.Err() != nil
	default:
		result.Judgment, result.Recommendation, result.Reason = assessment.Judgment, assessment.Recommendation, assessment.Outcome
		switch assessment.Outcome {
		case "suspected_missed_acceptance":
			result.Status = "finding"
		case "normal_waiting":
			result.Status = "no_finding"
		}
	}
	return service.cleanup(ctx, mass, result, round)
}

func (service *service) recover(ctx context.Context, round pendingRound) Result {
	result := round.Result
	switch {
	case !round.Dispatched:
		result.Reason = "interrupted_before_dispatch"
		return service.cleanup(ctx, nil, result, round)
	case round.MassEndpoint != service.options.MassEndpoint || round.MassSocket != service.options.MassSocket:
		result.Status, result.Reason = "incomplete", "original_massd_required"
		result.OutcomeUnknown, result.ReleaseUnconfirmed = true, true
		return service.finish(result, &round)
	}
	result.Status, result.Reason = "incomplete", "recovered_without_result"
	result.OutcomeUnknown = true
	mass, err := service.massClient()
	if err != nil {
		result.ReleaseUnconfirmed = true
		return service.finish(result, &round)
	}
	defer mass.Close()
	return service.cleanup(ctx, mass, result, round)
}

func (service *service) cleanup(ctx context.Context, mass *client.Client, result Result, round pendingRound) Result {
	workspace := service.workspace(round)
	if round.Dispatched {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
		defer cancel()
		ref := resource.SessionRef{Namespace: namespace, Name: round.name()}
		if result.SessionID != "" {
			ref = resource.SessionRef{SessionID: result.SessionID}
		}
		var observed resource.Session
		err := mass.GetSession(closeCtx, ref, &observed)
		confirmed := false
		if err == nil && round.matches(observed, workspace) {
			result.SessionID = observed.Status.SessionID
			if !ownerReleased(observed) {
				ref = resource.SessionRef{SessionID: observed.Status.SessionID}
				err = mass.CloseSessionWithPrecondition(closeCtx, ref, observed.Metadata.ResourceVersion, &observed)
			}
			confirmed = err == nil && round.matches(observed, workspace) && ownerReleased(observed)
		}
		if !confirmed {
			result.Status, result.Reason, result.ReleaseUnconfirmed = "incomplete", "release_unconfirmed", true
			result.Judgment, result.Recommendation = "", ""
			return service.finish(result, &round)
		}
	}
	if err := os.RemoveAll(workspace); err != nil {
		result.Status, result.Reason, result.ReleaseUnconfirmed = "incomplete", "workspace_cleanup_failed", true
		result.Judgment, result.Recommendation = "", ""
		return service.finish(result, &round)
	}
	result.ReleaseUnconfirmed = false
	return service.finish(result, nil)
}

func ownerReleased(session resource.Session) bool {
	return session.Status.State == "offline" && session.Status.Reason == resource.SessionReasonOwnerReleased
}

func incomplete(reason string) Result {
	observed := sessionpkg.WatchdogResult{ObservedAt: time.Now().UTC(), Status: "incomplete", Reason: reason}
	return Result{WatchdogResult: observed}
}

func failureReason(err error, fallback string) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timed_out"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return fallback
	}
}

func (service *service) finish(result Result, pending *pendingRound) Result {
	for _, token := range []string{service.options.ControlToken, service.options.EvidenceToken, service.options.MassToken} {
		if token != "" {
			result.Judgment = strings.ReplaceAll(result.Judgment, token, "[redacted]")
			result.Recommendation = strings.ReplaceAll(result.Recommendation, token, "[redacted]")
		}
	}
	if pending != nil {
		updated := *pending
		updated.Result = result
		pending = &updated
	}
	if !service.persist(journal{Pending: pending, Latest: &result}) {
		result.Status, result.Reason = "incomplete", "state_unavailable"
		result.Judgment, result.Recommendation = "", ""
		result.OutcomeUnknown = true
	}
	return result
}

func (service *service) persist(record journal) bool {
	service.mu.Lock()
	defer service.mu.Unlock()
	if service.storageFailure {
		return false
	}
	if err := service.store.save(roundFile, record); err != nil {
		service.storageFailure = true
		return false
	}
	service.journal = record
	return true
}

func (service *service) massClient() (*client.Client, error) {
	return client.New(service.options.MassEndpoint, service.options.MassToken, client.Options{
		SocketPath: service.options.MassSocket, WriteTimeout: time.Second,
		SubscriptionQueueCapacity: 32, ChatSubscriptionQueueWait: time.Second,
	})
}

func (service *service) evidence(ctx context.Context) (*sessionpkg.WatchdogEvidence, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, service.options.CoreOrigin+sessionpkg.WatchdogEvidencePath, http.NoBody)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+service.options.EvidenceToken)
	if service.options.MassBinding != "" {
		request.Header.Set(corehttp.WatchdogBindingHeader, service.options.MassBinding)
	}
	response, err := service.http.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, errors.New("core Watchdog evidence is unavailable")
	}
	const maxEvidenceBytes = 128 << 10
	body, err := io.ReadAll(io.LimitReader(response.Body, maxEvidenceBytes+1))
	if err != nil || len(body) > maxEvidenceBytes {
		return nil, errors.New("invalid Core Watchdog evidence response")
	}
	var evidence *sessionpkg.WatchdogEvidence
	if err := json.Unmarshal(body, &evidence); err != nil {
		return nil, err
	}
	if evidence != nil && (evidence.Delivery.EventID == "" || evidence.Delivery.TicketID == "" ||
		evidence.Delivery.IssueID == "" || evidence.Delivery.SentAt.IsZero() || evidence.ObservedAt.IsZero()) {
		return nil, errors.New("invalid Core Watchdog evidence identity")
	}
	return evidence, nil
}
