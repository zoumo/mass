package entrypoints_test

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
)

func (s *entrypointSuite) TestArchiveWhileRunning() {
	t := s.T()
	peer := fixture.NewConfigNativePeer(t, fixtureBinary(t, "live-config-peer"), "codex")
	c := fixture.NewRPCClient(t, s.url, "")
	ctx := fixture.Context(t)
	ref := openConfigDaemonSession(t, c, peer)
	var created resource.Session
	s.Require().NoError(c.GetSession(ctx, ref, &created))
	s.False(created.Spec.Archived)
	named := resource.SessionRef{Namespace: created.Metadata.Namespace, Name: created.Metadata.Name}

	input := runtime.Input{Content: []events.ContentBlock{events.Text("hello")}}
	pending := sendDaemonPrompt(t, c, ref, input)
	call := peer.Next(t)
	s.Require().Equal("turn/start", call.Method)
	const turnID = "turn-archive"
	turn := map[string]any{"id": turnID, "status": "inProgress", "items": []any{}}
	call.Respond(map[string]any{"turn": turn})
	call.Notify("thread/status/changed", map[string]any{"threadId": created.Status.NativeID, "status": map[string]any{"type": "active", "activeFlags": []string{}}})
	call.Notify("turn/started", map[string]any{"threadId": created.Status.NativeID, "turn": turn})
	s.Require().NoError(awaitDaemonPrompt(t, pending).err)

	var running resource.Session
	s.Require().Eventually(func() bool {
		return c.GetSession(ctx, ref, &running) == nil && running.Status.State == events.Running
	}, 2*time.Second, 10*time.Millisecond)

	s.Require().Error(c.ArchiveSession(ctx, ref, nil))
	s.Require().NoError(c.GetSession(ctx, ref, &running))
	s.False(running.Spec.Archived)
	s.Equal(events.Running, running.Status.State)
	const messageID = "archive-final"
	call.Notify("item/completed", map[string]any{
		"threadId": created.Status.NativeID, "turnId": turnID, "completedAtMs": 1,
		"item": map[string]any{"type": "agentMessage", "id": messageID, "text": "committed before archive"},
	})
	finalItem := fixture.MessageItemID("codex", messageID)
	hasMessage := func() bool {
		var page store.HistoryPage
		if err := c.History(ctx, ref, store.HistoryQuery{}, &page); err != nil {
			return false
		}
		return slices.ContainsFunc(page.Events, func(e events.SessionEvent) bool {
			message, ok := e.Payload().(events.AgentMessage)
			return ok && message.MessageID == finalItem
		})
	}
	s.Require().Eventually(hasMessage, 2*time.Second, 10*time.Millisecond)

	var archived resource.Session
	s.call("session.archive", workflowParams{Session: named, Force: true}, &archived)
	s.True(archived.Spec.Archived)
	s.EqualValues("offline", archived.Status.State)
	s.Equal(running.Metadata.Generation, archived.Metadata.Generation)
	s.True(peer.Archived.Load())
	var methods []string
	for _, line := range peer.Trace() {
		var frame struct{ Method string }
		s.Require().NoError(json.Unmarshal([]byte(line), &frame))
		switch frame.Method {
		case "turn/interrupt", "thread/unsubscribe", "thread/archive":
			methods = append(methods, frame.Method)
		}
	}
	s.Equal([]string{"turn/interrupt", "thread/unsubscribe", "thread/archive"}, methods)
	var readback resource.Session
	s.call("session.get", workflowParams{Session: ref}, &readback)
	s.Equal(archived, readback)

	for _, test := range []struct {
		query resource.SessionQuery
		want  []resource.Session
	}{
		{resource.SessionQuery{}, []resource.Session{}},
		{resource.SessionQuery{Archive: resource.SessionArchiveAll}, []resource.Session{archived}},
		{resource.SessionQuery{Archive: resource.SessionArchiveExclude}, []resource.Session{}},
		{resource.SessionQuery{Archive: resource.SessionArchiveOnly, Namespace: named.Namespace, RuntimeRef: "agent", State: "offline"}, []resource.Session{archived}},
		{resource.SessionQuery{Archive: resource.SessionArchiveOnly, Namespace: "other", RuntimeRef: "agent", State: events.Running}, []resource.Session{}},
		{resource.SessionQuery{Archive: resource.SessionArchiveOnly, Namespace: named.Namespace, RuntimeRef: "other", State: events.Running}, []resource.Session{}},
		{resource.SessionQuery{Archive: resource.SessionArchiveOnly, Namespace: named.Namespace, RuntimeRef: "agent", State: events.Running}, []resource.Session{}},
	} {
		var page resource.SessionPage
		s.call("session.list", workflowParams{SessionQuery: test.query}, &page)
		s.Equal(test.want, page.Items, "query: %+v", test.query)
	}

	s.True(hasMessage())

	var closed resource.Session
	s.call("session.close", workflowParams{Session: ref}, &closed)
	s.True(closed.Spec.Archived)
	s.EqualValues("offline", closed.Status.State)

	var stopped resource.Runtime
	s.call("runtime.stop", workflowParams{Name: "agent"}, &stopped)
	s.Require().Equal("stopped", stopped.Status.State)
	err := c.DeleteRuntime(ctx, "agent")
	var problem *runtime.OperationError
	s.Require().ErrorAs(err, &problem)
	s.Equal("conflict", problem.Code)
	s.Equal("operation_rejected", problem.Reason)

	var restored resource.Session
	peer.RejectArchive.Store(true)
	s.call("session.unarchive", workflowParams{Session: ref}, &restored)
	s.False(restored.Spec.Archived)
	s.True(peer.Archived.Load())
	peer.RejectArchive.Store(false)
	var retried resource.Session
	s.call("session.unarchive", workflowParams{Session: ref}, &retried)
	s.Equal(restored, retried)
	s.False(peer.Archived.Load())
	s.Equal(closed.Status, restored.Status)
	var visible resource.SessionPage
	s.call("session.list", workflowParams{}, &visible)
	s.Equal([]resource.Session{restored}, visible.Items)
}

