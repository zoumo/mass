package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zoumo/mass/extensions/cua"
	"github.com/zoumo/mass/massd"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/superagent/internal/telemetryquery"
)

type Server struct {
	admitting                    atomic.Bool
	cua                          *cuaHTTP
	bindingOperations            sync.Map
	sessionInputs                sync.Map
	sessionTitleWrites           sync.Map
	internalEventDispatchRetries sync.Map
	runtimeOperations            sync.RWMutex
	ticketWatches                sync.Map
	ticketWatchGroup             sync.WaitGroup
	executionCancel              context.CancelFunc
	executionDone                chan struct{}
	observerCancel               context.CancelFunc
	observerLife                 context.Context
	observerTelemetry            *observerTelemetryGateway
	metricsQuery                 *telemetryquery.MetricsClient
	traceQuery                   *telemetryquery.TraceClient
	embeddedMassd                *massd.Instance
	massdHTTP                    http.Handler
	watchdogMu                   sync.RWMutex
	watchdogStatus               WatchdogSnapshot
	watchdogDone                 chan struct{}
	credentials                  instanceCredentials
	store                        *Store
	config                       Config
	httpLogger                   *slog.Logger
	http                         *http.Server
	listener                     net.Listener
	listenAuthority              string
}

// MassdMountPath is the Core HTTP prefix for the embedded MASS instance.
const MassdMountPath = "/apis/massd"

// StartWithContext starts Core and uses ctx for startup operations.
func StartWithContext(ctx context.Context, c Config, options TelemetryOptions) (_ *Server, result error) {
	metrics, err := openMetricsQuery(c.MetricsQuery)
	if err != nil {
		return nil, err
	}
	defer func() {
		if result != nil {
			metrics.Close()
		}
	}()
	traces, err := openTraceQuery(c.TraceQuery)
	if err != nil {
		return nil, err
	}
	defer func() {
		if result != nil {
			traces.Close()
		}
	}()
	if c.Massd != nil {
		if c.WatchdogInterval > 0 {
			return nil, problem("invalid_argument", "Watchdog requires Core embedded MASS")
		}
		external := *c.Massd
		if err := external.validateEndpoint(); err != nil {
			return nil, err
		}
		if err := external.loadToken(); err != nil {
			return nil, err
		}
		c.Massd = &external
	}
	var relay *cua.StaticRelay
	if c.RemoteComputer != nil {
		var err error
		relay, err = c.RemoteComputer.openRelay()
		if err != nil {
			return nil, err
		}
	}
	gateway, err := newObserverTelemetryGateway(options.OTLP)
	if err != nil {
		return nil, err
	}
	defer func() {
		if result != nil {
			gateway.close()
		}
	}()
	store, err := OpenStore(ctx, c, options)
	if err != nil {
		return nil, err
	}
	defer func() {
		if result != nil {
			result = errors.Join(result, store.Close())
		}
	}()
	credentials, err := c.loadCredentials(true)
	if err != nil {
		return nil, err
	}
	var instance *massd.Instance
	if c.Massd == nil {
		instance, err = startEmbeddedMassd(ctx, c.DataDir, options, credentials.adminToken)
		if err != nil {
			return nil, err
		}
		defer func() {
			if result != nil {
				result = errors.Join(result, instance.Shutdown(context.WithoutCancel(ctx)))
			}
		}()
	}
	if err := c.prepareMCPFiles(); err != nil {
		return nil, err
	}
	l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", c.Listen)
	if err != nil {
		return nil, problem("unavailable", "cannot bind listen address")
	}
	defer func() {
		if result != nil {
			result = errors.Join(result, l.Close())
		}
	}()
	host, _, _ := net.SplitHostPort(c.Listen)
	_, port, _ := net.SplitHostPort(l.Addr().String())
	s := &Server{
		store: store, config: c, listener: l, embeddedMassd: instance, credentials: credentials,
		observerTelemetry: gateway, metricsQuery: metrics, traceQuery: traces, httpLogger: c.HTTPLogger,
	}
	if host != "" && net.ParseIP(host) == nil {
		s.listenAuthority = net.JoinHostPort(host, port)
	}
	if instance != nil {
		s.massdHTTP = http.StripPrefix(MassdMountPath, instance.Handler())
	}
	if err := store.resetReadyBindings(ctx); err != nil {
		return nil, err
	}
	if relay != nil {
		s.cua = newCUAHTTP(ctx, store, cuaPTYIdleTimeout, relay)
	}
	life, cancel := context.WithCancel(context.WithoutCancel(ctx))
	s.executionCancel = cancel
	s.executionDone = make(chan struct{})
	go s.coordinate(life)
	s.observerLife, s.observerCancel = context.WithCancel(context.WithoutCancel(ctx))
	routes := s.newHTTPAPI()
	s.http = &http.Server{Handler: s.accessLogHTTP(s.guardHTTP(routes.router)), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second}
	s.admitting.Store(true)
	if c.WatchdogInterval > 0 {
		s.watchdogStatus = WatchdogSnapshot{Enabled: true, Running: true}
		s.watchdogDone = make(chan struct{})
		go s.watchdogLoop(life)
	}
	return s, nil
}

