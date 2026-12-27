package supervisor

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/zoumo/mass/internal/childproc"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

const (
	APIPrefix = "/apis/supervisor/v1"
)

var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,95}$`)

func (s *service) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	if request.URL.Path == corehttp.ComponentConfigPath {
		writeProblem(w, http.StatusNotFound, model.Problem("not_found", "unknown route"))
		return
	}
	if request.URL.Path == APIPrefix || strings.HasPrefix(request.URL.Path, APIPrefix+"/") {
		s.manage(w, request)
		return
	}
	s.mu.Lock()
	route := s.route
	s.mu.Unlock()
	if route == nil || !route.active() {
		writeProblem(w, http.StatusServiceUnavailable, model.Problem("unavailable", "Core is not ready"))
		return
	}
	ctx, cancel := context.WithCancel(request.Context())
	defer cancel()
	stop := context.AfterFunc(route.ctx, cancel)
	defer stop()
	route.proxy.ServeHTTP(w, request.WithContext(ctx))
}

func (s *service) manage(w http.ResponseWriter, request *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	if !strings.EqualFold("http://"+request.Host, s.origin) ||
		(request.Header.Get("Origin") != "" && request.Header.Get("Origin") != s.origin) ||
		(request.Header.Get("Sec-Fetch-Site") != "" && request.Header.Get("Sec-Fetch-Site") != "same-origin" && request.Header.Get("Sec-Fetch-Site") != "none") {
		writeProblem(w, http.StatusForbidden, model.Problem("forbidden", "foreign management request origin"))
		return
	}
	token, ok := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
	provided, expected := sha256.Sum256([]byte(token)), sha256.Sum256([]byte(s.config.Token))
	if !ok || s.config.Token == "" || subtle.ConstantTimeCompare(provided[:], expected[:]) != 1 {
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeProblem(w, http.StatusUnauthorized, model.Problem("unauthorized", "Supervisor credential is required"))
		return
	}
	var method, action string
	switch request.URL.Path {
	case APIPrefix + "/components/core/config":
		s.manageCoreConfig(w, request, false)
		return
	case APIPrefix + "/components/core/config/apply":
		s.manageCoreConfig(w, request, true)
		return
	case APIPrefix + "/status":
		method = http.MethodGet
	case APIPrefix + "/deployment/start":
		method, action = http.MethodPost, "start"
	case APIPrefix + "/deployment/stop":
		method, action = http.MethodPost, "stop"
	case APIPrefix + "/components/core/restart":
		method, action = http.MethodPost, "restart"
	default:
		writeProblem(w, http.StatusNotFound, model.Problem("not_found", "unknown management operation"))
		return
	}
	if request.Method != method {
		w.Header().Set("Allow", method)
		writeProblem(w, http.StatusMethodNotAllowed, model.Problem("invalid_argument", "method not allowed"))
		return
	}
	if action == "" {
		s.mu.Lock()
		status := s.snapshot()
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, status)
		return
	}
	requestID := ""
	if action == "restart" {
		requestID = request.Header.Get("Idempotency-Key")
		if !requestIDPattern.MatchString(requestID) {
			writeProblem(w, http.StatusBadRequest, model.Problem("invalid_argument", "restart requires a valid Idempotency-Key"))
			return
		}
	}
	status, problem := s.change(action, requestID)
	if problem != nil {
		code := http.StatusConflict
		if problem.Code == "unavailable" {
			code = http.StatusServiceUnavailable
		}
		writeProblem(w, code, problem)
		return
	}
	writeJSON(w, http.StatusAccepted, status)
}

func writeProblem(w http.ResponseWriter, code int, problem *model.Error) {
	writeJSON(w, code, map[string]*model.Error{"error": problem})
}

func writeJSON(w http.ResponseWriter, code int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(value)
}

type coreRoute struct {
	ctx       context.Context
	cancel    context.CancelFunc
	inactive  <-chan struct{}
	transport *http.Transport
	proxy     *httputil.ReverseProxy
	probeURL  string
	target    string
}

func awaitCore(ctx, cycle context.Context, handle *childproc.Handle, generation string) (*coreRoute, string) {
	line, err := handle.Startup(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "startup_timeout"
		}
		return nil, "core_startup_failed"
	}
	target, err := startupEndpoint(line, generation)
	if errors.Is(err, childproc.ErrLockHeld) {
		return nil, "slot_conflict"
	}
	if errors.Is(err, errConfigurationUnavailable) {
		return nil, "configuration_unavailable"
	}
	if err != nil {
		return nil, "invalid_startup_frame"
	}
	route := newCoreRoute(cycle, target, handle.Inactive())
	ticker := time.NewTicker(startupProbeInterval)
	defer ticker.Stop()
	for route.active() && ctx.Err() == nil {
		if route.probe(ctx, generation) && route.active() && ctx.Err() == nil {
			return route, ""
		}
		select {
		case <-ctx.Done():
		case <-handle.Inactive():
		case <-ticker.C:
			continue
		}
		break
	}
	route.close()
	if ctx.Err() != nil {
		return nil, "startup_timeout"
	}
	return nil, "core_exited"
}

func newCoreRoute(ctx context.Context, target *url.URL, inactive <-chan struct{}) *coreRoute {
	life, cancel := context.WithCancel(ctx)
	transport := &http.Transport{
		DialContext:     (&net.Dialer{Timeout: 2 * time.Second}).DialContext,
		IdleConnTimeout: 30 * time.Second,
	}
	route := &coreRoute{ctx: life, cancel: cancel, inactive: inactive, transport: transport, target: target.String(), probeURL: target.String() + "/readyz"}
	route.proxy = &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(request *httputil.ProxyRequest) {
			request.SetURL(target)
			request.Out.Host = request.In.Host
			request.Out.URL.RawQuery = request.In.URL.RawQuery
			request.Out.Header.Del(corehttp.GenerationHeader)
		},
		ModifyResponse: func(response *http.Response) error {
			response.Header.Del(corehttp.GenerationHeader)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			writeProblem(w, http.StatusServiceUnavailable, model.Problem("unavailable", "Core connection unavailable"))
		},
	}
	return route
}

func (route *coreRoute) active() bool {
	select {
	case <-route.inactive:
		return false
	default:
		return route.ctx.Err() == nil
	}
}

func (route *coreRoute) probe(ctx context.Context, generation string) bool {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, route.probeURL, http.NoBody)
	if err != nil {
		return false
	}
	response, err := route.transport.RoundTrip(request)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1024))
	return response.StatusCode == http.StatusOK && response.Header.Get(corehttp.GenerationHeader) == generation
}

func (route *coreRoute) observe(ctx context.Context, generation string) string {
	ticker := time.NewTicker(healthInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return "stopping"
		case <-route.inactive:
			return "core_exited"
		case <-ticker.C:
			if !route.probe(ctx, generation) {
				return "readiness_lost"
			}
		}
	}
}

func (route *coreRoute) close() {
	route.cancel()
	route.transport.CloseIdleConnections()
}