func (s *entrypointSuite) TestArchiveRetryAndResume() {
	t := s.T()
	peer := fixture.NewConfigNativePeer(t, fixtureBinary(t, "live-config-peer"), "codex")
	c := fixture.NewRPCClient(t, s.url, "")
	ctx := fixture.Context(t)
	ref := openConfigDaemonSession(t, c, peer)
	peer.RejectArchive.Store(true)
	var first, again resource.Session
	s.call("session.archive", workflowParams{Session: ref}, &first)
	s.True(first.Spec.Archived)
	s.False(peer.Archived.Load())
	peer.RejectArchive.Store(false)
	s.call("session.archive", workflowParams{Session: ref}, &again)
	s.Equal(first, again)
	s.True(peer.Archived.Load())
	peer.RejectArchive.Store(true)
	s.Require().Error(c.ResumeSession(ctx, ref, nil))
	s.Require().NoError(c.GetSession(ctx, ref, &again))
	s.True(again.Spec.Archived)
	peer.RejectArchive.Store(false)
	s.call("session.resume", workflowParams{Session: ref}, &again)
	s.False(again.Spec.Archived)
	s.False(peer.Archived.Load())
	s.Equal(ref.SessionID, again.Status.SessionID)
	s.call("session.close", workflowParams{Session: ref}, nil)
	peer.Archived.Store(true)
	s.call("session.resume", workflowParams{Session: ref}, &again)
	s.False(peer.Archived.Load())
	s.Equal(ref.SessionID, again.Status.SessionID)
}

func (s *entrypointSuite) TestClaudeArchiveResume() {
	ref, evidence := s.openClaudeContinuity()
	var session resource.Session
	s.call("session.archive", workflowParams{Session: ref}, &session)
	s.True(session.Spec.Archived)
	s.EqualValues("offline", session.Status.State)
	var resumed resource.SessionResumed
	s.call("session.resume", workflowParams{Session: ref, Input: runtime.Input{Content: []events.ContentBlock{events.Text("first")}}}, &resumed)
	s.Require().NotNil(resumed.InitialInputReceipt)
	s.Require().Eventually(func() bool {
		data, err := os.ReadFile(evidence)
		return err == nil && strings.Count(string(data), "\n") == 1 && strings.Contains(string(data), resumed.InitialInputReceipt.Submission)
	}, time.Second, time.Millisecond)
	s.call("session.get", workflowParams{Session: ref}, &session)
	s.False(session.Spec.Archived)
	s.Equal(ref.SessionID, session.Status.SessionID)
}

func (s *entrypointSuite) TestArchiveCloseFailure() {
	t := s.T()
	peer := fixture.NewConfigNativePeer(t, fixtureBinary(t, "live-config-peer"), "codex")
	c := fixture.NewRPCClient(t, s.url, "")
	ref := openConfigDaemonSession(t, c, peer)
	peer.RejectClose.Store(true)
	err := c.ArchiveSessionWithForce(fixture.Context(t), ref, true, nil)
	var failure *runtime.OperationError
	s.Require().ErrorAs(err, &failure)
	s.Equal("session_close_failed", failure.Reason)
	s.NotContains(err.Error(), "SECRET")
	var current resource.Session
	s.call("session.get", workflowParams{Session: ref}, &current)
	s.False(current.Spec.Archived)
	s.False(peer.Archived.Load())
	s.EqualValues("closing", current.Status.State)
}
