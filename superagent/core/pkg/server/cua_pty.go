package server

import (
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"

	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/zoumo/mass/extensions/cua"
	"github.com/zoumo/mass/superagent/core/internal/ent/sessionbinding"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

type cuaHTTP struct {
	handler   http.Handler
	store     *Store
	relay     *cua.StaticRelay
	idle      time.Duration
	stopWatch context.CancelFunc
	watchDone chan struct{}

	mu       sync.Mutex
	closed   bool
	bindings map[string]*cuaPTYBinding
}

type cuaPTYBinding struct {
	dispatchID string
	state      *cua.PTYState
	operations map[*cuaPTYOperation]struct{}
	idleFrom   time.Time
	done       chan struct{}
	failure    error
}

type cuaPTYOperation struct {
	cancel context.CancelFunc
}

// The binding check and lease occur under the same lock as cleanup and shutdown
// admission. No Relay request holds that lock.
func (c *cuaHTTP) acquirePTY(ctx context.Context, handle *string, create bool) (context.Context, *cua.PTYState, func(bool), error) {
	binding, _ := ctx.Value(cuaBindingKey{}).(sessionpkg.SessionBinding)
	id := binding.ID
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ctx, nil, nil, model.Problem("unavailable", "Core is shutting down")
	}
	scope := c.bindings[id]
	current, err := readBinding(ctx, c.store.entClient().SessionBinding, sessionbinding.BusinessIDEQ(id))
	if err != nil {
		if ctx.Err() != nil {
			return ctx, nil, nil, ctx.Err()
		}
		return ctx, nil, nil, storageError()
	}
	if current.State != "ready" {
		c.closeBinding(ctx, id, scope)
		return ctx, nil, nil, model.Problem("stale_binding", "binding was revoked")
	}
	if !sameBinding(current, binding) || current.StartEventID != binding.StartEventID {
		return ctx, nil, nil, model.Problem("stale_binding", "Session dispatch changed")
	}
	if err := ctx.Err(); err != nil {
		return ctx, nil, nil, err
	}
	now := time.Now()
	if scope != nil && (scope.dispatchID != binding.StartEventID || scope.expired(now, c.idle)) {
		c.closeBinding(ctx, id, scope)
	}
	if handle != nil {
		if scope == nil || scope.done != nil || !scope.state.HasHandle(*handle) {
			return ctx, nil, nil, cua.ErrPTYHandleUnavailable
		}
	} else if scope == nil {
		if !create {
			return ctx, nil, nil, nil
		}
		scope = &cuaPTYBinding{
			dispatchID: binding.StartEventID,
			state:      c.relay.NewPTYState(), operations: make(map[*cuaPTYOperation]struct{}), idleFrom: now,
		}
		c.bindings[id] = scope
	} else if scope.done != nil {
		if scope.failure != nil {
			return ctx, nil, nil, errors.New("previous PTY cleanup could not be confirmed")
		}
		return ctx, nil, nil, errors.New("previous PTY state is closing")
	}

	opCtx, cancel := context.WithCancel(ctx)
	operation := &cuaPTYOperation{cancel: cancel}
	scope.operations[operation] = struct{}{}
	return opCtx, scope.state, func(valid bool) {
		cancel()
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(scope.operations, operation)
		if valid {
			scope.idleFrom = time.Now()
		}
		if len(scope.operations) == 0 && scope.done != nil {
			go c.cleanup(ctx, id, scope)
		}
	}, nil
}

func (scope *cuaPTYBinding) expired(now time.Time, idle time.Duration) bool {
	return scope.done == nil && len(scope.operations) == 0 && now.Sub(scope.idleFrom) >= idle
}

func (c *cuaHTTP) bindingActive(ctx context.Context, id string) (bool, error) {
	if id == "" {
		return false, nil
	}
	return c.store.entClient().SessionBinding.Query().Where(
		sessionbinding.BusinessIDEQ(id), sessionbinding.StateEQ("ready"),
	).Exist(ctx)
}

// closeBinding runs under c.mu. The map slot stays occupied through draining
// and cleanup, so no successor can start before the old processes exit.
func (c *cuaHTTP) closeBinding(ctx context.Context, id string, scope *cuaPTYBinding) {
	if scope == nil || scope.done != nil {
		return
	}
	scope.done = make(chan struct{})
	for operation := range scope.operations {
		operation.cancel()
	}
	if len(scope.operations) == 0 {
		go c.cleanup(ctx, id, scope)
	}
}

func (c *cuaHTTP) cleanup(ctx context.Context, id string, scope *cuaPTYBinding) {
	err := scope.state.Close(context.WithoutCancel(ctx))
	if err != nil {
		err = fmt.Errorf("PTY cleanup for binding %s could not be confirmed: %w", id, err)
		slog.Warn("CUA PTY cleanup failed", "error", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	scope.failure = err
	scope.state = nil
	if err == nil {
		delete(c.bindings, id)
	}
	close(scope.done)
}

func (c *cuaHTTP) revoke(ctx context.Context, id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closeBinding(ctx, id, c.bindings[id])
}

func (c *cuaHTTP) watchBindings(ctx context.Context) {
	defer close(c.watchDone)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for _, id := range c.sweepIdle(ctx, time.Now()) {
				if active, err := c.bindingActive(ctx, id); err == nil && !active {
					c.revoke(ctx, id)
				}
			}
		}
	}
}

func (c *cuaHTTP) sweepIdle(ctx context.Context, now time.Time) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	ids := make([]string, 0, len(c.bindings))
	for id, scope := range c.bindings {
		if scope.done != nil {
			continue
		}
		if scope.expired(now, c.idle) {
			c.closeBinding(ctx, id, scope)
		} else {
			ids = append(ids, id)
		}
	}
	return ids
}

func (c *cuaHTTP) beginShutdown(ctx context.Context) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.stopWatch()
	for id, scope := range c.bindings {
		c.closeBinding(ctx, id, scope)
	}
}

func (c *cuaHTTP) shutdown(ctx context.Context) error {
	c.mu.Lock()
	scopes := make([]*cuaPTYBinding, 0, len(c.bindings))
	for _, scope := range c.bindings {
		scopes = append(scopes, scope)
	}
	c.mu.Unlock()
	var err error
	for _, scope := range scopes {
		select {
		case <-scope.done:
			err = errors.Join(err, scope.failure)
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		}
	}
	select {
	case <-c.watchDone:
		return err
	case <-ctx.Done():
		return errors.Join(err, ctx.Err())
	}
}
