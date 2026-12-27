package subcommand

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
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/zoumo/mass/internal/childproc"
	"github.com/zoumo/mass/internal/httpaddress"
	"github.com/zoumo/mass/internal/otlpexport"
	"github.com/zoumo/mass/massd/pkg/massd"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
)

const (
	composeCoreStartupTimeout  = 3 * time.Minute
	triggerStartupTimeout      = 30 * time.Second
	composeCoreShutdownTimeout = coreShutdownTimeout + massd.ShutdownTimeout + otlpexport.ShutdownTimeout + 5*time.Second
)

func newCompose() *cobra.Command {
	var config string
	cmd := &cobra.Command{
		Use:   "compose",
		Short: "Run Core and enabled components",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runCompose(cmd, config)
		},
	}
	cmd.Flags().StringVar(&config, "config", "", "Compose YAML configuration file")
	_ = cmd.MarkFlagRequired("config")
	return cmd
}

func runCompose(cmd *cobra.Command, path string) (result error) {
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	config, err := loadComposeConfig(path)
	if err != nil {
		return err
	}
	paths, err := config.resolvePaths(path)
	if err != nil {
		return err
	}
	coreConfig, err := coreserver.LoadComposeConfig(path, bytes.NewReader(config.core))
	if err != nil {
		return errors.New("core configuration: " + err.Error())
	}
	triggers, err := prepareComposeTriggers(path, config.triggers, coreConfig)
	if err != nil {
		return err
	}
	superagent, err := os.Executable()
	if err != nil {
		return fmt.Errorf("cannot find the Superagent executable: %w", err)
	}
	environment := os.Environ()
	if ctx.Err() != nil {
		return nil
	}
	sharedEnvironment := composeChildEnvironment(environment, triggers, "", "")
	diagnostics, err := startComposeLogRelay(superagent, cmd.ErrOrStderr())
	if err != nil {
		return err
	}
	defer diagnostics.close()
	var started []*childProcess
	defer func() {
		for _, child := range started {
			child.writeDiagnostics(diagnostics)
		}
		if result != nil {
			writeCommandError(diagnostics, result)
			result = reportedComposeError{result}
		}
	}()

	if config.watchdogInterval > 0 && coreConfig.Massd != nil {
		return errors.New("watchdog requires Core embedded MASS")
	}
	if err := coreConfig.CheckComposeDependencies(); err != nil {
		return err
	}
	if err := paths.prepare(path); err != nil {
		return err
	}
	statusServer, err := startComposeStatus(ctx, triggers)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, statusServer.close()) }()
	arguments := []string{managedCoreEntry, "--config", path, "--compose-config-stdin", "--compose-status-socket", statusServer.socket}
	arguments = append(arguments, managedParentArgs()...)
	for _, trigger := range triggers {
		arguments = append(arguments, "--compose-status-trigger", trigger.kind)
	}
	if config.watchdogInterval > 0 {
		arguments = append(arguments, "--compose-watchdog-interval", config.watchdogInterval.String())
	}
	server, err := startChild(ctx, "core", childproc.Spec{
		Program: superagent, Args: arguments, Input: config.core, Env: sharedEnvironment,
		TermGrace: composeCoreShutdownTimeout, LiveLogs: diagnostics.LogPipe,
	})
	if err != nil {
		return err
	}
	started = append(started, server)
	defer func() { result = errors.Join(result, server.stop()) }()
	parseCoreEndpoint := func(line []byte) (*url.URL, error) {
		return coreStartupEndpoint(line, coreConfig.Listen)
	}
	coreEndpoint, err := awaitStartup(ctx, composeCoreStartupTimeout, server, parseCoreEndpoint, "/readyz")
	if ctx.Err() != nil {
		return nil
	}
	if err != nil {
		return err
	}

	children := []*childProcess{server}
	var triggerToken string
	if len(triggers) != 0 {
		triggerToken, err = coreConfig.ReadTriggerToken()
		if err != nil {
			return err
		}
	}
	for i := range triggers {
		trigger := &triggers[i]
		if err := trigger.resolveUpstreamToken(ctx, coreConfig, triggerToken); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("%s preflight: %w", trigger.name(), err)
		}
		err := trigger.check(ctx, superagent, path, coreEndpoint, composeChildEnvironment(environment, triggers, trigger.kind, triggerToken))
		if errors.Is(err, childproc.ErrCleanupUnknown) {
			return err
		}
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		if err := runningComposeChildren(children); err != nil {
			return err
		}
	}

	addresses := composeStartup{
		Endpoint:         coreEndpoint,
		TriggerEndpoints: make(map[string]string, len(triggers)),
		Status:           "ready",
	}
	if coreConfig.Massd == nil {
		addresses.MassdEndpoint = embeddedMASSRPCURL(coreEndpoint)
	}
	var triggerChildren []*childProcess
	startupComplete := false
	defer func() {
		result = errors.Join(result, stopComposeTriggers(triggerChildren, startupComplete))
	}()
	for _, trigger := range triggers {
		if ctx.Err() != nil {
			return nil
		}
		if err := runningComposeChildren(children); err != nil {
			return err
		}
		spec := trigger.processSpec(superagent, "serve", path, coreEndpoint, composeChildEnvironment(environment, triggers, trigger.kind, triggerToken))
		spec.LiveLogs = diagnostics.LogPipe
		child, err := startChild(ctx, trigger.name(), spec)
		if err != nil {
			return err
		}
		started = append(started, child)
		statusServer.register(trigger.kind, "", child)
		triggerChildren = append(triggerChildren, child)
		endpoint, err := awaitStartup(ctx, triggerStartupTimeout, child, func(line []byte) (*url.URL, error) {
			endpoint, err := triggerStartupEndpoint(line, trigger.binding.StatusListen)
			if err == nil {
				statusServer.register(trigger.kind, endpoint.String(), child)
			}
			return endpoint, err
		}, "/status", children...)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		addresses.TriggerEndpoints[trigger.kind] = endpoint
		children = append(children, child)
	}
	if ctx.Err() != nil {
		return nil
	}
	if err := runningComposeChildren(children); err != nil {
		return err
	}
	if err := json.NewEncoder(cmd.OutOrStdout()).Encode(addresses); err != nil {
		return err
	}
	startupComplete = true
	logger := slog.New(slog.NewJSONHandler(diagnostics, nil))
	return observeCompose(ctx, logger, server, triggerChildren)
}

