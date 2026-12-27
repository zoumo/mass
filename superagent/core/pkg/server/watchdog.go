package server

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"time"

	"github.com/google/uuid"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	"github.com/zoumo/mass/superagent/watchdog"
)

// WatchdogDefaultTimeout bounds evidence collection and inference.
const WatchdogDefaultTimeout = watchdog.DefaultTimeout

const (
	watchdogReplyAge     = 30 * time.Minute
	watchdogCloseTimeout = 5 * time.Second
	watchdogNamespace    = "superagent-watchdog"
	watchdogRuntime      = "claude"
)

func (s *Server) runWatchdog(ctx context.Context, timeout time.Duration) sessionpkg.WatchdogResult {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	result := sessionpkg.WatchdogResult{ObservedAt: time.Now().UTC(), Status: "incomplete"}
	evidence, err := s.collectWatchdogEvidence(ctx, result.ObservedAt)
	if err != nil {
		result.Reason = watchdogFailureReason(ctx.Err(), "core_read_failed")
		return result
	}
	if evidence == nil {
		result.Status, result.Reason = "no_finding", "no_candidate"
		return result
	}
	result.WatchdogDelivery = &evidence.Delivery
	data, err := s.responseJSON(ctx, evidence)
	if err != nil {
		result.Reason = watchdogFailureReason(ctx.Err(), "core_read_failed")
		return result
	}

	assessment, err, unconfirmed := s.judgeWithWatchdogSession(ctx, sessionpkg.WatchdogAssessmentPrompt+data)
	result.ReleaseUnconfirmed = unconfirmed
	switch {
	case errors.Is(err, sessionpkg.ErrInvalidWatchdogOutput):
		result.Reason = watchdogFailureReason(ctx.Err(), "invalid_output")
	case err != nil:
		result.Reason = watchdogFailureReason(errors.Join(ctx.Err(), err), "agent_failed")
	case unconfirmed:
		result.Reason = "release_unconfirmed"
	default:
		result.Judgment, result.Recommendation = assessment.Judgment, assessment.Recommendation
		result.Reason = assessment.Outcome
		switch assessment.Outcome {
		case "suspected_missed_acceptance":
			result.Status = "finding"
		case "normal_waiting":
			result.Status = "no_finding"
		}
	}
	return result
}

func (s *Server) judgeWithWatchdogSession(ctx context.Context, prompt string) (_ sessionpkg.WatchdogAssessment, resultErr error, unconfirmed bool) {
	if s.embeddedMassd == nil {
		return sessionpkg.WatchdogAssessment{}, errors.New("watchdog requires embedded MASS"), false
	}
	c, err := s.massClient()
	if err != nil {
		return sessionpkg.WatchdogAssessment{}, err, false
	}
	defer func() { _ = c.Close() }()
	workspace, err := os.MkdirTemp("", "superagent-watchdog-")
	if err != nil {
		return sessionpkg.WatchdogAssessment{}, err, false
	}
	name := "check-" + uuid.NewString()
	ref := resource.SessionRef{Namespace: watchdogNamespace, Name: name}
	defer func() {
		if unconfirmed {
			// A Session may still use this directory.
			return
		}
		if err := os.RemoveAll(workspace); err != nil {
			unconfirmed = true
		}
	}()

	var session resource.Session
	err = c.CreateSession(ctx, resource.Session{
		Metadata: resource.Metadata{Namespace: ref.Namespace, Name: ref.Name},
		Spec: resource.SessionSpec{
			RuntimeRef:  watchdogRuntime,
			SessionSpec: runtime.SessionSpec{Cwd: workspace, SystemPrompt: sessionpkg.WatchdogInstructions},
		},
	}, &session)
	if err != nil {
		var op *runtime.OperationError
		if !errors.As(err, &op) || op.Code != "outcome_unknown" {
			return sessionpkg.WatchdogAssessment{}, err, false
		}
	}
	if session.Status.SessionID != "" {
		ref = resource.SessionRef{SessionID: session.Status.SessionID}
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), watchdogCloseTimeout)
		defer cancel()
		var closed resource.Session
		err := c.CloseSession(closeCtx, ref, &closed)
		unconfirmed = err != nil || closed.Status.State != "offline" || closed.Status.Reason != resource.SessionReasonOwnerReleased
	}()
	if err != nil {
		return sessionpkg.WatchdogAssessment{}, err, false
	}

	assessment, err := watchdog.Assess(ctx, c, session.Status.SessionID, prompt)
	return assessment, err, false
}

func watchdogFailureReason(err error, fallback string) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timed_out"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return fallback
	}
}

func (s *Server) watchdogLoop(ctx context.Context) {
	defer close(s.watchdogDone)
	defer func() {
		s.watchdogMu.Lock()
		s.watchdogStatus.Running = false
		s.watchdogMu.Unlock()
	}()
	logger := s.config.WatchdogLogger
	if logger == nil {
		logger = slog.Default()
	}
	for ctx.Err() == nil {
		result := s.runWatchdog(ctx, WatchdogDefaultTimeout)
		level := slog.LevelInfo
		if result.Status == "incomplete" {
			level = slog.LevelWarn
		}
		logResult := result
		logResult.Judgment, logResult.Recommendation = "", ""
		logger.Log(ctx, level, "Watchdog check", "component", "watchdog", "result", logResult)
		if ctx.Err() != nil {
			return
		}
		check := corehttp.WatchdogCheck{
			ObservedAt: result.ObservedAt, Status: result.Status, Reason: result.Reason,
			Judgment: result.Judgment, Recommendation: result.Recommendation, ReleaseUnconfirmed: result.ReleaseUnconfirmed,
		}
		if result.WatchdogDelivery != nil {
			check.IssueID, check.TicketID = result.IssueID, result.TicketID
		}
		s.watchdogMu.Lock()
		s.watchdogStatus.Latest = &check
		s.watchdogMu.Unlock()

		timer := time.NewTimer(s.config.WatchdogInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
