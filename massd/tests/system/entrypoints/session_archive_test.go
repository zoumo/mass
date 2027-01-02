package entrypoints_test

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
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
	var created rpcwire.SessionV7
	s.Require().NoError(fixture.SaveResult(&created)(c.GetSessionV7(ctx, ref)))
	s.False(created.Spec.Archived)
	named := resource.SessionRef{Namespace: created.Metadata.Namespace, Name: created.Metadata.Name}

	input := runtime.PromptInput{Content: []events.ContentBlock{events.Text("hello")}}
	pending := sendDaemonPrompt(t, c, ref, input)
	call := peer.Next(t)
	s.Require().Equal("turn/start", call.Method)
	const turnID = "turn-archive"
	turn := map[string]any{"id": turnID, "status": "inProgress", "items": []any{}}
	call.Respond(map[string]any{"turn": turn})
	call.Notify("thread/status/changed", map[string]any{"threadId": created.Status.Agent.SessionID, "status": map[string]any{"type": "active", "activeFlags": []string{}}})
	call.Notify("turn/started", map[string]any{"threadId": created.Status.Agent.SessionID, "turn": turn})
	s.Require().NoError(awaitDaemonPrompt(t, pending).err)

	var running rpcwire.SessionV7
	s.Require().Eventually(func() bool {
		return fixture.SaveResult(&running)(c.GetSessionV7(ctx, ref)) == nil && running.Status.State == events.Running
	}, 2*time.Second, 10*time.Millisecond)

	s.Require().Error(fixture.DiscardResult(c.ArchiveSessionV7(ctx, ref, false)))
	s.Require().NoError(fixture.SaveResult(&running)(c.GetSessionV7(ctx, ref)))
	s.False(running.Spec.Archived)
	s.Equal(events.Running, running.Status.State)
	const messageID = "archive-final"
	call.Notify("item/completed", map[string]any{
		"threadId": created.Status.Agent.SessionID, "turnId": turnID, "completedAtMs": 1,
		"item": map[string]any{"type": "agentMessage", "id": messageID, "text": "committed before archive"},
	})
	finalItem := fixture.MessageItemID("codex", messageID)
	hasMessage := func() bool {
		var page store.HistoryPage
		if err := fixture.SaveResult(&page)(c.HistoryV7(ctx, ref, store.HistoryQuery{})); err != nil {
			return false
		}
		return slices.ContainsFunc(page.Events, func(e events.SessionEvent) bool {
			message, ok := e.Payload().(events.AgentMessage)
			return ok && message.MessageID == finalItem
		})
	}
	s.Require().Eventually(hasMessage, 2*time.Second, 10*time.Millisecond)

	var archived rpcwire.SessionV7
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
	var readback rpcwire.SessionV7
	s.call("session.get", workflowParams{Session: ref}, &readback)
	s.Equal(archived, readback)

	for _, test := range []struct {
		query resource.SessionQuery
		want  []rpcwire.SessionV7
	}{
		{resource.SessionQuery{}, []rpcwire.SessionV7{}},
		{resource.SessionQuery{Archive: resource.SessionArchiveAll}, []rpcwire.SessionV7{archived}},
		{resource.SessionQuery{Archive: resource.SessionArchiveExclude}, []rpcwire.SessionV7{}},
		{resource.SessionQuery{Archive: resource.SessionArchiveOnly, Namespace: named.Namespace, RuntimeRef: "agent", State: "offline"}, []rpcwire.SessionV7{archived}},
		{resource.SessionQuery{Archive: resource.SessionArchiveOnly, Namespace: "other", RuntimeRef: "agent", State: events.Running}, []rpcwire.SessionV7{}},
		{resource.SessionQuery{Archive: resource.SessionArchiveOnly, Namespace: named.Namespace, RuntimeRef: "other", State: events.Running}, []rpcwire.SessionV7{}},
		{resource.SessionQuery{Archive: resource.SessionArchiveOnly, Namespace: named.Namespace, RuntimeRef: "agent", State: events.Running}, []rpcwire.SessionV7{}},
	} {
		var page rpcwire.SessionPageV7
		s.call("session.list", workflowParams{SessionQuery: test.query}, &page)
		s.Equal(test.want, page.Items, "query: %+v", test.query)
	}

	s.True(hasMessage())

	var closed rpcwire.SessionV7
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

	var restored rpcwire.SessionV7
	peer.RejectArchive.Store(true)
	s.call("session.unarchive", workflowParams{Session: ref}, &restored)
	s.False(restored.Spec.Archived)
	s.True(peer.Archived.Load())
	peer.RejectArchive.Store(false)
	var retried rpcwire.SessionV7
	s.call("session.unarchive", workflowParams{Session: ref}, &retried)
	s.Equal(restored, retried)
	s.False(peer.Archived.Load())
	s.Equal(closed.Status, restored.Status)
	var visible rpcwire.SessionPageV7
	s.call("session.list", workflowParams{}, &visible)
	s.Equal([]rpcwire.SessionV7{restored}, visible.Items)
}

