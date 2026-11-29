package fixture

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const ClaudeLoadID = "11111111-1111-4111-8111-111111111111"

func ClaudeLoadRows() []map[string]any {
	return []map[string]any{
		{"type": "user", "uuid": "first", "parentUuid": nil, "message": map[string]any{"role": "user", "content": "first retained"}},
		{"type": "assistant", "uuid": "last", "parentUuid": "first", "message": map[string]any{"id": "answer", "role": "assistant", "content": []any{map[string]any{"type": "text", "text": "last retained"}}}},
	}
}

type NativeCall struct {
	Method string         `json:"method"`
	Params map[string]any `json:"params"`
	PID    int            `json:"pid"`
}

func ReadNativeCalls(t *testing.T, path string) []NativeCall {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	var calls []NativeCall
	for line := range strings.SplitSeq(strings.TrimSpace(string(b)), "\n") {
		var call NativeCall
		require.NoError(t, json.Unmarshal([]byte(line), &call))
		calls = append(calls, call)
	}
	return calls
}

// The SDK validates saved native identity before starting a resume process.
// These constructed rows are protocol fixtures, never recorded Agent evidence.
func PrepareClaudeSavedSession(t *testing.T, config, cwd, id string) {
	t.Helper()
	project := filepath.Join(config, "projects", regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(cwd, "-"))
	require.NoError(t, os.MkdirAll(project, 0o700))
	var data bytes.Buffer
	encoder := json.NewEncoder(&data)
	for _, row := range ClaudeLoadRows() {
		row["sessionId"] = id
		row["cwd"] = cwd
		require.NoError(t, encoder.Encode(row))
	}
	require.NoError(t, os.WriteFile(filepath.Join(project, id+".jsonl"), data.Bytes(), 0o600))
}

func ReplaceClaudeScenarioSessionID(t *testing.T, path, id string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	out := filepath.Join(t.TempDir(), "native-session-scenario.json")
	require.NoError(t, os.WriteFile(out, []byte(strings.ReplaceAll(string(data), `"claude-session"`, `"`+id+`"`)), 0o600))
	return out
}
