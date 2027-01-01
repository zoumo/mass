package componentintegration_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
)

func TestClaudeRetainedToolsRejectReuseAfterCompletion(t *testing.T) {
	for _, kind := range []string{"call", "result"} {
		t.Run(kind, func(t *testing.T) {
			call := map[string]any{"type": "tool_use", "id": "tool-1", "name": "Bash", "input": map[string]any{"command": "synthetic"}}
			result := map[string]any{"type": "tool_result", "tool_use_id": "tool-1", "content": "retained output"}
			rows := fixture.ClaudeLoadRows()
			rows[1]["message"] = map[string]any{"role": "assistant", "content": []any{call}}
			rows = append(rows, map[string]any{"type": "user", "uuid": "result-row", "parentUuid": "last", "message": map[string]any{"role": "user", "content": []any{result}}})
			role, block := "assistant", call
			if kind == "result" {
				role, block = "user", result
			}
			rows = append(rows, map[string]any{"type": role, "uuid": "duplicate-row", "parentUuid": "result-row", "message": map[string]any{"role": role, "content": []any{block}}})
			svc, _, cwd, evidence := ticket07HTTP(t, "", rows)
			_, err := claudeImport(t, svc, cwd)
			require.Error(t, err)
			require.NoFileExists(t, evidence)
			ref := resource.SessionRef{NativeID: fixture.ClaudeLoadID}
			_, err = svc.ListHistoryEvents(ref, store.HistoryQuery{})
			require.ErrorIs(t, err, store.ErrNotFound, "a corrupt source publishes no partial history")
		})
	}
}
