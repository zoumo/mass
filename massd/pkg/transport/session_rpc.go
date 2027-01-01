package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/internal/promptwire"
	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

type sessionRefRPCParams struct {
	Session json.RawMessage `json:"session"`
}
type sessionCloseRPCParams struct {
	Session      json.RawMessage `json:"session"`
	Precondition json.RawMessage `json:"precondition"`
}
type sessionPromptRPCParams struct {
	Session json.RawMessage `json:"session"`
	Input   json.RawMessage `json:"input"`
}
type sessionPromptRPCInput struct {
	Content json.RawMessage        `json:"content"`
	InputID json.RawMessage        `json:"inputId,omitempty"`
	Purpose agent.UserInputPurpose `json:"purpose,omitempty"`
}

type sessionAnswerRPCParams struct {
	Session     json.RawMessage `json:"session"`
	Interaction json.RawMessage `json:"interaction"`
	Answer      json.RawMessage `json:"answer"`
}
type sessionCreateRPCParams struct {
	Input json.RawMessage `json:"input"`
}
type sessionCreateRPCInput struct {
	Metadata     json.RawMessage `json:"metadata"`
	Spec         json.RawMessage `json:"spec"`
	InitialInput json.RawMessage `json:"initialInput"`
}
type objectCreateMetadataRPC struct {
	Namespace   json.RawMessage `json:"namespace"`
	Name        json.RawMessage `json:"name"`
	Annotations json.RawMessage `json:"annotations"`
	Labels      json.RawMessage `json:"labels"`
}
type sessionResumeRPCParams struct {
	Session            json.RawMessage `json:"session"`
	CredentialRotation json.RawMessage `json:"credentialRotation"`
	SystemPrompt       json.RawMessage `json:"systemPrompt"`
	Prompt             json.RawMessage `json:"prompt"`
}
type sessionListRPCParams struct {
	Query json.RawMessage `json:"query"`
}
type sessionQueryRPC struct {
	Namespace  json.RawMessage `json:"namespace"`
	RuntimeRef json.RawMessage `json:"runtimeRef"`
	State      json.RawMessage `json:"state"`
	Archive    json.RawMessage `json:"archive"`
	Page       json.RawMessage `json:"page"`
}
type pageRPC struct {
	After json.RawMessage `json:"after"`
	Limit json.RawMessage `json:"limit"`
}
type sessionLoadRPCParams struct {
	Input json.RawMessage `json:"input"`
}
type sessionLoadRPCInput struct {
	Metadata            json.RawMessage `json:"metadata"`
	RuntimeRef          json.RawMessage `json:"runtimeRef"`
	Cwd                 json.RawMessage `json:"cwd"`
	SessionID           json.RawMessage `json:"sessionId"`
	Config              json.RawMessage `json:"config"`
	Tools               json.RawMessage `json:"tools"`
	MCPServers          json.RawMessage `json:"mcpServers"`
	DisableNativeEvents bool            `json:"disableNativeEvents"`
}
type sessionCancelLoadRPCParams struct {
	Session json.RawMessage `json:"session"`
	LoadID  json.RawMessage `json:"loadId"`
}
type sessionHistoryRPCParams struct {
	Session json.RawMessage `json:"session"`
	Query   json.RawMessage `json:"query"`
}
type historyQueryRPC struct {
	Types json.RawMessage `json:"types"`
	After json.RawMessage `json:"after"`
	Limit json.RawMessage `json:"limit"`
	Order json.RawMessage `json:"order"`
}
type sessionSetConfigRPCParams struct {
	Session json.RawMessage `json:"session"`
	Change  json.RawMessage `json:"change"`
}
type sessionConfigChangeRPC struct {
	ID    json.RawMessage `json:"id"`
	Value json.RawMessage `json:"value"`
}

