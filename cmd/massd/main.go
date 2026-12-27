// massd composes Service and independently owned metadata and event stores.
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/zoumo/mass/cmd/massd/subcommand"
	"github.com/zoumo/mass/internal/sharedmassd"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/massd"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/pkg/transport/unixsocket"
)

type options struct {
	local              *sharedmassd.Daemon
	MetaStore          metastore.Config `mapstructure:"metaStore"`
	Data               string           `mapstructure:"data"`
	DataDir            *string          `mapstructure:"dataDir"`
	Listen             string           `mapstructure:"listen"`
	Socket             string           `mapstructure:"socket"`
	TokenFile          string           `mapstructure:"tokenFile"`
	TLSCert            string           `mapstructure:"tlsCert"`
	TLSKey             string           `mapstructure:"tlsKey"`
	AllowedOrigins     []string         `mapstructure:"allowedOrigins"`
	Approve            bool             `mapstructure:"prototypeAutoApprovePermissions"`
	SessionIdleTimeout time.Duration    `mapstructure:"sessionIdleTimeout"`
	WriteTimeout       time.Duration    `mapstructure:"writeTimeout"`
}

func newCommand() *cobra.Command {
	var o options
	var configPath string
	home, homeErr := os.UserHomeDir()
	defaultConfig := filepath.Join(home, ".mass", "config.yaml")
	cmd := &cobra.Command{
		Use:           "massd",
		Short:         "Serve MASS resources and agent sessions",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if homeErr != nil {
				return homeErr
			}
			configured, err := readOptions(cmd, configPath)
			if err != nil {
				return err
			}
			return run(cmd.Context(), configured)
		},
	}
	f := cmd.Flags()
	f.StringVar(&configPath, "config", defaultConfig, "YAML configuration file (flags override configuration)")
	f.StringVar(&o.Data, "data", filepath.Join(home, ".mass"), "absolute owned data directory")
	f.StringVar(&o.Listen, "listen", "127.0.0.1:24368", "loopback listen address (port 0 supported)")
	f.StringVar(&o.Socket, "socket", "", "listen on this absolute Unix socket path instead of TCP")
	f.BoolVar(&o.Approve, "prototype-auto-approve-permissions", false, "explicit synthetic prototype policy; questions remain manual")
	f.StringVar(&o.TokenFile, "token-file", "", "file containing an instance Bearer token (required for Unix socket and non-loopback listeners)")
	f.StringVar(&o.TLSCert, "tls-cert", "", "TLS certificate for direct remote access")
	f.StringVar(&o.TLSKey, "tls-key", "", "TLS private key for direct remote access")
	f.StringSliceVar(&o.AllowedOrigins, "allowed-origin", nil, "allowed WebSocket Origin (repeatable)")
	f.DurationVar(&o.SessionIdleTimeout, "session-idle-timeout", service.DefaultSessionIdleTimeout, "idle Session close timeout (0 disables)")
	f.DurationVar(&o.WriteTimeout, "write-timeout", massd.DefaultWriteTimeout, "WebSocket write deadline")
	cmd.AddCommand(subcommand.MigrateMetaStore())
	addSharedCommands(cmd)
	return cmd
}

