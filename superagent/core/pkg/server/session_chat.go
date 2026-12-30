package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	massstore "github.com/zoumo/mass/massd/pkg/store"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

type sessionChatCommand struct {
	Action      string          `json:"action" enum:"prompt,cancel,answer"`
	Text        string          `json:"text,omitempty"`
	InputID     string          `json:"inputId,omitempty"`
	Interaction string          `json:"interaction,omitempty"`
	Answer      json.RawMessage `json:"answer,omitempty"`
}

type sessionChatFrame struct {
	Kind  string               `json:"kind"`
	State events.SessionState  `json:"state,omitempty"`
	Event *events.SessionEvent `json:"event,omitempty"`
}

type sessionChatEventSchema struct {
	events.EventBase
	Type    string         `json:"type" doc:"SDK event type. session.native_event requires native and only carries a reason in payload."`
	Payload map[string]any `json:"payload" doc:"SDK event payload. For session.native_event, reason is consumed, unsupported, or expanded."`
}

type sessionChatNativeSchema struct {
	AgentType string         `json:"agentType" minLength:"1"`
	Raw       map[string]any `json:"raw" doc:"Original native JSON object after Core credential redaction."`
}

// historyPage describes the Core response using persisted business events.
type historyPage struct {
	Events        []historyEventSchema `json:"events" nullable:"false"`
	Next          string               `json:"next,omitempty"`
	SyncedEventID *string              `json:"syncedEventId"`
	ResumeAfter   string               `json:"resumeAfter,omitempty"`
}

type historyEventSchema struct {
	events.EventBase
	Native  struct{}       `json:"-"` // Omit the embedded live-only field from OpenAPI.
	ItemID  string         `json:"itemId" minLength:"1"`
	Type    string         `json:"type" enum:"dialogue.user,agent.message,agent.thinking,agent.tool_call,agent.tool_result,session.history_coverage"`
	Payload map[string]any `json:"payload"`
}

func (s *Server) registerSessionChatOperations(api *httpAPI, bindingParam *huma.Param) {
	path := sessionBindingPath + "/chat"
	schemas := api.huma.OpenAPI().Components.Schemas
	schemas.RegisterTypeAlias(reflect.TypeFor[events.SessionEvent](), reflect.TypeFor[sessionChatEventSchema]())
	schemas.RegisterTypeAlias(reflect.TypeFor[agent.NativeEvent](), reflect.TypeFor[sessionChatNativeSchema]())
	responses := func(success *huma.Response) map[string]*huma.Response {
		return map[string]*huma.Response{
			"200": success,
			"400": api.coreError("Invalid command or cursor"),
			"403": api.coreError("Request is outside the trusted Host or Origin boundary"),
			"404": api.coreError("Current Issue or Ticket binding not found"),
			"409": api.coreError("Session state or identity conflict"),
			"503": api.coreError("Session operation unavailable or outcome unconfirmed"),
		}
	}
	register := func(operation huma.Operation, handler http.HandlerFunc) {
		api.registerRaw(operation, s.observeResourceHTTP(handler).ServeHTTP)
	}
	register(huma.Operation{
		Method: http.MethodGet, Path: path + "/history", OperationID: "getSessionChatHistory",
		Summary: "Read Issue or Ticket chat history", Tags: []string{"Core"},
		Parameters: []*huma.Param{bindingParam, queryString("cursor", "Opaque history cursor"), sessionHistoryOrder("Persistent append order")},
		Responses:  responses(jsonResponse("Session chat history", api.schema(reflect.TypeFor[historyPage]()))),
	}, s.readSessionChatHistory)
	api.registerIndependent(huma.Operation{
		Method: http.MethodGet, Path: path + "/live", OperationID: "streamSessionChat",
		Summary: "Stream Issue or Ticket chat events", Tags: []string{"Core"},
		Parameters: []*huma.Param{bindingParam},
		Responses: responses(&huma.Response{Description: "Connection state, live Session events (including native events when enabled) and heartbeats", Content: map[string]*huma.MediaType{
			"application/x-ndjson": {Schema: &huma.Schema{Type: huma.TypeString, Extensions: map[string]any{
				"x-frame-schema": api.schema(reflect.TypeFor[sessionChatFrame]()),
			}}},
		}}),
	}, s.observeResourceHTTP(http.HandlerFunc(s.streamSessionChat)).ServeHTTP)
	register(huma.Operation{
		Method: http.MethodPost, Path: path, OperationID: "controlSessionChat",
		Summary:     "Send, cancel or answer in an Issue or Ticket chat",
		Description: "A prompt resumes a verified offline Session before sending the input. Commands accept up to 32 MiB.",
		Tags:        []string{"Core"}, Parameters: []*huma.Param{bindingParam},
		RequestBody: &huma.RequestBody{Required: true, Content: jsonContent(api.schema(reflect.TypeFor[sessionChatCommand]()))},
		Responses: responses(jsonResponse("MASS operation receipt", &huma.Schema{AnyOf: []*huma.Schema{
			api.schema(reflect.TypeFor[runtime.InputReceipt]()),
			api.schema(reflect.TypeFor[runtime.CancelReceipt]()),
			api.schema(reflect.TypeFor[runtime.InteractionReceipt]()),
		}})),
	}, s.controlSessionChat)
}

