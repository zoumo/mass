// Package otlpexport resolves process OTLP settings and initializes SDK providers.
package otlpexport

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/http/httpguts"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/zoumo/mass/internal/httpaddress"
)

const (
	HTTPProtobuf = "http/protobuf"
	GRPC         = "grpc"
)

// Config describes the enabled OTLP signals. A nil signal is disabled.
type Config struct {
	Traces         *SignalConfig
	Metrics        *SignalConfig
	MetricInterval time.Duration
}

// SignalConfig supplies the same resolved upstream settings to the SDK and Web relay.
type SignalConfig struct {
	Endpoint *url.URL
	Protocol string
	Headers  map[string]string
	TLS      *tls.Config
	Timeout  time.Duration
}

// DialOptions uses the security selected by the endpoint scheme.
func (s SignalConfig) DialOptions() []grpc.DialOption {
	if s.TLS == nil {
		return []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	}
	return []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(s.TLS))}
}

// LoadEnv reads standard OTLP environment variables once per process start.
func LoadEnv() (Config, error) {
	var config Config
	var err error
	config.Traces, err = loadSignal("TRACES")
	if err != nil {
		return Config{}, err
	}
	config.Metrics, err = loadSignal("METRICS")
	if err != nil {
		return Config{}, err
	}
	if config.Metrics != nil {
		const key = "OTEL_METRIC_EXPORT_INTERVAL"
		config.MetricInterval, err = milliseconds(key, os.Getenv(key), time.Minute)
		if err != nil {
			return Config{}, err
		}
	}
	return config, nil
}

func loadSignal(signal string) (*SignalConfig, error) {
	key := "OTEL_" + signal + "_EXPORTER"
	switch os.Getenv(key) {
	case "", "none":
		return nil, nil
	case "otlp":
	default:
		return nil, fmt.Errorf("%s must be none or otlp", key)
	}

	protocolKey, protocol := setting(signal, "PROTOCOL")
	switch protocol {
	case "":
		protocol = HTTPProtobuf
	case HTTPProtobuf, GRPC:
	default:
		return nil, fmt.Errorf("%s must be http/protobuf or grpc", protocolKey)
	}
	endpoint, err := resolveEndpoint(signal, protocol)
	if err != nil {
		return nil, err
	}

	headersKey, headersValue := setting(signal, "HEADERS")
	headers, err := parseHeaders(headersKey, headersValue, protocol)
	if err != nil {
		return nil, err
	}
	timeoutKey, timeoutValue := setting(signal, "TIMEOUT")
	timeout, err := milliseconds(timeoutKey, timeoutValue, 10*time.Second)
	if err != nil {
		return nil, err
	}
	tlsConfig, err := loadTLS(signal, endpoint)
	if err != nil {
		return nil, err
	}
	return &SignalConfig{
		Protocol: protocol, Endpoint: endpoint, Headers: headers, TLS: tlsConfig, Timeout: timeout,
	}, nil
}

func setting(signal, name string) (string, string) {
	key := "OTEL_EXPORTER_OTLP_" + signal + "_" + name
	value := os.Getenv(key)
	if value != "" {
		return key, value
	}
	key = "OTEL_EXPORTER_OTLP_" + name
	return key, os.Getenv(key)
}

func resolveEndpoint(signal, protocol string) (*url.URL, error) {
	key, raw := setting(signal, "ENDPOINT")
	if raw == "" {
		if protocol == GRPC {
			raw = "http://localhost:4317"
		} else {
			raw = "https://localhost:4318"
		}
	}
	if protocol == GRPC {
		endpoint, err := httpaddress.ParseOrigin(raw)
		if err != nil {
			return nil, fmt.Errorf("%s %w", key, err)
		}
		if endpoint.Port() == "" {
			port := "80"
			if endpoint.Scheme == "https" {
				port = "443"
			}
			endpoint.Host = net.JoinHostPort(endpoint.Hostname(), port)
		}
		return endpoint, nil
	}

	endpoint, err := httpaddress.ParseBaseURL(raw)
	if err != nil {
		return nil, fmt.Errorf("%s %w", key, err)
	}
	if key == "OTEL_EXPORTER_OTLP_ENDPOINT" {
		return endpoint.JoinPath("v1", strings.ToLower(signal)), nil
	}
	if endpoint.Path == "" {
		endpoint.Path = "/"
	}
	return endpoint, nil
}

func milliseconds(key, raw string, fallback time.Duration) (time.Duration, error) {
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value <= 0 || value > math.MaxInt64/int64(time.Millisecond) {
		return 0, fmt.Errorf("%s must be a positive number of milliseconds", key)
	}
	return time.Duration(value) * time.Millisecond, nil
}

func parseHeaders(key, raw, protocol string) (map[string]string, error) {
	if raw == "" {
		return nil, nil
	}
	headers := make(map[string]string)
	for pair := range strings.SplitSeq(raw, ",") {
		name, encodedValue, ok := strings.Cut(pair, "=")
		name = strings.ToLower(strings.TrimSpace(name))
		value, err := url.PathUnescape(encodedValue)
		value = strings.TrimSpace(value)
		if !ok || err != nil || !httpguts.ValidHeaderFieldName(name) ||
			!validHeaderValue(protocol, name, value) {
			return nil, fmt.Errorf("%s must contain valid comma-separated key=value pairs", key)
		}
		headers[name] = value
	}
	return headers, nil
}

func validHeaderValue(protocol, name, value string) bool {
	if protocol != GRPC {
		return httpguts.ValidHeaderFieldValue(value)
	}
	for _, c := range name {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && !strings.ContainsRune("-_.", c) {
			return false
		}
	}
	if strings.HasSuffix(name, "-bin") {
		return true
	}
	for _, c := range value {
		if c < ' ' || c > '~' {
			return false
		}
	}
	return true
}

func loadTLS(signal string, endpoint *url.URL) (*tls.Config, error) {
	if endpoint.Scheme != "https" {
		return nil, nil
	}
	config := &tls.Config{MinVersion: tls.VersionTLS12}
	if key, path := setting(signal, "CERTIFICATE"); path != "" {
		pem, err := os.ReadFile(path)
		roots := x509.NewCertPool()
		if err != nil || !roots.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("%s must name a readable PEM certificate file", key)
		}
		config.RootCAs = roots
	}

	certKey, certPath := setting(signal, "CLIENT_CERTIFICATE")
	keyKey, keyPath := setting(signal, "CLIENT_KEY")
	if certPath != "" || keyPath != "" {
		if certPath == "" || keyPath == "" {
			return nil, fmt.Errorf("%s and %s must be configured together", certKey, keyKey)
		}
		cert, err := tls.LoadX509KeyPair(certPath, keyPath)
		if err != nil {
			return nil, fmt.Errorf("%s and %s must name a valid PEM certificate and key pair", certKey, keyKey)
		}
		config.Certificates = []tls.Certificate{cert}
	}
	return config, nil
}
