package entrypoints_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
)

// Runs against the actual daemon and CLI for both the default SQLite authority
// and explicit file authority. All upstream protocol facts are synthetic.
func (s *entrypointSuite) TestMetadataRestartAndEventRebuild() {
	ref, _, _ := s.open("codex", "basic")
	var receipt runtime.InputReceipt
	// No watch exists: history responsibility must not depend on subscribers.
	s.call("session.input", workflowParams{Session: ref, Input: runtime.PromptInput{Content: []events.ContentBlock{events.Text("hello")}}}, &receipt)
	s.Require().NotEmpty(receipt.Submission)
	s.Require().Eventually(func() bool {
		var page store.HistoryPage
		s.call("session.history", workflowParams{Session: ref, History: store.HistoryQuery{Types: []string{"agent.message"}}}, &page)
		var session rpcwire.SessionV7
		s.call("session.get", workflowParams{Session: ref}, &session)
		return len(page.Events) == 1 && session.Status.State == events.Idle
	}, 3*time.Second, 10*time.Millisecond)
	s.call("session.close", workflowParams{Session: ref}, nil)
	s.call("runtime.stop", workflowParams{Name: "agent"}, nil)

	// A real executable records even an attempted activation. Ordinary resource,
	// history and observation requests must never run it, including after rebuild.
	probe := filepath.Join(s.data, "unexpected-agent")
	s.Require().NoError(os.WriteFile(probe, []byte("#!/bin/sh\n: > \"$0.called\"\nexit 79\n"), 0o700))
	var runtimeBefore resource.Runtime
	s.call("runtime.get", workflowParams{Name: "agent"}, &runtimeBefore)
	spec := runtimeBefore.Spec
	spec.Config["launch"].(map[string]any)["executable"] = probe
	s.call("runtime.update", workflowParams{Name: "agent", Spec: &spec}, nil)
	var before rpcwire.SessionV7
	s.call("session.get", workflowParams{Session: ref}, &before)
	s.Equal(events.SessionState("offline"), before.Status.State)
	s.Equal(resource.SessionReasonOwnerReleased, before.Status.Reason)
	s.call("runtime.get", workflowParams{Name: "agent"}, &runtimeBefore)
	history := s.history(ref)
	s.Require().NotEmpty(history.Events)
	var first store.HistoryPage
	s.call("session.history", workflowParams{Session: ref, History: store.HistoryQuery{Limit: 1}}, &first)
	s.Require().NotEmpty(first.Next)
	var rest store.HistoryPage
	s.call("session.history", workflowParams{Session: ref, History: store.HistoryQuery{After: first.Next}}, &rest)

	for _, rebuild := range []bool{false, true} {
		func() {
			s.restartForHistory(rebuild)
			named := resource.SessionRef{Namespace: before.Metadata.Namespace, Name: before.Metadata.Name}
			// Subscription readiness is established before the queries.
			idWatch, err := fixture.NewRPCClient(s.T(), s.url, "").Subscribe(fixture.Context(s.T()), ref)
			s.Require().NoError(err)
			defer idWatch.Close()
			nameWatch, err := fixture.NewRPCClient(s.T(), s.url, "").Subscribe(fixture.Context(s.T()), named)
			s.Require().NoError(err)
			defer nameWatch.Close()
			// Read during the queries; shutdown is allowed to end a stream without
			// draining its queue, so its terminal frame alone cannot prove no replay.
			idResult, nameResult := make(chan error, 1), make(chan error, 1)
			readCtx := fixture.Context(s.T())
			go func() { _, err := idWatch.Next(readCtx); idResult <- err }()
			go func() { _, err := nameWatch.Next(readCtx); nameResult <- err }()
			var after rpcwire.SessionV7
			s.call("session.get", workflowParams{Session: named}, &after)
			expected := before
			originalVersion := expected.Metadata.ResourceVersion
			expected.Metadata.ResourceVersion = ""
			reconciledVersion := after.Metadata.ResourceVersion
			after.Metadata.ResourceVersion = ""
			s.Equal(expected, after, "preserve authority, identity and spec while retaining offline")
			s.Equal(originalVersion, reconciledVersion, "restart must not rewrite an already offline Session")
			var runtimeAfter resource.Runtime
			s.call("runtime.get", workflowParams{Name: "agent"}, &runtimeAfter)
			s.Equal(runtimeBefore, runtimeAfter)
			s.Require().NotNil(history.SyncedEventID)
			s.Equal(history, s.historyAt(ref, *history.SyncedEventID))
			var remaining store.HistoryPage
			s.call("session.history", workflowParams{Session: named, History: store.HistoryQuery{After: first.Next}}, &remaining)
			s.Equal(rest, remaining, "public cursors and whole-session progress survive SQL rebuild")
			// This is bounded external absence evidence. The synchronous registered
			// Handler/Reconcile Service test separately establishes no replay.
			select {
			case err := <-idResult:
				s.FailNow("ID observation delivered or ended during offline queries", "%v", err)
			case err := <-nameResult:
				s.FailNow("name observation delivered or ended during offline queries", "%v", err)
			case <-time.After(100 * time.Millisecond):
			}
			s.stopForHistory()
			err = <-idResult
			var terminal *runtime.OperationError
			s.Require().ErrorAs(err, &terminal, "ID observation must end without historical events")
			s.Equal("unavailable", terminal.Code)
			s.Equal("server_shutdown", terminal.Reason)
			_, again := idWatch.Next(readCtx)
			s.Same(err, again, "terminal cause remains stable")
			err = <-nameResult
			s.Require().ErrorAs(err, &terminal, "name observation must end without historical events")
			s.Equal("server_shutdown", terminal.Reason)
			s.Require().NoError(idWatch.Close())
			s.Require().NoError(nameWatch.Close())
			_, err = os.Stat(probe + ".called")
			s.True(os.IsNotExist(err), "read/rebuild/subscribe/shutdown must not activate an Agent")
			// The suite owns the final process and verifies its port/data cleanup.
			s.startDaemon("")
		}()
	}
	if s.backend == "" {
		for _, name := range []string{"runtime.jsonl", ".store.json", filepath.Join("sessions", "demo", "session", "state.json")} {
			_, err := os.Stat(filepath.Join(s.data, name))
			s.True(os.IsNotExist(err), "SQLite must not require resource file copies: "+name)
		}
	}
	s.T().Log("PASS no-subscriber persistence, restart then SQL rebuild, exact history/cursors/metadata, ID/name offline subscriptions without replay or Agent activation")
}

