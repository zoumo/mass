package server

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/go-viper/mapstructure/v2"
	"github.com/spf13/viper"
	"go.yaml.in/yaml/v3"

	"github.com/zoumo/mass/internal/httpaddress"
	"github.com/zoumo/mass/massd/pkg/massd"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

type FeaturesConfig struct {
	CodeModeCoreTools bool `mapstructure:"-"`
}

type Config struct {
	Runtimes         []massd.RuntimeDeclaration `mapstructure:"-"`
	Massd            *MassdConfig               `mapstructure:"massd"`
	Sessions         SessionsConfig             `mapstructure:"sessions"`
	Features         FeaturesConfig             `mapstructure:"-"`
	RemoteComputer   *RemoteComputerConfig      `mapstructure:"-"`
	DataDir          string                     `mapstructure:"dataDir"`
	Listen           string                     `mapstructure:"listen"`
	ExternalURL      string                     `mapstructure:"externalURL"`
	ReadAllowedHosts []string                   `mapstructure:"readAllowedHosts"`
	// StorageMaxPages optionally bounds SQLite main database growth (4096-byte pages).
	StorageMaxPages int                 `mapstructure:"storageMaxPages"`
	MetricsQuery    *MetricsQueryConfig `mapstructure:"-"`
	TraceQuery      *TraceQueryConfig   `mapstructure:"-"`
	// ComposeTriggerStatus reads Trigger observations from the local supervisor.
	ComposeTriggerStatus func(context.Context) corehttp.TriggerStatuses `mapstructure:"-"`
	AcquireDataLock      func(string) error                             `mapstructure:"-"`
	WatchdogInterval     time.Duration                                  `mapstructure:"-"`
	IdleReminderDelay    time.Duration                                  `mapstructure:"idleReminderDelay"`
	WatchdogLogger       *slog.Logger                                   `mapstructure:"-"`
	HTTPLogger           *slog.Logger                                   `mapstructure:"-"`
	SupervisorGeneration string                                         `mapstructure:"-"`
	codeModeBinaryPath   string

	ComponentConfig           *ComponentConfig `mapstructure:"-"`
	ComponentConfigToken      string           `mapstructure:"-"`
	ComponentConfigRevision   uint64           `mapstructure:"-"`
	WatchdogEvidenceTokenFile string           `mapstructure:"watchdogEvidenceTokenFile"`
	watchdogEvidenceToken     string
}

func LoadConfig(path string) (Config, error) {
	return loadConfig(path, nil, "", "")
}

// LoadComposeConfig reads a Core section from Compose.
func LoadComposeConfig(path string, section io.Reader) (Config, error) {
	return loadConfig(path, section, "", "")
}

func LoadSupervisorConfig(path string, input io.Reader, origin, dataDir, generation string) (Config, error) {
	config, err := loadConfig(path, input, origin, dataDir)
	if err != nil {
		return config, err
	}
	if config.Runtimes != nil {
		return config, model.Problem("invalid_argument", "supervised Core cannot declare embedded runtimes; configure them in massd")
	}
	if config.DataDir != dataDir {
		return config, model.Problem("invalid_argument", "supervised Core dataDir must match the deployment core directory")
	}
	if filepath.Base(dataDir) != "core" {
		return config, model.Problem("invalid_argument", "supervised Core dataDir must be the deployment core directory")
	}
	for _, path := range []string{dataDir, config.Sessions.Router.Workspace} {
		resolved, err := resolveExistingPrefix(path)
		relative, relErr := filepath.Rel(dataDir, resolved)
		if err != nil || relErr != nil || resolved != path || !filepath.IsLocal(relative) {
			return config, model.Problem("invalid_argument", "supervised Core workspace and data must remain in the deployment without aliases")
		}
	}
	if _, err := os.Lstat(filepath.Join(dataDir, embeddedMassdDir)); !errors.Is(err, os.ErrNotExist) {
		return config, model.Problem("invalid_argument", "supervised Core cannot use an existing embedded MASS data directory")
	}
	config.SupervisorGeneration = generation
	return config, nil
}

func resolveExistingPrefix(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errors.New("path must be absolute")
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil || !errors.Is(err, os.ErrNotExist) || path == "/" {
		return resolved, err
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return "", errors.New("path contains an unresolved link")
	}
	parent, err := resolveExistingPrefix(filepath.Dir(path))
	return filepath.Join(parent, filepath.Base(path)), err
}

