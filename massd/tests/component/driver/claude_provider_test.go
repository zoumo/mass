package drivercontract_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/internal/massdtest/fixture"
	"github.com/zoumo/mass/internal/testpeer"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/claude"
)

// Synthetic process evidence verifies the SDK bridge, not real Claude/model behavior.
func TestClaudeProviderZeroInputResumeAndExplicitInitialInput(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "claude-provider-peer")
	linkFixture(t, bin, "claude-load-peer")
	work, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	config, evidence := t.TempDir(), filepath.Join(t.TempDir(), "peer.jsonl")
	d, err := (claude.Factory{RecoveryDir: t.TempDir()}).New("provider", runtime.Config{"launch": map[string]any{
		"executable": bin,
		"env":        testpeer.RuntimeEnv(map[string]string{"CLAUDE_CONFIG_DIR": config, "LOAD_EVIDENCE": evidence}),
	}})
	require.NoError(t, err)
	stream, err := d.Events()
	require.NoError(t, err)
	read, cancel := context.WithCancel(context.Background())
	observed, drained := make(chan events.SessionEvent, 128), make(chan struct{})
	go func() {
		defer close(drained)
		for {
			e, nextErr := stream.Next(read)
			if nextErr != nil {
				return
			}
			select {
			case observed <- e.Event:
			case <-read.Done():
				return
			}
		}
	}()
	var active string
	t.Cleanup(func() {
		cleanup, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		if active != "" {
			if closeErr := d.CloseSession(cleanup, active); closeErr != nil {
				t.Errorf("close synthetic session: %v", closeErr)
			}
		}
		if stopErr := d.Stop(cleanup); stopErr != nil {
			t.Errorf("stop synthetic driver: %v", stopErr)
		}
		cancel()
		select {
		case <-drained:
		case <-cleanup.Done():
			t.Error("event reader did not exit")
		}
	})
	_, err = d.Start(fixture.Context(t))
	require.NoError(t, err)
	address, spec := runtime.Address{Namespace: "provider", SessionName: "resume"}, runtime.SessionSpec{Cwd: work}
	opened, err := d.OpenSession(fixture.Context(t), address, spec)
	active = opened.SessionID
	require.NoError(t, err)
	_, err = uuid.Parse(active)
	require.NoError(t, err)
	require.NoError(t, d.CloseSession(fixture.Context(t), active))
	active = ""

	// The native peer does not write transcripts. Supply an owned saved source for
	// the SDK's identity/project preflight rather than bypassing that check.
	key := regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(work, "-")
	dir := filepath.Join(config, "projects", key)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	row, err := json.Marshal(map[string]any{
		"type": "user", "sessionId": opened.SessionID, "cwd": work, "uuid": "saved-user",
		"message": map[string]any{"role": "user", "content": "saved"},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, opened.SessionID+".jsonl"), append(row, '\n'), 0o600))
	resumed, err := d.ResumeSession(fixture.Context(t), opened.SessionID, address, spec)
	active = resumed.SessionID
	require.NoError(t, err)
	require.Equal(t, opened.SessionID, resumed.SessionID)
	require.Nil(t, resumed.InitialInputReceipt)
	require.NoError(t, d.CloseSession(fixture.Context(t), active))
	active = ""
	data, err := os.ReadFile(evidence)
	require.NoError(t, err)
	require.NotContains(t, string(data), `"event":"input"`, "zero-input resume must not dispatch a hidden prompt")

	resumed, err = d.(runtime.ResumptionDriver).ResumeSessionWithInput(fixture.Context(t), opened.SessionID, address, spec, runtime.Input{Content: []events.ContentBlock{events.Text("continue")}})
	active = resumed.SessionID
	require.NoError(t, err)
	require.Equal(t, opened.SessionID, active)
	require.NotNil(t, resumed.InitialInputReceipt)
	require.EqualValues(t, "applied_best_effort", resumed.InitialInputReceipt.Result)
	require.NotEmpty(t, resumed.InitialInputReceipt.Submission)
	messageSeen := false
	for !messageSeen {
		select {
		case e := <-observed:
			if message, ok := e.Payload().(events.AgentMessage); ok {
				require.Equal(t, "live-1:0", message.MessageID)
				require.Equal(t, message.MessageID, e.ItemID)
				require.Equal(t, events.Text("same retained process"), message.Content[0])
				messageSeen = true
			}
		case <-fixture.Context(t).Done():
			t.Fatal("resumed input produced no agent message")
		}
	}
	data, err = os.ReadFile(evidence)
	require.NoError(t, err)
	inputs := 0
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		var record map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &record))
		if record["event"] == "input" {
			inputs++
			require.Equal(t, resumed.InitialInputReceipt.Submission, record["uuid"])
			require.Equal(t, "next", record["priority"])
			require.Equal(t, true, record["shouldQuery"])
		}
	}
	require.Equal(t, 1, inputs, "only the caller's explicit initial input is dispatched")
}