func sessionHistoryOrder(description string) *huma.Param {
	param := queryString("order", description)
	param.Schema.Enum = []any{massstore.HistoryOrderAsc, massstore.HistoryOrderDesc}
	return param
}

// Resolve only the current binding, including when a client calls Core directly.
func (s *Store) sessionChatBinding(ctx context.Context, id string) (sessionpkg.SessionBinding, error) {
	var b sessionpkg.SessionBinding
	tx, err := s.beginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return b, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	return currentChatBinding(ctx, tx, id)
}

func currentChatBinding(ctx context.Context, tx *sql.Tx, id string) (sessionpkg.SessionBinding, error) {
	b, err := readBindingByID(ctx, tx, id)
	if err != nil {
		return b, err
	}
	var current string
	switch b.Role {
	case "issue":
		issue, err := issuepkg.Read(ctx, tx, b.OwnerID)
		if err != nil {
			return b, err
		}
		current = issue.SessionBindingID
	case "ticket":
		ticket, err := readTicket(ctx, tx, b.OwnerID)
		if err != nil {
			return b, err
		}
		current = ticket.CurrentSessionBindingID
	}
	if current == "" || current != b.ID || b.RetiredAt != "" || b.State == "dormant" {
		return b, model.Problem("not_found", "Current Issue or Ticket Session binding not found")
	}
	if (!b.AwaitingArchivedInput() && b.State != "ready") || b.ReplacementStarted || b.SessionID == "" || b.SessionUID == "" {
		return b, model.Problem("conflict", "Session binding is not ready")
	}
	return b, nil
}

type chatSession struct {
	binding sessionpkg.SessionBinding
	ref     resource.SessionRef
	client  *client.Client
	server  *Server
}

func (s *Server) openSessionChat(ctx context.Context, r *http.Request) (chatSession, error) {
	b, err := s.store.sessionChatBinding(ctx, resourcePathValue(r, "bindingId"))
	if err != nil {
		return chatSession{}, err
	}
	c, err := s.massClient()
	if err != nil {
		return chatSession{}, model.Problem("unavailable", "MASS connection unavailable")
	}
	return chatSession{binding: b, ref: bindingSessionRef(b), client: c, server: s}, nil
}

func (chat chatSession) requireCurrent(ctx context.Context) error {
	current, err := chat.server.store.sessionChatBinding(ctx, chat.binding.ID)
	if err != nil {
		return err
	}
	return chat.checkIdentity(current)
}

func (chat chatSession) requirePromptCurrent(ctx context.Context) error {
	current, err := chat.server.store.sessionChatBinding(ctx, chat.binding.ID)
	if err != nil {
		return err
	}
	if current.HandoffPending || current.Stop != nil && (current.Stop.Status == "requested" || current.Stop.Status == "dispatching") ||
		current.Recovery != nil && current.Recovery.Status == "reconciling" {
		return model.Problem("conflict", "Session binding cannot accept input")
	}
	return chat.checkIdentity(current)
}