func (s *entrypointSuite) TestArchiveRetryAndResume() {
	t := s.T()
	peer := fixture.NewConfigNativePeer(t, fixtureBinary(t, "live-config-peer"), "codex")
	c := fixture.NewRPCClient(t, s.url, "")
	ctx := fixture.Context(t)
	ref := openConfigDaemonSession(t, c, peer)
	peer.RejectArchive.Store(true)
	var first, again rpcwire.SessionV7
	s.call("session.archive", workflowParams{Session: ref}, &first)
	s.True(first.Spec.Archived)
	s.False(peer.Archived.Load())
	peer.RejectArchive.Store(false)
	s.call("session.archive", workflowParams{Session: ref}, &again)
	s.Equal(first, again)
	s.True(peer.Archived.Load())
	peer.RejectArchive.Store(true)
	s.Require().Error(fixture.DiscardResult(c.ResumeSessionV7(ctx, ref, resource.SessionResumeV7{})))
	s.Require().NoError(fixture.SaveResult(&again)(c.GetSessionV7(ctx, ref)))
	s.True(again.Spec.Archived)
	peer.RejectArchive.Store(false)
	s.call("session.resume", workflowParams{Session: ref}, &again)
	s.False(again.Spec.Archived)
	s.False(peer.Archived.Load())
	s.Equal(ref.NativeID, again.Status.Agent.SessionID)
	s.call("session.close", workflowParams{Session: ref}, nil)
	peer.Archived.Store(true)
	s.call("session.resume", workflowParams{Session: ref}, &again)
	s.False(peer.Archived.Load())
	s.Equal(ref.NativeID, again.Status.Agent.SessionID)
}

func (s *entrypointSuite) TestClaudeArchiveResume() {
	ref, evidence := s.openClaudeContinuity()
	var session rpcwire.SessionV7
	s.call("session.archive", workflowParams{Session: ref}, &session)
	s.True(session.Spec.Archived)
	s.EqualValues("offline", session.Status.State)
	var resumed rpcwire.SessionV7
	s.call("session.resume", workflowParams{Session: ref}, &resumed)
	s.Require().Equal(ref.NativeID, resumed.Status.Agent.SessionID)
	var receipt rpcwire.PromptReceipt
	s.call("session.input", workflowParams{Session: ref, Input: runtime.PromptInput{Content: []events.ContentBlock{events.Text("first")}}}, &receipt)
	s.Require().NotEmpty(receipt.Submission)
	s.Require().Eventually(func() bool {
		data, err := os.ReadFile(evidence)
		return err == nil && strings.Count(string(data), "\n") == 1 && strings.Contains(string(data), receipt.Submission)
	}, time.Second, time.Millisecond)
	s.call("session.get", workflowParams{Session: ref}, &session)
	s.False(session.Spec.Archived)
	s.Equal(ref.NativeID, session.Status.Agent.SessionID)
}

func (s *entrypointSuite) TestArchiveCloseFailure() {
	t := s.T()
	peer := fixture.NewConfigNativePeer(t, fixtureBinary(t, "live-config-peer"), "codex")
	c := fixture.NewRPCClient(t, s.url, "")
	ref := openConfigDaemonSession(t, c, peer)
	peer.RejectClose.Store(true)
	err := fixture.DiscardResult(c.ArchiveSessionV7(fixture.Context(t), ref, true))
	var failure *runtime.OperationError
	s.Require().ErrorAs(err, &failure)
	s.Equal("session_close_failed", failure.Reason)
	s.NotContains(err.Error(), "SECRET")
	var current rpcwire.SessionV7
	s.call("session.get", workflowParams{Session: ref}, &current)
	s.False(current.Spec.Archived)
	s.False(peer.Archived.Load())
	s.EqualValues("closing", current.Status.State)
}
