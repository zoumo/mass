package core

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zoumo/mass/extensions/cua"
	"github.com/zoumo/mass/superagent/pkg/core/internal/ent/sessionbinding"
)

const (
	cuaSessionTimeout = 30 * time.Minute
	cuaSessionHeader  = "Mcp-Session-Id"
)

var cuaMCPLogger = slog.New(slog.DiscardHandler)

type cuaHTTP struct {
	handler   *mcp.StreamableHTTPHandler
	relay     *cua.StaticRelay
	stopWatch context.CancelFunc
	watchDone chan struct{}

	mu       sync.Mutex
	closed   bool
	sessions map[string]*cuaSession
}

type cuaSession struct {
	bindingID string
	session   *mcp.ServerSession
	cancel    context.CancelFunc
	done      chan struct{}
	closeOnce sync.Once
}

type cuaServerKey struct{}

func newCUAHTTP(parent context.Context, store *Store, idle time.Duration, relay *cua.StaticRelay) *cuaHTTP {
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	c := &cuaHTTP{
		relay: relay, sessions: make(map[string]*cuaSession),
		stopWatch: cancel, watchDone: make(chan struct{}),
	}
	c.handler = mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		server, _ := r.Context().Value(cuaServerKey{}).(*mcp.Server)
		return server
	}, &mcp.StreamableHTTPOptions{
		JSONResponse: true, SessionTimeout: idle, Logger: cuaMCPLogger,
		MaxRequestBodyBytes: mcpMaxRequestBytes,
		// Core's HTTP guard checks Host and Origin before the MCP transport.
		DisableLocalhostProtection: true,
	})
	go c.watchBindings(ctx, store)
	return c
}

func (s *Server) serveCUA(w http.ResponseWriter, r *http.Request) {
	if s.cua == nil {
		s.fail(w, problem("not_found", "CUA is disabled"))
		return
	}
	if !s.admitting.Load() {
		s.fail(w, problem("unavailable", "Core is shutting down"))
		return
	}
	binding, err := s.store.authenticateRole(r.Context(), r.Header.Get("Authorization"))
	if err != nil {
		s.fail(w, err)
		return
	}
	if !cuaRole(binding.Role) {
		s.fail(w, problem("forbidden", "CUA requires an Issue or Ticket binding"))
		return
	}
	if binding.State == "revoked" {
		s.cua.revoke(binding.ID)
		s.fail(w, problem("stale_binding", "binding was revoked"))
		return
	}
	if version := r.Header.Get("MCP-Protocol-Version"); version != "" && !supportedMCPVersion(version) {
		s.fail(w, problem("invalid_argument", "unsupported MCP-Protocol-Version"))
		return
	}
	s.cua.serve(w, r, binding.ID)
}

func (c *cuaHTTP) serve(w http.ResponseWriter, r *http.Request, bindingID string) {
	if id := r.Header.Get(cuaSessionHeader); id != "" {
		c.mu.Lock()
		scope := c.sessions[id]
		c.mu.Unlock()
		if scope == nil {
			http.Error(w, "CUA MCP session not found", http.StatusNotFound)
			return
		}
		if scope.bindingID != bindingID {
			http.Error(w, "CUA MCP session belongs to a different binding", http.StatusForbidden)
			return
		}
		if r.Method == http.MethodDelete {
			// Cancel tool calls before the SDK waits for them during Close.
			scope.cancel()
		}
		c.handler.ServeHTTP(w, r)
		return
	}
	if r.Method != http.MethodPost {
		c.handler.ServeHTTP(w, r)
		return
	}

	life, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
	scope := &cuaSession{bindingID: bindingID, cancel: cancel, done: make(chan struct{})}
	versions := slices.DeleteFunc(mcp.SupportedProtocolVersions(), func(version string) bool {
		return !supportedMCPVersion(version)
	})
	server := mcp.NewServer(&mcp.Implementation{Name: cuaMCPName, Version: "v1"}, &mcp.ServerOptions{
		Logger: cuaMCPLogger, SupportedProtocolVersions: versions,
	})
	cleanup := c.relay.RegisterTools(server)
	defer func() {
		c.mu.Lock()
		tracked := scope.session != nil
		c.mu.Unlock()
		if !tracked {
			cancel()
			cleanupCUASession(cleanup)
		}
	}()
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "initialize" {
				if !c.track(scope, req.GetSession().(*mcp.ServerSession), cleanup) {
					return nil, errors.New("CUA MCP session cannot be initialized")
				}
			}
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			stop := context.AfterFunc(life, cancel)
			defer stop()
			if life.Err() != nil {
				return nil, errors.New("CUA MCP session is closing")
			}
			return next(ctx, method, req)
		}
	})
	c.handler.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), cuaServerKey{}, server)))
}

func (c *cuaHTTP) track(scope *cuaSession, session *mcp.ServerSession, cleanup func() error) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || scope.session != nil {
		return false
	}
	scope.session = session
	id := session.ID()
	c.sessions[id] = scope
	go func() {
		_ = session.Wait()
		_ = session.Close()
		scope.cancel()
		cleanupCUASession(cleanup)
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.sessions, id)
		close(scope.done)
	}()
	return true
}

func cleanupCUASession(cleanup func() error) {
	if cleanup() != nil {
		slog.Warn("CUA MCP session resource cleanup failed")
	}
}

func (s *cuaSession) stop() {
	s.cancel()
	s.closeOnce.Do(func() {
		go func() { _ = s.session.Close() }()
	})
}

func (c *cuaHTTP) watchBindings(ctx context.Context, store *Store) {
	defer close(c.watchDone)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			bindings := make(map[string]struct{})
			c.mu.Lock()
			for _, scope := range c.sessions {
				bindings[scope.bindingID] = struct{}{}
			}
			c.mu.Unlock()
			for id := range bindings {
				active, err := store.entities.SessionBinding.Query().Where(
					sessionbinding.BusinessIDEQ(id), sessionbinding.StateNEQ("revoked"),
				).Exist(ctx)
				if err == nil && !active {
					c.revoke(id)
				}
			}
		}
	}
}

func (c *cuaHTTP) revoke(bindingID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, scope := range c.sessions {
		if scope.bindingID == bindingID {
			scope.stop()
		}
	}
}

func (c *cuaHTTP) shutdown(ctx context.Context) error {
	c.stopWatch()
	c.mu.Lock()
	c.closed = true
	sessions := make([]*cuaSession, 0, len(c.sessions))
	for _, scope := range c.sessions {
		scope.stop()
		sessions = append(sessions, scope)
	}
	c.mu.Unlock()
	for _, scope := range sessions {
		select {
		case <-scope.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	select {
	case <-c.watchDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
