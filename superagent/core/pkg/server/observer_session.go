package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	massstore "github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

type sessionPreviewEvent struct {
	Meta       map[string]map[string]string `json:"_meta,omitempty"`
	Agent      *events.AgentOrigin          `json:"agent,omitempty"`
	SessionRef observedSessionRef           `json:"sessionRef"`
	ID         string                       `json:"id"`
	Type       string                       `json:"type"`
	At         time.Time                    `json:"at"`
	Text       string                       `json:"text,omitempty"`
	Truncated  bool                         `json:"truncated,omitempty"`
	Replayed   bool                         `json:"replayed,omitempty"`
	ItemID     string                       `json:"itemId,omitempty"`
	MessageID  string                       `json:"messageId,omitempty"`
	ToolCallID string                       `json:"toolCallId,omitempty"`
}

type sessionPreviewFrame struct {
	Kind  string               `json:"kind"`
	Event *sessionPreviewEvent `json:"event,omitempty"`
}

type sessionPreviewHistory struct {
	Events        []sessionPreviewEvent `json:"events"`
	NextCursor    string                `json:"nextCursor"`
	SyncedEventID *string               `json:"syncedEventId" nullable:"true"`
	ObservedAt    string                `json:"observedAt"`
	ResumeAfter   string                `json:"resumeAfter,omitempty"`
}

func workspaceHistoryIdentityError(message string) *model.Error {
	return &model.Error{Code: "unavailable", Message: message}
}

// Only Core-owned bindings can be inspected. The browser never chooses a
// massd target or sees its connection configuration.
func (s *Server) previewSessionBinding(w http.ResponseWriter, r *http.Request, id, view string) {
	raw, err := s.store.Get(r.Context(), "session-bindings", id)
	if err != nil {
		s.fail(w, err)
		return
	}
	query := r.URL.Query()
	workspace := view == "usage" || query.Get("view") == "workspace"
	var binding sessionpkg.SessionBinding
	if json.Unmarshal(raw, &binding) != nil || binding.SessionID == "" || binding.SessionUID == "" {
		const message = "Session identity has not been recorded"
		if workspace {
			s.fail(w, workspaceHistoryIdentityError(message))
		} else {
			s.fail(w, model.Problem("unavailable", message))
		}
		return
	}
	if workspace {
		if query.Get("sessionId") != binding.SessionID || query.Get("bindingGeneration") != strconv.Itoa(binding.Generation) ||
			query.Get("namespace") != binding.Namespace || query.Get("name") != binding.Name {
			s.fail(w, workspaceHistoryIdentityError("Session identity does not match the requested binding"))
			return
		}
		if err := s.store.requireWorkspaceHistoryIdentity(r.Context(), binding, view == "live"); err != nil {
			s.fail(w, err)
			return
		}
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(s.observerLife, cancel) //nolint:contextcheck // live observation is server-scoped
	defer stop()
	c, err := s.massClient()
	if err != nil {
		s.fail(w, model.Problem("unavailable", "massd observation unavailable"))
		return
	}
	defer func() { _ = c.Close() }()
	setup, finish := context.WithTimeout(ctx, 3*time.Second)
	defer finish()
	ref := bindingSessionRef(binding)
	session, err := readPreviewSession(setup, c, binding, ref, workspace)
	if err != nil {
		s.fail(w, err)
		return
	}
	if view == "usage" {
		if err := s.store.requireWorkspaceHistoryIdentity(setup, binding, false); err != nil {
			s.fail(w, err)
			return
		}
		s.write(w, http.StatusOK, projectSessionUsage(session, binding.Generation))
		return
	}
	if view == "live" {
		sub, subErr := c.SubscribeBusiness(setup, ref)
		if subErr != nil {
			s.fail(w, model.Problem("unavailable", "massd live observation unavailable"))
			return
		}
		if _, identityErr := readPreviewSession(setup, c, binding, ref, workspace); identityErr != nil {
			if !workspace {
				identityErr = model.Problem("unavailable", "massd live observation unavailable")
			}
			s.fail(w, identityErr)
			return
		}
		if workspace {
			if err := s.store.requireWorkspaceHistoryIdentity(setup, binding, true); err != nil {
				s.fail(w, err)
				return
			}
		}
		finish()
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.WriteHeader(http.StatusOK)
			return
		}
		s.streamSessionPreview(ctx, w, sub, binding, workspace)
		return
	}
	history := massstore.HistoryQuery{After: query.Get("cursor"), Limit: 50}
	if workspace {
		history.Order = query.Get("order")
	}
	page, err := readSessionHistoryPage(setup, c, ref, history)
	if err != nil {
		switch errorCode(err) {
		case "invalid_argument", "not_found":
			s.fail(w, model.Problem("invalid_argument", "massd did not recognize the history cursor"))
		default:
			s.fail(w, model.Problem("unavailable", "massd history unavailable"))
		}
		return
	}
	rows := make([]sessionPreviewEvent, 0, len(page.Events))
	for _, event := range page.Events {
		if !previewEventMatches(event, binding) {
			const message = "massd history identity unconfirmed"
			if workspace {
				s.fail(w, workspaceHistoryIdentityError(message))
			} else {
				s.fail(w, model.Problem("unavailable", message))
			}
			return
		}
		rows = append(rows, projectPreviewEvent(event))
	}
	if workspace {
		if _, err := readPreviewSession(setup, c, binding, ref, true); err != nil {
			s.fail(w, err)
			return
		}
		if err := s.store.requireWorkspaceHistoryIdentity(setup, binding, false); err != nil {
			s.fail(w, err)
			return
		}
	}
	s.write(w, http.StatusOK, sessionPreviewHistory{
		Events: rows, NextCursor: page.Next, SyncedEventID: page.SyncedEventID, ObservedAt: model.Now(), ResumeAfter: page.ResumeAfter,
	})
}