func (s *Server) httpLog() *slog.Logger {
	if s.httpLogger != nil {
		return s.httpLogger
	}
	return slog.Default()
}

func (s *Server) Endpoint() string {
	endpoint := url.URL{Scheme: "http", Host: s.listener.Addr().String()}
	return endpoint.String()
}

func (s *Server) Serve() error {
	err := s.http.Serve(s.listener)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (s *Server) Shutdown(ctx context.Context) (result error) {
	if s.cua != nil {
		s.cua.beginShutdown(ctx)
	}
	s.admitting.Store(false)
	if s.embeddedMassd != nil {
		// Stop admitting WebSocket work while Core drains its own calls.
		s.embeddedMassd.Handler().CloseExternalAdmission()
		defer func() {
			if result != nil {
				s.embeddedMassd.Handler().Shutdown()
			}
		}()
	}
	defer s.metricsQuery.Close()
	defer s.traceQuery.Close()
	defer s.observerTelemetry.close()
	// Shutdown closes admission before waiting for active requests. A timeout never
	// closes SQLite underneath an active transaction; the process exits without a false receipt.
	if s.executionCancel != nil {
		s.executionCancel()
	}
	s.observerCancel()
	var cuaDone chan error
	if s.cua != nil {
		defer s.cua.relay.CloseIdleConnections()
		cuaDone = make(chan error, 1)
		// Drain PTY state and stop accepting HTTP connections concurrently.
		go func() { cuaDone <- s.cua.shutdown(ctx) }()
	}
	err := s.http.Shutdown(ctx)
	var cuaErr error
	if cuaDone != nil {
		cuaErr = shutdownError("drain CUA PTYs", <-cuaDone)
	}
	if err != nil {
		_ = s.http.Close()
		return errors.Join(cuaErr, shutdownError("drain Core HTTP requests", err))
	}
	if s.executionDone != nil {
		select {
		case <-s.executionDone:
		case <-ctx.Done():
			return errors.Join(cuaErr, shutdownError("wait for Core execution coordinator", ctx.Err()))
		}
	}
	if s.watchdogDone != nil {
		select {
		case <-s.watchdogDone:
		case <-ctx.Done():
			return errors.Join(cuaErr, shutdownError("wait for Core Watchdog loop", ctx.Err()))
		}
	}
	if s.embeddedMassd == nil {
		return errors.Join(cuaErr, shutdownError("close Core store", s.store.Close()))
	}
	return errors.Join(cuaErr,
		shutdownError("shut down embedded MASS", s.embeddedMassd.Shutdown(ctx)),
		shutdownError("close Core store", s.store.Close()))
}

func shutdownError(stage string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", stage, err)
}

func (s *Server) guardHTTP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		expectedHost := s.listener.Addr().String()
		if local, ok := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr); ok {
			expectedHost = net.JoinHostPort(local.IP.String(), strconv.Itoa(local.Port))
		}
		allowedReadHost := isTrustedResourceRead(r.URL.Path) && isReadMethod(r.Method) && slices.Contains(s.config.ReadAllowedHosts, r.Host)
		operatorMessageList := r.URL.Path == triggerMessagesPath && hasOperatorMessageFilter(r.URL.Query())
		directHost := matchesCoreHost(r.Host, expectedHost) || matchesCoreHost(r.Host, s.listenAuthority)
		if !directHost && (!allowedReadHost || operatorMessageList) {
			s.fail(w, problem("forbidden", "Host must match the Core endpoint"))
			return
		}
		if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
			s.fail(w, problem("forbidden", "cross-site requests are not allowed"))
			return
		}
		if s.massdHTTP != nil && r.URL.Path == MassdMountPath+rpcwire.WebSocketPath {
			// MASS owns WebSocket Origin and bearer checks.
			next.ServeHTTP(w, r)
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && origin != "http://"+r.Host {
			s.fail(w, problem("forbidden", "foreign Origin is not allowed"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func matchesCoreHost(host, authority string) bool {
	return authority != "" && (strings.EqualFold(host, authority) || strings.EqualFold(host+":80", authority))
}

func isReadMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead
}

func (s *Server) coreRecord(ctx context.Context, kind, id string, trace, observe bool) (json.RawMessage, error) {
	raw, err := s.store.getRecord(ctx, kind, id, nil, nil, trace)
	if err == nil && kind == "tickets" && observe {
		raw = s.observeTicket(ctx, raw)
	}
	return raw, err
}

//nolint:contextcheck // Response scrubbing intentionally outlives request cancellation.
func (s *Server) fail(w http.ResponseWriter, err error) {
	status, body := coreFailure(err)
	s.write(w, status, body)
}

func coreFailure(err error) (int, coreHTTPError) {
	var e *Error
	if !errors.As(err, &e) {
		e = problem("unavailable", "operation failed")
	}
	status := http.StatusBadRequest
	switch e.Code {
	case "unauthorized":
		status = 401
	case "forbidden":
		status = 403
	case "not_found":
		status = 404
	case "conflict", "failed_precondition", "unsupported", "stale_binding":
		status = 409
	case "unavailable":
		status = 503
	}
	return status, coreHTTPError{Error: e}
}

//nolint:contextcheck // Response scrubbing intentionally outlives request cancellation.
func (s *Server) write(w http.ResponseWriter, status int, v any) {
	body, err := s.responseJSON(context.Background(), v)
	if err != nil {
		http.Error(w, "response encoding failed", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body+"\n")
}

func (s *Server) responseJSON(ctx context.Context, v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	// Never return a reusable credential, even if untrusted text contains it.
	body := string(b)
	configured := []string{s.credentials.triggerToken, s.credentials.adminToken}
	if s.config.Massd != nil {
		configured = append(configured, s.config.Massd.token)
	}
	roleTokens, err := s.store.bindingTokens(ctx)
	if err != nil {
		return "", err
	}
	if frame, ok := v.(sessionChatFrame); ok && frame.Event != nil && frame.Event.Native != nil {
		return redactNativeFrame(b, append(configured, roleTokens...))
	}
	for _, token := range configured {
		if token == "" {
			continue
		}
		encoded, err := json.Marshal(token)
		if err != nil {
			return "", err
		}
		needle := string(encoded[1 : len(encoded)-1])
		// MCP tool text includes an escaped copy of the structured JSON.
		if needle != token {
			doubleEncoded, err := json.Marshal(needle)
			if err != nil {
				return "", err
			}
			body = strings.ReplaceAll(body, string(doubleEncoded[1:len(doubleEncoded)-1]), "[redacted]")
		}
		body = strings.ReplaceAll(body, needle, "[redacted]")
	}
	for _, token := range roleTokens {
		if token != "" {
			body = strings.ReplaceAll(body, token, "[redacted]")
		}
	}
	return body, nil
}

// Walk JSON tokens in wire order so duplicate members and unrelated numbers
// survive credential redaction.
func redactNativeFrame(body []byte, tokens []string) (string, error) {
	const marker = "[redacted]"
	var replacements []string
	for _, token := range tokens {
		if token == "" {
			continue
		}
		replacements = append(replacements, token, marker)
		encoded, err := json.Marshal(token)
		if err != nil {
			return "", err
		}
		escaped := string(encoded[1 : len(encoded)-1])
		if escaped != token {
			replacements = append(replacements, escaped, marker)
		}
	}
	if len(replacements) == 0 {
		return string(body), nil
	}

	replace := strings.NewReplacer(replacements...)
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var output strings.Builder
	var offset int64
	for {
		start := decoder.InputOffset()
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			output.Write(body[offset:])
			return output.String(), nil
		}
		if err != nil {
			return "", err
		}
		end := decoder.InputOffset()
		var redacted string
		switch value := token.(type) {
		case string:
			redacted = replace.Replace(value)
			if redacted == value {
				continue
			}
			// Between token offsets, the decoder may have skipped a comma or colon.
			start += int64(bytes.IndexByte(body[start:end], '"'))
		case json.Number:
			if replace.Replace(value.String()) == value.String() {
				continue
			}
			// Replacing part of a number in place would produce invalid JSON.
			start = end - int64(len(value))
			redacted = marker
		default:
			continue
		}
		encoded, err := json.Marshal(redacted)
		if err != nil {
			return "", err
		}
		output.Write(body[offset:start])
		output.Write(encoded)
		offset = end
	}
}
