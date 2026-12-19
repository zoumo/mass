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

	"github.com/zoumo/mass/superagent/integration/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/claude"
)

// Synthetic process evidence verifies the SDK bridge, not real Claude/model behavior.
func drainSession(stream events.Stream) {
	for {
		if _, err := stream.Next(context.Background()); err != nil {
			return
		}
	}
}

func TestClaudeProviderZeroInputResumeAndExplicitInitialInput(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "claude-provider-peer")
	linkFixture(t, bin, "claude-load-peer")
	work, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	config, evidence := t.TempDir(), filepath.Join(t.TempDir(), "peer.jsonl")
	d, err := (claude.Factory{}).New("provider", runtime.Config{"launch": map[string]any{
		"executable": bin,
		"env":        testpeer.RuntimeEnv(map[string]string{"CLAUDE_CONFIG_DIR": config, "LOAD_EVIDENCE": evidence}),
	}})
	require.NoError(t, err)
	var session runtime.Session
	var active string
	t.Cleanup(func() {
		cleanup, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		if active != "" {
			if closeErr := session.Close(cleanup); closeErr != nil {
				t.Errorf("close synthetic session: %v", closeErr)
			}
		}
		if stopErr := d.Stop(cleanup); stopErr != nil {
			t.Errorf("stop synthetic driver: %v", stopErr)
		}
	})
	_, err = d.Start(fixture.Context(t))
	require.NoError(t, err)
	address, spec := runtime.Address{Namespace: "provider", SessionName: "resume"}, runtime.SessionSpec{Cwd: work}
	session = d.NewSession(address)
	go drainSession(session.Events())
	opened, err := session.Open(fixture.Context(t), runtime.OpenRequest{Spec: spec})
	active = opened.SessionID
	require.NoError(t, err)
	_, err = uuid.Parse(active)
	require.NoError(t, err)
	require.NoError(t, session.Close(fixture.Context(t)))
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
	session = d.NewSession(address)
	go drainSession(session.Events())
	resumed, err := session.Open(fixture.Context(t), runtime.OpenRequest{ResumeID: opened.SessionID, Spec: spec})
	active = resumed.SessionID
	require.NoError(t, err)
	require.Equal(t, opened.SessionID, resumed.SessionID)
	require.Nil(t, resumed.InitialInputReceipt)
	require.NoError(t, session.Close(fixture.Context(t)))
	active = ""
	data, err := os.ReadFile(evidence)
	require.NoError(t, err)
	require.NotContains(t, string(data), `"event":"input"`, "zero-input resume must not dispatch a hidden prompt")

	session = d.NewSession(address)
	observed := make(chan events.SessionEvent, 128)
	go func(stream events.Stream) {
		for {
			item, err := stream.Next(context.Background())
			if err != nil {
				return
			}
			observed <- item.Event
		}
	}(session.Events())
	resumed, err = session.Open(fixture.Context(t), runtime.OpenRequest{ResumeID: opened.SessionID, Spec: spec})
	active = resumed.SessionID
	require.NoError(t, err)
	require.Equal(t, opened.SessionID, active)
	require.Nil(t, resumed.InitialInputReceipt)
	receipt, err := session.SendPrompt(fixture.Context(t), runtime.Input{Content: []events.ContentBlock{events.Text("continue")}})
	require.NoError(t, err)
	require.EqualValues(t, "applied", receipt.Result)
	require.NotEmpty(t, receipt.Submission)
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
			require.Equal(t, receipt.Submission, record["uuid"])
			require.Equal(t, "next", record["priority"])
			require.Equal(t, true, record["shouldQuery"])
		}
	}
	require.Equal(t, 1, inputs, "only the caller's explicit initial input is dispatched")
}
