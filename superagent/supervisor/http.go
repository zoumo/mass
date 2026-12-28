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
	"github.com/zoumo/mass/superagent/core/pkg/session"
	"github.com/zoumo/mass/superagent/triggers/pkg/managed"
	"github.com/zoumo/mass/superagent/watchdog"
)

const (
	APIPrefix = "/apis/supervisor/v1"
)

var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,95}$`)

func (s *service) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	if request.URL.Path == corehttp.GitHubEgressPath {
		s.githubEgress(w, request)
		return
	}
	if strings.HasPrefix(request.URL.Path, "/internal/supervisor/") || request.URL.Path == managed.ConfigPath ||
		request.URL.Path == watchdog.Prefix || strings.HasPrefix(request.URL.Path, watchdog.Prefix+"/") {
		writeProblem(w, http.StatusNotFound, model.Problem("not_found", "unknown route"))
		return
	}
	if request.URL.Path == APIPrefix || strings.HasPrefix(request.URL.Path, APIPrefix+"/") {
		s.manage(w, request)
		return
	}
	if request.URL.Path == session.WatchdogEvidencePath && (!s.bearer(request, s.config.WatchdogEvidenceToken) ||
		!strings.EqualFold("http://"+request.Host, s.origin) ||
		request.Header.Get("Origin") != "" || request.Header.Get("Sec-Fetch-Site") != "") {
		writeProblem(w, http.StatusNotFound, model.Problem("not_found", "unknown route"))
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
	defer route.cancelOnRetirement(cancel)()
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
	if !s.bearer(request, s.config.Token) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeProblem(w, http.StatusUnauthorized, model.Problem("unauthorized", "Supervisor credential is required"))
		return
	}
	if path, found := strings.CutPrefix(request.URL.Path, APIPrefix+"/components/triggers/"); found {
		id, action, _ := strings.Cut(path, "/")
		s.manageComponent(w, request, s.triggers[id], action)
		return
	}
	if action, found := strings.CutPrefix(request.URL.Path, APIPrefix+"/components/watchdog/"); found {
		s.manageComponent(w, request, s.watchdog, action)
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
	case APIPrefix + "/status", APIPrefix + "/components/core/status":
		method = http.MethodGet
	case APIPrefix + "/deployment/start":
		method, action = http.MethodPost, "start"
	case APIPrefix + "/deployment/stop":
		method, action = http.MethodPost, "stop"
	case APIPrefix + "/components/core/restart":
		method, action = http.MethodPost, "restart"
	case APIPrefix + "/components/core/stop":
		writeProblem(w, http.StatusNotFound, model.Problem("not_found", "Core is mandatory; stop the deployment instead"))
		return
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
		route := s.route
		s.mu.Unlock()
		if request.URL.Path == APIPrefix+"/components/core/status" {
			writeJSON(w, http.StatusOK, status.Core)
			return
		}
		if route != nil && status.Core.State == "ready" {
			ctx, cancel := context.WithTimeout(request.Context(), time.Second)
			defer cancel()
			var observation corehttp.ExecutionConfig
			status.ExecutionState = "unavailable"
			if route.watchdogRequest(ctx, http.MethodGet, corehttp.ExecutionConfigPath, status.Core.Generation, s.config.CoreConfigToken, &observation) == nil {
				status.ExecutionState = observation.State
			}
		}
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

func (s *service) bearer(request *http.Request, credential string) bool {
	token, ok := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
	return ok && sameCredential(token, credential)
}

func sameCredential(candidate, credential string) bool {
	provided, expected := sha256.Sum256([]byte(candidate)), sha256.Sum256([]byte(credential))
	return credential != "" && subtle.ConstantTimeCompare(provided[:], expected[:]) == 1
}

func writeProblem(w http.ResponseWriter, code int, problem *model.Error) {
	writeJSON(w, code, map[string]*model.Error{"error": problem})
}

func writeJSON(w http.ResponseWriter, code int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		panic(http.ErrAbortHandler)
	}
}

type coreRoute struct {
	ctx       context.Context
	cancel    context.CancelFunc
	inactive  <-chan struct{}
	transport *http.Transport
	proxy     *httputil.ReverseProxy
	probeURL  string
	target    string
	token     string
}

func (route *coreRoute) cancelOnRetirement(cancel context.CancelFunc) func() bool {
	return context.AfterFunc(route.ctx, cancel)
}

func awaitComponent(ctx, cycle context.Context, handle *childproc.Handle, generation, role, token string) (*coreRoute, string) {
	line, err := handle.Startup(ctx)
	if startupBudgetExpired(ctx) {
		return nil, "startup_timeout"
	}
	if err != nil {
		return nil, role + "_startup_failed"
	}
	target, err := startupEndpoint(line, generation)
	if errors.Is(err, errStartupTimeout) {
		return nil, "startup_timeout"
	}
	if errors.Is(err, childproc.ErrLockHeld) {
		return nil, "slot_conflict"
	}
	if errors.Is(err, errConfigurationUnavailable) {
		return nil, "configuration_unavailable"
	}
	if errors.Is(err, errMassdUnavailable) {
		return nil, "massd_unavailable"
	}
	if err != nil {
		return nil, "invalid_startup_frame"
	}
	route := newCoreRoute(cycle, target, handle.Inactive())
	route.token = token
	ticker := time.NewTicker(startupProbeInterval)
	defer ticker.Stop()
	for route.active() && !startupBudgetExpired(ctx) {
		if route.probe(ctx, generation) && route.active() && !startupBudgetExpired(ctx) {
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
	if startupBudgetExpired(ctx) {
		return nil, "startup_timeout"
	}
	return nil, role + "_exited"
}

func startupBudgetExpired(ctx context.Context) bool {
	deadline, limited := ctx.Deadline()
	return ctx.Err() != nil || limited && !time.Now().Before(deadline)
}

func (s *service) manageComponent(w http.ResponseWriter, request *http.Request, slot *componentSlot, action string) {
	if slot == nil {
		writeProblem(w, http.StatusNotFound, model.Problem("not_found", "unknown component instance"))
		return
	}
	var method string
	switch action {
	case "status":
		method = http.MethodGet
	case "start", "stop", "restart", "config/apply":
		method = http.MethodPost
	case "config":
		method = "GET, PUT"
	case "check":
		if slot.role == "watchdog" {
			method = http.MethodPost
		}
	default:
	}
	if method == "" {
		writeProblem(w, http.StatusNotFound, model.Problem("not_found", "unknown component operation"))
		return
	}
	if request.Method != method && (action != "config" || request.Method != http.MethodGet && request.Method != http.MethodPut) {
		w.Header().Set("Allow", method)
		writeProblem(w, http.StatusMethodNotAllowed, model.Problem("invalid_argument", "method not allowed"))
		return
	}
	if action == "status" {
		s.mu.Lock()
		route := slot.route
		if slot.role == "watchdog" {
			status := s.watchdogSnapshot()
			s.mu.Unlock()
			if route != nil && status.State == "ready" {
				ctx, cancel := context.WithTimeout(request.Context(), time.Second)
				defer cancel()
				var observation watchdog.Status
				if route.watchdogRequest(ctx, http.MethodGet, watchdog.StatusPath, status.Generation, route.token, &observation) == nil {
					status.Observation = &observation
				}
			}
			writeJSON(w, http.StatusOK, status)
			return
		}
		status := s.triggerSnapshot(slot.id, slot)
		s.mu.Unlock()
		if route != nil && status.State == "ready" {
			status.Observation = route.triggerObservation(request.Context(), status.Generation)
		}
		writeJSON(w, http.StatusOK, status)
		return
	}
	if action == "check" {
		s.checkWatchdog(w, request)
		return
	}
	var requestID string
	if action == "restart" || action == "config/apply" {
		requestID = request.Header.Get("Idempotency-Key")
		if !requestIDPattern.MatchString(requestID) {
			writeProblem(w, http.StatusBadRequest, model.Problem("invalid_argument", "restart and apply require a valid Idempotency-Key"))
			return
		}
	}
	var update *corehttp.ConfigUpdate
	var apply corehttp.ConfigApply
	if request.Method == http.MethodPut {
		update = new(corehttp.ConfigUpdate)
		if err := corehttp.DecodeConfigRequest(w, request, update); err != nil {
			writeProblem(w, http.StatusBadRequest, model.Problem("invalid_argument", err.Error()))
			return
		}
	}
	if action == "config/apply" {
		if err := corehttp.DecodeConfigRequest(w, request, &apply); err != nil || apply.ExpectedRevision == nil {
			writeProblem(w, http.StatusBadRequest, model.Problem("invalid_argument", "apply requires expectedRevision"))
			return
		}
		requestID = "apply:" + requestID
	}
	slot.operation.Lock()
	defer slot.operation.Unlock()
	if action == "config" || action == "config/apply" {
		code, response, err := s.dependentConfiguration(request.Context(), slot, update, apply.ExpectedRevision, requestID)
		if err != nil {
			writeConfigProblem(w, err)
			return
		}
		writeJSON(w, code, response)
		return
	}
	s.mu.Lock()
	status, err := s.changeComponent(slot, action, requestID)
	s.mu.Unlock()
	if err != nil {
		writeConfigProblem(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, status)
}

func (route *coreRoute) triggerObservation(ctx context.Context, generation string) json.RawMessage {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	defer route.cancelOnRetirement(cancel)()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, route.target+"/status", http.NoBody)
	if err != nil {
		return nil
	}
	request.Header.Set("Authorization", "Bearer "+route.token)
	request.Header.Set(corehttp.GenerationHeader, generation)
	response, err := route.transport.RoundTrip(request)
	if err != nil {
		return nil
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || response.Header.Get(corehttp.GenerationHeader) != generation {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, corehttp.MaxConfigBytes+1))
	if err != nil || len(data) > corehttp.MaxConfigBytes || !json.Valid(data) || !route.active() {
		return nil
	}
	return data
}

func (s *service) dependentConfiguration(ctx context.Context, slot *componentSlot, update *corehttp.ConfigUpdate, apply *uint64, requestID string) (int, any, error) {
	s.mu.Lock()
	path := managed.ConfigPath
	offline := s.config.OfflineWatchdogConfig
	if slot.role == "watchdog" {
		path = watchdog.ConfigPath
		if apply != nil {
			path += "/apply"
		}
	} else if s.config.OfflineTriggerConfig != nil {
		spec := s.intent.Triggers[slot.id].TriggerSpec
		offline = func(update *corehttp.ConfigUpdate) (corehttp.ConfigView, error) {
			return s.config.OfflineTriggerConfig(spec, slot.id, s.origin, update)
		}
	} else {
		offline = nil
	}
	if s.closing || s.fatal != nil || offline == nil {
		s.mu.Unlock()
		return 0, nil, model.Problem("unavailable", "component configuration is unavailable")
	}
	record := s.componentIntent(slot)
	if apply != nil {
		if revision, exists := record.Restarts[requestID]; exists {
			status := s.snapshot()
			status.OperationRevision = revision
			s.mu.Unlock()
			return http.StatusAccepted, status, nil
		}
	}
	if (!s.intent.Running || !record.Enabled) && slot.cancel == nil && record.Unsettled == "" {
		defer s.mu.Unlock()
		if apply != nil {
			return 0, nil, model.Problem("conflict", "start the component to apply its saved configuration")
		}
		view, err := offline(update)
		return http.StatusOK, view, err
	}
	route, generation := slot.route, slot.status.Generation
	s.mu.Unlock()
	if route == nil || !route.active() {
		return 0, nil, model.Problem("unavailable", "wait for component readiness or stop it to edit offline")
	}
	method := http.MethodGet
	var input any
	switch {
	case update != nil:
		method, input = http.MethodPut, update
	case apply != nil:
		method, input = http.MethodPost, corehttp.ConfigApply{ExpectedRevision: apply}
	}
	view, err := route.configuration(ctx, path, route.token, generation, method, input)
	if err != nil || apply == nil {
		return http.StatusOK, view, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if slot.route != route || !route.active() {
		return 0, nil, model.Problem("unavailable", "component generation changed; read the saved revision before retrying")
	}
	if view.AppliedRevision == view.SavedRevision {
		return http.StatusOK, s.snapshot(), nil
	}
	status, err := s.changeComponent(slot, "restart", requestID)
	return http.StatusAccepted, status, err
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
	if route.token != "" {
		request.Header.Set("Authorization", "Bearer "+route.token)
		request.Header.Set(corehttp.GenerationHeader, generation)
	}
	response, err := route.transport.RoundTrip(request)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1024))
	return response.StatusCode == http.StatusOK && response.Header.Get(corehttp.GenerationHeader) == generation
}

func (route *coreRoute) observe(ctx context.Context, generation, role string) string {
	ticker := time.NewTicker(healthInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return "stopping"
		case <-route.inactive:
			return role + "_exited"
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