func (c *rpcConnection) prepareSessionCall(method string, raw *json.RawMessage) (rpcCall, bool, error) {
	switch method {
	case "session/create":
		input, err := decodeSessionCreate(raw)
		if err != nil {
			return nil, true, err
		}
		if input.InitialInput == nil {
			return func(ctx context.Context) (any, error) {
				return c.api.CreateSession(ctx, resource.Session{Metadata: input.Metadata, Spec: input.Spec})
			}, true, nil
		}
		return func(ctx context.Context) (any, error) {
			return c.api.CreateSessionWithInput(ctx, input)
		}, true, nil

	case "session/get":
		ref, err := decodeSessionRefParams(raw)
		if err != nil {
			return nil, true, err
		}
		return func(context.Context) (any, error) { return c.api.GetSession(ref) }, true, nil

	case "session/list":
		query, err := decodeSessionQuery(raw)
		if err != nil {
			return nil, true, err
		}
		return func(context.Context) (any, error) { return c.api.ListSessions(query) }, true, nil

	case "session/archive":
		var params struct {
			Session json.RawMessage `json:"session"`
			Force   json.RawMessage `json:"force"`
		}
		if decodeFixedObject(raw, &params) != nil {
			return nil, true, errInvalidRPCParams
		}
		ref, err := decodeSessionRef(params.Session)
		if err != nil {
			return nil, true, err
		}
		force, err := decodeOptionalValue[bool](params.Force)
		if err != nil {
			return nil, true, err
		}
		return func(ctx context.Context) (any, error) {
			return c.api.ArchiveSessionWithForce(ctx, ref, force != nil && *force)
		}, true, nil

	case "session/unarchive":
		ref, err := decodeSessionRefParams(raw)
		if err != nil {
			return nil, true, err
		}
		return func(context.Context) (any, error) { return c.api.UnarchiveSession(ref) }, true, nil

	case "session/handoff":
		var params struct {
			Session        json.RawMessage `json:"session"`
			Target         json.RawMessage `json:"target"`
			Prompt         json.RawMessage `json:"prompt"`
			WithoutHistory json.RawMessage `json:"withoutHistory"`
		}
		if decodeFixedObject(raw, &params) != nil {
			return nil, true, errInvalidRPCParams
		}
		ref, err := decodeSessionRef(params.Session)
		if err != nil {
			return nil, true, err
		}
		var wire struct {
			RuntimeRef string          `json:"runtimeRef"`
			Model      json.RawMessage `json:"model"`
			Effort     json.RawMessage `json:"effort"`
		}
		if decodeFixedObject(&params.Target, &wire) != nil || wire.RuntimeRef == "" {
			return nil, true, errInvalidRPCParams
		}
		withoutHistory, err := decodeOptionalValue[bool](params.WithoutHistory)
		if err != nil {
			return nil, true, err
		}
		if !utf8.Valid(wire.Model) || !runtime.ValidConfigStringJSON(bytes.TrimSpace(wire.Model)) ||
			!utf8.Valid(wire.Effort) || !runtime.ValidConfigStringJSON(bytes.TrimSpace(wire.Effort)) {
			return nil, true, errInvalidRPCParams
		}
		model, err := decodeOptionalString(wire.Model, true)
		if err != nil {
			return nil, true, err
		}
		effort, err := decodeOptionalString(wire.Effort, true)
		if err != nil {
			return nil, true, err
		}
		prompt, err := decodeOptionalSessionInput(params.Prompt, true)
		if err != nil {
			return nil, true, err
		}
		input := resource.SessionHandoff{
			Target:         resource.SessionHandoffTarget{RuntimeRef: wire.RuntimeRef, Model: model, Effort: effort},
			WithoutHistory: withoutHistory != nil && *withoutHistory,
			Prompt:         prompt,
		}
		return func(ctx context.Context) (any, error) {
			return c.api.HandoffSession(ctx, ref, input)
		}, true, nil

	case "session/resume":
		ref, input, err := decodeSessionResume(raw)
		if err != nil {
			return nil, true, err
		}
		return func(ctx context.Context) (any, error) {
			return c.api.ResumeSessionWithOptions(ctx, ref, input)
		}, true, nil

	case "session/close":
		ref, precondition, err := decodeSessionClose(raw)
		if err != nil {
			return nil, true, err
		}
		if precondition != nil {
			return func(ctx context.Context) (any, error) {
				return c.api.CloseSessionWithPrecondition(ctx, ref, precondition)
			}, true, nil
		}
		return func(ctx context.Context) (any, error) { return c.api.CloseSession(ctx, ref) }, true, nil

	case "session/inject":
		ref, input, err := decodeSessionPrompt(raw)
		if err != nil {
			return nil, true, err
		}
		return func(ctx context.Context) (any, error) { return c.api.Inject(ctx, ref, input) }, true, nil

	case "session/prompt":
		ref, input, err := decodeSessionPrompt(raw)
		if err != nil {
			return nil, true, err
		}
		return func(ctx context.Context) (any, error) {
			return c.api.SendPrompt(ctx, ref, input)
		}, true, nil

	case "session/inputEvidence":
		var params struct {
			Session json.RawMessage `json:"session"`
			InputID string          `json:"inputId"`
		}
		if decodeFixedObject(raw, &params) != nil || !runtime.ValidInputID(params.InputID) {
			return nil, true, errInvalidRPCParams
		}
		ref, err := decodeSessionRef(params.Session)
		if err != nil {
			return nil, true, err
		}
		return func(context.Context) (any, error) {
			reader, ok := c.api.(interface {
				InputEvidence(resource.SessionRef, string) (runtime.InputEvidence, error)
			})
			if !ok {
				return nil, runtime.Unsupported()
			}
			return reader.InputEvidence(ref, params.InputID)
		}, true, nil

	case "session/answer":
		ref, interaction, answer, err := decodeSessionAnswer(raw)
		if err != nil {
			return nil, true, err
		}
		return func(ctx context.Context) (any, error) {
			return c.api.AnswerInteraction(ctx, ref, interaction, answer)
		}, true, nil

	case "session/setConfig":
		ref, change, err := decodeSessionSetConfig(raw)
		if err != nil {
			return nil, true, err
		}
		return func(ctx context.Context) (any, error) {
			return c.api.SetSessionConfig(ctx, ref, change)
		}, true, nil

	case "session/cancel":
		ref, err := decodeSessionRefParams(raw)
		if err != nil {
			return nil, true, err
		}
		return func(ctx context.Context) (any, error) {
			return c.api.Cancel(ctx, ref)
		}, true, nil

	case "session/load":
		input, err := decodeSessionLoad(raw)
		if err != nil {
			return nil, true, err
		}
		return func(ctx context.Context) (any, error) { return c.api.LoadSession(ctx, input) }, true, nil

	case "session/cancelLoad":
		ref, loadID, err := decodeSessionCancelLoad(raw)
		if err != nil {
			return nil, true, err
		}
		return func(ctx context.Context) (any, error) {
			return c.api.CancelHistoryLoad(ctx, ref, loadID)
		}, true, nil

	case "session/history":
		ref, query, err := decodeSessionHistory(raw)
		if err != nil {
			return nil, true, err
		}
		return func(context.Context) (any, error) {
			page, err := c.api.ListHistoryEvents(ref, query)
			for index := range page.Events {
				page.Events[index].Agent = nil
			}
			return page, err
		}, true, nil

	default:
		return nil, false, nil
	}
}

