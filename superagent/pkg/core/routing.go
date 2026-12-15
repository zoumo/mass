package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
)

type Issue struct {
	ID                  string           `json:"id"`
	Title               string           `json:"title"`
	Description         string           `json:"description,omitempty"`
	Goal                string           `json:"goal"`
	PullRequests        []PullRequest    `json:"pullRequests,omitempty"`
	Workspace           string           `json:"workspace"`
	Status              string           `json:"status"`
	Revision            int              `json:"revision"`
	SessionBindingID    string           `json:"sessionBindingId"`
	CreatedAt           string           `json:"createdAt"`
	UpdatedAt           string           `json:"updatedAt"`
	Completion          *Completion      `json:"completion,omitempty"`
	LifecycleGeneration int              `json:"lifecycleGeneration,omitempty"`
	Cancellation        *LifecycleChange `json:"cancellation,omitempty"`
	Reopening           *LifecycleChange `json:"reopening,omitempty"`
	Stop                *StopRequest     `json:"stop,omitempty"`
}
type SessionBinding struct {
	ID         string `json:"id"`
	Role       string `json:"role"`
	OwnerID    string `json:"ownerId"`
	Generation int    `json:"generation"`
	Workspace  string `json:"workspace"`
	Namespace  string `json:"namespace"`
	Name       string `json:"name"`
	ExecutionProfile
	RuntimeType              string             `json:"runtimeType,omitempty"`
	RuntimeUID               string             `json:"runtimeUid,omitempty"`
	RuntimeVersion           string             `json:"runtimeResourceVersion,omitempty"`
	PreviousOwnerUnknown     bool               `json:"previousOwnerUnknown,omitempty"`
	State                    string             `json:"state"`
	CreatedAt                string             `json:"createdAt"`
	SessionID                string             `json:"sessionId,omitempty"`
	SessionUID               string             `json:"sessionUid,omitempty"`
	LastError                string             `json:"lastError,omitempty"`
	NextAttemptAt            string             `json:"nextAttemptAt,omitempty"`
	IssueID                  string             `json:"issueId,omitempty"`
	TicketID                 string             `json:"ticketId,omitempty"`
	PreparationStarted       bool               `json:"preparationStarted"`
	CapabilityFileID         string             `json:"capabilityFileId,omitempty"`
	PreviousSessionBindingID string             `json:"previousSessionBindingId,omitempty"`
	Close                    *BindingClose      `json:"close,omitempty"`
	IssueOwnerRebuild        *issueOwnerRebuild `json:"issueOwnerRebuild,omitempty" hidden:"true"`
	ReuseError               string             `json:"reuseError,omitempty"`
	Stop                     *StopRequest       `json:"stop,omitempty"`
	Recovery                 *Recovery          `json:"recovery,omitempty"`
	StartEventID             string             `json:"startEventId,omitempty"`
	StartGoalRevision        int                `json:"startGoalRevision,omitempty"`
	RetiredGoalRevision      int                `json:"retiredGoalRevision,omitempty"`
	RetiredAt                string             `json:"retiredAt,omitempty"`
	WorkObservation          *WorkObservation   `json:"workObservation,omitempty"`
	ReminderEventID          string             `json:"reminderEventId,omitempty"`
}

func (b SessionBinding) eventRecipientID() string {
	if b.Role == "router" {
		return "router"
	}
	return b.OwnerID
}

