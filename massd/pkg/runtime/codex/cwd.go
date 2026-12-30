package codex

import (
	"context"
	"os"
	"path/filepath"

	"github.com/zoumo/agent-sdk-go/agent"
	agentcodex "github.com/zoumo/agent-sdk-go/agent/codex"
	native "github.com/zoumo/agent-sdk-go/client/codex/types"

	"github.com/zoumo/mass/massd/pkg/runtime"
)

func localAttachment(provider *agentcodex.Core) func(context.Context, runtime.OpenRequest, *agent.OpenOptions) error {
	return func(ctx context.Context, request runtime.OpenRequest, options *agent.OpenOptions) error {
		cwd, err := filepath.EvalSymlinks(options.Cwd)
		if err != nil {
			return runtime.FailedPrecondition("Codex working directory cannot be resolved")
		}
		dir, err := os.Stat(cwd)
		if err != nil || !dir.IsDir() {
			return runtime.FailedPrecondition("Codex working directory is unavailable")
		}
		if request.ResumeID != "" && request.LoadID == "" && !request.RecoverHistory {
			client, err := provider.NativeClient()
			if err != nil {
				return runtime.Unavailable("codex_thread_metadata_unavailable")
			}
			response, err := client.ReadThread(ctx, native.ThreadReadParams{ThreadID: request.ResumeID, IncludeTurns: native.Some(false)})
			if err != nil {
				return runtime.Unavailable("codex_thread_metadata_unavailable")
			}
			if response.Thread.ID != request.ResumeID || response.Thread.Cwd != cwd {
				return &runtime.OperationError{
					Code: "conflict", Reason: "codex_resume_directory_mismatch",
					Message: "Saved Codex session does not match the requested working directory",
				}
			}
		}
		options.Cwd = cwd
		return nil
	}
}