func decodeSessionPrompt(raw *json.RawMessage) (resource.SessionRef, runtime.Input, error) {
	var params sessionPromptRPCParams
	if decodeRPCParams(raw, &params) != nil || len(params.Session) == 0 || len(params.Input) == 0 {
		return resource.SessionRef{}, runtime.Input{}, errInvalidRPCParams
	}
	ref, err := decodeSessionRef(params.Session)
	if err != nil {
		return resource.SessionRef{}, runtime.Input{}, err
	}
	input, err := decodeSessionInput(params.Input, false)
	if err != nil {
		return resource.SessionRef{}, runtime.Input{}, err
	}
	return ref, input, nil
}

func decodeSessionInput(raw json.RawMessage, validateExplicitID bool) (runtime.Input, error) {
	var wire sessionPromptRPCInput
	if decodeFixedObject(&raw, &wire) != nil {
		return runtime.Input{}, errInvalidRPCParams
	}
	var inputID string
	if len(wire.InputID) != 0 {
		if json.Unmarshal(wire.InputID, &inputID) != nil || validateExplicitID && !runtime.ValidInputID(inputID) {
			return runtime.Input{}, errInvalidRPCParams
		}
	}
	content := bytes.TrimSpace(wire.Content)
	if len(content) == 0 || content[0] != '[' {
		return runtime.Input{}, errInvalidRPCParams
	}
	var blocks promptwire.Blocks
	if json.Unmarshal(content, &blocks) != nil {
		return runtime.Input{}, errInvalidRPCParams
	}
	return runtime.Input{Content: blocks, InputID: inputID, Purpose: wire.Purpose}, nil
}

