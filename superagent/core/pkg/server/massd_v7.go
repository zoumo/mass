package server

import (
	"context"
	"errors"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

type coreMASS struct{ *client.Client }

func sessionSnapshot(snapshot rpcwire.SessionV7) resource.Session {
	meta, spec, status := snapshot.Metadata, snapshot.Spec, snapshot.Status
	session := resource.Session{
		Metadata: resource.Metadata{
			Namespace: meta.Namespace, Name: meta.Name,
			CreatedAt: meta.CreatedAt, Generation: meta.Generation, ResourceVersion: meta.ResourceVersion,
			Annotations: meta.Annotations, Labels: meta.Labels,
		},
		Spec: resource.SessionSpec{SessionSpec: spec.SessionSpec, Archived: spec.Archived, RuntimeRef: spec.RuntimeRef.Name},
		Status: resource.SessionStatus{
			NativeID: status.Agent.SessionID, State: status.State,
			LastWorkState: status.LastWorkState, Reason: status.Reason, AppliedGeneration: status.AppliedGeneration,
			RuntimeGeneration: status.RuntimeGeneration, Capabilities: status.Capabilities,
			ContextUsage: status.ContextUsage, TokenUsage: status.TokenUsage,
		},
	}
	if status.EffectiveTools != nil {
		session.Status.EffectiveTools = &agent.EffectiveTools{
			Elicitation: status.EffectiveTools.Elicitation, RestrictLocal: status.EffectiveTools.RestrictLocal,
		}
	}
	return session
}

func captureSession(snapshot rpcwire.SessionV7, err error, out *resource.Session) error {
	if err != nil {
		return err
	}
	if snapshot.Status.Agent.RuntimeRef.Name == "" || snapshot.Status.Agent.RuntimeRef.Name != snapshot.Spec.RuntimeRef.Name {
		return &runtime.OperationError{Code: "outcome_unknown", Reason: "session_target_unconfirmed"}
	}
	if out != nil {
		*out = sessionSnapshot(snapshot)
	}
	return nil
}

func (c *coreMASS) CreateSession(ctx context.Context, session resource.Session, out *resource.Session) error {
	snapshot, err := c.CreateSessionV7(ctx, session)
	return captureSession(snapshot, err, out)
}

func (c *coreMASS) GetSession(ctx context.Context, ref resource.SessionRef, out *resource.Session) error {
	snapshot, err := c.GetSessionV7(ctx, ref)
	return captureSession(snapshot, err, out)
}

func (c *coreMASS) ResumeSession(ctx context.Context, ref resource.SessionRef, out *resource.Session) error {
	snapshot, err := c.ResumeSessionV7(ctx, ref, resource.SessionResumeV7{})
	return captureSession(snapshot, err, out)
}

func (c *coreMASS) CloseSession(ctx context.Context, ref resource.SessionRef, out *resource.Session) error {
	return c.CloseSessionWithPrecondition(ctx, ref, "", out)
}

func (c *coreMASS) CloseSessionWithPrecondition(ctx context.Context, ref resource.SessionRef, version string, out *resource.Session) error {
	var expected *resource.SessionClosePrecondition
	if version != "" {
		expected = &resource.SessionClosePrecondition{ResourceVersion: version}
	}
	snapshot, err := c.CloseSessionV7(ctx, ref, expected)
	return captureSession(snapshot, err, out)
}

func (c *coreMASS) ArchiveSession(ctx context.Context, ref resource.SessionRef, out *resource.Session) error {
	snapshot, err := c.ArchiveSessionV7(ctx, ref)
	return captureSession(snapshot, err, out)
}

func (c *coreMASS) UnarchiveSession(ctx context.Context, ref resource.SessionRef, out *resource.Session) error {
	snapshot, err := c.UnarchiveSessionV7(ctx, ref)
	return captureSession(snapshot, err, out)
}

func (c *coreMASS) History(ctx context.Context, ref resource.SessionRef, query store.HistoryQuery, out *store.HistoryPage) error {
	page, err := c.HistoryV7(ctx, ref, query)
	*out = page
	return err
}

func (c *coreMASS) SubscribeChat(ctx context.Context, ref resource.SessionRef) (*client.Subscription, error) {
	return c.SubscribeChatV7(ctx, ref)
}

func (c *coreMASS) SubscribeBusiness(ctx context.Context, ref resource.SessionRef) (*client.Subscription, error) {
	return c.SubscribeBusinessV7(ctx, ref)
}

func (c *coreMASS) GetRuntime(ctx context.Context, name string, out *resource.Runtime) error {
	return c.RuntimeV7().GetRuntime(ctx, name, out)
}

func (c *coreMASS) StopRuntime(ctx context.Context, name string, out *resource.Runtime) error {
	return c.RuntimeV7().StopRuntime(ctx, name, out)
}

func (c *coreMASS) ListRuntimes(ctx context.Context, query resource.RuntimeQuery, out *[]resource.Runtime) error {
	page := resource.PageRequest{Limit: 100}
	var items []resource.Runtime
	for {
		var result resource.RuntimePage
		if err := c.RuntimeV7().ListRuntimePage(ctx, query, page, &result); err != nil {
			return err
		}
		items = append(items, result.Items...)
		if result.Next == "" {
			*out = items
			return nil
		}
		if result.Next == page.After {
			return runtime.Unavailable("runtime_pagination_stalled")
		}
		page.After = result.Next
	}
}

func (c *coreMASS) prompt(ctx context.Context, snapshot resource.Session, input runtime.Input) (rpcwire.PromptReceipt, error) {
	ref := resource.SessionRef{Namespace: snapshot.Metadata.Namespace, Name: snapshot.Metadata.Name}
	if snapshot.Status.NativeID == "" || snapshot.Spec.RuntimeRef == "" {
		return rpcwire.PromptReceipt{}, runtime.FailedPrecondition("Session native target is unconfirmed")
	}
	receipt, err := c.SendPromptV7(ctx, ref, input, &rpcwire.PromptPrecondition{
		Namespace: ref.Namespace, Name: ref.Name,
		Agent: rpcwire.SessionAgentV7{RuntimeRef: rpcwire.RuntimeRef{Name: snapshot.Spec.RuntimeRef}, SessionID: snapshot.Status.NativeID},
	})
	if err == nil && (receipt.Evidence.Sent != rpcwire.EvidenceYes || receipt.Evidence.Accepted != rpcwire.EvidenceYes) {
		err = &runtime.OperationError{Code: "outcome_unknown", Reason: "prompt_acceptance_unconfirmed", Message: "Prompt acceptance could not be confirmed"}
	}
	return receipt, err
}

func acceptance(evidence rpcwire.DispatchEvidence) runtime.Acceptance {
	read := func(value rpcwire.EvidenceValue) *bool {
		switch value {
		case rpcwire.EvidenceYes:
			return new(true)
		case rpcwire.EvidenceNo:
			return new(false)
		default:
			return nil
		}
	}
	return runtime.Acceptance{Sent: read(evidence.Sent), NativeAccepted: read(evidence.Accepted)}
}

func errorReceipt[T any](err error, fallback T) T {
	if failure, ok := errors.AsType[*client.ReceiptError](err); ok {
		if receipt, ok := failure.Receipt.(*T); ok {
			return *receipt
		}
	}
	return fallback
}

func wireRef(ref resource.SessionRef) rpcwire.SessionRefV7 {
	return rpcwire.SessionRefV7{Namespace: ref.Namespace, Name: ref.Name, SessionID: ref.NativeID}
}

func (c *coreMASS) Inject(ctx context.Context, ref resource.SessionRef, content []events.ContentBlock) (rpcwire.InjectReceipt, error) {
	var receipt rpcwire.InjectReceipt
	err := c.InjectV7(ctx, wireRef(ref), content, &receipt)
	return errorReceipt(err, receipt), err
}

func (c *coreMASS) Cancel(ctx context.Context, ref resource.SessionRef, out *runtime.CancelReceipt) error {
	var receipt rpcwire.CancelReceipt
	err := c.CancelV7(ctx, wireRef(ref), &receipt)
	receipt = errorReceipt(err, receipt)
	*out = runtime.CancelReceipt{Acceptance: acceptance(receipt.Evidence), Result: receipt.Result}
	return err
}

func (c *coreMASS) SetSessionConfig(ctx context.Context, ref resource.SessionRef, change runtime.ConfigChange, out *resource.ConfigUpdated) error {
	var result rpcwire.ConfigUpdatedV7
	err := c.SetSessionConfigV7(ctx, wireRef(ref), change, &result)
	receipt := errorReceipt(err, result.Receipt)
	out.Receipt = runtime.ConfigReceipt{
		Change: receipt.Change, Acceptance: acceptance(receipt.Evidence),
		Persistence: receipt.Persistence, Skipped: receipt.Skipped,
	}
	return captureSession(result.Session, err, &out.Session)
}
