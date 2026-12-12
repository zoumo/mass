package drivercontract_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/internal/massdtest/fixture"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/claude"
)

const claudeLiveBlockStateCapacity = 4096

func TestClaudeLiveBlockStateCapacityFailsClosed(t *testing.T) {
	const sessionID = "capacity-session"
	frames := fixture.ClaudePromptFrames(sessionID)
	frames = fixture.AppendServerFrame(frames, map[string]any{
		"type": "stream_event", "session_id": sessionID,
		"event": map[string]any{"type": "message_start", "message": map[string]any{"id": "msg-capacity", "role": "assistant", "content": []any{}}},
	})
	frames = fixture.AppendServerFrame(frames, map[string]any{
		"type": "stream_event", "session_id": sessionID,
		"event": map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}},
	})
	frames = fixture.AppendServerFrame(frames, map[string]any{
		"type": "stream_event", "session_id": sessionID,
		"event": map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": "preview"}},
	})
	frames = fixture.AppendServerFrame(frames, map[string]any{
		"type": "assistant", "session_id": sessionID, "uuid": "capacity-complete",
		"message": map[string]any{"id": "msg-capacity", "role": "assistant", "content": []any{
			map[string]any{"type": "text", "text": "completed", "apiBlockIndex": 0},
		}},
	})
	for index := 1; index < claudeLiveBlockStateCapacity; index++ {
		frames = fixture.AppendServerFrame(frames, map[string]any{
			"type": "stream_event", "session_id": sessionID,
			"event": map[string]any{"type": "content_block_start", "index": index, "content_block": map[string]any{"type": "text", "text": ""}},
		})
	}
	frames = fixture.AppendServerFrame(frames, map[string]any{
		"type": "stream_event", "session_id": sessionID,
		"event": map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": "reopened"}},
	})
	frames = fixture.AppendServerFrame(frames, map[string]any{
		"type": "stream_event", "session_id": sessionID,
		"event": map[string]any{"type": "content_block_start", "index": claudeLiveBlockStateCapacity, "content_block": map[string]any{"type": "text", "text": ""}},
	})
	sub := runClaudeDriverScenario(t, sessionID, frames)
	full := 0
	reopened := false
	requireClaudeObservationFailure(t, sub, "live_block_capacity", func(event events.SessionEvent) {
		switch payload := event.Payload().(type) {
		case events.AgentMessage:
			if payload.MessageID == "msg-capacity:0" {
				full++
			}
		case events.MessageChunk:
			if payload.MessageID == "msg-capacity:0" {
				for _, block := range payload.Content {
					if block.Text != nil && block.Text.Text == "reopened" {
						reopened = true
					}
				}
			}
		}
	})
	require.Equal(t, 1, full)
	require.False(t, reopened, "an evicted completed item must never be reopened by a late chunk")
}

func TestClaudeLiveLaneStateCapacityFailsClosed(t *testing.T) {
	const sessionID = "lane-capacity-session"
	frames := fixture.ClaudePromptFrames(sessionID)
	for index := 0; index <= claudeLiveBlockStateCapacity; index++ {
		frames = fixture.AppendServerFrame(frames, map[string]any{
			"type": "stream_event", "session_id": sessionID, "parent_tool_use_id": "child-" + strconv.Itoa(index),
			"event": map[string]any{"type": "message_start", "message": map[string]any{"id": "msg-lane-" + strconv.Itoa(index), "role": "assistant", "content": []any{}}},
		})
	}
	sub := runClaudeDriverScenario(t, sessionID, frames)
	requireClaudeObservationFailure(t, sub, "live_block_lane_capacity")
}