type composeStartup struct {
	Endpoint         string            `json:"endpoint"`
	MassdEndpoint    string            `json:"massdEndpoint,omitempty"`
	Status           string            `json:"status"`
	TriggerEndpoints map[string]string `json:"triggerEndpoints,omitempty"`
}

func runningComposeChildren(children []*childProcess) error {
	for _, child := range children {
		select {
		case <-child.Inactive():
			return child.unexpectedExit()
		default:
		}
	}
	return nil
}

func observeCompose(ctx context.Context, logger *slog.Logger, server *childProcess, triggers []*childProcess) error {
	exits := make(chan *childProcess, len(triggers))
	for _, child := range triggers {
		go func() {
			<-child.Done()
			exits <- child
		}()
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-server.Inactive():
			return server.unexpectedExit()
		case child := <-exits:
			logger.Error("Trigger exited", "component", child.name, "error", child.unexpectedExit())
		}
	}
}

type childProcess struct {
	name string
	*childproc.Handle
}

func startChild(ctx context.Context, name string, spec childproc.Spec) (*childProcess, error) {
	spec.StartupFrame = true
	handle, err := childproc.Start(ctx, spec)
	if err != nil {
		return nil, fmt.Errorf("cannot start %s: %w", name, err)
	}
	return &childProcess{name: name, Handle: handle}, nil
}

func (d *childProcess) unexpectedExit() error {
	result, _ := d.Wait(context.Background())
	if err := errors.Join(result.WaitErr, result.CleanupErr); err != nil {
		return fmt.Errorf("%s exited unexpectedly: %w", d.name, err)
	}
	return fmt.Errorf("%s exited unexpectedly", d.name)
}

