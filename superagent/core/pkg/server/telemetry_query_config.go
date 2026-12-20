package server

import (
	"fmt"
	"io"
	"net/url"
	"os"
	"slices"
	"strings"
	"syscall"

	"github.com/zoumo/mass/internal/httpaddress"
	"github.com/zoumo/mass/superagent/core/internal/telemetryquery"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

// MetricsQueryConfig selects a Prometheus-compatible range query endpoint.
type MetricsQueryConfig struct {
	Endpoint       string
	CredentialFile string
}

// TraceQueryConfig selects a trace query API and optional stream.
type TraceQueryConfig struct {
	Backend        string
	Endpoint       string
	Stream         string
	CredentialFile string
}

func takeTelemetryQueryConfig(c *Config, fields map[string]any, resolve func(string) string) error {
	for key := range fields {
		if strings.EqualFold(key, "openobserve") {
			return model.Problem("invalid_argument", "openobserve was replaced by metricsQuery and traceQuery. See superagent/telemetry/README.md#migrate-openobserve-query-configuration")
		}
	}
	metrics, err := takeQueryFields(fields, "metricsQuery", "endpoint", "credentialFile")
	if err != nil {
		return err
	}
	traces, err := takeQueryFields(fields, "traceQuery", "backend", "endpoint", "stream", "credentialFile")
	if err != nil {
		return err
	}
	if metrics != nil {
		c.MetricsQuery = &MetricsQueryConfig{
			Endpoint: metrics["endpoint"], CredentialFile: resolve(metrics["credentialFile"]),
		}
	}
	if traces != nil {
		if _, specified := traces["stream"]; traces["backend"] == "tempo" && specified {
			return model.Problem("invalid_argument", "traceQuery.stream is only supported by openobserve")
		}
		c.TraceQuery = &TraceQueryConfig{
			Backend: traces["backend"], Endpoint: traces["endpoint"], Stream: traces["stream"],
			CredentialFile: resolve(traces["credentialFile"]),
		}
	}
	return nil
}

func takeQueryFields(fields map[string]any, section string, allowed ...string) (map[string]string, error) {
	var result map[string]string
	for key, value := range fields {
		if !strings.EqualFold(key, section) {
			continue
		}
		if result != nil {
			return nil, model.Problem("invalid_argument", "configuration contains duplicate "+section+" fields")
		}
		mapping, ok := value.(map[string]any)
		if !ok || len(mapping) == 0 {
			return nil, model.Problem("invalid_argument", section+" must be a nonempty mapping")
		}
		result = make(map[string]string, len(mapping))
		for name, value := range mapping {
			index := slices.IndexFunc(allowed, func(field string) bool { return strings.EqualFold(name, field) })
			if index < 0 {
				return nil, model.Problem("invalid_argument", fmt.Sprintf("%s.%s is an unknown field", section, name))
			}
			field := allowed[index]
			if _, duplicate := result[field]; duplicate {
				return nil, model.Problem("invalid_argument", section+"."+field+" is configured more than once")
			}
			text, ok := value.(string)
			if !ok {
				return nil, model.Problem("invalid_argument", section+"."+field+" must be a string")
			}
			result[field] = text
		}
		delete(fields, key)
	}
	return result, nil
}

func openMetricsQuery(config *MetricsQueryConfig) (*telemetryquery.MetricsClient, error) {
	if config == nil {
		return nil, nil
	}
	endpoint, auth, err := loadQuerySettings("metricsQuery", config.Endpoint, config.CredentialFile)
	if err != nil {
		return nil, err
	}
	if !strings.HasSuffix(endpoint.EscapedPath(), "/api/v1/query_range") {
		return nil, model.Problem("invalid_argument", "metricsQuery.endpoint must be the full range query URL ending in /api/v1/query_range")
	}
	return telemetryquery.NewMetricsClient(endpoint, auth), nil
}

func openTraceQuery(config *TraceQueryConfig) (*telemetryquery.TraceClient, error) {
	if config == nil {
		return nil, nil
	}
	switch config.Backend {
	case "openobserve":
	case "tempo":
		if config.Stream != "" {
			return nil, model.Problem("invalid_argument", "traceQuery.stream is only supported by openobserve")
		}
	default:
		return nil, model.Problem("invalid_argument", "traceQuery.backend must be openobserve or tempo")
	}
	endpoint, auth, err := loadQuerySettings("traceQuery", config.Endpoint, config.CredentialFile)
	if err != nil {
		return nil, err
	}
	if config.Backend == "tempo" {
		return telemetryquery.NewTempoTraceClient(endpoint, auth), nil
	}
	query, err := telemetryquery.NewOpenObserveTraceClient(endpoint, config.Stream, auth)
	if err != nil {
		return nil, model.Problem("invalid_argument", "traceQuery."+err.Error())
	}
	return query, nil
}

func loadQuerySettings(section, address, credentialFile string) (*url.URL, telemetryquery.BasicAuth, error) {
	var auth telemetryquery.BasicAuth
	endpoint, err := httpaddress.ParseBaseURL(address)
	if err != nil {
		return nil, auth, model.Problem("invalid_argument", section+".endpoint "+err.Error())
	}
	if credentialFile == "" {
		return endpoint, auth, nil
	}
	auth, err = readQueryCredential(credentialFile, section+".credentialFile")
	return endpoint, auth, err
}

func readQueryCredential(path, field string) (telemetryquery.BasicAuth, error) {
	var auth telemetryquery.BasicAuth
	invalid := model.Problem("invalid_argument", field+" must be a readable private regular file of at most 4096 bytes")
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return auth, invalid
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() > 4096 {
		return auth, invalid
	}
	data, err := io.ReadAll(io.LimitReader(file, 4097))
	if err != nil || len(data) > 4096 {
		return auth, invalid
	}
	lines := strings.Split(strings.TrimSuffix(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n"), "\n")
	if len(lines) != 2 || lines[0] == "" || strings.Contains(lines[0], ":") || lines[1] == "" {
		return auth, model.Problem("invalid_argument", field+" requires a username and password on separate lines")
	}
	return telemetryquery.BasicAuth{Username: lines[0], Password: lines[1]}, nil
}
