package core

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

// WatchdogDefaultTimeout bounds evidence collection and inference.
const WatchdogDefaultTimeout = 2 * time.Minute

const (
	watchdogReportAge    = 30 * time.Minute
	watchdogCloseTimeout = 5 * time.Second
	watchdogNamespace    = "superagent-watchdog"
	watchdogRuntime      = "claude"
)

type WatchdogDelivery struct {
	TicketID     string    `json:"ticketId"`
	IssueID      string    `json:"issueId"`
	GoalRevision int       `json:"goalRevision"`
	ReportID     string    `json:"reportId"`
	EventID      string    `json:"eventId"`
	SentAt       time.Time `json:"sentAt"`
}

type WatchdogResult struct {
	ObservedAt         time.Time `json:"observedAt"`
	Status             string    `json:"status" enum:"finding,no_finding,incomplete"`
	Reason             string    `json:"reason"`
	ReleaseUnconfirmed bool      `json:"releaseUnconfirmed,omitempty"`
	*WatchdogDelivery
	Judgment       string `json:"judgment,omitempty"`
	Recommendation string `json:"recommendation,omitempty"`
}

func (s *Server) runWatchdog(ctx context.Context, timeout time.Duration) WatchdogResult {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	result := WatchdogResult{ObservedAt: time.Now().UTC(), Status: "incomplete"}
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

	assessment, err, unconfirmed := s.judgeWithWatchdogSession(ctx, watchdogAssessmentPrompt+data)
	result.ReleaseUnconfirmed = unconfirmed
	switch {
	case errors.Is(err, errInvalidWatchdogOutput):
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

func (s *Server) judgeWithWatchdogSession(ctx context.Context, prompt string) (_ watchdogAssessment, resultErr error, unconfirmed bool) {
	if s.embeddedMassd == nil {
		return watchdogAssessment{}, errors.New("watchdog requires embedded MASS"), false
	}
	c, err := s.massClient()
	if err != nil {
		return watchdogAssessment{}, err, false
	}
	defer func() { _ = c.Close() }()
	workspace, err := os.MkdirTemp("", "superagent-watchdog-")
	if err != nil {
		return watchdogAssessment{}, err, false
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
			SessionSpec: runtime.SessionSpec{Cwd: workspace, SystemPrompt: watchdogInstructions},
		},
	}, &session)
	if err != nil {
		var op *runtime.OperationError
		if !errors.As(err, &op) || op.Code != "outcome_unknown" {
			return watchdogAssessment{}, err, false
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
		return watchdogAssessment{}, err, false
	}

	observation, cancel := context.WithCancel(ctx)
	defer cancel()
	sub, err := c.SubscribeBusiness(observation, ref)
	if err != nil {
		return watchdogAssessment{}, err, false
	}
	defer func() { _ = sub.Close() }()

	// A fast turn can finish before the input receipt. Drain the bounded
	// subscription while the prompt call is still in progress.
	type answer struct {
		value watchdogAssessment
		err   error
	}
	reply := make(chan answer, 1)
	go func() {
		value, err := receiveWatchdogAssessment(observation, sub, session.Status.SessionID)
		reply <- answer{value, err}
	}()
	var receipt runtime.InputReceipt
	input := runtime.Input{Content: []agent.ContentBlock{{Text: &agent.ContentBlockText{Text: prompt}}}}
	if err := c.SendPrompt(ctx, ref, input, &receipt); err != nil {
		return watchdogAssessment{}, err, false
	}
	if receipt.Acceptance.Sent == nil || !*receipt.Acceptance.Sent ||
		(receipt.Result != agent.InputAppliedBestEffort && receipt.Result != agent.InputAppliedNewWork) {
		return watchdogAssessment{}, errors.New("watchdog prompt was not accepted for new work"), false
	}
	select {
	case outcome := <-reply:
		return outcome.value, outcome.err, false
	case <-ctx.Done():
		return watchdogAssessment{}, ctx.Err(), false
	}
}

func receiveWatchdogAssessment(ctx context.Context, sub *client.Subscription, sessionID string) (watchdogAssessment, error) {
	var running, overflow bool
	var output strings.Builder
	var messageID string
	for {
		event, err := sub.Next(ctx)
		if err != nil {
			return watchdogAssessment{}, err
		}
		if event.SessionID != sessionID || event.Replay != nil {
			continue
		}
		claude, _ := event.Meta["claude"].(map[string]any)
		parent, _ := claude["parentToolUseId"].(string)
		agentID, _ := claude["agentId"].(string)
		if parent != "" || agentID != "" {
			continue
		}
		switch payload := event.Payload().(type) {
		case events.SessionError:
			if payload.Reason == "native_relationship_gap" {
				switch claude["observationReason"] {
				case "forwarding-not-confirmed", "relationship-version-unverified":
					// These startup diagnostics concern subagent attribution.
					// The main Session can still produce a confirmed reply.
					continue
				}
			}
			return watchdogAssessment{}, errors.New("watchdog Session reported an error")
		case events.StateUpdate:
			if payload.State == events.Unknown || payload.Error != nil {
				return watchdogAssessment{}, errors.New("watchdog Session state is unconfirmed")
			}
			switch payload.State {
			case events.RequiresAction:
				return watchdogAssessment{}, errors.New("watchdog Session requires interaction")
			case events.Running:
				running = true
			case events.Idle:
				if running {
					if overflow {
						return watchdogAssessment{}, errInvalidWatchdogOutput
					}
					return parseWatchdogAssessment(output.String())
				}
			}
		case events.AgentMessage:
			if !running {
				continue
			}
			id, _ := claude["responseId"].(string)
			if id == "" || id != messageID {
				output.Reset()
				overflow, messageID = false, id
			}
			for _, block := range payload.Content {
				if block.Text == nil || overflow {
					continue
				}
				if len(block.Text.Text) > watchdogMaxOutputBytes-output.Len() {
					overflow = true
					break
				}
				output.WriteString(block.Text.Text)
			}
		}
	}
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
		check := WatchdogCheck{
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