func run(parent context.Context, o options) (result error) {
	if o.SessionIdleTimeout < 0 {
		return errors.New("session idle timeout must not be negative")
	}
	if o.WriteTimeout <= 0 {
		return errors.New("write timeout must be positive")
	}
	var token string
	if o.TokenFile != "" {
		b, err := os.ReadFile(o.TokenFile)
		if err != nil {
			return errors.New("cannot read token file")
		}
		token = strings.TrimSpace(string(b))
		if token == "" || strings.ContainsAny(token, " \t\r\n") {
			return errors.New("token file must contain a single nonempty token")
		}
	}
	if (o.TLSCert == "") != (o.TLSKey == "") {
		return errors.New("TLS requires both certificate and key")
	}
	var tlsConfig *tls.Config
	if o.TLSCert != "" {
		certificate, err := tls.LoadX509KeyPair(o.TLSCert, o.TLSKey)
		if err != nil {
			return &transport.Error{Code: "invalid_argument", Reason: "invalid_tls_keypair", Message: "Cannot load TLS certificate and key"}
		}
		tlsConfig = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	}
	var listener net.Listener
	if o.Socket == "" {
		host, _, err := net.SplitHostPort(o.Listen)
		if err != nil {
			return err
		}
		ip := net.ParseIP(host)
		if ip == nil {
			return errors.New("listen address must be an IP literal")
		}
		if !ip.IsLoopback() && (token == "" || o.TLSCert == "" || o.TLSKey == "") {
			return errors.New("remote access requires a token and TLS")
		}
	} else {
		if o.Listen != "" {
			return &transport.Error{Code: "invalid_argument", Reason: "socket_listen_conflict", Message: "socket cannot be combined with listen"}
		}
		if token == "" {
			return &transport.Error{Code: "invalid_argument", Reason: "socket_token_required", Message: "socket requires tokenFile"}
		}
		if err := unixsocket.ValidatePath(o.Socket); err != nil {
			return &transport.Error{Code: "invalid_argument", Reason: "invalid_socket_path", Message: err.Error()}
		}
		if o.local == nil {
			var err error
			listener, err = unixsocket.Listen(o.Socket)
			if err != nil {
				return &transport.Error{Code: "unavailable", Reason: "socket_listen_failed", Message: err.Error()}
			}
			defer func() {
				result = errors.Join(result, listener.Close())
			}()
		}
	}
	telemetry, err := newTelemetry(parent)
	if err != nil {
		return &runtime.OperationError{Code: "invalid_argument", Reason: "invalid_telemetry_config", Message: err.Error()}
	}
	defer telemetry.shutdown(context.WithoutCancel(parent))
	signals, stopSignals := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	ctx, cancel := context.WithCancel(signals)
	defer cancel()
	var version string
	if o.local != nil {
		version = o.local.Version
	}
	instance, err := massd.Start(ctx, massd.Options{
		DataDir:                         o.Data,
		MetaStore:                       o.MetaStore,
		ExplicitRuntimesOnly:            o.local != nil,
		SessionIdleTimeout:              o.SessionIdleTimeout,
		PrototypeAutoApprovePermissions: o.Approve,
		Transport: transport.Options{
			Token: token, AllowedOrigins: o.AllowedOrigins, WriteTimeout: o.WriteTimeout,
			TracerProvider: telemetry.traces, MeterProvider: telemetry.metrics,
			ServerVersion: version,
		},
	})
	if err != nil {
		return err
	}
	settled := false
	defer func() {
		if !settled {
			result = errors.Join(result, instance.Shutdown(context.WithoutCancel(ctx)))
		}
	}()
	var handler http.Handler = instance.Handler()
	if o.local != nil {
		listener, err = unixsocket.Listen(o.Socket)
		if err != nil {
			return err
		}
		defer func() {
			result = errors.Join(result, listener.Close())
		}()
		handler, err = o.local.Publish(handler, instance.Handler().Ready, cancel)
		if err != nil {
			return err
		}
	} else if listener == nil {
		listener, err = (&net.ListenConfig{}).Listen(ctx, "tcp", o.Listen)
		if err != nil {
			return err
		}
		defer listener.Close()
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, TLSConfig: tlsConfig}
	done := make(chan error, 1)
	go func() {
		if o.TLSCert != "" {
			done <- server.ServeTLS(listener, "", "")
		} else {
			done <- server.Serve(listener)
		}
	}()
	if token == "" {
		slog.Warn("massd RPC accepts unauthenticated loopback connections because tokenFile is unset")
	}
	scheme := "ws://"
	if o.TLSCert != "" {
		scheme = "wss://"
	}
	address := listener.Addr().String()
	if o.Socket != "" {
		address = "localhost"
	}
	startup := struct {
		URL    string `json:"url"`
		Socket string `json:"socket,omitempty"`
	}{URL: scheme + address + rpcwire.WebSocketPath, Socket: o.Socket}
	if err = json.NewEncoder(os.Stdout).Encode(startup); err != nil {
		server.Close()
		return err
	}
	var serveErr error
	select {
	case serveErr = <-done:
	case <-ctx.Done():
	}
	settleErr := instance.Shutdown(context.WithoutCancel(ctx))
	settled = true
	httpCtx, httpCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	httpErr := server.Shutdown(httpCtx)
	httpCancel()
	if httpErr != nil {
		_ = server.Close()
	}
	if serveErr == nil {
		// The serve goroutine reports after the listener is shut down.
		serveErr = <-done
	}
	if errors.Is(serveErr, http.ErrServerClosed) {
		serveErr = nil
	}
	return errors.Join(serveErr, settleErr, httpErr)
}

func main() {
	if cmd, err := newCommand().ExecuteC(); err != nil {
		switch formatErr, isFormatError := errors.AsType[*backend.SQLiteFormatError](err); {
		case cmd != nil && (cmd.Name() == subcommand.MigrateMetaStoreName ||
			cmd.Name() == sharedmassd.ServeCommand || cmd.Name() == "stop"), errors.Is(err, errConflictingDataFields):
			fmt.Fprintln(os.Stderr, err)
		case isFormatError:
			fmt.Fprintln(os.Stderr, formatErr)
		default:
			fmt.Fprintln(os.Stderr, transport.PublicError(err))
		}
		os.Exit(1)
	}
}
