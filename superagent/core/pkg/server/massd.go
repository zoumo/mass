package server

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-viper/mapstructure/v2"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/massd"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/pkg/transport/unixsocket"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

const embeddedMassdDir = "massd"

var ErrMASSCredential = errors.New("MASS credential unavailable")

type MassdConfig struct {
	Endpoint  string `mapstructure:"endpoint"`
	Socket    string `mapstructure:"socket"`
	TokenFile string `mapstructure:"tokenFile"`
	token     string
	version   string
}

func NewSharedMassdConfig(endpoint, socket, tokenFile, version string) *MassdConfig {
	return &MassdConfig{Endpoint: endpoint, Socket: socket, TokenFile: tokenFile, version: version}
}

func takeMassdConfig(fields map[string]any) (*MassdConfig, error) {
	var config *MassdConfig
	for name, raw := range fields {
		if !strings.EqualFold(name, "massd") {
			continue
		}
		if config != nil {
			return nil, model.Problem("invalid_argument", "configuration contains duplicate massd fields")
		}
		mapping, ok := raw.(map[string]any)
		if !ok {
			return nil, model.Problem("invalid_argument", "massd must be a mapping with an endpoint")
		}
		seen := make(map[string]bool, len(mapping))
		for field := range mapping {
			key := strings.ToLower(field)
			if seen[key] {
				return nil, model.Problem("invalid_argument", "massd configuration contains duplicate fields")
			}
			seen[key] = true
		}
		config = &MassdConfig{}
		decoder, err := mapstructure.NewDecoder(&mapstructure.DecoderConfig{ErrorUnused: true, Result: config})
		if err != nil {
			return nil, err
		}
		if err := decoder.Decode(raw); err != nil {
			return nil, model.Problem("invalid_argument", "massd configuration contains unknown or invalid fields")
		}
		delete(fields, name)
	}
	return config, nil
}

func (c *MassdConfig) validateEndpoint() error {
	if _, err := client.WebSocketEndpoint(c.Endpoint); err != nil {
		return model.Problem("invalid_argument", "massd.endpoint must be a ws/wss MASS endpoint")
	}
	if c.Socket != "" {
		if err := unixsocket.ValidatePath(c.Socket); err != nil {
			return model.Problem("invalid_argument", "massd.socket: "+err.Error())
		}
		if c.TokenFile == "" {
			return model.Problem("invalid_argument", "massd.socket requires massd.tokenFile")
		}
	}
	return nil
}

func (c *MassdConfig) loadToken() error {
	if c.TokenFile != "" {
		data, err := readPrivate(c.TokenFile)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrMASSCredential, model.Problem("invalid_argument", "massd.tokenFile must be a readable private regular file"))
		}
		c.token = strings.TrimSpace(string(data))
		if c.token == "" {
			return fmt.Errorf("%w: %w", ErrMASSCredential, model.Problem("invalid_argument", "empty massd tokenFile"))
		}
		if c.Socket != "" && strings.ContainsAny(c.token, " \t\r\n") {
			return fmt.Errorf("%w: %w", ErrMASSCredential, model.Problem("invalid_argument", "massd.tokenFile must contain one Bearer token"))
		}
	}
	return nil
}

func (c MassdConfig) Probe(ctx context.Context) error {
	if err := c.loadToken(); err != nil {
		return err
	}
	mass, err := client.New(c.Endpoint, c.token, client.Options{
		SocketPath: c.Socket, WriteTimeout: time.Second, SubscriptionQueueCapacity: 1,
	})
	if err != nil {
		return err
	}
	defer mass.Close()
	return mass.Initialize(ctx, nil, nil)
}

func takeRuntimes(fields map[string]any) ([]massd.RuntimeDeclaration, error) {
	var declarations []massd.RuntimeDeclaration
	for key, value := range fields {
		if !strings.EqualFold(key, "runtimes") {
			continue
		}
		delete(fields, key)
		entries, ok := value.([]any)
		if !ok || declarations != nil {
			return nil, model.Problem("invalid_argument", "runtimes must be a single list")
		}
		declarations = make([]massd.RuntimeDeclaration, len(entries))
		for index, entry := range entries {
			fields, ok := entry.(map[string]any)
			if !ok {
				return nil, model.Problem("invalid_argument", fmt.Sprintf("runtimes[%d] must be a mapping", index))
			}
			name, _ := fields["name"].(string)
			kind, _ := fields["type"].(string)
			config, _ := fields["config"].(map[string]any)
			switch {
			case name == "":
				return nil, model.Problem("invalid_argument", fmt.Sprintf("runtimes[%d].name must be a nonempty string", index))
			case kind == "":
				return nil, model.Problem("invalid_argument", fmt.Sprintf("runtimes[%d].type must be a nonempty string", index))
			case config == nil:
				return nil, model.Problem("invalid_argument", fmt.Sprintf("runtimes[%d].config must be an object", index))
			case len(fields) != 3:
				return nil, model.Problem("invalid_argument", fmt.Sprintf("runtimes[%d] contains unknown fields", index))
			}
			declarations[index] = massd.RuntimeDeclaration{Name: name, Type: kind, Config: config}
		}
	}
	return declarations, nil
}

func (c Config) startEmbeddedMassd(ctx context.Context, options TelemetryOptions, adminToken string) (*massd.Instance, error) {
	return massd.Start(ctx, massd.Options{
		DataDir:            filepath.Join(c.DataDir, embeddedMassdDir),
		Runtimes:           c.Runtimes,
		SessionIdleTimeout: service.DefaultSessionIdleTimeout,
		Transport: transport.Options{
			Token: adminToken, WriteTimeout: massd.DefaultWriteTimeout,
			TracerProvider: options.Traces, MeterProvider: options.Metrics,
		},
	})
}

func (s *Server) massClient() (*client.Client, error) {
	options := client.Options{
		WriteTimeout:              5 * time.Second,
		SubscriptionQueueCapacity: 32,
		ChatSubscriptionQueueWait: 5 * time.Second,
	}
	if s.embeddedMassd != nil {
		return client.NewInProcess(s.embeddedMassd.Handler().Connect, options)
	}
	return s.config.Massd.client(options)
}

func (c MassdConfig) client(options client.Options) (*client.Client, error) {
	options.SocketPath = c.Socket
	options.ExpectedServerVersion = c.version
	return client.New(c.Endpoint, c.token, options)
}
