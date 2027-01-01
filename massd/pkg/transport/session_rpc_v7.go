package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"

	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

type sessionRefV7Params struct {
	SessionRef json.RawMessage `json:"sessionRef"`
}

func (c *rpcConnection) prepareSessionV7Call(method string, raw *json.RawMessage) (rpcCall, bool, error) {
	var call func(context.Context) (resource.Session, error)
	switch method {
	case "session/prompt":
		prompt, err := c.preparePromptV7Call(raw)
		return prompt, true, err
	case "session/list":
		return c.prepareSessionV7List(raw)
	case "session/history":
		return c.prepareSessionV7History(raw)
	case "session/inject":
		call, err := c.prepareInjectV7Call(raw)
		return call, true, err
	case "session/answer":
		call, err := c.prepareAnswerV7Call(raw)
		return call, true, err
	case "session/cancel":
		call, err := c.prepareCancelV7Call(raw)
		return call, true, err
	case "session/setConfig":
		call, err := c.prepareConfigV7Call(raw)
		return call, true, err
	case "session/create":
		session, err := decodeSessionV7Create(raw)
		if err != nil {
			return nil, true, err
		}
		call = func(ctx context.Context) (resource.Session, error) { return c.api.CreateSession(ctx, session) }
	case "session/import":
		var params struct {
			Metadata  json.RawMessage `json:"metadata"`
			Spec      json.RawMessage `json:"spec"`
			SessionID json.RawMessage `json:"sessionId"`
		}
		if decodeFixedObject(raw, &params) != nil {
			return nil, true, errInvalidRPCParams
		}
		nativeID, err := decodeNonemptyString(params.SessionID)
		session, decodeErr := decodeSessionV7Definition(params.Metadata, params.Spec)
		if err != nil || resource.ValidateSessionID(nativeID) != nil || decodeErr != nil {
			return nil, true, errInvalidRPCParams
		}
		call = func(ctx context.Context) (resource.Session, error) {
			return c.api.ImportSession(ctx, session.Metadata, session.Spec, nativeID)
		}
	case "session/resume":
		ref, options, err := decodeSessionV7Resume(raw)
		if err != nil {
			return nil, true, err
		}
		call = func(ctx context.Context) (resource.Session, error) {
			return c.api.ResumeSessionV7(ctx, ref, options)
		}
	case "session/handoff":
		handoff, err := c.prepareHandoffV7Call(raw)
		return handoff, true, err
	case "session/get", "session/unarchive":
		var params sessionRefV7Params
		if decodeFixedObject(raw, &params) != nil {
			return nil, true, errInvalidRPCParams
		}
		ref, err := decodeSessionV7Ref(params.SessionRef)
		if err != nil {
			return nil, true, err
		}
		if method == "session/get" {
			call = func(context.Context) (resource.Session, error) { return c.api.GetSession(ref) }
		} else {
			call = func(context.Context) (resource.Session, error) { return c.api.UnarchiveSession(ref) }
		}
	case "session/close":
		var params struct {
			sessionRefV7Params
			Precondition json.RawMessage `json:"precondition"`
		}
		if decodeFixedObject(raw, &params) != nil {
			return nil, true, errInvalidRPCParams
		}
		ref, err := decodeSessionV7Ref(params.SessionRef)
		if err != nil {
			return nil, true, err
		}
		var precondition *resource.SessionClosePrecondition
		if len(params.Precondition) != 0 {
			precondition = new(resource.SessionClosePrecondition)
			if decodeFixedObject(&params.Precondition, precondition) != nil || precondition.ResourceVersion == "" {
				return nil, true, errInvalidRPCParams
			}
		}
		call = func(ctx context.Context) (resource.Session, error) {
			return c.api.CloseSessionWithPrecondition(ctx, ref, precondition)
		}
	case "session/archive":
		var params struct {
			sessionRefV7Params
			Force json.RawMessage `json:"force"`
		}
		if decodeFixedObject(raw, &params) != nil {
			return nil, true, errInvalidRPCParams
		}
		ref, err := decodeSessionV7Ref(params.SessionRef)
		if err != nil {
			return nil, true, err
		}
		force, err := decodeOptionalValue[bool](params.Force)
		if err != nil {
			return nil, true, err
		}
		call = func(ctx context.Context) (resource.Session, error) {
			return c.api.ArchiveSessionWithForce(ctx, ref, force != nil && *force)
		}
	default:
		return nil, false, nil
	}
	return func(ctx context.Context) (any, error) {
		session, err := call(ctx)
		if err != nil {
			return nil, err
		}
		return rpcwire.NewSessionV7(session), nil
	}, true, nil
}

