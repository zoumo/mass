package exporter

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/zoumo/mass/superagent/exporter/mirror"
	"github.com/zoumo/mass/superagent/pkg/core"
)

var errCoreContract = errors.New("configured Core endpoint does not serve Issue/Ticket change lists; use the Issue/Ticket Core with exporter support")

// Run wires the indexed Core API, durable candidates, and Multica CLI. The
// queue lock covers both discovery and reconciliation until the runner exits.
func Run(ctx context.Context, config Config, once bool) error {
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
		slog.Warn("Core source unavailable", "category", failureCategory(err), "retry_in", interval)
		if !wait(ctx, interval) {
			return nil
		}
	}
	remote := mirror.NewCLI(config.Multica)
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
			return atStage("prepare_target", err)
		}
		slog.Warn("Multica target unavailable", "category", failureCategory(err), "retry_in", interval)
		if !wait(ctx, interval) {
			return nil
		}
	}

	queue, err := OpenCandidateQueue(ctx, config.StateFile, QueueBinding{
		CoreID: config.CoreID, CoreEndpoint: config.Endpoint(), TargetInstance: config.Multica.ServerURL,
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
		render: mirror.Renderer{CoreID: config.CoreID, DetailBaseURL: config.Endpoint()},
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
			slog.Warn("export round incomplete", "completed", result.Completed, "failed", result.Failed,
				"pending", result.Pending, "error", roundErr)
		} else {
			slog.Info("export round complete", "completed", result.Completed)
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
