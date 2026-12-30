package codex

import (
	"context"

	"github.com/zoumo/agent-sdk-go/agent"
	agentcodex "github.com/zoumo/agent-sdk-go/agent/codex"
	native "github.com/zoumo/agent-sdk-go/client/codex/types"

	"github.com/zoumo/mass/massd/pkg/runtime"
)

func localAttachment(provider *agentcodex.Core) func(context.Context, runtime.OpenRequest, *agent.OpenOptions) error {
	return func(ctx context.Context, request runtime.OpenRequest, options *agent.OpenOptions) error {
		if request.ResumeID != "" && request.LoadID == "" && !request.RecoverHistory {
			client, err := provider.NativeClient()
			if err != nil {
				return runtime.Unavailable("codex_thread_metadata_unavailable")
			}
			response, err := client.ReadThread(ctx, native.ThreadReadParams{ThreadID: request.ResumeID, IncludeTurns: native.Some(false)})
			if err != nil {
				return runtime.Unavailable("codex_thread_metadata_unavailable")
			}
			if response.Thread.ID != request.ResumeID || response.Thread.Cwd != options.Cwd {
				return &runtime.OperationError{
					Code: "conflict", Reason: "codex_resume_directory_mismatch",
					Message: "Saved Codex session does not match the requested working directory",
				}
			}
		}
		return nil
	}
}