func (chat chatSession) checkIdentity(current sessionpkg.SessionBinding) error {
	if !sameBinding(current, chat.binding) || current.Generation != chat.binding.Generation || current.StartEventID != chat.binding.StartEventID ||
		current.Namespace != chat.binding.Namespace || current.Name != chat.binding.Name {
		return model.Problem("conflict", "Session binding identity changed")
	}
	return nil
}

func (chat chatSession) state(ctx context.Context) (events.SessionState, error) {
	var session resource.Session
	if err := chat.client.GetSession(ctx, chat.ref, &session); err != nil {
		return "", err
	}
	if !previewSessionMatches(session, chat.binding) {
		return "", model.Problem("conflict", "Core binding and MASS Session identity do not match")
	}
	return session.Status.State, nil
}

func (s *Server) readSessionChatHistory(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	chat, err := s.openSessionChat(ctx, r)
	if err != nil {
		s.fail(w, err)
		return
	}
	defer func() { _ = chat.client.Close() }()
	if _, err := chat.state(ctx); err != nil {
		s.failSessionChat(w, err)
		return
	}
	query := r.URL.Query()
	page, err := readSessionHistoryPage(ctx, chat.client, chat.ref, massstore.HistoryQuery{
		After: query.Get("cursor"), Limit: 100, Order: query.Get("order"),
	})
	if err != nil {
		s.failSessionChat(w, err)
		return
	}
	for _, event := range page.Events {
		if !previewEventMatches(event, chat.binding) {
			s.fail(w, model.Problem("conflict", "Session history identity does not match"))
			return
		}
	}
	if err := chat.requireCurrent(ctx); err != nil {
		s.fail(w, err)
		return
	}
	if page.Events == nil {
		page.Events = []events.SessionEvent{}
	}
	s.write(w, http.StatusOK, page)
}

func readSessionHistoryPage(ctx context.Context, historyClient *client.Client, ref resource.SessionRef, query massstore.HistoryQuery) (massstore.HistoryPage, error) {
	for {
		var page massstore.HistoryPage
		err := historyClient.History(ctx, ref, query, &page)
		if err == nil || query.Order == "" || query.Limit <= 1 {
			return page, err
		}
		failure, ok := errors.AsType[*runtime.OperationError](err)
		if !ok || failure.Code != "resource_exhausted" || failure.Reason != "history_page_capacity" {
			return page, err
		}
		query.Limit /= 2
	}
}

func (s *Server) streamSessionChat(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(s.observerLife, cancel) //nolint:contextcheck // chat streaming is server-scoped
	defer stop()
	setup, finish := context.WithTimeout(ctx, 3*time.Second)
	defer finish()
	chat, err := s.openSessionChat(setup, r)
	if err != nil {
		s.fail(w, err)
		return
	}
	defer func() { _ = chat.client.Close() }()
	if _, err := chat.state(setup); err != nil {
		s.failSessionChat(w, err)
		return
	}
	sub, err := chat.client.SubscribeChat(setup, chat.ref)
	if err != nil {
		s.failSessionChat(w, err)
		return
	}
	state, err := chat.state(setup)
	if err != nil {
		s.failSessionChat(w, err)
		return
	}
	if err := chat.requireCurrent(setup); err != nil {
		s.fail(w, err)
		return
	}
	finish()
	w.Header().Set("Content-Type", "application/x-ndjson")
	controller := http.NewResponseController(w)
	if !s.writeSessionFrame(ctx, w, controller, sessionChatFrame{Kind: "connected", State: state}) {
		return
	}
	if observed, ok := w.(*telemetryResponse); ok {
		observed.finishRequest()
	}
	const heartbeat = 10 * time.Second
	checkAt := time.Now().Add(heartbeat)
	for ctx.Err() == nil {
		wait, cancelWait := context.WithDeadline(ctx, checkAt)
		event, err := sub.Next(wait)
		cancelWait()
		if !time.Now().Before(checkAt) {
			if chat.requireCurrent(ctx) != nil {
				return
			}
			checkAt = time.Now().Add(heartbeat)
		}
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			if !s.writeSessionFrame(ctx, w, controller, sessionChatFrame{Kind: "heartbeat"}) {
				return
			}
			continue
		}
		if err != nil || !previewEventMatches(event, chat.binding) {
			return
		}
		if _, request := event.Payload().(events.InteractionRequested); request && chat.requireCurrent(ctx) != nil {
			return
		}
		if !s.writeSessionFrame(ctx, w, controller, sessionChatFrame{Kind: "event", Event: &event}) {
			return
		}
	}
}