func TestClaudeLiveAssistantFramesReviseCompletedContent(t *testing.T) {
	const sessionID = "frame-capacity-session"
	frames := fixture.ClaudePromptFrames(sessionID)
	frames = fixture.AppendServerFrame(frames, map[string]any{
		"type": "stream_event", "session_id": sessionID,
		"event": map[string]any{"type": "message_start", "message": map[string]any{"id": "msg-frame", "role": "assistant", "content": []any{}}},
	})
	frames = fixture.AppendServerFrame(frames, map[string]any{
		"type": "assistant", "session_id": sessionID, "uuid": "frame-0",
		"message": map[string]any{"id": "msg-frame", "role": "assistant", "content": []any{
			map[string]any{"type": "text", "text": "first-full", "apiBlockIndex": 0},
		}},
	})
	for index := 1; index < claudeLiveBlockStateCapacity; index++ {
		frames = fixture.AppendServerFrame(frames, map[string]any{
			"type": "assistant", "session_id": sessionID, "uuid": "frame-" + strconv.Itoa(index),
			"message": map[string]any{"id": "msg-frame", "role": "assistant", "content": []any{}},
		})
	}
	frames = fixture.AppendServerFrame(frames, map[string]any{
		"type": "assistant", "session_id": sessionID, "uuid": "frame-0",
		"message": map[string]any{"id": "msg-frame", "role": "assistant", "content": []any{
			map[string]any{"type": "text", "text": "duplicate-full", "apiBlockIndex": 0},
		}},
	})
	frames = fixture.AppendServerFrame(frames, map[string]any{
		"type": "stream_event", "session_id": sessionID,
		"event": map[string]any{"type": "content_block_start", "index": 1, "content_block": map[string]any{"type": "text", "text": ""}},
	})
	frames = fixture.AppendServerFrame(frames, map[string]any{
		"type": "stream_event", "session_id": sessionID,
		"event": map[string]any{"type": "content_block_delta", "index": 1, "delta": map[string]any{"type": "text_delta", "text": "after-duplicate"}},
	})
	frames = fixture.AppendServerFrame(frames, map[string]any{
		"type": "assistant", "session_id": sessionID, "uuid": "frame-overflow",
		"message": map[string]any{"id": "msg-frame", "role": "assistant", "content": []any{}},
	})
	frames = fixture.AppendServerFrame(frames, map[string]any{
		"type": "system", "subtype": "session_state_changed", "session_id": sessionID, "state": "idle",
	})
	sub := runClaudeDriverScenario(t, sessionID, frames)
	duplicateSurvived := false
	fullCount := 0
	duplicateFull := false
	var first events.SessionEvent
	observe := func(event events.SessionEvent) {
		switch payload := event.Payload().(type) {
		case events.AgentMessage:
			if payload.MessageID != "msg-frame:0" {
				return
			}
			fullCount++
			if fullCount == 1 {
				first = event
			} else {
				require.Equal(t, first.ItemID, event.ItemID)
				require.NotEqual(t, first.EventID, event.EventID)
			}
			for _, block := range payload.Content {
				if block.Text != nil && block.Text.Text == "duplicate-full" {
					duplicateFull = true
				}
			}
		case events.MessageChunk:
			if payload.MessageID != "msg-frame:1" {
				return
			}
			for _, block := range payload.Content {
				if block.Text != nil && block.Text.Text == "after-duplicate" {
					duplicateSurvived = true
				}
			}
		}
	}
	diagnostics := 0
	forwardingGaps := 0
	read, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		item, err := sub.Next(read)
		event := item.Event
		require.NoError(t, err)
		observe(event)
		if problem, ok := event.Payload().(events.SessionError); ok {
			if problem.Reason == "native_relationship_gap" {
				fixture.RequireClaudeForwardingGap(t, event)
				forwardingGaps++
			} else {
				require.Equal(t, "assistant_block_reopened", problem.Reason)
				diagnostics++
			}
		}
		if state, ok := event.Payload().(events.StateUpdate); ok && state.State != nil && *state.State == events.Idle {
			break
		}
	}
	require.Zero(t, diagnostics)
	require.Equal(t, 1, forwardingGaps)
	require.True(t, duplicateSurvived, "observation continues after a revision")
	require.Equal(t, 2, fullCount)
	require.True(t, duplicateFull)
}