func decodeOptionalSessionInput(raw json.RawMessage, validateExplicitID bool) (*runtime.Input, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	input, err := decodeSessionInput(raw, validateExplicitID)
	if err != nil || input.Validate() != nil {
		return nil, errInvalidRPCParams
	}
	return &input, nil
}

func decodeSessionAnswer(raw *json.RawMessage) (resource.SessionRef, string, any, error) {
	var params sessionAnswerRPCParams
	if decodeRPCParams(raw, &params) != nil ||
		len(params.Session) == 0 || len(params.Interaction) == 0 || len(params.Answer) == 0 {
		return resource.SessionRef{}, "", nil, errInvalidRPCParams
	}
	ref, err := decodeSessionRef(params.Session)
	if err != nil {
		return resource.SessionRef{}, "", nil, err
	}
	interaction, err := decodeNonemptyString(params.Interaction)
	if err != nil {
		return resource.SessionRef{}, "", nil, err
	}
	answer, err := decodeOpenJSON(params.Answer)
	if err != nil {
		return resource.SessionRef{}, "", nil, err
	}
	return ref, interaction, answer, nil
}

func decodeSessionSetConfig(raw *json.RawMessage) (resource.SessionRef, runtime.ConfigChange, error) {
	var params sessionSetConfigRPCParams
	if decodeRPCParams(raw, &params) != nil || len(params.Session) == 0 || len(params.Change) == 0 {
		return resource.SessionRef{}, runtime.ConfigChange{}, errInvalidRPCParams
	}
	ref, err := decodeSessionRef(params.Session)
	if err != nil {
		return resource.SessionRef{}, runtime.ConfigChange{}, err
	}
	var wire sessionConfigChangeRPC
	if decodeObject(params.Change, &wire) != nil || len(wire.ID) == 0 || len(wire.Value) == 0 {
		return resource.SessionRef{}, runtime.ConfigChange{}, errInvalidRPCParams
	}
	id, err := decodeConfigString(wire.ID)
	if err != nil {
		return resource.SessionRef{}, runtime.ConfigChange{}, err
	}
	value, err := decodeConfigString(wire.Value)
	if err != nil {
		return resource.SessionRef{}, runtime.ConfigChange{}, err
	}
	change := runtime.ConfigChange{ID: agent.ConfigID(id), Value: value}
	if runtime.ValidateConfigChange(change) != nil {
		return resource.SessionRef{}, runtime.ConfigChange{}, errInvalidRPCParams
	}
	return ref, change, nil
}

func decodeConfigString(raw json.RawMessage) (string, error) {
	value, err := decodeJSONString(raw)
	if err != nil || !runtime.ValidConfigStringJSON(bytes.TrimSpace(raw)) {
		return "", errInvalidRPCParams
	}
	return value, nil
}

func decodeOpenJSON(raw json.RawMessage) (any, error) {
	var value any
	if rpcwire.DecodeStrict(bytes.TrimSpace(raw), &value) != nil || events.CheckDynamicJSON(value) != nil {
		return nil, errInvalidRPCParams
	}
	return value, nil
}

