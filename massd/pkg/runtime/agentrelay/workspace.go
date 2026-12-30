package agentrelay

import (
	"cmp"
	"os"
	"path/filepath"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/runtime"
)

type LocalWorkspace struct {
	LaunchDir             string
	PinnedLaunchDir       string
	NormalizeLegacyResume bool
}

func ResolveLocalCwd(path string) (string, error) {
	cwd, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", runtime.FailedPrecondition("Local working directory cannot be resolved")
	}
	dir, err := os.Stat(cwd)
	if err != nil || !dir.IsDir() {
		return "", runtime.FailedPrecondition("Local working directory is unavailable")
	}
	return cwd, nil
}

func (workspace *LocalWorkspace) prepare(request runtime.OpenRequest, options *agent.OpenOptions) (string, error) {
	expected := request.ExpectedLocalCwd
	if request.RequireLocalCwd && expected == "" {
		return "", &runtime.OperationError{
			Code: "failed_precondition", Reason: "handoff_workspace_unverified",
			Message: "Session has no verified local working directory",
		}
	}
	unverifiedResume := request.ResumeID != "" && request.LoadID == "" && expected == "" && !workspace.NormalizeLegacyResume
	if unverifiedResume && workspace.LaunchDir == "" {
		return "", nil
	}
	cwd, err := ResolveLocalCwd(cmp.Or(workspace.LaunchDir, options.Cwd))
	if err != nil {
		return "", err
	}
	if (workspace.PinnedLaunchDir != "" && cwd != workspace.PinnedLaunchDir) ||
		(expected != "" && cwd != expected) {
		return "", &runtime.OperationError{
			Code: "conflict", Reason: "local_workspace_mismatch",
			Message: "Effective working directory no longer matches the Session",
		}
	}
	options.Cwd = cwd
	if unverifiedResume {
		return "", nil
	}
	return cwd, nil
}
