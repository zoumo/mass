package client

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func (c *Client) GetSessionV7(ctx context.Context, ref resource.SessionRef) (rpcwire.SessionV7, error) {
	return c.sessionSnapshotV7(ctx, "session/get", ref, nil, false)
}

func (c *Client) UnarchiveSessionV7(ctx context.Context, ref resource.SessionRef) (rpcwire.SessionV7, error) {
	return c.sessionSnapshotV7(ctx, "session/unarchive", ref, nil, false)
}

func (c *Client) ArchiveSessionV7(ctx context.Context, ref resource.SessionRef) (rpcwire.SessionV7, error) {
	return c.sessionSnapshotV7(ctx, "session/archive", ref, nil, true)
}

func (c *Client) CloseSessionV7(ctx context.Context, ref resource.SessionRef, precondition *resource.SessionClosePrecondition) (rpcwire.SessionV7, error) {
	return c.sessionSnapshotV7(ctx, "session/close", ref, precondition, true)
}

func (c *Client) sessionSnapshotV7(ctx context.Context, method string, ref resource.SessionRef, precondition *resource.SessionClosePrecondition, work bool) (rpcwire.SessionV7, error) {
	target, err := encodeSessionRefV7(ref)
	if err != nil {
		return rpcwire.SessionV7{}, err
	}
	params := struct {
		SessionRef   sessionRefV7                       `json:"sessionRef"`
		Precondition *resource.SessionClosePrecondition `json:"precondition,omitempty"`
	}{target, precondition}
	var snapshot rpcwire.SessionV7
	if err := c.callWith(ctx, method, params, &snapshot, work, nil); err != nil {
		return rpcwire.SessionV7{}, err
	}
	if snapshot.Metadata.Namespace == "" || snapshot.Metadata.Name == "" ||
		ref.Name != "" && (snapshot.Metadata.Namespace != ref.Namespace || snapshot.Metadata.Name != ref.Name) ||
		ref.NativeID != "" && snapshot.Status.Agent.SessionID != ref.NativeID {
		return rpcwire.SessionV7{}, unconfirmedWork()
	}
	return snapshot, nil
}

type sessionRefV7 struct {
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name,omitempty"`
	SessionID string `json:"sessionId,omitempty"`
}

func encodeSessionRefV7(ref resource.SessionRef) (sessionRefV7, error) {
	if ref.SessionID != "" {
		return sessionRefV7{}, invalid()
	}
	if ref.NativeID != "" {
		if ref.Namespace != "" || ref.Name != "" || resource.ValidateSessionID(ref.NativeID) != nil {
			return sessionRefV7{}, invalid()
		}
		return sessionRefV7{SessionID: ref.NativeID}, nil
	}
	if !validSegment(ref.Namespace) || !validSegment(ref.Name) {
		return sessionRefV7{}, invalid()
	}
	return sessionRefV7{Namespace: ref.Namespace, Name: ref.Name}, nil
}

// CreateSessionV7 uses the isolated v7 method binding without changing the handshake.
func (c *Client) CreateSessionV7(ctx context.Context, session resource.Session) (rpcwire.SessionV7, error) {
	return c.defineSessionV7(ctx, session, "")
}

func (c *Client) ImportSessionV7(ctx context.Context, metadata resource.Metadata, spec resource.SessionSpec, nativeID string) (rpcwire.SessionV7, error) {
	if resource.ValidateSessionID(nativeID) != nil {
		return rpcwire.SessionV7{}, invalid()
	}
	return c.defineSessionV7(ctx, resource.Session{Metadata: metadata, Spec: spec}, nativeID)
}

func (c *Client) defineSessionV7(ctx context.Context, session resource.Session, nativeID string) (rpcwire.SessionV7, error) {
	if validateSessionCreate(session.Metadata, session.Spec) != nil ||
		!validSegment(session.Metadata.Name) || !validSegment(session.Metadata.Namespace) || !validSegment(session.Spec.RuntimeRef) {
		return rpcwire.SessionV7{}, invalid()
	}
	params := struct {
		Metadata  objectCreateMetadata `json:"metadata"`
		SessionID string               `json:"sessionId,omitempty"`
		Spec      struct {
			runtime.SessionSpec
			RuntimeRef rpcwire.RuntimeRef `json:"runtimeRef"`
		} `json:"spec"`
	}{Metadata: createMetadata(session.Metadata), SessionID: nativeID}
	params.Spec.SessionSpec = session.Spec.SessionSpec
	params.Spec.RuntimeRef.Name = session.Spec.RuntimeRef
	var result rpcwire.SessionV7
	method := "session/create"
	if nativeID != "" {
		method = "session/import"
	}
	if err := c.callWork(ctx, method, params, &result); err != nil {
		return rpcwire.SessionV7{}, err
	}
	if result.Metadata.Name != session.Metadata.Name || result.Metadata.Namespace != session.Metadata.Namespace ||
		result.Status.Agent.RuntimeRef != params.Spec.RuntimeRef || resource.ValidateSessionID(result.Status.Agent.SessionID) != nil ||
		nativeID != "" && (result.Status.Agent.SessionID != nativeID || result.Status.State != "offline") {
		return rpcwire.SessionV7{}, unconfirmedWork()
	}
	return result, nil
}