func decodeSessionCreate(raw *json.RawMessage) (resource.SessionCreateInput, error) {
	var params sessionCreateRPCParams
	if decodeRPCParams(raw, &params) != nil || len(params.Input) == 0 {
		return resource.SessionCreateInput{}, errInvalidRPCParams
	}
	var wire sessionCreateRPCInput
	if decodeObject(params.Input, &wire) != nil || len(wire.Metadata) == 0 || len(wire.Spec) == 0 {
		return resource.SessionCreateInput{}, errInvalidRPCParams
	}
	metadata, err := decodeObjectMetadata(wire.Metadata)
	if err != nil {
		return resource.SessionCreateInput{}, err
	}
	spec, err := decodeSessionSpec(wire.Spec)
	if err != nil {
		return resource.SessionCreateInput{}, err
	}
	initial, err := decodeOptionalSessionInput(wire.InitialInput, false)
	if err != nil {
		return resource.SessionCreateInput{}, err
	}
	return resource.SessionCreateInput{Metadata: metadata, Spec: spec, InitialInput: initial}, nil
}

func decodeSessionSpec(raw json.RawMessage) (resource.SessionSpec, error) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return resource.SessionSpec{}, errInvalidRPCParams
	}
	data := bytes.TrimSpace(raw)
	if len(data) == 0 || data[0] != '{' {
		return resource.SessionSpec{}, errInvalidRPCParams
	}
	var spec resource.SessionSpec
	if rpcwire.DecodeStrict(data, &spec) != nil {
		return resource.SessionSpec{}, errInvalidRPCParams
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil || bytes.Equal(fields["config"], []byte("null")) {
		return resource.SessionSpec{}, errInvalidRPCParams
	}
	for key := range fields {
		if strings.EqualFold(key, "archived") {
			return resource.SessionSpec{}, errInvalidRPCParams
		}
	}
	if err := validateDisableNativeEvents(fields); err != nil {
		return resource.SessionSpec{}, err
	}
	return spec, nil
}

func validateDisableNativeEvents(fields map[string]json.RawMessage) error {
	const name = "disableNativeEvents"
	if bytes.Equal(fields[name], []byte("null")) {
		return errInvalidRPCParams
	}
	// encoding/json accepts case-insensitive aliases for struct fields.
	for field := range fields {
		if field != name && strings.EqualFold(field, name) {
			return errInvalidRPCParams
		}
	}
	return nil
}

func decodeObjectMetadata(raw json.RawMessage) (resource.Metadata, error) {
	if rpcwire.ValidateLossless(raw) != nil {
		return resource.Metadata{}, errInvalidRPCParams
	}
	var wire objectCreateMetadataRPC
	if decodeObject(raw, &wire) != nil {
		return resource.Metadata{}, errInvalidRPCParams
	}
	return objectMetadataFromRPC(wire)
}

func objectMetadataFromRPC(wire objectCreateMetadataRPC) (resource.Metadata, error) {
	name, err := decodeJSONString(wire.Name)
	if err != nil {
		return resource.Metadata{}, err
	}
	namespace := ""
	if len(wire.Namespace) != 0 {
		namespace, err = decodeJSONString(wire.Namespace)
		if err != nil {
			return resource.Metadata{}, err
		}
	}
	metadata := resource.Metadata{Namespace: namespace, Name: name}
	if len(wire.Annotations) != 0 {
		annotations, err := decodeStringMap(wire.Annotations)
		if err != nil {
			return resource.Metadata{}, err
		}
		metadata.Annotations = annotations
	}
	if len(wire.Labels) != 0 {
		labels, err := decodeStringMap(wire.Labels)
		if err != nil || resource.ValidateLabels(labels) != nil {
			return resource.Metadata{}, errInvalidRPCParams
		}
		metadata.Labels = labels
	}
	return metadata, nil
}

func decodeStringMap(raw json.RawMessage) (map[string]string, error) {
	var values map[string]json.RawMessage
	if decodeObject(raw, &values) != nil {
		return nil, errInvalidRPCParams
	}
	result := make(map[string]string, len(values))
	for key, rawValue := range values {
		value, err := decodeJSONString(rawValue)
		if err != nil {
			return nil, errInvalidRPCParams
		}
		result[key] = value
	}
	return result, nil
}

func decodeSessionRefParams(raw *json.RawMessage) (resource.SessionRef, error) {
	var params sessionRefRPCParams
	if decodeRPCParams(raw, &params) != nil || len(params.Session) == 0 {
		return resource.SessionRef{}, errInvalidRPCParams
	}
	return decodeSessionRef(params.Session)
}