type sessionBindingUsage struct {
	SessionID    string                `json:"sessionId"`
	Namespace    string                `json:"namespace"`
	Name         string                `json:"name"`
	Generation   int                   `json:"bindingGeneration"`
	ContextUsage **sessionContextUsage `json:"contextUsage,omitempty"`
	TokenUsage   *resource.TokenUsage  `json:"tokenUsage,omitempty"`
}

type sessionContextUsage struct {
	UsedTokens   int64  `json:"usedTokens"`
	WindowTokens *int64 `json:"windowTokens,omitempty"`
}

func projectSessionUsage(session resource.Session, generation int) sessionBindingUsage {
	usage := sessionBindingUsage{
		SessionID: session.Status.NativeID, Namespace: session.Metadata.Namespace, Name: session.Metadata.Name, Generation: generation,
		TokenUsage: session.Status.TokenUsage,
	}
	if snapshot := session.Status.ContextUsage; snapshot != nil {
		switch snapshot.State {
		case resource.ContextUsageUnknown:
			usage.ContextUsage = new(*sessionContextUsage)
		case resource.ContextUsageAvailable:
			if snapshot.UsedTokens != nil {
				usage.ContextUsage = new(&sessionContextUsage{UsedTokens: *snapshot.UsedTokens, WindowTokens: snapshot.WindowTokens})
			}
		}
	}
	return usage
}

func readPreviewSession(ctx context.Context, c *coreMASS, b sessionpkg.SessionBinding, ref resource.SessionRef, workspace bool) (resource.Session, error) {
	var session resource.Session
	if err := c.GetSession(ctx, ref, &session); err == nil {
		if previewSessionMatches(session, b) {
			return session, nil
		}
		if workspace {
			return resource.Session{}, workspaceHistoryIdentityError("MASS Session identity does not match the binding")
		}
	} else if workspace && errorCode(err) == "not_found" {
		return resource.Session{}, workspaceHistoryIdentityError("MASS Session for this binding no longer exists")
	}
	return resource.Session{}, model.Problem("unavailable", "massd Session unavailable or identity unconfirmed")
}

func previewSessionMatches(session resource.Session, b sessionpkg.SessionBinding) bool {
	return sessionpkg.MatchesSessionIdentity(session, b.SessionID, b.SessionUID) && session.Spec.RuntimeRef == b.RuntimeRef &&
		session.Metadata.Namespace == b.Namespace && session.Metadata.Name == b.Name
}

func previewEventMatches(e events.SessionEvent, b sessionpkg.SessionBinding) bool {
	return eventSessionRef(e) == (observedSessionRef{Namespace: b.Namespace, Name: b.Name})
}

func (s *Server) streamSessionPreview(ctx context.Context, w http.ResponseWriter, sub *client.Subscription, b sessionpkg.SessionBinding, workspace bool) {
	w.Header().Set("Content-Type", "application/x-ndjson")
	controller := http.NewResponseController(w)
	send := func(frame sessionPreviewFrame) bool {
		return s.writeSessionFrame(ctx, w, controller, frame)
	}
	if !send(sessionPreviewFrame{Kind: "connected"}) {
		return
	}
	if observed, ok := w.(*telemetryResponse); ok {
		observed.finishRequest()
	}
	closePreview := s.store.telemetry.preview(ctx)
	outcome := "closed"
	defer func() {
		if ctx.Err() != nil {
			outcome = "canceled"
		}
		closePreview(outcome)
	}()
	const heartbeatInterval = 10 * time.Second
	nextHeartbeat := time.Now().Add(heartbeatInterval)
	for ctx.Err() == nil {
		wait, cancel := context.WithDeadline(ctx, nextHeartbeat)
		event, err := sub.Next(wait)
		cancel()
		if workspace && ctx.Err() == nil {
			check, finish := context.WithTimeout(ctx, 3*time.Second)
			identityErr := s.store.requireWorkspaceHistoryIdentity(check, b, true)
			finish()
			if identityErr != nil {
				outcome = "interrupted"
				return
			}
		}
		var frame sessionPreviewFrame
		switch {
		case ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded):
			frame.Kind = "heartbeat"
		case err != nil || !previewEventMatches(event, b):
			if !errors.Is(err, io.EOF) {
				outcome = "interrupted"
			}
			return
		default:
			frame = previewFrame(event)
		}
		if !send(frame) {
			outcome = "write_failed"
			return
		}
		nextHeartbeat = time.Now().Add(heartbeatInterval)
	}
}

