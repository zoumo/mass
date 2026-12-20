package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zoumo/mass/extensions/cua"
	mcppkg "github.com/zoumo/mass/superagent/core/pkg/mcp"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

const cuaPTYIdleTimeout = 30 * time.Minute

type cuaBindingKey struct{}

func newCUAHTTP(parent context.Context, store *Store, idle time.Duration, relay *cua.StaticRelay) *cuaHTTP {
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	endpoint := &cuaHTTP{
		store: store, relay: relay, idle: idle, bindings: make(map[string]*cuaPTYBinding),
		stopWatch: cancel, watchDone: make(chan struct{}),
	}
	logger := slog.New(slog.DiscardHandler)
	server := mcp.NewServer(&mcp.Implementation{Name: cuaMCPName, Version: "v1"}, &mcp.ServerOptions{
		Logger: logger, SupportedProtocolVersions: []string{mcppkg.ModernProtocolVersion},
	})
	relay.RegisterTools(server, endpoint.acquirePTY)
	endpoint.handler = mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true, Logger: logger, PropagateRequestCancellation: true,
		MaxRequestBodyBytes:        mcpMaxRequestBytes,
		DisableLocalhostProtection: true,
	})
	go endpoint.watchBindings(ctx)
	return endpoint
}

func (s *Server) serveCUA(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Connection", "close")
	if s.cua == nil {
		s.fail(w, model.Problem("not_found", "CUA is disabled"))
		return
	}
	if !s.admitting.Load() {
		s.fail(w, model.Problem("unavailable", "Core is shutting down"))
		return
	}
	binding, err := s.store.authenticateRole(r.Context(), r.Header.Get("Authorization"))
	if err != nil {
		s.fail(w, err)
		return
	}
	if !cuaRole(binding.Role) {
		s.fail(w, model.Problem("forbidden", "CUA requires an Issue or Ticket binding"))
		return
	}
	if binding.State != "ready" && binding.State != "pending" {
		s.cua.revoke(r.Context(), binding.ID)
		s.fail(w, model.Problem("stale_binding", "binding was revoked"))
		return
	}
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType != "application/json" {
		w.WriteHeader(http.StatusUnsupportedMediaType)
		return
	}
	body, err := io.ReadAll(httpMaxBytesReader(w, r.Body, mcpMaxRequestBytes))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
		} else {
			s.fail(w, model.Problem("invalid_argument", "cannot read MCP request"))
		}
		return
	}
	request, parseErr := decodeMCPHTTPRequest(body)
	if parseErr != nil {
		s.write(w, http.StatusBadRequest, mcpHTTPResponse{JSONRPC: "2.0", Error: parseErr})
		return
	}
	if rejection := mcppkg.AdmitModernMCPRequest(r.Header, request); rejection != nil {
		s.write(w, rejection.StatusCode, mcpHTTPResponse{JSONRPC: "2.0", ID: request.ID, Error: rejection.RPCError})
		return
	}

	ctx := r.Context()
	r = r.Clone(context.WithValue(ctx, cuaBindingKey{}, binding))
	r.Header.Del("Mcp-Session-Id")
	r.Header.Del("Last-Event-ID")
	if request.Method == "tools/call" {
		if err := s.checkRoleSession(ctx, binding); err != nil {
			s.fail(w, err)
			return
		}
		r.Header.Set(mcppkg.NameHeader, mcppkg.ToolName(request.Params))
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	s.cua.handler.ServeHTTP(w, r)
}
