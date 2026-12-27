package watchdog

import (
	"context"
	"errors"
	"strings"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

func Assess(ctx context.Context, mass *client.Client, sessionID, prompt string) (sessionpkg.WatchdogAssessment, error) {
	observation, cancel := context.WithCancel(ctx)
	defer cancel()
	ref := resource.SessionRef{SessionID: sessionID}
	subscription, err := mass.SubscribeBusiness(observation, ref)
	if err != nil {
		return sessionpkg.WatchdogAssessment{}, err
	}
	defer subscription.Close()

	type answer struct {
		value sessionpkg.WatchdogAssessment
		err   error
	}
	reply := make(chan answer, 1)
	go func() {
		value, err := receiveWatchdogAssessment(observation, subscription, sessionID)
		reply <- answer{value, err}
	}()
	var receipt runtime.InputReceipt
	input := runtime.Input{Content: []agent.ContentBlock{{Text: &agent.ContentBlockText{Text: prompt}}}}
	if err := mass.SendPrompt(ctx, ref, input, &receipt); err != nil {
		return sessionpkg.WatchdogAssessment{}, err
	}
	if receipt.Acceptance.Sent == nil || !*receipt.Acceptance.Sent ||
		receipt.Result != agent.InputApplied {
		return sessionpkg.WatchdogAssessment{}, errors.New("watchdog prompt was not accepted for new work")
	}
	select {
	case outcome := <-reply:
		return outcome.value, outcome.err
	case <-ctx.Done():
		return sessionpkg.WatchdogAssessment{}, ctx.Err()
	}
}

func receiveWatchdogAssessment(ctx context.Context, sub *client.Subscription, sessionID string) (sessionpkg.WatchdogAssessment, error) {
	var running, overflow bool
	var output strings.Builder
	var messageID string
	for {
		event, err := sub.Next(ctx)
		if err != nil {
			return sessionpkg.WatchdogAssessment{}, err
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
			return sessionpkg.WatchdogAssessment{}, errors.New("watchdog Session reported an error")
		case events.StateUpdate:
			if payload.State == events.Unknown || payload.Error != nil {
				return sessionpkg.WatchdogAssessment{}, errors.New("watchdog Session state is unconfirmed")
			}
			switch payload.State {
			case events.RequiresAction:
				return sessionpkg.WatchdogAssessment{}, errors.New("watchdog Session requires interaction")
			case events.Running:
				running = true
			case events.Idle:
				if running {
					if overflow {
						return sessionpkg.WatchdogAssessment{}, sessionpkg.ErrInvalidWatchdogOutput
					}
					return sessionpkg.ParseWatchdogAssessment(output.String())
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
				if len(block.Text.Text) > sessionpkg.WatchdogMaxOutputBytes-output.Len() {
					overflow = true
					break
				}
				output.WriteString(block.Text.Text)
			}
		}
	}
}