func loadConfig(path string, section io.Reader, supervisorOrigin, managedDataDir string) (Config, error) {
	var c Config
	v := viper.New()
	v.SetConfigFile(path)
	v.SetConfigType("yaml")
	if managedDataDir == "" {
		managedDataDir = "./superagent-core-data"
	}
	v.SetDefault("dataDir", managedDataDir)
	v.SetDefault("listen", "127.0.0.1:24370")
	if section == nil {
		file, err := os.Open(path)
		if err != nil {
			return c, model.Problem("invalid_argument", "cannot read YAML configuration")
		}
		defer file.Close()
		section = file
	}
	var fields map[string]any
	input := yaml.NewDecoder(section)
	if err := input.Decode(&fields); err != nil {
		return c, model.Problem("invalid_argument", "cannot read YAML configuration")
	}
	if supervisorOrigin != "" && (fields == nil || input.Decode(new(any)) != io.EOF) {
		return c, model.Problem("invalid_argument", "supervised Core configuration must be one YAML mapping")
	}
	base, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return c, err
	}
	resolve := func(p string) string {
		if p != "" && !filepath.IsAbs(p) {
			return filepath.Join(base, p)
		}
		if p != "" {
			return filepath.Clean(p)
		}
		return p
	}
	if err := takeTelemetryQueryConfig(&c, fields, resolve); err != nil {
		return c, err
	}
	// Viper normalizes keys in place. Validate this section against the original
	// YAML fields so a case-insensitive duplicate cannot hide an invalid value.
	remoteComputer, err := decodeRemoteComputer(fields)
	if err != nil {
		return c, err
	}
	features, err := decodeFeatures(fields)
	if err != nil {
		return c, err
	}
	sessions, err := takeSessionsConfig(fields)
	if err != nil {
		return c, err
	}
	external, err := takeMassdConfig(fields)
	if err != nil {
		return c, err
	}
	c.Runtimes, err = takeRuntimes(fields)
	if err != nil {
		return c, err
	}
	if external != nil && c.Runtimes != nil {
		return c, model.Problem("invalid_argument", "runtimes and external massd are mutually exclusive")
	}
	if err := v.MergeConfigMap(fields); err != nil {
		return c, model.Problem("invalid_argument", "cannot read YAML configuration")
	}
	// Decode the original mapping so unknown empty and null fields are rejected.
	c.DataDir = v.GetString("dataDir")
	c.Listen = v.GetString("listen")
	decoder, err := mapstructure.NewDecoder(&mapstructure.DecoderConfig{
		ErrorUnused:      true,
		WeaklyTypedInput: true,
		DecodeHook: mapstructure.ComposeDecodeHookFunc(
			mapstructure.StringToTimeDurationHookFunc(),
			mapstructure.StringToWeakSliceHookFunc(","),
		),
		Result: &c,
	})
	if err != nil {
		return c, err
	}
	if err := decoder.Decode(fields); err != nil {
		return c, model.Problem("invalid_argument", "configuration contains unknown or invalid fields")
	}
	c.DataDir = resolve(c.DataDir)
	c.WatchdogEvidenceTokenFile = resolve(c.WatchdogEvidenceTokenFile)
	c.Features = features
	c.RemoteComputer = remoteComputer
	if c.RemoteComputer != nil {
		if err := c.RemoteComputer.resolvePaths(resolve); err != nil {
			return c, err
		}
	}
	strict := func(d *mapstructure.DecoderConfig) {
		d.ErrorUnused = true
		d.WeaklyTypedInput = false
		d.DecodeHook = nil
	}
	if v.IsSet("readAllowedHosts") {
		if err := v.UnmarshalKey("readAllowedHosts", &c.ReadAllowedHosts, strict); err != nil {
			return c, model.Problem("invalid_argument", "readAllowedHosts must be a list of strings")
		}
		for _, authority := range c.ReadAllowedHosts {
			if !httpaddress.ValidAuthority(authority) {
				return c, model.Problem("invalid_argument", "readAllowedHosts entries must be DNS names or IP addresses with an optional port")
			}
		}
	}
	c.Sessions = sessions
	if c.Sessions.Namespace == "" && supervisorOrigin != "" && external == nil {
		digest := sha256.Sum256([]byte(managedDataDir))
		c.Sessions.Namespace = fmt.Sprintf("sa-%x", digest[:10])
	}
	if c.Sessions.Router.Workspace == "" {
		c.Sessions.Router.Workspace = filepath.Join(c.DataDir, routerWorkspaceDir)
	} else {
		c.Sessions.Router.Workspace = resolve(c.Sessions.Router.Workspace)
	}
	if err := c.Sessions.validate(); err != nil {
		return c, err
	}
	c.Massd = external
	if c.Massd != nil {
		if err := c.Massd.validateEndpoint(); err != nil {
			return c, err
		}
		c.Massd.TokenFile = resolve(c.Massd.TokenFile)
	}
	if c.DataDir == "" || c.StorageMaxPages < 0 {
		return c, model.Problem("invalid_argument", "dataDir is required and storageMaxPages must be nonnegative")
	}
	if supervisorOrigin != "" {
		c.Listen, c.ExternalURL = "127.0.0.1:0", supervisorOrigin
	}
	_, portNumber, err := httpaddress.SplitListen(c.Listen)
	if err != nil {
		return c, model.Problem("invalid_argument", "listen "+err.Error())
	}
	if portNumber == 0 && c.ExternalURL == "" {
		return c, model.Problem("invalid_argument", "sessions require a fixed listen port for role MCP across Core restarts")
	}
	if _, err := c.mcpOrigin(); err != nil {
		return c, err
	}
	return c, nil
}

