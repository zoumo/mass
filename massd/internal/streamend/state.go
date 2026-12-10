package streamend

import (
	"io"
	"sync"
)

type State struct {
	mu    sync.RWMutex
	cause error
}

func (state *State) streamEnd() *State { return state }

func End(state *State, cause error) {
	state.mu.Lock()
	defer state.mu.Unlock()
	if cause == nil {
		cause = io.EOF
	}
	state.cause = cause
}

func Cause(state *State) error {
	state.mu.RLock()
	defer state.mu.RUnlock()
	return state.cause
}

func WhileOpen[Result any](stream any, commit func() (Result, error)) (Result, error) {
	if owner, ok := stream.(interface{ streamEnd() *State }); ok {
		state := owner.streamEnd()
		state.mu.RLock()
		defer state.mu.RUnlock()
		if state.cause != nil {
			var zero Result
			return zero, state.cause
		}
	}
	return commit()
}
