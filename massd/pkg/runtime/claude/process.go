package claude

import (
	"context"
	"log/slog"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func sessionLocalProcess(native agent.Session) agent.LocalProcess {
	owner, ok := native.(agent.LocalProcessOwner)
	if !ok {
		return nil
	}
	process, _ := owner.LocalProcess()
	return process
}

func (d *Driver) processSession(id string, source events.Source) *session {
	d.mu.Lock()
	defer d.mu.Unlock()
	session := d.sessions[id]
	if session == nil || session.process == nil || !session.source.SameRun(source) {
		return nil
	}
	return session
}

func (d *Driver) WaitSessionExit(ctx context.Context, id string, source events.Source) (bool, error) {
	session := d.processSession(id, source)
	if session == nil {
		return false, nil
	}
	exit, err := session.process.WaitExit(ctx)
	if err != nil || exit.Expected {
		return false, err
	}
	slog.Info("Claude local process exited", "scope", "session", "session_id", id, "source", source,
		"stage", "process_wait", "unexpected", true, "zero_exit_status", exit.WaitErr == nil)
	return true, nil
}

func (d *Driver) ReleaseExitedSession(ctx context.Context, id string, source events.Source) (bool, error) {
	session := d.processSession(id, source)
	if session == nil {
		return false, nil
	}
	probe, cancel := context.WithCancel(ctx)
	cancel()
	exit, err := session.process.WaitExit(probe)
	if err != nil || exit.Expected {
		return false, nil
	}
	session.mu.Lock()
	session.closing = true
	session.mu.Unlock()
	if err := session.process.WaitRelease(ctx); err != nil {
		return true, localReleaseFailed("process_release_unconfirmed")
	}
	if err := d.drainSession(ctx, session, true); err != nil {
		return true, localReleaseFailed("process_delivery_unconfirmed")
	}
	d.mu.Lock()
	if d.sessions[id] == session {
		delete(d.sessions, id)
	}
	d.mu.Unlock()
	return true, nil
}

func localReleaseFailed(reason string) error {
	return &runtime.OperationError{Code: "outcome_unknown", Reason: reason, Message: "Claude Session release did not settle"}
}