const routerWorkspaceDir = "router-workspace"

func decodeFeatures(fields map[string]any) (FeaturesConfig, error) {
	var result FeaturesConfig
	var found bool
	for name, input := range fields {
		if !strings.EqualFold(name, "features") {
			continue
		}
		if found {
			return FeaturesConfig{}, model.Problem("invalid_argument", "configuration contains duplicate features fields")
		}
		found = true
		delete(fields, name)
		mapping, ok := input.(map[string]any)
		if !ok {
			return FeaturesConfig{}, model.Problem("invalid_argument", "features must be a mapping")
		}
		var seenCodeMode bool
		for key, value := range mapping {
			if !strings.EqualFold(key, "codeModeCoreTools") {
				return FeaturesConfig{}, model.Problem("invalid_argument", "features contains an unknown field")
			}
			if seenCodeMode {
				return FeaturesConfig{}, model.Problem("invalid_argument", "features contains a duplicate field")
			}
			seenCodeMode = true
			enabled, ok := value.(bool)
			if !ok {
				return FeaturesConfig{}, model.Problem("invalid_argument", "features.codeModeCoreTools must be a boolean")
			}
			result.CodeModeCoreTools = enabled
		}
	}
	return result, nil
}

// takeSessionsConfig decodes sessions before Viper normalizes the rest of the
// configuration. Both entry points use the same strict role field types.
func takeSessionsConfig(fields map[string]any) (SessionsConfig, error) {
	sessions := SessionsConfig{
		Router: RouterSessionConfig{ExecutionProfile: sessionpkg.ExecutionProfile{RuntimeRef: "claude"}},
		Issue:  sessionpkg.ExecutionProfile{RuntimeRef: "codex"},
	}
	var found bool
	for name, raw := range fields {
		if !strings.EqualFold(name, "sessions") {
			continue
		}
		if found {
			return SessionsConfig{}, model.Problem("invalid_argument", "configuration contains duplicate sessions fields")
		}
		found = true
		if _, ok := raw.(map[string]any); !ok {
			return SessionsConfig{}, model.Problem("invalid_argument", "sessions must be a mapping")
		}
		decoder, err := mapstructure.NewDecoder(&mapstructure.DecoderConfig{
			ErrorUnused: true,
			Result:      &sessions,
			RootName:    "sessions",
			DecodeHook: mapstructure.DecodeHookFuncType(func(_, _ reflect.Type, data any) (any, error) {
				mapping, _ := data.(map[string]any)
				for _, value := range mapping {
					if value == nil {
						return nil, errors.New("session fields must not be null")
					}
				}
				return data, nil
			}),
		})
		if err != nil {
			return SessionsConfig{}, err
		}
		if err := decoder.Decode(raw); err != nil {
			if field, ok := errors.AsType[*mapstructure.DecodeError](err); ok {
				return SessionsConfig{}, model.Problem("invalid_argument", field.Name()+" contains an unknown field or invalid value")
			}
			return SessionsConfig{}, model.Problem("invalid_argument", "sessions contains unknown or invalid fields")
		}
		delete(fields, name)
	}
	if sessions.Ticket.Templates == nil {
		sessions.Ticket.Templates = []TicketTemplate{{Name: "default", ExecutionProfile: sessionpkg.ExecutionProfile{RuntimeRef: "codex"}}}
	}
	return sessions, nil
}

func (c Config) String() string { return "superagent configuration" }

// CheckCoreInputs validates credentials and query settings without opening Core state.
func (c Config) CheckCoreInputs() error {
	if err := c.loadWatchdogEvidenceToken(); err != nil {
		return err
	}
	metrics, err := openMetricsQuery(c.MetricsQuery)
	if err != nil {
		return err
	}
	metrics.Close()
	traces, err := openTraceQuery(c.TraceQuery)
	if err != nil {
		return err
	}
	traces.Close()
	if c.Massd != nil {
		external := *c.Massd
		return external.loadToken()
	}
	return nil
}

const mcpCredentialsDir = "mcp-files"

func (c Config) prepareMCPFiles() error {
	dir := filepath.Join(c.DataDir, mcpCredentialsDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return model.Problem("unavailable", "cannot prepare MCP credentials directory")
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return model.Problem("failed_precondition", "MCP credentials directory must be private")
	}
	return nil
}
