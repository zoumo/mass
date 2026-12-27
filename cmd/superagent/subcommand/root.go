package subcommand

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/zoumo/mass/internal/httpaddress"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/massd"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
)

const coreShutdownTimeout = 10 * time.Second

func Execute() int {
	if len(os.Args) == 3 && os.Args[1] == composeLogRelayArg {
		return runComposeLogRelay(os.Args[2])
	}
	cmd := New()
	if err := cmd.Execute(); err != nil {
		var reported reportedComposeError
		if !errors.As(err, &reported) {
			writeCommandError(cmd.ErrOrStderr(), err)
		}
		return 1
	}
	return 0
}

func writeCommandError(output io.Writer, err error) {
	var problem *model.Error
	if !errors.As(err, &problem) {
		problem = &model.Error{Code: "invalid_argument", Message: err.Error(), Retryable: false}
	}
	if encodeErr := json.NewEncoder(output).Encode(map[string]any{"error": problem}); encodeErr != nil {
		fmt.Fprintln(output, "error output failed")
	}
}

func New() *cobra.Command {
	root := &cobra.Command{Use: "superagent", Short: "Superagent Core and Trigger administration", SilenceUsage: true, SilenceErrors: true}
	var config string
	var composed bool
	var statusSocket string
	var statusTriggers []string
	var watchdogInterval time.Duration
	serve := &cobra.Command{Use: "serve", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		signals, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		var c coreserver.Config
		var err error
		if composed {
			c, err = coreserver.LoadComposeConfig(config, cmd.InOrStdin())
		} else {
			c, err = coreserver.LoadConfig(config)
		}
		if err != nil {
			return err
		}
		if statusSocket != "" || len(statusTriggers) != 0 {
			if !composed || statusSocket == "" {
				return errors.New("status options require Compose configuration and a supervisor socket")
			}
			c.ComposeTriggerStatus = readComposeStatus(statusSocket, statusTriggers)
		}
		if watchdogInterval > 0 && !composed {
			return errors.New("watchdog interval requires Compose configuration")
		}
		c.WatchdogInterval = watchdogInterval
		return runCore(signals, cmd, c)
	}}
	serve.Flags().StringVar(&config, "config", "", "YAML configuration file")
	serve.Flags().BoolVar(&composed, "compose-config-stdin", false, "Read the Core configuration section from Compose")
	serve.Flags().StringVar(&statusSocket, "compose-status-socket", "", "Private Compose status socket")
	serve.Flags().StringArrayVar(&statusTriggers, "compose-status-trigger", nil, "Trigger managed by Compose")
	serve.Flags().DurationVar(&watchdogInterval, "compose-watchdog-interval", 0, "Wait between Watchdog checks")
	_ = serve.Flags().MarkHidden("compose-config-stdin")
	_ = serve.Flags().MarkHidden("compose-status-socket")
	_ = serve.Flags().MarkHidden("compose-status-trigger")
	_ = serve.Flags().MarkHidden("compose-watchdog-interval")
	_ = serve.MarkFlagRequired("config")
	root.AddCommand(serve, newCompose(), newTriggers(), &cobra.Command{
		Use:   "openapi",
		Short: "Export the Superagent HTTP API as OpenAPI JSON",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			encoder := json.NewEncoder(cmd.OutOrStdout())
			encoder.SetIndent("", "  ")
			return encoder.Encode(coreserver.OpenAPI())
		},
	})
	var endpoint, cursor, thread, issue, ticket, message, activityFilter string
	var limit int
	var newest bool
	observe := &cobra.Command{Use: "observe", Short: "Read Core snapshots without write credentials"}
	observe.PersistentFlags().StringVar(&endpoint, "endpoint", "http://127.0.0.1:24370", "Core HTTP endpoint")
	observe.Flags().StringVar(&cursor, "cursor", "", "Opaque continuation cursor")
	observe.Flags().StringVar(&thread, "thread-id", "", "Filter Trigger Messages or Outbox Messages by exact Thread ID")
	observe.Flags().StringVar(&message, "message-id", "", "Filter Ticket message grants, Outbox Messages, Router Messages or Internal Events by Message ID")
	observe.Flags().StringVar(&issue, "issue-id", "", "Filter Tickets or Outbox Messages by Issue ID")
	observe.Flags().StringVar(&ticket, "ticket-id", "", "Filter Session Bindings or Internal Events by Ticket ID")
	observe.Flags().IntVar(&limit, "limit", 50, "Page size (1–200)")
	observe.Flags().BoolVar(&newest, "newest", false, "List newest records first")
	for _, kind := range []string{"trigger-messages", "threads", "internal-events", "issues", "tickets", "router-messages", "issue-activity", "session-bindings", "status", "outbox-messages"} {
		cmd := &cobra.Command{Use: kind + " [id]", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			path := coreserver.APIPrefix + "/" + kind
			q := url.Values{}
			switch kind {
			case "status":
				path = "/status"
			case "router-messages":
				path = coreserver.APIPrefix + "/trigger-messages"
				q.Set("view", "router")
			case "issue-activity":
				path = coreserver.APIPrefix + "/issues/" + url.PathEscape(args[0]) + "/activity"
				if activityFilter != "" {
					q.Set("filter", activityFilter)
				}
			default:
				if len(args) > 0 {
					path += "/" + url.PathEscape(args[0])
				}
			}
			if cmd.Flags().Changed("limit") {
				q.Set("limit", strconv.Itoa(limit))
			}
			if newest {
				q.Set("order", "newest")
			}
			if cursor != "" {
				q.Set("cursor", cursor)
			}
			if thread != "" {
				q.Set("threadId", thread)
			}
			if message != "" {
				q.Set("messageId", message)
			}
			if issue != "" {
				q.Set("issueId", issue)
			}
			if ticket != "" {
				q.Set("ticketId", ticket)
			}
			return readSnapshot(cmd, endpoint, path, q)
		}}
		cmd.Flags().AddFlagSet(observe.Flags())
		switch kind {
		case "issue-activity":
			cmd.Use, cmd.Args = kind+" ISSUE_ID", cobra.ExactArgs(1)
			cmd.Flags().StringVar(&activityFilter, "filter", "", "Show all, message or ticket activity")
		case "router-messages", "status":
			cmd.Use, cmd.Args = kind, cobra.NoArgs
		}
		observe.AddCommand(cmd)
	}
	root.AddCommand(observe)
	root.AddCommand(newRecoverInput(), newInspectBinding(), newScheduledTasks(), newWatchdog(), newMCP())
	return root
}