func decodeSessionClose(raw *json.RawMessage) (resource.SessionRef, *resource.SessionClosePrecondition, error) {
	var params sessionCloseRPCParams
	if decodeRPCParams(raw, &params) != nil || len(params.Session) == 0 {
		return resource.SessionRef{}, nil, errInvalidRPCParams
	}
	ref, err := decodeSessionRef(params.Session)
	if err != nil {
		return resource.SessionRef{}, nil, err
	}
	precondition, err := decodeOptionalValue[resource.SessionClosePrecondition](params.Precondition)
	if err != nil || precondition != nil && precondition.ResourceVersion == "" {
		return resource.SessionRef{}, nil, errInvalidRPCParams
	}
	return ref, precondition, nil
}

func decodeSessionRef(raw json.RawMessage) (resource.SessionRef, error) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return resource.SessionRef{}, errInvalidRPCParams
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return resource.SessionRef{}, errInvalidRPCParams
	}
	if idRaw, ok := fields["sessionId"]; ok {
		if len(fields) != 1 {
			return resource.SessionRef{}, errInvalidRPCParams
		}
		id, err := decodeNonemptyString(idRaw)
		if err != nil {
			return resource.SessionRef{}, err
		}
		return resource.SessionRef{SessionID: id}, nil
	}
	namespaceRaw, hasNamespace := fields["namespace"]
	nameRaw, hasName := fields["name"]
	if !hasNamespace || !hasName || len(fields) != 2 {
		return resource.SessionRef{}, errInvalidRPCParams
	}
	namespace, err := decodeNonemptyString(namespaceRaw)
	if err != nil {
		return resource.SessionRef{}, err
	}
	name, err := decodeNonemptyString(nameRaw)
	if err != nil {
		return resource.SessionRef{}, err
	}
	return resource.SessionRef{Namespace: namespace, Name: name}, nil
}

func decodeSessionResume(raw *json.RawMessage) (resource.SessionRef, resource.SessionResume, error) {
	var params sessionResumeRPCParams
	if decodeFixedObject(raw, &params) != nil || len(params.Session) == 0 {
		return resource.SessionRef{}, resource.SessionResume{}, errInvalidRPCParams
	}
	ref, err := decodeSessionRef(params.Session)
	if err != nil {
		return resource.SessionRef{}, resource.SessionResume{}, err
	}
	initial, err := decodeOptionalSessionInput(params.Prompt, true)
	if err != nil {
		return resource.SessionRef{}, resource.SessionResume{}, err
	}
	input := resource.SessionResume{Prompt: initial}
	if len(params.CredentialRotation) != 0 {
		var rotation resource.CredentialRotation
		if decodeFixedObject(&params.CredentialRotation, &rotation) != nil || initial != nil || len(params.SystemPrompt) != 0 {
			return resource.SessionRef{}, resource.SessionResume{}, errInvalidRPCParams
		}
		input.CredentialRotation = &rotation
	}
	if len(params.SystemPrompt) != 0 {
		prompt, err := decodeSessionSystemPrompt(params.SystemPrompt)
		if err != nil {
			return resource.SessionRef{}, resource.SessionResume{}, err
		}
		input.SystemPrompt = &prompt
	}
	return ref, input, nil
}

func decodeSessionSystemPrompt(raw json.RawMessage) (string, error) {
	prompt, err := decodeJSONString(raw)
	if err != nil || !utf8.Valid(raw) || !runtime.ValidConfigStringJSON(bytes.TrimSpace(raw)) {
		return "", errInvalidRPCParams
	}
	return prompt, nil
}

