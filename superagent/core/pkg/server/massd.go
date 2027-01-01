package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/go-viper/mapstructure/v2"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/transport/unixsocket"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

const embeddedMassdDir = "massd"

var ErrMASSCredential = errors.New("MASS credential unavailable")

type MassdConfig struct {
	Endpoint  string `mapstructure:"endpoint"`
	Socket    string `mapstructure:"socket"`
	TokenFile string `mapstructure:"tokenFile"`
	token     string
	tokenFile corehttp.CredentialFileID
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

func (c MassdConfig) validateEndpoint() error {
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

func loadMassdToken(config *MassdConfig) error {
	if config.TokenFile != "" {
		token, identity, err := config.readTokenFile(0)
		if err != nil {
			return err
		}
		config.token, config.tokenFile = token, identity
	}
	return nil
}

func (c MassdConfig) readTokenFile(limit int64) (string, corehttp.CredentialFileID, error) {
	var identity corehttp.CredentialFileID
	invalid := fmt.Errorf("%w: %w", ErrMASSCredential, model.Problem("invalid_argument", "massd.tokenFile must be a readable private regular file"))
	file, err := os.OpenFile(c.TokenFile, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", identity, invalid
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return "", identity, invalid
	}
	var reader io.Reader = file
	if limit > 0 {
		reader = io.LimitReader(file, limit+1)
	}
	data, err := io.ReadAll(reader)
	if err != nil || limit > 0 && int64(len(data)) > limit {
		return "", identity, invalid
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", identity, fmt.Errorf("%w: %w", ErrMASSCredential, model.Problem("invalid_argument", "empty massd tokenFile"))
	}
	if c.Socket != "" && strings.ContainsAny(token, " \t\r\n") {
		return "", identity, fmt.Errorf("%w: %w", ErrMASSCredential, model.Problem("invalid_argument", "massd.tokenFile must contain one Bearer token"))
	}
	return token, corehttp.OpenedCredentialFileID(info), nil
}

func (c MassdConfig) Probe(ctx context.Context) error {
	if err := loadMassdToken(&c); err != nil {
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

func (s *Server) massClient() (*coreMASS, error) {
	options := client.Options{
		WriteTimeout:              5 * time.Second,
		SubscriptionQueueCapacity: 32,
		ChatSubscriptionQueueWait: 5 * time.Second,
	}
	mass, err := s.config.Massd.client(options)
	if err != nil {
		return nil, err
	}
	return &coreMASS{mass}, nil
}

func (c MassdConfig) client(options client.Options) (*client.Client, error) {
	options.SocketPath = c.Socket
	options.ExpectedServerVersion = c.version
	return client.New(c.Endpoint, c.token, options)
}