func readSnapshot(cmd *cobra.Command, endpoint, path string, q url.Values) error {
	u, err := httpaddress.ParseOrigin(endpoint)
	if err != nil {
		return &model.Error{Code: "invalid_argument", Message: "endpoint " + err.Error()}
	}

	target := u.String() + path
	if len(q) != 0 {
		target += "?" + q.Encode()
	}
	request, err := http.NewRequestWithContext(cmd.Context(), http.MethodGet, target, http.NoBody)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		return &model.Error{Code: "unavailable", Message: "Core query failed", Retryable: true}
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		var body struct {
			Error model.Error `json:"error"`
		}
		if json.NewDecoder(response.Body).Decode(&body) == nil && body.Error.Code != "" {
			return &body.Error
		}
		return &model.Error{Code: "unavailable", Message: fmt.Sprintf("query failed: HTTP %d", response.StatusCode), Retryable: true}
	}

	_, err = io.Copy(cmd.OutOrStdout(), response.Body)
	return err
}

func runCore(ctx context.Context, cmd *cobra.Command, config coreserver.Config) (result error) {
	if ctx.Err() != nil {
		return nil
	}
	logger := slog.New(slog.NewJSONHandler(cmd.ErrOrStderr(), nil))
	config.WatchdogLogger = logger
	config.HTTPLogger = logger
	telemetry, err := newTelemetryRuntime(ctx, logger)
	if err != nil {
		return err
	}
	defer telemetry.shutdown(context.WithoutCancel(ctx))
	server, err := coreserver.StartWithContext(ctx, config, telemetry.options)
	if err != nil {
		return err
	}
	done := make(chan struct{})
	var serveErr error
	go func() {
		defer close(done)
		serveErr = server.Serve()
	}()
	defer func() {
		budget := coreShutdownTimeout
		if config.Massd == nil {
			budget += massd.ShutdownTimeout
		}
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget)
		defer cancel()
		if err := server.Shutdown(shutdown); err != nil {
			logger.Error("Core shutdown incomplete", "reason", "shutdown_failed")
			result = errors.Join(result, err)
		}
		<-done
	}()

	addresses := map[string]string{"endpoint": server.Endpoint(), "status": "ready"}
	if config.Massd == nil {
		addresses["massdEndpoint"] = embeddedMASSRPCURL(addresses["endpoint"])
	}
	if ctx.Err() != nil {
		return nil
	}
	if err := json.NewEncoder(cmd.OutOrStdout()).Encode(addresses); err != nil {
		return err
	}
	select {
	case <-done:
		return serveErr
	case <-ctx.Done():
		return nil
	}
}

func embeddedMASSRPCURL(coreEndpoint string) string {
	return "ws" + strings.TrimPrefix(coreEndpoint, "http") + coreserver.MassdMountPath + rpcwire.WebSocketPath
}
