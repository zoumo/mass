package entrypoints_test

import (
	"context"

	"github.com/zoumo/mass/massd/pkg/client"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
)

// workflowParams describes existing executable scenario tables; no wire envelope.
type workflowParams struct {
	Force        bool
	Name         string
	Session      resource.SessionRef
	Runtime      *resource.Runtime
	Create       *resource.Session
	Spec         *resource.RuntimeSpec
	RuntimeQuery resource.RuntimeQuery
	SessionQuery resource.SessionQuery
	History      store.HistoryQuery
	Input        runtime.PromptInput
	SystemPrompt *string
	Interaction  string
	Answer       any
}

func workflowHTTP(c *client.Client, ctx context.Context, op string, p workflowParams, out any) error {
	switch op {
	case "runtime.create":
		return c.CreateRuntime(ctx, *p.Runtime, out)
	case "runtime.list":
		return c.ListRuntimes(ctx, p.RuntimeQuery, out)
	case "runtime.get":
		return c.GetRuntime(ctx, p.Name, out)
	case "runtime.update":
		return c.UpdateRuntime(ctx, p.Name, *p.Spec, out)
	case "runtime.start":
		return c.StartRuntime(ctx, p.Name, out)
	case "runtime.stop":
		return c.StopRuntime(ctx, p.Name, out)
	case "runtime.delete":
		return c.DeleteRuntime(ctx, p.Name)
	case "session.create":
		return saveWorkflowResult[rpcwire.SessionV7](out)(c.CreateSessionV7(ctx, *p.Create))
	case "session.list":
		return c.ListSessions(ctx, p.SessionQuery, out)
	case "session.get":
		return saveWorkflowResult[rpcwire.SessionV7](out)(c.GetSessionV7(ctx, p.Session))
	case "session.input":
		receipt, err := c.SendPromptV7(ctx, p.Session, p.Input.WithID(), nil)
		if out != nil {
			*out.(*rpcwire.PromptReceipt) = receipt
		}
		return err
	case "session.resume":
		return saveWorkflowResult[rpcwire.SessionV7](out)(c.ResumeSessionV7(ctx, p.Session, resource.SessionResumeV7{SystemPrompt: p.SystemPrompt}))
	case "session.answer":
		return c.AnswerV7(ctx, fixture.RefV7(p.Session), p.Interaction, p.Answer, out)
	case "session.history":
		return saveWorkflowResult[store.HistoryPage](out)(c.HistoryV7(ctx, p.Session, p.History))
	case "session.cancel":
		return c.CancelV7(ctx, fixture.RefV7(p.Session), out)
	case "session.close":
		return saveWorkflowResult[rpcwire.SessionV7](out)(c.CloseSessionV7(ctx, p.Session, nil))
	}
	return transport.Invalid()
}

func saveWorkflowResult[T any](out any) func(T, error) error {
	if out == nil {
		return fixture.DiscardResult[T]
	}
	return fixture.SaveResult(out.(*T))
}
