package server

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

const (
	maxHTTPLogPath      = 512
	maxHTTPLogUserAgent = 256
)

type (
	requestIDContextKey      struct{}
	requestTraceIDContextKey struct{}
	httpRouteContextKey      struct{}
)

type httpRouteInfo struct {
	pattern string
}

var requestIDFallback atomic.Uint64

func newRequestID() string {
	var value [8]byte
	if _, err := rand.Read(value[:]); err == nil {
		return hex.EncodeToString(value[:])
	}
	return fmt.Sprintf("%016x", requestIDFallback.Add(1)^uint64(time.Now().UnixNano()))
}

func requestIDFromContext(ctx context.Context) string {
	value, _ := ctx.Value(requestIDContextKey{}).(string)
	return value
}

func requestTraceIDFromContext(ctx context.Context) string {
	value, _ := ctx.Value(requestTraceIDContextKey{}).(string)
	return value
}

func validTraceID(ctx context.Context, traceparent string) string {
	if traceparent == "" {
		return ""
	}
	ctx = (propagation.TraceContext{}).Extract(ctx, propagation.MapCarrier{"traceparent": traceparent})
	span := trace.SpanContextFromContext(ctx)
	if !span.IsValid() {
		return ""
	}
	return span.TraceID().String()
}

func boundedLogString(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return value[:limit]
}

// MaxBytesReader marks the original server response when a request exceeds its
// limit. Pass through wrappers so that connection handling keeps that signal.
func httpMaxBytesReader(w http.ResponseWriter, body io.ReadCloser, limit int64) io.ReadCloser {
	for range 16 {
		unwrapper, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			break
		}
		next := unwrapper.Unwrap()
		if next == nil || next == w {
			break
		}
		w = next
	}
	return http.MaxBytesReader(w, body, limit)
}

type accessResponseWriter struct {
	http.ResponseWriter
	status   int
	bytes    int64
	writeErr error
	hijacked bool
}

var (
	_ http.ResponseWriter = (*accessResponseWriter)(nil)
	_ http.Hijacker       = (*accessResponseWriter)(nil)
	_ http.Flusher        = (*accessResponseWriter)(nil)
	_ http.Pusher         = (*accessResponseWriter)(nil)
)

func (w *accessResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *accessResponseWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *accessResponseWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	if err != nil && w.writeErr == nil {
		w.writeErr = err
	}
	return n, err
}

func (w *accessResponseWriter) Flush() {
	_ = w.FlushError()
}

func (w *accessResponseWriter) FlushError() error {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if flusher, ok := w.ResponseWriter.(interface{ FlushError() error }); ok {
		return flusher.FlushError()
	}
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
		return nil
	}
	return http.ErrNotSupported
}

func (w *accessResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, http.ErrNotSupported
	}
	conn, readWriter, err := hijacker.Hijack()
	if err == nil {
		if w.status == 0 {
			w.status = http.StatusSwitchingProtocols
		}
		w.hijacked = true
	}
	return conn, readWriter, err
}

func (w *accessResponseWriter) Push(target string, options *http.PushOptions) error {
	pusher, ok := w.ResponseWriter.(http.Pusher)
	if !ok {
		return http.ErrNotSupported
	}
	return pusher.Push(target, options)
}

func (s *Server) accessLogHTTP(next http.Handler) http.Handler {
	logger := s.httpLog()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		requestID := newRequestID()
		traceID := validTraceID(r.Context(), r.Header.Get("Traceparent"))
		route := &httpRouteInfo{}
		ctx := context.WithValue(r.Context(), requestIDContextKey{}, requestID)
		ctx = context.WithValue(ctx, httpRouteContextKey{}, route)
		if traceID != "" {
			ctx = context.WithValue(ctx, requestTraceIDContextKey{}, traceID)
		}
		r = r.WithContext(ctx)
		path := boundedLogString(r.URL.Path, maxHTTPLogPath)
		logger.Info("Core HTTP request",
			"phase", "received",
			"requestId", requestID,
			"method", r.Method,
			"path", path,
			"protocol", r.Proto,
			"remoteAddr", r.RemoteAddr,
			"contentLength", r.ContentLength,
			"userAgent", boundedLogString(r.UserAgent(), maxHTTPLogUserAgent),
			"traceId", traceID,
		)

		response := &accessResponseWriter{ResponseWriter: w}
		outcome := "completed"
		defer func() {
			if recovered := recover(); recovered != nil {
				outcome = "panic"
				if response.status == 0 {
					response.status = http.StatusInternalServerError
				}
				logHTTPFinished(logger, r, path, requestID, route.pattern, response, start, outcome)
				panic(recovered)
			}
			if response.writeErr != nil {
				outcome = "write_error"
			}
			logHTTPFinished(logger, r, path, requestID, route.pattern, response, start, outcome)
		}()
		next.ServeHTTP(response, r)
	})
}

func (s *Server) captureHTTPRoute(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r)
		route, _ := r.Context().Value(httpRouteContextKey{}).(*httpRouteInfo)
		if route == nil {
			return
		}
		route.pattern = chi.RouteContext(r.Context()).RoutePattern()
	})
}

func logHTTPFinished(logger *slog.Logger, r *http.Request, path, requestID, route string, response *accessResponseWriter, start time.Time, outcome string) {
	status := response.status
	if status == 0 {
		status = http.StatusOK
	}
	args := []any{
		"phase", "finished",
		"requestId", requestID,
		"method", r.Method,
		"path", path,
		"route", route,
		"status", status,
		"responseBytes", response.bytes,
		"durationMs", time.Since(start).Milliseconds(),
		"outcome", outcome,
		"hijacked", response.hijacked,
	}
	if response.writeErr != nil {
		args = append(args, "writeError", response.writeErr.Error())
	}
	logger.Info("Core HTTP request", args...)
}