func decodeSessionQuery(raw *json.RawMessage) (resource.SessionQuery, error) {
	var query resource.SessionQuery
	if raw == nil {
		return query, nil
	}
	var params sessionListRPCParams
	if decodeRPCParams(raw, &params) != nil {
		return resource.SessionQuery{}, errInvalidRPCParams
	}
	if len(params.Query) == 0 {
		return query, nil
	}
	var wire sessionQueryRPC
	if decodeObject(params.Query, &wire) != nil {
		return resource.SessionQuery{}, errInvalidRPCParams
	}
	namespace, err := decodeOptionalString(wire.Namespace, false)
	if err != nil {
		return resource.SessionQuery{}, err
	}
	runtimeRef, err := decodeOptionalString(wire.RuntimeRef, false)
	if err != nil {
		return resource.SessionQuery{}, err
	}
	state, err := decodeOptionalValue[events.SessionState](wire.State)
	if err != nil || state != nil && resource.ValidateSessionState(*state) != nil {
		return resource.SessionQuery{}, errInvalidRPCParams
	}
	archive, err := decodeOptionalString(wire.Archive, false)
	if err != nil || resource.ValidateSessionArchiveFilter(resource.SessionArchiveFilter(archive)) != nil {
		return resource.SessionQuery{}, errInvalidRPCParams
	}
	query.Namespace = namespace
	query.RuntimeRef = runtimeRef
	query.Archive = resource.SessionArchiveFilter(archive)
	if state != nil {
		query.State = *state
	}
	if len(wire.Page) == 0 {
		return query, nil
	}
	var pageWire pageRPC
	if decodeObject(wire.Page, &pageWire) != nil {
		return resource.SessionQuery{}, errInvalidRPCParams
	}
	after, err := decodeOptionalString(pageWire.After, true)
	if err != nil {
		return resource.SessionQuery{}, err
	}
	limit, err := decodeOptionalValue[int](pageWire.Limit)
	if err != nil || limit != nil && *limit < 1 {
		return resource.SessionQuery{}, errInvalidRPCParams
	}
	query.After = after
	if limit != nil {
		query.Limit = *limit
	}
	return query, nil
}

