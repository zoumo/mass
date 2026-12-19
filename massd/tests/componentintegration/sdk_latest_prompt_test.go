package componentintegration_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/integration/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/massdtest/runtimefixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/claude"
)

func TestLatestSDKClaudeAdditionalPromptOpenResumeAndLoad(t *testing.T) {
	const preflightID = "11111111-1111-4111-8111-111111111111"
	bin := filepath.Join(t.TempDir(), "claude-prompt-peer")
	linkFixture(t, bin, "claude-load-peer")
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	config := t.TempDir()
	evidence := filepath.Join(t.TempDir(), "argv.jsonl")
	core, err := (claude.Factory{}).New("agent", runtime.Config{"launch": map[string]any{
		"executable": bin, "env": testpeer.RuntimeEnv(map[string]string{"CLAUDE_CONFIG_DIR": config, "LOAD_EVIDENCE": evidence}),
	}})
	require.NoError(t, err)
	driver := runtimefixture.Start(t, core)
	_, err = driver.Start(fixture.Context(t))
	require.NoError(t, err)
	address := runtime.Address{Namespace: "one", SessionName: "prompt"}
	spec := runtime.SessionSpec{Cwd: cwd, SystemPrompt: "Append instructions.\n保留默认提示词。"}
	for i, invalid := range []struct{ prompt, reason string }{{string([]byte{0xff}), "additional_system_prompt_invalid_utf8"}, {"bad\x00prompt", "additional_system_prompt_contains_nul"}} {
		bad := spec
		bad.SystemPrompt = invalid.prompt
		rejected, err := driver.Open(fixture.Context(t), address, runtime.OpenRequest{Spec: bad})
		require.Empty(t, rejected.SessionID)
		assertPromptValidation(t, err, invalid.reason)
		require.ErrorIs(t, err, runtime.ErrResourcesReleased)
		rejected, err = driver.Open(fixture.Context(t), address, runtime.OpenRequest{ResumeID: preflightID, Spec: bad})
		require.Empty(t, rejected.SessionID)
		assertPromptValidation(t, err, invalid.reason)
		require.ErrorIs(t, err, runtime.ErrResourcesReleased)
		invalidID := fmt.Sprintf("invalid-%d", i)

		_, err = driver.Open(fixture.Context(t), address, runtime.OpenRequest{ResumeID: invalidID, Spec: bad, LoadID: "invalid-load"})
		assertPromptValidation(t, err, invalid.reason)
	}
	extra := spec
	extra.AdditionalDirs = []string{"/extra"}
	rejected, err := driver.Open(fixture.Context(t), address, runtime.OpenRequest{Spec: extra})
	require.Empty(t, rejected.SessionID)
	var unsupported *runtime.OperationError
	require.ErrorAs(t, err, &unsupported)
	require.Equal(t, "additional_dirs_unsupported", unsupported.Reason)
	rejected, err = driver.Open(fixture.Context(t), address, runtime.OpenRequest{ResumeID: preflightID, Spec: extra})
	require.Empty(t, rejected.SessionID)
	require.ErrorAs(t, err, &unsupported)
	require.Equal(t, "additional_dirs_unsupported", unsupported.Reason)

	_, err = driver.Open(fixture.Context(t), address, runtime.OpenRequest{ResumeID: "invalid-dirs", Spec: extra, LoadID: "invalid-dirs-load"})
	require.ErrorAs(t, err, &unsupported)
	require.Equal(t, "additional_dirs_unsupported", unsupported.Reason)
	require.NoFileExists(t, evidence, "invalid prompt cannot launch the native CLI")
	opened, err := driver.Open(fixture.Context(t), address, runtime.OpenRequest{Spec: spec})
	require.NoError(t, err)
	_, err = uuid.Parse(opened.SessionID)
	require.NoError(t, err)
	id := opened.SessionID
	fixture.PrepareClaudeSavedSession(t, config, cwd, id)
	require.NoError(t, driver.Current.Close(fixture.Context(t)))
	for range 2 {
		opened, err = driver.Open(fixture.Context(t), address, runtime.OpenRequest{ResumeID: id, Spec: spec})
		require.NoError(t, err)
		require.Equal(t, id, opened.SessionID)
		require.NoError(t, driver.Current.Close(fixture.Context(t)))
	}
	_, err = driver.Open(fixture.Context(t), address, runtime.OpenRequest{ResumeID: id, Spec: spec, LoadID: "prompt-load"})
	require.NoError(t, err)
	require.NoError(t, driver.Current.Close(fixture.Context(t)))
	data, err := os.ReadFile(evidence)
	require.NoError(t, err)
	opens := 0
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		var record struct {
			Event string   `json:"event"`
			Args  []string `json:"args"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &record))
		if record.Event != "opened" {
			continue
		}
		opens++
		require.Contains(t, record.Args, "--append-system-prompt="+spec.SystemPrompt)
		require.NotContains(t, record.Args, "--system-prompt="+spec.SystemPrompt)
		if opens > 1 {
			require.Contains(t, record.Args, "--resume="+id)
		}
	}
	require.Equal(t, 4, opens, "open, two independent resumes, and load must repeat the full prompt")
}

func assertPromptValidation(t *testing.T, err error, reason string) {
	t.Helper()
	var public *runtime.OperationError
	require.ErrorAs(t, err, &public)
	require.Equal(t, "invalid_argument", public.Code)
	require.Equal(t, reason, public.Reason)
}