type NewIssue struct {
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	Goal        string `json:"goal,omitempty"`
	Workspace   string `json:"workspace"`
}
type RouteTarget struct {
	IssueID    string            `json:"issueId,omitempty"`
	Create     *NewIssue         `json:"create,omitempty"`
	MessageIDs []string          `json:"messageIds"`
	EventIDs   map[string]string `json:"eventIds,omitempty"`
}
type RouteRequest struct {
	OperationID string         `json:"operationId"`
	MessageIDs  []string       `json:"messageIds"`
	Rounds      map[string]int `json:"rounds"`
	Kind        string         `json:"kind"`
	Targets     []RouteTarget  `json:"targets,omitempty"`
	Reason      string         `json:"reason"`
}
type RouteDecision struct {
	ID string `json:"id"`
	RouteRequest
	CreatedAt string `json:"createdAt"`
}
type DeclineMessageRequest struct {
	EventID string `json:"event_id"`
	Reason  string `json:"reason"`
}
type Relation struct {
	ID         string `json:"id"`
	MessageID  string `json:"messageId"`
	IssueID    string `json:"issueId"`
	Action     string `json:"action"`
	Round      int    `json:"round"`
	Reason     string `json:"reason"`
	DecisionID string `json:"decisionId,omitempty"`
	CreatedAt  string `json:"createdAt"`
	Status     string `json:"status,omitempty"`
	EventID    string `json:"eventId,omitempty"`
	Returned   bool   `json:"returned,omitempty"`
}

type Subscription struct {
	ID            string `json:"id"`
	IssueID       string `json:"issueId"`
	ThreadID      string `json:"threadId"`
	MessageID     string `json:"messageId,omitempty"`
	PullRequestID string `json:"pullRequestId,omitempty"`
	CreatedAt     string `json:"createdAt"`
}

func putJSON(ctx context.Context, tx *sql.Tx, query string, value any, args ...any) error {
	b, err := json.Marshal(value)
	if err != nil {
		return storageError()
	}
	args = append(args, b)
	if _, err = tx.ExecContext(ctx, query, args...); err != nil {
		return storageError()
	}
	return nil
}

func readJSON(ctx context.Context, tx *sql.Tx, query string, dest any, args ...any) error {
	var b []byte
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&b); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return problem("not_found", "resource not found")
		}
		return storageError()
	}
	if json.Unmarshal(b, dest) != nil {
		return storageError()
	}
	return nil
}

func validateRoute(r RouteRequest) error {
	if strings.TrimSpace(r.OperationID) == "" || len(r.MessageIDs) == 0 || len(r.Rounds) != len(r.MessageIDs) || strings.TrimSpace(r.Reason) == "" {
		return problem("invalid_argument", "operationId, explicit messageIds, rounds and reason are required")
	}
	if r.Kind != "route" && r.Kind != "ignore" {
		return problem("invalid_argument", "kind must be route or ignore; clarification is delivered separately by Outbox")
	}
	ids := map[string]bool{}
	for _, id := range r.MessageIDs {
		if id == "" || ids[id] || r.Rounds[id] < 1 {
			return problem("invalid_argument", "messageIds must be unique and each needs a positive round")
		}
		ids[id] = true
	}
	if r.Kind == "ignore" {
		if len(r.Targets) > 0 {
			return problem("invalid_argument", "ignore cannot have targets")
		}
		return nil
	}
	covered := map[string]bool{}
	targets := map[string]bool{}
	for _, target := range r.Targets {
		if len(target.EventIDs) != 0 || (target.Create == nil) == (target.IssueID == "") || len(target.MessageIDs) == 0 {
			return problem("invalid_argument", "each target needs one issueId or create and explicit messageIds")
		}
		if target.Create != nil {
			if strings.TrimSpace(target.Create.Title) == "" || !filepath.IsAbs(target.Create.Workspace) {
				return problem("invalid_argument", "new Issue needs title and an absolute workspace selected by Router")
			}
		} else {
			if targets[target.IssueID] {
				return problem("invalid_argument", "combine duplicate target Issue entries")
			}
			targets[target.IssueID] = true
		}
		seen := map[string]bool{}
		for _, id := range target.MessageIDs {
			if !ids[id] || seen[id] {
				return problem("invalid_argument", "target messageIds must be a unique subset of decision messageIds")
			}
			seen[id] = true
			covered[id] = true
		}
	}
	if len(covered) != len(ids) {
		return problem("invalid_argument", "route must cover every decision Message")
	}
	return nil
}