func TestClaudeLiveToolBlockIdentityConflictFailsClosed(t *testing.T) {
	const sessionID = "tool-identity-session"
	frames := fixture.ClaudePromptFrames(sessionID)
	frames = fixture.AppendServerFrame(frames, map[string]any{
		"type": "stream_event", "session_id": sessionID,
		"event": map[string]any{"type": "message_start", "message": map[string]any{"id": "msg-tool", "role": "assistant", "content": []any{}}},
	})
	for _, id := range []string{"tool-first", "tool-second"} {
		frames = fixture.AppendServerFrame(frames, map[string]any{
			"type": "stream_event", "session_id": sessionID,
			"event": map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "tool_use", "id": id, "name": "Bash", "input": map[string]any{}}},
		})
	}
	sub := runClaudeDriverScenario(t, sessionID, frames)
	requireClaudeObservationFailure(t, sub, "conflicting_tool_block_identity")
}

type claudeDriverObservation struct {
	events.Stream
	observation runtime.SessionObservation
}

func runClaudeDriverScenario(t *testing.T, name string, frames []any) claudeDriverObservation {
	t.Helper()
	scenario := map[string]any{"version": 1, "provenance": "synthetic", "frames": frames}
	for _, value := range frames {
		frame, ok := value.(map[string]any)
		if !ok || frame["direction"] != "server" {
			continue
		}
		data, ok := frame["data"].(map[string]any)
		if ok && data["session_id"] == name {
			data["session_id"] = "claude-session"
		}
	}
	path, work := fixture.WriteNativeScenario(t, scenario)
	driver, err := (claude.Factory{RecoveryDir: t.TempDir()}).New(name, runtime.Config{"launch": map[string]any{"executable": claudeMock, "scenario": path, "contextSampling": runtime.ContextSamplingDisabled}})
	require.NoError(t, err)
	stream, err := driver.Events()
	require.NoError(t, err)
	var opened runtime.DriverSession
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		drained := make(chan struct{})
		go func() {
			defer close(drained)
			for {
				if _, receiveErr := stream.Next(cleanup); receiveErr != nil {
					return
				}
			}
		}()
		if opened.SessionID != "" {
			if closeErr := driver.CloseSession(cleanup, opened.SessionID); closeErr != nil {
				t.Errorf("close owned Claude session: %v", closeErr)
			}
		}
		if stopErr := driver.Stop(cleanup); stopErr != nil {
			t.Errorf("stop owned Claude driver: %v", stopErr)
		}
		cancel()
		<-drained
	})
	_, err = driver.Start(fixture.Context(t))
	require.NoError(t, err)
	opened, err = driver.OpenSession(fixture.Context(t), runtime.Address{Namespace: "default", SessionName: name}, runtime.SessionSpec{Cwd: work})
	require.NoError(t, err)
	_, err = driver.SendPrompt(fixture.Context(t), opened.SessionID, runtime.Input{Content: []events.ContentBlock{events.Text("hello")}})
	require.NoError(t, err)
	return claudeDriverObservation{Stream: stream, observation: opened.Observation}
}

func requireClaudeObservationFailure(t *testing.T, stream claudeDriverObservation, reason string, observe ...func(events.SessionEvent)) {
	t.Helper()
	require.NotNil(t, stream.observation)
	read, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	watcherDone := make(chan struct{})
	defer func() {
		cancel()
		select {
		case <-watcherDone:
		case <-time.After(time.Second):
			t.Error("Claude observation watcher cleanup did not finish")
		}
	}()
	go func() {
		defer close(watcherDone)
		select {
		case <-stream.observation.Done():
			cancel()
		case <-read.Done():
		}
	}()
	for {
		item, err := stream.Next(read)
		event := item.Event
		if err != nil {
			require.ErrorIs(t, err, context.Canceled, "the shared stream must remain open after one observation fails")
			var operation *runtime.OperationError
			require.ErrorAs(t, stream.observation.Err(), &operation)
			require.Equal(t, reason, operation.Reason)
			break
		}
		for _, observe := range observe {
			observe(event)
		}
		if payload, ok := event.Payload().(events.StateUpdate); ok && payload.State != nil && *payload.State == events.Idle {
			t.Fatal("native observation failure reached idle")
		}
	}
	healthy, stop := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer stop()
	_, err := stream.Next(healthy)
	require.ErrorIs(t, err, context.DeadlineExceeded, "session failure must not terminate the shared Driver stream")
}