func (c *rpcConnection) prepareHandoffV7Call(raw *json.RawMessage) (rpcCall, error) {
	var params struct {
		sessionRefV7Params
		Target json.RawMessage `json:"target"`
	}
	var target struct {
		RuntimeRef rpcwire.RuntimeRef `json:"runtimeRef"`
		Model      json.RawMessage    `json:"model"`
		Effort     json.RawMessage    `json:"effort"`
	}
	if decodeFixedObject(raw, &params) != nil || decodeFixedObject(&params.Target, &target) != nil ||
		target.RuntimeRef.Name == "" {
		return nil, errInvalidRPCParams
	}
	ref, err := decodeSessionV7Ref(params.SessionRef)
	if err != nil {
		return nil, err
	}
	model, modelErr := decodeOptionalString(target.Model, true)
	effort, effortErr := decodeOptionalString(target.Effort, true)
	if modelErr != nil || effortErr != nil {
		return nil, errInvalidRPCParams
	}
	options := resource.SessionHandoffTarget{RuntimeRef: target.RuntimeRef.Name, Model: model, Effort: effort}
	return func(ctx context.Context) (any, error) {
		result, err := c.api.HandoffSessionV7(ctx, ref, options)
		if err != nil {
			return nil, err
		}
		return rpcwire.SessionHandoffV7{Session: rpcwire.NewSessionV7(result.Session), Warnings: result.Warnings}, nil
	}, nil
}

func decodeSessionV7Resume(raw *json.RawMessage) (resource.SessionRef, resource.SessionResumeV7, error) {
	var params struct {
		sessionRefV7Params
		SystemPrompt       json.RawMessage `json:"systemPrompt"`
		CredentialRotation json.RawMessage `json:"credentialRotation"`
	}
	var options resource.SessionResumeV7
	if decodeFixedObject(raw, &params) != nil {
		return resource.SessionRef{}, options, errInvalidRPCParams
	}
	ref, err := decodeSessionV7Ref(params.SessionRef)
	if err != nil {
		return resource.SessionRef{}, options, err
	}
	if len(params.SystemPrompt) != 0 {
		prompt, err := decodeSessionSystemPrompt(params.SystemPrompt)
		if err != nil || strings.ContainsRune(prompt, 0) {
			return resource.SessionRef{}, options, errInvalidRPCParams
		}
		options.SystemPrompt = &prompt
	}
	if len(params.CredentialRotation) != 0 {
		var rotation resource.CredentialRotationV7
		if ref.NativeID != "" || options.SystemPrompt != nil || decodeFixedObject(&params.CredentialRotation, &rotation) != nil ||
			rotation.ResourceVersion == "" || rotation.PreviousPath == "" ||
			rotation.Previous.ID == "" || rotation.Previous.Generation < 1 ||
			rotation.Next.ID == "" || rotation.Next.Generation < 1 {
			return resource.SessionRef{}, options, errInvalidRPCParams
		}
		options.CredentialRotation = &rotation
	}
	return ref, options, nil
}

func decodeSessionV7Ref(raw json.RawMessage) (resource.SessionRef, error) {
	var fields struct {
		Namespace json.RawMessage `json:"namespace"`
		Name      json.RawMessage `json:"name"`
		SessionID json.RawMessage `json:"sessionId"`
	}
	if decodeFixedObject(&raw, &fields) != nil {
		return resource.SessionRef{}, errInvalidRPCParams
	}
	if len(fields.SessionID) != 0 {
		nativeID, err := decodeNonemptyString(fields.SessionID)
		if err != nil || resource.ValidateSessionID(nativeID) != nil || len(fields.Namespace) != 0 || len(fields.Name) != 0 {
			return resource.SessionRef{}, errInvalidRPCParams
		}
		return resource.SessionRef{NativeID: nativeID}, nil
	}
	namespace, nsErr := decodeNonemptyString(fields.Namespace)
	name, nameErr := decodeNonemptyString(fields.Name)
	if nsErr != nil || nameErr != nil {
		return resource.SessionRef{}, errInvalidRPCParams
	}
	return resource.SessionRef{Namespace: namespace, Name: name}, nil
}

func decodeSessionV7Create(raw *json.RawMessage) (resource.Session, error) {
	var params struct {
		Metadata json.RawMessage `json:"metadata"`
		Spec     json.RawMessage `json:"spec"`
	}
	if decodeFixedObject(raw, &params) != nil {
		return resource.Session{}, errInvalidRPCParams
	}
	return decodeSessionV7Definition(params.Metadata, params.Spec)
}

func decodeSessionV7Definition(metadataRaw, specRaw json.RawMessage) (resource.Session, error) {
	var metadataFields objectCreateMetadataRPC
	var spec struct {
		runtime.SessionSpec
		RuntimeRef json.RawMessage `json:"runtimeRef"`
	}
	if decodeFixedObject(&metadataRaw, &metadataFields) != nil || decodeFixedObject(&specRaw, &spec) != nil {
		return resource.Session{}, errInvalidRPCParams
	}
	metadata, err := decodeObjectMetadata(metadataRaw)
	if err != nil {
		return resource.Session{}, err
	}
	var ref rpcwire.RuntimeRef
	if decodeFixedObject(&spec.RuntimeRef, &ref) != nil || ref.Name == "" {
		return resource.Session{}, errInvalidRPCParams
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(specRaw, &fields) != nil || bytes.Equal(fields["config"], []byte("null")) ||
		validateDisableNativeEvents(fields) != nil {
		return resource.Session{}, errInvalidRPCParams
	}
	return resource.Session{
		Metadata: metadata,
		Spec:     resource.SessionSpec{SessionSpec: spec.SessionSpec, RuntimeRef: ref.Name},
	}, nil
}