func (d *childProcess) stop() error {
	result, _ := d.Stop(context.Background())
	if result.CleanupErr != nil {
		return fmt.Errorf("cannot clean up %s: %w", d.name, result.CleanupErr)
	}
	if result.Escalated {
		return fmt.Errorf("%s exceeded shutdown timeout", d.name)
	}
	if result.ExpectedStop && result.WaitErr != nil && result.Signal != syscall.SIGTERM {
		return fmt.Errorf("%s shutdown incomplete: %w", d.name, result.WaitErr)
	}
	return nil
}

func (d *childProcess) writeDiagnostics(output io.Writer) {
	result, _ := d.Wait(context.Background())
	if result.DroppedLogBytes != 0 || result.LogErr != nil {
		_, _ = fmt.Fprintf(output, "%s logs: %d dropped bytes, log error: %v\n", d.name, result.DroppedLogBytes, result.LogErr)
	}
}

func awaitStartup(ctx context.Context, timeout time.Duration, child *childProcess, parse func([]byte) (*url.URL, error), healthPath string, dependencies ...*childProcess) (string, error) {
	startup, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return child.waitReady(startup, parse, healthPath, dependencies...)
}

func (d *childProcess) waitReady(ctx context.Context, parse func([]byte) (*url.URL, error), healthPath string, dependencies ...*childProcess) (string, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	for _, dependency := range dependencies {
		go func() {
			select {
			case <-ctx.Done():
			case <-dependency.Inactive():
				cancel(dependency.unexpectedExit())
			}
		}()
	}

	type startupRecord struct {
		line string
		err  error
	}
	startup := make(chan startupRecord, 1)
	go func() {
		line, err := d.Startup(ctx)
		startup <- startupRecord{line, err}
	}()

	var endpoint *url.URL
	select {
	case <-ctx.Done():
		return "", fmt.Errorf("waiting for %s startup: %w", d.name, context.Cause(ctx))
	case <-d.Inactive():
		return "", d.unexpectedExit()
	case record := <-startup:
		if record.err != nil {
			if ctx.Err() != nil {
				return "", fmt.Errorf("waiting for %s startup: %w", d.name, context.Cause(ctx))
			}
			return "", fmt.Errorf("%s: %w", d.name, record.err)
		}
		var err error
		endpoint, err = parse([]byte(record.line))
		if err != nil {
			return "", fmt.Errorf("%s: %w", d.name, err)
		}
	}

	probe := *endpoint
	probe.Path = healthPath

	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Timeout:   time.Second,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, probe.String(), http.NoBody)
	if err != nil {
		return "", err
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		response, err := client.Do(request)
		if err == nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				select {
				case <-d.Inactive():
					return "", d.unexpectedExit()
				default:
				}
				if err := runningComposeChildren(dependencies); err != nil {
					return "", err
				}
				return endpoint.String(), nil
			}
		}
		select {
		case <-d.Inactive():
			return "", d.unexpectedExit()
		case <-ctx.Done():
			return "", fmt.Errorf("waiting for %s readiness: %w", d.name, context.Cause(ctx))
		case <-ticker.C:
		}
	}
}

func coreStartupEndpoint(line []byte, listen string) (*url.URL, error) {
	var record struct {
		Endpoint string `json:"endpoint"`
		Status   string `json:"status"`
	}
	if err := json.Unmarshal(line, &record); err != nil || record.Status != "ready" {
		return nil, errors.New("invalid core startup record")
	}
	host, _, _ := net.SplitHostPort(listen)
	endpoint := childHTTPOrigin(record.Endpoint, host)
	if endpoint == nil {
		return nil, errors.New("invalid core startup HTTP endpoint")
	}
	return endpoint, nil
}

func childHTTPOrigin(raw, listenHost string) *url.URL {
	endpoint, err := httpaddress.ParseOrigin(raw)
	if err != nil || endpoint.Scheme != "http" || endpoint.Port() == "" {
		return nil
	}
	address := net.ParseIP(endpoint.Hostname())
	// Connect to the matching loopback address when the listener is a wildcard.
	if address.IsUnspecified() {
		host := "::1"
		// Go can bind an IPv4 wildcard using a dual-stack socket.
		if address.To4() != nil || net.ParseIP(listenHost).Equal(net.IPv4zero) {
			host = "127.0.0.1"
		}
		endpoint.Host = net.JoinHostPort(host, endpoint.Port())
	}
	return endpoint
}
