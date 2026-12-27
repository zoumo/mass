package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/go-viper/mapstructure/v2"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

var errConflictingDataFields = errors.New("choose only one of dataDir or data")

func readOptions(cmd *cobra.Command, path string) (options, error) {
	config := viper.New()
	config.SetConfigFile(path)
	config.SetConfigType("yaml")
	if err := config.ReadInConfig(); err != nil {
		if !errors.Is(err, os.ErrNotExist) || cmd.Flags().Changed("config") {
			// Parser errors may include configuration values; do not expose them.
			return options{}, errors.New("cannot read configuration as YAML")
		}
	}
	if err := validateSessionIdleTimeoutType(config); err != nil {
		return options{}, err
	}
	keys := config.AllKeys()
	if slices.Contains(keys, "data") && slices.Contains(keys, "datadir") {
		return options{}, errConflictingDataFields
	}
	// Validate the file before flags can hide invalid field values.
	if _, err := decodeOptions(config); err != nil {
		return options{}, err
	}
	for key, flag := range map[string]string{
		"data":                            "data",
		"listen":                          "listen",
		"socket":                          "socket",
		"tokenFile":                       "token-file",
		"tlsCert":                         "tls-cert",
		"tlsKey":                          "tls-key",
		"allowedOrigins":                  "allowed-origin",
		"prototypeAutoApprovePermissions": "prototype-auto-approve-permissions",
		"sessionIdleTimeout":              "session-idle-timeout",
		"writeTimeout":                    "write-timeout",
	} {
		if err := config.BindPFlag(key, cmd.Flags().Lookup(flag)); err != nil {
			return options{}, fmt.Errorf("cannot bind configuration flag: %w", err)
		}
	}
	configured, err := decodeOptions(config)
	if err != nil {
		return options{}, err
	}
	if configured.Socket != "" && !config.InConfig("listen") && !cmd.Flags().Changed("listen") {
		configured.Listen = ""
	}
	if configured.DataDir != nil && !cmd.Flags().Changed("data") {
		configured.Data = *configured.DataDir
		if configured.Data != "" && !filepath.IsAbs(configured.Data) {
			configured.Data, err = filepath.Abs(filepath.Join(filepath.Dir(path), configured.Data))
			if err != nil {
				return options{}, err
			}
		}
	}
	return configured, nil
}

func validateSessionIdleTimeoutType(config *viper.Viper) error {
	for key, raw := range config.AllSettings() {
		if !strings.EqualFold(key, "sessionIdleTimeout") {
			continue
		}
		if _, ok := raw.(string); ok {
			return nil
		}
		value := reflect.ValueOf(raw)
		switch value.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
			reflect.Float32, reflect.Float64:
			if value.IsZero() {
				return nil
			}
		}
		return errors.New("session idle timeout must be a duration string")
	}
	return nil
}

func decodeOptions(config *viper.Viper) (options, error) {
	if fields, ok := config.Get("metaStore").(map[string]any); ok {
		if raw, present := fields["backend"]; present {
			name, valid := raw.(string)
			if !valid || (name != "sqlite" && name != "file") {
				return options{}, errors.New("MetaStore backend must be sqlite or file")
			}
		}
	}

	var configured options
	if err := config.UnmarshalExact(&configured, func(c *mapstructure.DecoderConfig) {
		c.WeaklyTypedInput = false
	}); err != nil {
		return options{}, errors.New("configuration must contain known fields with valid types")
	}
	switch configured.MetaStore.Backend {
	case "", "sqlite", "file":
	default:
		return options{}, errors.New("unknown MetaStore backend: select sqlite or file")
	}
	if configured.SessionIdleTimeout < 0 {
		return options{}, errors.New("session idle timeout must not be negative")
	}
	return configured, nil
}
