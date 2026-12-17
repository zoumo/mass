package entrypoints_test

import (
	"slices"
	"time"

	"github.com/zoumo/mass/internal/massdtest/fixture"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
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
	call.Notify("turn/started", map[string]any{"threadId": ref.SessionID, "turn": turn})
	s.Require().NoError(awaitDaemonPrompt(t, pending).err)

	var running resource.Session
	s.Require().Eventually(func() bool {
		return c.GetSession(ctx, ref, &running) == nil && running.Status.State == events.Running
	}, 2*time.Second, 10*time.Millisecond)

	var archived resource.Session
	s.call("session.archive", workflowParams{Session: named}, &archived)
	s.True(archived.Spec.Archived)
	s.Equal(running.Status, archived.Status)
	s.Equal(running.Spec, archived.Spec)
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
		{resource.SessionQuery{Archive: resource.SessionArchiveOnly, Namespace: named.Namespace, RuntimeRef: "agent", State: events.Running}, []resource.Session{archived}},
		{resource.SessionQuery{Archive: resource.SessionArchiveOnly, Namespace: "other", RuntimeRef: "agent", State: events.Running}, []resource.Session{}},
		{resource.SessionQuery{Archive: resource.SessionArchiveOnly, Namespace: named.Namespace, RuntimeRef: "other", State: events.Running}, []resource.Session{}},
		{resource.SessionQuery{Archive: resource.SessionArchiveOnly, Namespace: named.Namespace, RuntimeRef: "agent", State: "offline"}, []resource.Session{}},
	} {
		var page resource.SessionPage
		s.call("session.list", workflowParams{SessionQuery: test.query}, &page)
		s.Equal(test.want, page.Items, "query: %+v", test.query)
	}

	// The original native turn stays pending until these frames are sent.
	const messageID = "archive-final"
	call.Notify("item/completed", map[string]any{
		"threadId": ref.SessionID, "turnId": turnID, "completedAtMs": 1,
		"item": map[string]any{"type": "agentMessage", "id": messageID, "text": "completed while archived"},
	})
	call.Notify("turn/completed", map[string]any{
		"threadId": ref.SessionID, "turn": map[string]any{"id": turnID, "status": "completed", "items": []any{}},
	})
	s.Require().Eventually(func() bool {
		var completed resource.Session
		return c.GetSession(ctx, ref, &completed) == nil && completed.Spec.Archived && completed.Status.State == events.Idle
	}, 2*time.Second, 10*time.Millisecond)
	finalItem := fixture.MessageItemID("codex", messageID)
	s.Require().Eventually(func() bool {
		var page store.HistoryPage
		if err := c.History(ctx, ref, store.HistoryQuery{}, &page); err != nil {
			return false
		}
		return slices.ContainsFunc(page.Events, func(e events.SessionEvent) bool {
			message, ok := e.Payload().(events.AgentMessage)
			return ok && message.MessageID == finalItem
		})
	}, 2*time.Second, 10*time.Millisecond, "the original work delivered its final event while archived")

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
	s.call("session.unarchive", workflowParams{Session: ref}, &restored)
	s.False(restored.Spec.Archived)
	s.Equal(closed.Status, restored.Status)
	var visible resource.SessionPage
	s.call("session.list", workflowParams{}, &visible)
	s.Equal([]resource.Session{restored}, visible.Items)
}
