package exporter

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/zoumo/mass/superagent/exporter/mirror"
	"github.com/zoumo/mass/superagent/pkg/core"
)

var errCoreContract = errors.New("configured Core endpoint does not serve Issue/Ticket change lists; use the Issue/Ticket Core with exporter support")

// Run starts the exporter with the standalone process environment and logger.
func Run(ctx context.Context, config Config, once bool) error {
	return Runner{}.Run(ctx, config, once)
}

// Runner supplies process settings when the exporter runs inside Compose.
type Runner struct {
	CLIEnvironment []string
	DirectCore     bool
	Logger         *slog.Logger
}

// Run holds the queue lock across discovery and reconciliation until it exits.
func (runner Runner) Run(ctx context.Context, config Config, once bool) error {
	logger := runner.Logger
	if logger == nil {
		logger = slog.Default()
	}
	if err := config.Validate(); err != nil {
		return err
	}
	if err := checkStateFile(config.StateFile); err != nil {
		return err
	}
	interval, err := config.PollInterval()
	if err != nil {
		return err
	}
	token, err := core.ReadOperatorToken(config.OperatorTokenFile)
	if err != nil {
		return err
	}
	client := NewCoreClient(config.Endpoint(), token)
	if runner.DirectCore {
		// A Compose operator credential must stay on the direct connection
		// to its supervised Core, including on non-loopback listeners.
		transport := &http.Transport{}
		defer transport.CloseIdleConnections()
		client.http.Transport = transport
	}
	// Prove this endpoint serves Tickets before consulting the destination.
	// The old model serves Issues at the same URL used by parent Issues now.
	for {
		page, err := client.ListTickets(ctx, discoveryInitialSince, "", "", 1)
		if err == nil {
			if page.Items == nil || (len(page.Items) > 0 && page.UpdatedThrough == "") {
				return errCoreContract
			}
			break
		}
		if errors.Is(err, coreStatusError(http.StatusNotFound)) {
			return errCoreContract
		}
		if once {
			return atStage("prepare_source", err)
		}
		logger.Warn("Core source unavailable", "category", failureCategory(err), "retry_in", interval)
		if !wait(ctx, interval) {
			return nil
		}
	}
	remote := mirror.NewCLIWithEnvironment(config.Multica, runner.CLIEnvironment)
	var target mirror.Target
	for {
		target, err = remote.Prepare(ctx)
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			if once {
				return ctx.Err()
			}
			return nil
		}
		if once {
			return fmt.Errorf("prepare Multica target: %w", err)
		}
		logger.Warn("Multica target unavailable", "error", err, "retry_in", interval)
		if !wait(ctx, interval) {
			return nil
		}
	}

	queue, err := OpenCandidateQueue(ctx, config.StateFile, QueueBinding{
		CoreEndpoint: config.Endpoint(), TargetRoute: target.RouteFingerprint,
		WorkspaceID: target.WorkspaceID, ProjectID: target.ProjectID, IssueCreatedAtFrom: config.IssueCreatedAtFrom,
	})
	if err != nil {
		return err
	}
	defer func() { _ = queue.Close() }()
	discovery, err := NewDiscoverer(queue, client, config.PageSize)
	if err != nil {
		return err
	}
	reconcile := &reconciler{
		queue: queue, core: client, remote: remote, from: discovery.from, pageSize: config.PageSize,
		render: mirror.Renderer{DetailBaseURL: config.Endpoint()},
	}

	for {
		discoveryErr := discovery.Scan(ctx)
		result, reconcileErr := reconcile.drain(ctx, time.Now())
		if ctx.Err() != nil {
			if once {
				return ctx.Err()
			}
			return nil
		}
		roundErr := errors.Join(atStage("discovery", discoveryErr), reconcileErr, result.incomplete())
		if roundErr != nil {
			logger.Warn("export round incomplete", "completed", result.Completed, "failed", result.Failed,
				"pending", result.Pending, "error", roundErr)
		} else {
			logger.Info("export round complete", "completed", result.Completed)
		}
		if once {
			return roundErr
		}

		// A candidate retry can be due before the next scheduled discovery.
		delay := interval
		if !result.NextRetry.IsZero() {
			delay = min(delay, max(100*time.Millisecond, time.Until(result.NextRetry)))
		}
		if !wait(ctx, delay) {
			return nil
		}
	}
}

func wait(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