func (c *Client) ResumeSessionV7(ctx context.Context, ref resource.SessionRef, options resource.SessionResumeV7) (rpcwire.SessionV7, error) {
	target, err := encodeSessionRefV7(ref)
	if err != nil {
		return rpcwire.SessionV7{}, err
	}
	if options.CredentialRotation != nil && (ref.NativeID != "" || options.SystemPrompt != nil) ||
		options.SystemPrompt != nil && (!utf8.ValidString(*options.SystemPrompt) || strings.ContainsRune(*options.SystemPrompt, 0)) {
		return rpcwire.SessionV7{}, invalid()
	}
	params := struct {
		SessionRef sessionRefV7 `json:"sessionRef"`
		resource.SessionResumeV7
	}{SessionRef: target, SessionResumeV7: options}
	var result rpcwire.SessionV7
	if err := c.callWork(ctx, "session/resume", params, &result); err != nil {
		return rpcwire.SessionV7{}, err
	}
	if !validSegment(result.Metadata.Name) || !validSegment(result.Metadata.Namespace) ||
		!validSegment(result.Status.Agent.RuntimeRef.Name) || resource.ValidateSessionID(result.Status.Agent.SessionID) != nil ||
		ref.NativeID != "" && ref.NativeID != result.Status.Agent.SessionID ||
		ref.NativeID == "" && (ref.Name != result.Metadata.Name || ref.Namespace != result.Metadata.Namespace) {
		return rpcwire.SessionV7{}, unconfirmedWork()
	}
	return result, nil
}

func (c *Client) HandoffSessionV7(ctx context.Context, ref resource.SessionRef, target resource.SessionHandoffTarget) (rpcwire.SessionHandoffV7, error) {
	sessionRef, err := encodeSessionRefV7(ref)
	if err != nil || !validSegment(target.RuntimeRef) ||
		(&runtime.InitialSessionConfig{Model: target.Model, Effort: target.Effort}).Validate() != nil {
		return rpcwire.SessionHandoffV7{}, invalid()
	}
	var params struct {
		SessionRef sessionRefV7 `json:"sessionRef"`
		Target     struct {
			RuntimeRef rpcwire.RuntimeRef `json:"runtimeRef"`
			Model      string             `json:"model,omitempty"`
			Effort     string             `json:"effort,omitempty"`
		} `json:"target"`
	}
	params.SessionRef = sessionRef
	params.Target.RuntimeRef.Name, params.Target.Model, params.Target.Effort = target.RuntimeRef, target.Model, target.Effort
	var result rpcwire.SessionHandoffV7
	if err := c.callWork(ctx, "session/handoff", params, &result); err != nil {
		return rpcwire.SessionHandoffV7{}, err
	}
	session := result.Session
	if !validSegment(session.Metadata.Name) || !validSegment(session.Metadata.Namespace) ||
		session.Status.Agent.RuntimeRef != params.Target.RuntimeRef || session.Spec.RuntimeRef != params.Target.RuntimeRef ||
		resource.ValidateSessionID(session.Status.Agent.SessionID) != nil || ref.NativeID == session.Status.Agent.SessionID ||
		ref.NativeID == "" && (ref.Name != session.Metadata.Name || ref.Namespace != session.Metadata.Namespace) {
		return rpcwire.SessionHandoffV7{}, unconfirmedWork()
	}
	return result, nil
}

func (c *Client) SendPromptV7(ctx context.Context, ref resource.SessionRef, input runtime.Input, expected *rpcwire.PromptPrecondition) (rpcwire.PromptReceipt, error) {
	target, err := encodeSessionRefV7(ref)
	if err != nil {
		return rpcwire.PromptReceipt{}, err
	}
	if err := runtime.ValidateInput(input); err != nil {
		return rpcwire.PromptReceipt{}, err
	}
	params := struct {
		SessionRef   sessionRefV7                `json:"sessionRef"`
		PromptID     string                      `json:"promptId,omitempty"`
		Purpose      string                      `json:"purpose,omitempty"`
		Content      []events.ContentBlock       `json:"content"`
		Precondition *rpcwire.PromptPrecondition `json:"precondition,omitempty"`
	}{target, input.InputID, string(input.Purpose), input.Content, expected}
	var receipt rpcwire.PromptReceipt
	err = c.callWork(ctx, "session/prompt", params, &receipt)
	if !runtime.ValidInputID(receipt.PromptID) || input.InputID != "" && receipt.PromptID != input.InputID ||
		!validEvidence(receipt.Evidence.Sent) || !validEvidence(receipt.Evidence.Accepted) {
		receipt = rpcwire.PromptReceipt{}
		if err == nil {
			err = unconfirmedWork()
		}
	}
	return receipt, err
}

func validEvidence(value rpcwire.EvidenceValue) bool {
	return value == rpcwire.EvidenceYes || value == rpcwire.EvidenceNo || value == rpcwire.EvidenceUnknown
}

// SendPromptFromSessionV7 fences a separate prompt to the ready snapshot. Retain
// the snapshot and input ID for retries; this call never creates or resumes.
func (c *Client) SendPromptFromSessionV7(ctx context.Context, snapshot rpcwire.SessionV7, input runtime.Input) (rpcwire.PromptReceipt, error) {
	if snapshot.Status.State != events.Idle || !validSegment(snapshot.Status.Agent.RuntimeRef.Name) ||
		resource.ValidateSessionID(snapshot.Status.Agent.SessionID) != nil {
		return rpcwire.PromptReceipt{}, runtime.FailedPrecondition("an idle Session snapshot with a native target is required")
	}
	ref := resource.SessionRef{Namespace: snapshot.Metadata.Namespace, Name: snapshot.Metadata.Name}
	return c.SendPromptV7(ctx, ref, input, &rpcwire.PromptPrecondition{
		Namespace: ref.Namespace, Name: ref.Name, Agent: snapshot.Status.Agent,
	})
}