func (s *Server) writeSessionFrame(ctx context.Context, w http.ResponseWriter, controller *http.ResponseController, frame any) bool {
	body, err := s.responseJSON(ctx, frame)
	if err != nil || controller.SetWriteDeadline(time.Now().Add(5*time.Second)) != nil {
		return false
	}
	if _, err := io.WriteString(w, body+"\n"); err != nil {
		return false
	}
	return controller.Flush() == nil && controller.SetWriteDeadline(time.Time{}) == nil
}

func previewFrame(event events.SessionEvent) sessionPreviewFrame {
	if event.Persistent() {
		record := previewIdentity(event)
		return sessionPreviewFrame{Kind: "history_changed", Event: &record}
	}
	record := projectPreviewEvent(event)
	return sessionPreviewFrame{Kind: "preview", Event: &record}
}

func previewIdentity(e events.SessionEvent) sessionPreviewEvent {
	record := sessionPreviewEvent{
		ID: e.EventID, Type: e.Type(), At: e.Time, Replayed: e.Replay != nil, ItemID: e.ItemID,
		SessionRef: eventSessionRef(e), Agent: e.Agent,
	}
	for provider, keys := range map[string][]string{"codex": {"sourceThreadId", "parentThreadId"}, "claude": {"agentId", "parentToolUseId"}} {
		meta, _ := e.Meta[provider].(map[string]any)
		for _, key := range keys {
			if value, ok := meta[key].(string); ok && value != "" && utf8.ValidString(value) && !strings.ContainsFunc(value, unicode.IsControl) {
				if record.Meta == nil {
					record.Meta = make(map[string]map[string]string)
				}
				if record.Meta[provider] == nil {
					record.Meta[provider] = make(map[string]string)
				}
				record.Meta[provider][key] = value
			}
		}
	}
	switch payload := e.Payload().(type) {
	case agent.DialogueUser:
		record.MessageID = e.ItemID
	case events.UserMessage:
		record.MessageID = payload.MessageID
	case events.AgentMessage:
		record.MessageID = payload.MessageID
	case events.AgentThinking:
		record.MessageID = payload.MessageID
	case events.ToolCall:
		record.ToolCallID = payload.ToolCallID
	case events.ToolResult:
		record.ToolCallID = payload.ToolCallID
	}
	return record
}

func projectPreviewEvent(e events.SessionEvent) sessionPreviewEvent {
	record := previewIdentity(e)
	// Select readable fields. Runtime metadata, raw tool values, errors and
	// configuration payloads may contain material unrelated to observation.
	switch payload := e.Payload().(type) {
	case agent.DialogueUser:
		record.Text = previewText(events.MessagePayload{Content: payload.Content})
		if payload.Kind == agent.DialogueUserKindUnverified || payload.Conflict || payload.Ambiguous {
			record.Text = "归属待核 · " + record.Text
		}
	case events.HistoryCoverage:
		if payload.Status == agent.HistoryCoverageGap {
			record.Text = "原生历史有缺口 · " + payload.Reason
		}
	case events.UserMessage:
		record.Text = previewText(events.MessagePayload(payload))
	case events.AgentMessage:
		record.Text = previewText(events.MessagePayload(payload))
	case events.AgentThinking:
		record.Text = previewText(events.MessagePayload(payload))
	case events.MessageChunk:
		record.MessageID = payload.MessageID
		record.Text = previewText(events.MessagePayload(payload))
	case events.ThinkingChunk:
		record.MessageID = payload.MessageID
		record.Text = previewText(events.MessagePayload(payload))
	case events.ToolCall:
		record.Text = payload.ToolName
	case events.ToolChunk:
		record.ToolCallID = payload.ToolCallID
	case events.StateUpdate:
		if payload.State != events.Unknown {
			record.Text = string(payload.State)
		}
	}
	const limit = 16 * 1024
	if len(record.Text) > limit {
		end := limit
		for !utf8.RuneStart(record.Text[end]) {
			end--
		}
		record.Text, record.Truncated = record.Text[:end], true
	}
	return record
}

func previewText(payload events.MessagePayload) string {
	text := make([]string, 0, len(payload.Content))
	for _, block := range payload.Content {
		if block.Text != nil {
			text = append(text, block.Text.Text)
		}
	}
	return strings.Join(text, "\n")
}