func (s *Server) controlSessionChat(w http.ResponseWriter, r *http.Request) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		s.fail(w, model.Problem("invalid_argument", "Expected a Session chat command as application/json"))
		return
	}
	body, err := readRequestBody(w, r, corehttp.MaxRequestBytes)
	if err != nil {
		s.fail(w, err)
		return
	}
	var command sessionChatCommand
	if decodeStrict(body, &command) != nil {
		s.fail(w, model.Problem("invalid_argument", "Expected a Session chat command as application/json"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	chat, err := s.openSessionChat(ctx, r)
	if err != nil {
		s.fail(w, err)
		return
	}
	state, err := chat.state(ctx)
	if err != nil {
		_ = chat.client.Close()
		s.failSessionChat(w, err)
		return
	}

	// The HTTP deadline bounds the caller's wait. The operation owns its
	// connection until MASS replies or the transport fails.
	type result struct {
		receipt any
		err     error
	}
	done := make(chan result, 1)
	go func() {
		defer func() { _ = chat.client.Close() }()
		receipt, err := chat.apply(ctx, state, command)
		done <- result{receipt, err}
	}()
	select {
	case outcome := <-done:
		if outcome.err != nil {
			s.failSessionChat(w, outcome.err)
			return
		}
		s.write(w, http.StatusOK, outcome.receipt)
	case <-ctx.Done():
		s.failSessionChat(w, model.Problem("outcome_unknown", "Session control result unconfirmed; inspect the event stream before sending again"))
	}
}

// Inputs use the native Session UID. Cancel and Answer must remain available
// during input, so handoff also reserves their independent keys.
type (
	sessionCancelKey string
	sessionAnswerKey string
)

func (chat chatSession) control(ctx context.Context, key any, call func(context.Context) error) error {
	inputs := &chat.server.store.sessionInputs
	if _, busy := inputs.LoadOrStore(key, struct{}{}); busy {
		return model.Problem("conflict", "Session operation in progress")
	}
	defer inputs.Delete(key)
	// A reopen keeps the Session identity but changes the current dispatch.
	if err := chat.requireCurrent(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// MASS continues admitted work after disconnect. Keep the handoff
	// reservation through the RPC, including an unknown result.
	owner, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	stop := context.AfterFunc(chat.server.observerLife, cancel) //nolint:contextcheck // Core shutdown ends the RPC wait.
	defer stop()
	return call(owner)
}

func (chat chatSession) apply(ctx context.Context, state events.SessionState, command sessionChatCommand) (any, error) {
	switch command.Action {
	case "prompt":
		if strings.TrimSpace(command.Text) != "" && command.Interaction == "" && len(command.Answer) == 0 &&
			(command.InputID == "" || runtime.ValidInputID(command.InputID)) {
			return chat.prompt(ctx, state, (runtime.Input{InputID: command.InputID, Content: []events.ContentBlock{events.Text(command.Text)}}).WithID())
		}
	case "cancel":
		if command.Text != "" || command.InputID != "" || command.Interaction != "" || len(command.Answer) != 0 {
			break
		}
		if state != events.Running {
			return nil, model.Problem("conflict", "Session is not running")
		}
		var receipt runtime.CancelReceipt
		err := chat.control(ctx, sessionCancelKey(chat.binding.SessionUID), func(ctx context.Context) error {
			return chat.client.Cancel(ctx, chat.ref, &receipt)
		})
		return receipt, err
	case "answer":
		if command.Text == "" && command.InputID == "" && command.Interaction != "" && len(command.Answer) != 0 {
			decoder := json.NewDecoder(bytes.NewReader(command.Answer))
			decoder.UseNumber()
			var answer any
			if err := decoder.Decode(&answer); err != nil {
				break
			}
			var receipt runtime.InteractionReceipt
			err := chat.control(ctx, sessionAnswerKey(chat.binding.SessionUID), func(ctx context.Context) error {
				return chat.client.Answer(ctx, chat.ref, command.Interaction, answer, &receipt)
			})
			return receipt, err
		}
	}
	return nil, model.Problem("invalid_argument", "Invalid Session chat command")
}

func (chat chatSession) awaitClose(ctx context.Context, state events.SessionState) (events.SessionState, error) {
	for range 20 {
		if state != "closing" {
			return state, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
		var err error
		state, err = chat.state(ctx)
		if err != nil {
			return "", err
		}
	}
	if state == "closing" {
		return "", model.Problem("conflict", "Session is closing; send again once it is offline")
	}
	return state, nil
}

func (chat chatSession) prompt(ctx context.Context, state events.SessionState, input runtime.Input) (runtime.InputReceipt, error) {
	var receipt runtime.InputReceipt
	state, err := chat.awaitClose(ctx, state)
	if err != nil {
		return receipt, err
	}
	err = chat.control(ctx, chat.binding.SessionUID, func(owner context.Context) error {
		if err := chat.requirePromptCurrent(owner); err != nil {
			return err
		}
		if chat.binding.Role == "issue" {
			if err := scheduleFollowupArchive(owner, chat.server.store.database(), chat.binding.ID, model.NewID("chat")); err != nil {
				return err
			}
		}
		if state != "offline" && chat.binding.State != "pending" {
			err := chat.client.SendPrompt(owner, chat.ref, input, &receipt)
			if !promptRequiresResume(receipt, err) {
				return err
			}
		}
		var err error
		receipt, err = chat.resume(owner, input)
		return err
	})
	return receipt, err
}

type chatResumeInput struct {
	input     runtime.Input
	attempted bool
	receipt   runtime.InputReceipt
	err       error
}

func (chat chatSession) resume(ctx context.Context, input runtime.Input) (runtime.InputReceipt, error) {
	var receipt runtime.InputReceipt
	s := chat.server
	b, token, err := s.store.bindingCredentials(ctx, chat.binding.ID)
	if err != nil {
		return receipt, err
	}
	if err := chat.checkIdentity(b); err != nil {
		return receipt, err
	}
	if !s.runtimeOperations.TryRLock() {
		return receipt, model.Problem("conflict", "Runtime operation in progress")
	}
	defer s.runtimeOperations.RUnlock()
	if b.AwaitingArchivedInput() {
		initial := chatResumeInput{input: input}
		s.prepare(ctx, ctx, b, token, &initial)
		if initial.attempted {
			return initial.receipt, initial.err
		}
		current, err := s.store.sessionChatBinding(ctx, b.ID)
		if err != nil {
			return receipt, err
		}
		if current.State != "ready" {
			return receipt, model.Problem("conflict", "Session is not ready")
		}
		if err := chat.requirePromptCurrent(ctx); err != nil {
			return receipt, err
		}
		err = chat.client.SendPrompt(ctx, chat.ref, input, &receipt)
		return receipt, err
	}
	if b.State != "ready" {
		return receipt, model.Problem("conflict", "Session is not ready")
	}
	var session resource.Session
	if err := chat.client.GetSession(ctx, chat.ref, &session); err != nil {
		return receipt, err
	}
	if !sessionpkg.BindingMatches(b, session) || !s.config.matchesSessionTools(b, session.Spec) {
		return receipt, model.Problem("conflict", "Session configuration changed")
	}
	if session.Status.State == "closing" || session.Status.State == "opening" {
		return receipt, model.Problem("conflict", "Session is changing state")
	}
	if err := chat.requirePromptCurrent(ctx); err != nil {
		return receipt, err
	}
	resumed, err := resumeInput(ctx, chat.client, b, input)
	if err != nil {
		return receipt, err
	}
	return resumeInputOutcome(resumed)
}

func (s *Server) failSessionChat(w http.ResponseWriter, err error) {
	if operation, ok := errors.AsType[*runtime.OperationError](err); ok {
		err = model.Problem(operation.Code, operation.Message)
	}
	if errorCode(err) == "outcome_unknown" {
		if failure, ok := errors.AsType[*model.Error](err); ok {
			s.write(w, http.StatusServiceUnavailable, coreHTTPError{Error: failure})
			return
		}
	}
	s.fail(w, err)
}