func decodeSessionLoad(raw *json.RawMessage) (resource.SessionLoad, error) {
	var params sessionLoadRPCParams
	if decodeRPCParams(raw, &params) != nil || len(params.Input) == 0 {
		return resource.SessionLoad{}, errInvalidRPCParams
	}
	var wire sessionLoadRPCInput
	if decodeObject(params.Input, &wire) != nil ||
		len(wire.Metadata) == 0 || len(wire.RuntimeRef) == 0 || len(wire.Cwd) == 0 || len(wire.SessionID) == 0 {
		return resource.SessionLoad{}, errInvalidRPCParams
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(params.Input, &fields) != nil {
		return resource.SessionLoad{}, errInvalidRPCParams
	}
	if err := validateDisableNativeEvents(fields); err != nil {
		return resource.SessionLoad{}, err
	}
	metadata, err := decodeObjectMetadata(wire.Metadata)
	if err != nil {
		return resource.SessionLoad{}, err
	}
	runtimeRef, err := decodeJSONString(wire.RuntimeRef)
	if err != nil {
		return resource.SessionLoad{}, err
	}
	cwd, err := decodeJSONString(wire.Cwd)
	if err != nil {
		return resource.SessionLoad{}, err
	}
	sessionID, err := decodeJSONString(wire.SessionID)
	if err != nil {
		return resource.SessionLoad{}, err
	}
	tools, err := decodeOptionalValue[runtime.ToolOptions](wire.Tools)
	if err != nil {
		return resource.SessionLoad{}, err
	}
	servers, err := decodeOptionalValue[[]runtime.MCPServer](wire.MCPServers)
	if err != nil {
		return resource.SessionLoad{}, err
	}
	config, err := decodeOptionalValue[runtime.InitialSessionConfig](wire.Config)
	if err != nil {
		return resource.SessionLoad{}, err
	}
	return resource.SessionLoad{
		Metadata: metadata, RuntimeRef: runtimeRef, Cwd: cwd, SessionID: sessionID,
		Config: config, Tools: tools, MCPServers: servers,
		DisableNativeEvents: wire.DisableNativeEvents,
	}, nil
}

func decodeSessionCancelLoad(raw *json.RawMessage) (resource.SessionRef, string, error) {
	var params sessionCancelLoadRPCParams
	if decodeRPCParams(raw, &params) != nil || len(params.Session) == 0 || len(params.LoadID) == 0 {
		return resource.SessionRef{}, "", errInvalidRPCParams
	}
	ref, err := decodeSessionRef(params.Session)
	if err != nil {
		return resource.SessionRef{}, "", err
	}
	loadID, err := decodeJSONString(params.LoadID)
	if err != nil {
		return resource.SessionRef{}, "", err
	}
	return ref, loadID, nil
}

func decodeSessionHistory(raw *json.RawMessage) (resource.SessionRef, store.HistoryQuery, error) {
	var params sessionHistoryRPCParams
	if decodeRPCParams(raw, &params) != nil || len(params.Session) == 0 {
		return resource.SessionRef{}, store.HistoryQuery{}, errInvalidRPCParams
	}
	ref, err := decodeSessionRef(params.Session)
	if err != nil {
		return resource.SessionRef{}, store.HistoryQuery{}, err
	}
	if len(params.Query) == 0 {
		return ref, store.HistoryQuery{}, nil
	}
	var wire historyQueryRPC
	if decodeObject(params.Query, &wire) != nil {
		return resource.SessionRef{}, store.HistoryQuery{}, errInvalidRPCParams
	}
	types, err := decodeOptionalValue[[]string](wire.Types)
	if err != nil || types != nil && len(*types) == 0 {
		return resource.SessionRef{}, store.HistoryQuery{}, errInvalidRPCParams
	}
	after, err := decodeOptionalString(wire.After, false)
	if err != nil {
		return resource.SessionRef{}, store.HistoryQuery{}, err
	}
	limit, err := decodeOptionalValue[int](wire.Limit)
	if err != nil || limit != nil && *limit < 1 {
		return resource.SessionRef{}, store.HistoryQuery{}, errInvalidRPCParams
	}
	order, err := decodeOptionalString(wire.Order, false)
	if err != nil || order != "" && order != store.HistoryOrderAsc && order != store.HistoryOrderDesc {
		return resource.SessionRef{}, store.HistoryQuery{}, errInvalidRPCParams
	}
	query := store.HistoryQuery{After: after, Order: order}
	if types != nil {
		for _, kind := range *types {
			if !events.PublicType(kind) {
				return resource.SessionRef{}, store.HistoryQuery{}, errInvalidRPCParams
			}
		}
		query.Types = *types
	}
	if limit != nil {
		query.Limit = *limit
	}
	return ref, query, nil
}

func decodeFixedObject(raw *json.RawMessage, out any) error {
	if raw == nil {
		return errInvalidRPCParams
	}
	data := bytes.TrimSpace(*raw)
	if len(data) == 0 || data[0] != '{' || rpcwire.DecodeFixed(data, out) != nil {
		return errInvalidRPCParams
	}
	return nil
}

func decodeObject(raw json.RawMessage, out any) error {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return errInvalidRPCParams
	}
	data := bytes.TrimSpace(raw)
	if len(data) == 0 || data[0] != '{' || rpcwire.DecodeStrict(data, out) != nil {
		return errInvalidRPCParams
	}
	return nil
}

func decodeOptionalValue[T any](raw json.RawMessage) (*T, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, errInvalidRPCParams
	}
	var value T
	if rpcwire.DecodeStrict(bytes.TrimSpace(raw), &value) != nil {
		return nil, errInvalidRPCParams
	}
	return &value, nil
}

func decodeOptionalString(raw json.RawMessage, allowEmpty bool) (string, error) {
	if len(raw) == 0 {
		return "", nil
	}
	return decodeStringValue(raw, allowEmpty)
}

func decodeNonemptyString(raw json.RawMessage) (string, error) {
	return decodeStringValue(raw, false)
}

func decodeJSONString(raw json.RawMessage) (string, error) {
	return decodeStringValue(raw, true)
}

func decodeStringValue(raw json.RawMessage, allowEmpty bool) (string, error) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return "", errInvalidRPCParams
	}
	var value string
	if rpcwire.DecodeStrict(bytes.TrimSpace(raw), &value) != nil || !allowEmpty && value == "" || !utf8.ValidString(value) {
		return "", errInvalidRPCParams
	}
	return value, nil
}
