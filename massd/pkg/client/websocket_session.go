package client

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"unicode/utf8"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

type sessionCreateParams struct {
	Input sessionCreateInput `json:"input"`
}
type sessionCreateSpec struct {
	runtime.SessionSpec
	RuntimeRef string `json:"runtimeRef"`
}

type sessionCreateInput struct {
	Metadata     objectCreateMetadata `json:"metadata"`
	Spec         sessionCreateSpec    `json:"spec"`
	InitialInput *runtime.Input       `json:"initialInput,omitempty"`
}
type objectCreateMetadata struct {
	Namespace   string            `json:"namespace,omitempty"`
	Name        string            `json:"name"`
	Annotations map[string]string `json:"annotations,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
}

func createMetadata(value resource.Metadata) objectCreateMetadata {
	return objectCreateMetadata{Namespace: value.Namespace, Name: value.Name, Annotations: value.Annotations, Labels: value.Labels}
}

type sessionRefParams struct {
	Session resource.SessionRef `json:"session"`
}
type sessionCloseParams struct {
	Session      resource.SessionRef                `json:"session"`
	Precondition *resource.SessionClosePrecondition `json:"precondition,omitempty"`
}
type sessionPromptParams struct {
	Session resource.SessionRef `json:"session"`
	Input   runtime.Input       `json:"input"`
}
type sessionAnswerParams struct {
	Session     resource.SessionRef `json:"session"`
	Interaction string              `json:"interaction"`
	Answer      json.RawMessage     `json:"answer"`
}
type sessionListParams struct {
	Query *sessionQuery `json:"query,omitempty"`
}
type sessionQuery struct {
	Namespace  string                        `json:"namespace,omitempty"`
	RuntimeRef string                        `json:"runtimeRef,omitempty"`
	State      string                        `json:"state,omitempty"`
	Archive    resource.SessionArchiveFilter `json:"archive,omitempty"`
	Page       *sessionPage                  `json:"page,omitempty"`
}
type sessionPage struct {
	After string `json:"after,omitempty"`
	Limit int    `json:"limit,omitempty"`
}
type sessionResumeParams struct {
	Session resource.SessionRef     `json:"session"`
	Input   *resource.SessionResume `json:"input,omitempty"`
}
type sessionLoadParams struct {
	Input sessionLoadInput `json:"input"`
}
type sessionLoadInput struct {
	Metadata   objectCreateMetadata          `json:"metadata"`
	RuntimeRef string                        `json:"runtimeRef"`
	Cwd        string                        `json:"cwd"`
	SessionID  string                        `json:"sessionId"`
	Config     *runtime.InitialSessionConfig `json:"config,omitempty"`
	Tools      *runtime.ToolOptions          `json:"tools,omitempty"`
	MCPServers *[]runtime.MCPServer          `json:"mcpServers,omitempty"`
}
type sessionSetConfigParams struct {
	Session resource.SessionRef  `json:"session"`
	Change  runtime.ConfigChange `json:"change"`
}
type sessionCancelLoadParams struct {
	Session resource.SessionRef `json:"session"`
	LoadID  string              `json:"loadId"`
}
type sessionHistoryParams struct {
	Session resource.SessionRef `json:"session"`
	Query   *store.HistoryQuery `json:"query,omitempty"`
}

// CreateSession creates a Session without sending an initial input.
func (c *Client) CreateSession(ctx context.Context, v resource.Session, out any) error {
	return c.CreateSessionWithInput(ctx, resource.SessionCreateInput{Metadata: v.Metadata, Spec: v.Spec}, out)
}

// CreateSessionWithInput sends a prepared input and preserves its receipt.
func (c *Client) CreateSessionWithInput(ctx context.Context, v resource.SessionCreateInput, out any) error {
	if v.Spec.Archived {
		return invalid()
	}
	if err := v.Spec.Config.Validate(); err != nil {
		return invalid()
	}
	if title, present := v.Metadata.Annotations[resource.SessionTitleAnnotation]; present && resource.ValidateSessionTitle(title) != nil {
		return invalid()
	}
	if resource.ValidateLabels(v.Metadata.Labels) != nil {
		return invalid()
	}
	var initial *runtime.Input
	if v.InitialInput != nil {
		copied, err := runtime.CopyInput(*v.InitialInput)
		if err != nil {
			return err
		}
		if copied.InputID == "" {
			return invalid()
		}
		initial = &copied
	}
	return c.callWork(ctx, "session/create", sessionCreateParams{Input: sessionCreateInput{
		Metadata:     createMetadata(v.Metadata),
		Spec:         sessionCreateSpec{SessionSpec: v.Spec.SessionSpec, RuntimeRef: v.Spec.RuntimeRef},
		InitialInput: initial,
	}}, out)
}

// GetSession resolves one explicit SessionRef without fallback or escaping.
func (c *Client) GetSession(ctx context.Context, ref resource.SessionRef, out any) error {
	if err := validateSessionRef(ref); err != nil {
		return err
	}
	return c.call(ctx, "session/get", sessionRefParams{Session: ref}, out)
}

// ListSessions uses the nested page object and returns the same page shape as Service.
func (c *Client) ListSessions(ctx context.Context, q resource.SessionQuery, out any) error {
	if q.Limit < 0 || q.SessionID != "" || resource.ValidateSessionArchiveFilter(q.Archive) != nil {
		return invalid()
	}
	params := sessionListParams{}
	query := sessionQuery{Namespace: q.Namespace, RuntimeRef: q.RuntimeRef, State: string(q.State), Archive: q.Archive}
	if q.After != "" || q.Limit != 0 {
		query.Page = &sessionPage{After: q.After, Limit: q.Limit}
	}
	if query != (sessionQuery{}) {
		params.Query = &query
	}
	return c.call(ctx, "session/list", params, out)
}

// ArchiveSession closes an inactive Session and hides it from the default list.
func (c *Client) ArchiveSession(ctx context.Context, ref resource.SessionRef, out any) error {
	return c.ArchiveSessionWithForce(ctx, ref, false, out)
}

// ArchiveSessionWithForce allows interrupting active work before close.
func (c *Client) ArchiveSessionWithForce(ctx context.Context, ref resource.SessionRef, force bool, out any) error {
	if err := validateSessionRef(ref); err != nil {
		return err
	}
	params := struct {
		Session resource.SessionRef `json:"session"`
		Force   bool                `json:"force,omitempty"`
	}{Session: ref, Force: force}
	return c.callWork(ctx, "session/archive", params, out)
}

// UnarchiveSession restores a Session to the default list.
func (c *Client) UnarchiveSession(ctx context.Context, ref resource.SessionRef, out any) error {
	if err := validateSessionRef(ref); err != nil {
		return err
	}
	return c.callWork(ctx, "session/unarchive", sessionRefParams{Session: ref}, out)
}

func (c *Client) HandoffSession(ctx context.Context, ref resource.SessionRef, options resource.SessionHandoff, out any) error {
	if err := validateSessionRef(ref); err != nil {
		return err
	}
	if options.RuntimeRef == "" || options.Generation == 0 {
		return invalid()
	}
	if err := (&runtime.InitialSessionConfig{Model: options.Model, Effort: options.Effort}).Validate(); err != nil {
		return err
	}
	if options.InitialInput != nil {
		input, err := runtime.CopyInput(*options.InitialInput)
		if err != nil {
			return err
		}
		if input.InputID == "" {
			return invalid()
		}
		options.InitialInput = &input
	}
	params := struct {
		Session resource.SessionRef     `json:"session"`
		Input   resource.SessionHandoff `json:"input"`
	}{Session: ref, Input: options}
	if options.InitialInput == nil || out == nil {
		return c.callWork(ctx, "session/handoff", params, out)
	}
	var raw json.RawMessage
	if err := c.callWork(ctx, "session/handoff", params, &raw); err != nil {
		return err
	}
	var evidence struct {
		InitialInputError   *runtime.OperationError `json:"initialInputError"`
		InitialInputReceipt *runtime.InputReceipt   `json:"initialInputReceipt"`
	}
	if err := json.Unmarshal(raw, &evidence); err != nil {
		return err
	}
	if evidence.InitialInputError == nil {
		if evidence.InitialInputReceipt != nil && evidence.InitialInputReceipt.InputID != options.InitialInput.InputID {
			evidence.InitialInputReceipt = nil
		}
		if problem := resource.InitialInputError("handoff", evidence.InitialInputReceipt); problem != nil {
			var result map[string]json.RawMessage
			if err := json.Unmarshal(raw, &result); err != nil {
				return err
			}
			if result == nil {
				return problem
			}
			encoded, err := json.Marshal(problem)
			if err != nil {
				return err
			}
			result["initialInputError"] = encoded
			raw, err = json.Marshal(result)
			if err != nil {
				return err
			}
		}
	}
	return decodeResult(raw, out)
}

// ResumeSession resumes without sending input.
func (c *Client) ResumeSession(ctx context.Context, ref resource.SessionRef, out *resource.Session) error {
	var result resource.SessionResumed
	if err := c.ResumeSessionWithOptions(ctx, ref, resource.SessionResume{}, &result); err != nil {
		return err
	}
	if out != nil {
		*out = result.Session
	}
	return nil
}

// ResumeSessionWithOptions returns the restore outcome and any input evidence separately.
func (c *Client) ResumeSessionWithOptions(ctx context.Context, ref resource.SessionRef, options resource.SessionResume, out *resource.SessionResumed) error {
	if out == nil {
		return invalid()
	}
	*out = resource.SessionResumed{}
	if err := validateSessionRef(ref); err != nil {
		return err
	}
	if options.CredentialRotation != nil && (ref.SessionID == "" || options.SystemPrompt != nil || options.InitialInput != nil) {
		return invalid()
	}
	if options.SystemPrompt != nil && (!utf8.ValidString(*options.SystemPrompt) || strings.ContainsRune(*options.SystemPrompt, 0)) {
		return invalid()
	}
	if options.InitialInput != nil {
		input, err := runtime.CopyInput(*options.InitialInput)
		if err != nil {
			return err
		}
		if input.InputID == "" {
			return invalid()
		}
		options.InitialInput = &input
	}
	params := sessionResumeParams{Session: ref}
	if options != (resource.SessionResume{}) {
		params.Input = &options
	}
	var result resource.SessionResumed
	if err := c.callWork(ctx, "session/resume", params, &result); err != nil {
		return err
	}
	if options.InitialInput != nil {
		result.InitialInputError = result.InputError()
	}
	*out = result
	return nil
}

// CloseSession waits for the existing Service close settlement.
func (c *Client) CloseSession(ctx context.Context, ref resource.SessionRef, out any) error {
	if err := validateSessionRef(ref); err != nil {
		return err
	}
	return c.callWork(ctx, "session/close", sessionRefParams{Session: ref}, out)
}

// CloseSessionWithPrecondition closes only the Session snapshot matching resourceVersion.
// A changed identity or version returns conflict without closing the Session.
func (c *Client) CloseSessionWithPrecondition(ctx context.Context, ref resource.SessionRef, resourceVersion string, out any) error {
	if err := validateSessionRef(ref); err != nil {
		return err
	}
	if resourceVersion == "" {
		return invalid()
	}
	return c.callWork(ctx, "session/close", sessionCloseParams{
		Session: ref, Precondition: &resource.SessionClosePrecondition{ResourceVersion: resourceVersion},
	}, out)
}

// SendPrompt submits a prepared input. Call runtime.Input.WithID and retain its
// result before sending, so a lost response cannot cause a new submission.
func (c *Client) SendPrompt(ctx context.Context, ref resource.SessionRef, input runtime.Input, out any) error {
	if err := validateSessionRef(ref); err != nil {
		return err
	}
	if !runtime.ValidInputID(input.InputID) || runtime.ValidateInput(input) != nil {
		return invalid()
	}
	return c.callWork(ctx, "session/prompt", sessionPromptParams{Session: ref, Input: input}, out)
}

func (c *Client) InputEvidence(ctx context.Context, ref resource.SessionRef, id string, out *runtime.InputEvidence) error {
	if out == nil || !runtime.ValidInputID(id) {
		return invalid()
	}
	if err := validateSessionRef(ref); err != nil {
		return err
	}
	return c.callWork(ctx, "session/inputEvidence", struct {
		Session resource.SessionRef `json:"session"`
		InputID string              `json:"inputId"`
	}{ref, id}, out)
}

// Inject appends context without requesting a response. After the RPC attempt,
// out holds the observed receipt even on a service error, or its zero value
// when no receipt arrived.
func (c *Client) Inject(ctx context.Context, ref resource.SessionRef, input runtime.Input, out any) error {
	if err := validateSessionRef(ref); err != nil {
		return err
	}
	copied, err := runtime.CopyInput(input)
	if err != nil {
		return invalid()
	}
	var raw json.RawMessage
	err = c.callWork(ctx, "session/inject", sessionPromptParams{Session: ref, Input: copied}, &raw)
	if decodeErr := decodeWorkReceipt(raw, out); decodeErr != nil {
		return errors.Join(err, decodeErr)
	}
	return err
}

func decodeWorkReceipt(raw json.RawMessage, out any) error {
	if out == nil {
		return nil
	}
	dst := reflect.ValueOf(out)
	if dst.Kind() != reflect.Pointer || dst.IsNil() {
		if len(raw) == 0 {
			return nil
		}
		return decodeResult(raw, out)
	}
	dst = dst.Elem()
	if len(raw) == 0 {
		dst.SetZero()
		return nil
	}
	// Clear *out on decode failure so neither stale fields nor a partial decode
	// can be mistaken for evidence from this operation.
	if err := decodeResult(raw, out); err != nil {
		dst.SetZero()
		return err
	}
	return nil
}

// Answer sends one open JSON value; nil is encoded as an explicit JSON null.
func (c *Client) Answer(ctx context.Context, ref resource.SessionRef, interaction string, answer, out any) error {
	if err := validateSessionRef(ref); err != nil {
		return err
	}
	if interaction == "" || !utf8.ValidString(interaction) {
		return invalid()
	}
	if err := events.CheckDynamicJSON(answer); err != nil {
		return invalid()
	}
	encoded, err := json.Marshal(answer)
	if err != nil {
		return err
	}
	return c.callWork(ctx, "session/answer", sessionAnswerParams{
		Session:     ref,
		Interaction: interaction,
		Answer:      json.RawMessage(encoded),
	}, out)
}

// SetSessionConfig applies one configuration change to the original live
// Session and never retries an unconfirmed outcome.
func (c *Client) SetSessionConfig(ctx context.Context, ref resource.SessionRef, change runtime.ConfigChange, out any) error {
	if err := validateSessionRef(ref); err != nil {
		return err
	}
	if err := runtime.ValidateConfigChange(change); err != nil {
		return invalid()
	}
	return c.callWork(ctx, "session/setConfig", sessionSetConfigParams{
		Session: ref,
		Change:  change,
	}, out)
}

// Cancel targets the work fixed when the Service admits the request.
func (c *Client) Cancel(ctx context.Context, ref resource.SessionRef, out any) error {
	if err := validateSessionRef(ref); err != nil {
		return err
	}
	var raw json.RawMessage
	err := c.callWork(ctx, "session/cancel", sessionRefParams{Session: ref}, &raw)
	if decodeErr := decodeWorkReceipt(raw, out); decodeErr != nil {
		return errors.Join(err, decodeErr)
	}
	return err
}

// LoadSession returns only the Service acceptance result.
func (c *Client) LoadSession(ctx context.Context, input resource.SessionLoad, out any) error {
	if err := resource.ValidateSessionID(input.SessionID); err != nil {
		return err
	}
	if title, present := input.Metadata.Annotations[resource.SessionTitleAnnotation]; present && resource.ValidateSessionTitle(title) != nil {
		return invalid()
	}
	if resource.ValidateLabels(input.Metadata.Labels) != nil {
		return invalid()
	}
	if err := input.Config.Validate(); err != nil {
		return invalid()
	}
	return c.callWork(ctx, "session/load", sessionLoadParams{Input: sessionLoadInput{
		Metadata:   createMetadata(input.Metadata),
		RuntimeRef: input.RuntimeRef,
		Cwd:        input.Cwd,
		SessionID:  input.SessionID,
		Config:     input.Config,
		Tools:      input.Tools,
		MCPServers: input.MCPServers,
	}}, out)
}

// CancelHistoryLoad cancels the original load identity, never a newer input.
func (c *Client) CancelHistoryLoad(ctx context.Context, ref resource.SessionRef, loadID string, out any) error {
	if err := validateSessionRef(ref); err != nil {
		return err
	}
	if loadID == "" || !utf8.ValidString(loadID) {
		return invalid()
	}
	return c.callWork(ctx, "session/cancelLoad", sessionCancelLoadParams{Session: ref, LoadID: loadID}, out)
}

// History reads committed events only.
func (c *Client) History(ctx context.Context, ref resource.SessionRef, q store.HistoryQuery, out any) error {
	if err := validateSessionRef(ref); err != nil {
		return err
	}
	if q.Limit < 0 || q.Types != nil && len(q.Types) == 0 {
		return invalid()
	}
	if q.Order != "" && q.Order != store.HistoryOrderAsc && q.Order != store.HistoryOrderDesc {
		return invalid()
	}
	params := sessionHistoryParams{Session: ref}
	if len(q.Types) != 0 || q.After != "" || q.Limit != 0 || q.Order != "" {
		params.Query = &q
	}
	return c.call(ctx, "session/history", params, out)
}

func validateSessionRef(ref resource.SessionRef) error {
	if ref.SessionID != "" {
		if ref.Namespace != "" || ref.Name != "" || !utf8.ValidString(ref.SessionID) {
			return invalid()
		}
		return nil
	}
	if !validSegment(ref.Namespace) || !validSegment(ref.Name) {
		return invalid()
	}
	return nil
}
