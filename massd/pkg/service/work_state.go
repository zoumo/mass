package service

import (
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
)

func workState(state events.SessionState) events.SessionState {
	switch state {
	case events.Running, events.RequiresAction:
		return state
	default:
		return ""
	}
}

func confirmedOnlineState(state events.SessionState) bool {
	switch state {
	case events.Idle, events.Running, events.RequiresAction:
		return true
	default:
		return false
	}
}

func workStateFromPersisted(status resource.SessionStatus) events.SessionState {
	switch status.State {
	case events.Running, events.RequiresAction:
		return status.State
	case events.Idle:
		return ""
	default:
		return workState(status.LastWorkState)
	}
}

// observeStateLocked tracks ordered stream observations under Service.mu and
// ignores teardown transitions once closing or capture has started.
func (l *lane) observeStateLocked(next events.SessionState) {
	if l.closing || l.releasing || l.processExited || l.workStateCaptured {
		return
	}
	if confirmedOnlineState(next) {
		l.observedState = next
		l.stateObserved = true
		l.stateVersion++
		l.lastWorkState = ""
		return
	}
	if next != events.Unknown {
		return
	}
	if l.stateObserved {
		switch l.observedState {
		case events.Running, events.RequiresAction:
			l.lastWorkState = l.observedState
		case events.Idle:
			l.lastWorkState = ""
		}
	}
	l.observedState = events.Unknown
	l.stateObserved = true
	l.stateVersion++
}

func (l *lane) currentLastWorkStateLocked(persisted resource.Session) events.SessionState {
	if l.workStateCaptured {
		return l.lastWorkState
	}
	if l.stateObserved {
		if confirmedOnlineState(l.observedState) {
			return workState(l.observedState)
		}
		return l.lastWorkState
	}
	if l.lastWorkState != "" {
		return l.lastWorkState
	}
	return workStateFromPersisted(persisted.Status)
}

func (l *lane) captureWorkStateLocked(persisted resource.Session) events.SessionState {
	if l.workStateCaptured {
		return l.lastWorkState
	}
	l.lastWorkState = l.currentLastWorkStateLocked(persisted)
	l.workStateCaptured = true
	return l.lastWorkState
}

func (l *lane) captureWorkStateWithSampleLocked(persisted resource.Session, sdkState events.SessionState, sampleVersion uint64) events.SessionState {
	if l.workStateCaptured {
		return l.lastWorkState
	}
	if l.stateVersion == sampleVersion && confirmedOnlineState(sdkState) {
		l.lastWorkState = workState(sdkState)
		l.workStateCaptured = true
		return l.lastWorkState
	}
	return l.captureWorkStateLocked(persisted)
}

func (l *lane) canSampleBindingStatusLocked(run *runBinding) bool {
	return l != nil && !l.workStateCaptured && l.err == nil &&
		(run == nil || !run.processExited) &&
		!l.closing && !l.releasing && !l.processExited &&
		(l.load == nil || l.load.complete.Load()) &&
		l.binding != nil && !l.binding.releasing.Load()
}
