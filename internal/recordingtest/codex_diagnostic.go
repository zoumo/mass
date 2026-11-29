package recordingtest

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/runtime"
)

// RunDiagnosticCodexMassSmoke exercises the real Codex connection through a test daemon.
func RunDiagnosticCodexMassSmoke(t *testing.T) {
	t.Helper()
	h := newHarness(t)
	scratch, err := recordingDirectory()
	require.NoError(t, err)
	h.reserveDiagnostic("codex", scratch)
	h.phase = "preflight"
	identity := h.preflight("codex")
	codex, version := identity.Executable, identity.Version
	recordProject := filepath.Join(scratch, "project")
	session := filepath.Join(scratch, "session")
	require.NoError(t, os.MkdirAll(recordProject, 0o700))
	selectedModel := identity.Model
	plan := filepath.Join(scratch, "plan.json")
	writeJSON(t, plan, map[string]any{
		"version": 1, "agentType": "codex", "caseId": "mass-diagnose-codex",
		"driverProfile": "consumer", "project": recordProject, "cliVersion": version, "model": selectedModel,
	})
	h.phase = "testify-prepare"
	prepared := h.prepare(session, "--plan", plan, "record", recordProject)
	cli := filepath.Join(scratch, "codex")
	require.NoError(t, os.Symlink(codex, cli))
	native := filepath.Join(scratch, "native-codex")
	require.NoError(t, os.WriteFile(native, []byte("#!/bin/sh\ncd "+quote(recordProject)+" || exit 1\nexec "+quote(cli)+" -c 'project_root_markers=[]' -c 'project_doc_max_bytes=0' \"$@\"\n"), 0o700))
	wrapper := filepath.Join(scratch, "record-codex")
	require.NoError(t, os.WriteFile(wrapper, []byte("#!/bin/sh\nexec "+quote(h.tool)+" agent record --fixture-dir "+quote(session)+" --cmd "+quote(native)+" -- \"$@\"\n"), 0o700))
	h.phase = "mass-sdk-smoke"
	observed := h.flow(prepared, wrapper, flowCase{
		name: "diagnostic", prompt: prompt, project: recordProject, evidence: scratch, budget: time.Minute,
		sessionConfig: &runtime.InitialSessionConfig{Model: selectedModel},
	})
	require.True(t, observed.Accepted)
	require.NotEmpty(t, observed.Events)
	h.diagnostic.report.Status = "ready"
	h.diagnostic.report.Boundaries["testify_export_strict_replay"] = "not_executed"
	t.Logf("MASS/SDK smoke ready; report=%s/diagnosis.json session=%s model=%s", h.diagnostic.root, session, selectedModel)
}