// Verify the observable post-crash contract for an answer the public API
// returned before the crash.
func (s *entrypointSuite) TestPublicHistoryAfterDaemonCrash() {
	t := s.T()
	ref, original, _ := s.open("codex", "close-resume")
	s.ticket05Input(ref, "hello")
	before := s.history(ref)
	var answers int
	for _, event := range before.Events {
		if answer, ok := event.Payload().(events.AgentMessage); ok {
			answers++
			s.Require().Equal([]events.ContentBlock{events.Text("complete answer")}, answer.Content)
		}
	}
	s.Require().Equal(1, answers, "observe the committed answer before stopping the process")
	var running resource.Runtime
	s.call("runtime.get", workflowParams{Name: original.Spec.RuntimeRef.Name}, &running)
	s.Require().Equal("running", running.Status.State)

	// Use a process kill so neither session close nor orderly daemon shutdown
	// can reconcile the live state or create the historical observation.
	s.Require().NoError(s.daemon.cmd.Process.Kill())
	var exit *exec.ExitError
	s.Require().ErrorAs(s.daemon.cmd.Wait(), &exit)
	s.Require().Equal(syscall.SIGKILL, exit.Sys().(syscall.WaitStatus).Signal())
	s.Require().True(s.daemon.checkReleased(t), "the killed daemon released the old listener")
	s.startDaemon("")

	var restored rpcwire.SessionV7
	s.call("session.get", workflowParams{Session: ref}, &restored)
	s.Require().Equal(original.Metadata.CreatedAt, restored.Metadata.CreatedAt)
	s.Require().Equal(ref.NativeID, restored.Status.Agent.SessionID)
	s.Require().Equal(events.Unknown, restored.Status.State)
	s.Require().Equal(before, s.history(ref), "preserve committed facts and cursor without duplicates")
	var dormant resource.Runtime
	s.call("runtime.get", workflowParams{Name: original.Spec.RuntimeRef.Name}, &dormant)
	s.Require().Equal("unknown", dormant.Status.State)

	c := fixture.NewRPCClient(t, s.url, "")
	err := fixture.DiscardResult(c.SendPromptV7(fixture.Context(t), ref, (runtime.PromptInput{Content: []events.ContentBlock{events.Text("blocked after restart")}}).WithID(), nil))
	var problem *runtime.OperationError
	s.Require().ErrorAs(err, &problem)
	s.Require().Equal("conflict", problem.Code)
	s.Require().Equal("session_resume_required", problem.Reason)
	s.Require().Equal(before, s.history(ref))
	t.Log("PASS committed public history and Session identity survived SIGKILL, with unknown state and explicit resume required")
}

func (s *entrypointSuite) stopForHistory() {
	s.Require().True(s.daemon.stop(s.T(), ""))
	s.Require().True(s.daemon.checkReleased(s.T()))
}

func (s *entrypointSuite) restartForHistory(rebuild bool) {
	s.stopForHistory()
	if rebuild {
		s.Require().NoError(os.Remove(filepath.Join(s.data, "history.sqlite")))
	}
	s.startDaemon("")
}
