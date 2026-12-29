package massd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/zoumo/agent-sdk-go/agent"
	agentclaude "github.com/zoumo/agent-sdk-go/agent/claude"
	agentcodex "github.com/zoumo/agent-sdk-go/agent/codex"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

const (
	discoveryInterval = 5 * time.Minute
	discoveryTimeout  = 2 * time.Second
)

type runtimeDiscoverer struct {
	name     string
	discover func(context.Context, agent.DiscoverOptions) (agent.Installation, error)
}

type discoveryStore interface {
	GetRuntime(string) (resource.Runtime, error)
	CreateRuntime(resource.Runtime) (resource.Runtime, error)
}

func undeclaredDiscoverers(declarations []RuntimeDeclaration) []runtimeDiscoverer {
	return slices.DeleteFunc([]runtimeDiscoverer{
		{name: "claude", discover: agentclaude.Discover},
		{name: "codex", discover: agentcodex.Discover},
	}, func(candidate runtimeDiscoverer) bool {
		return slices.ContainsFunc(declarations, func(declaration RuntimeDeclaration) bool {
			return declaration.Name == candidate.name
		})
	})
}

func discoverRuntimes(ctx context.Context, records discoveryStore, discoverers []runtimeDiscoverer) error {
	var missing []runtimeDiscoverer
	for _, candidate := range discoverers {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, err := records.GetRuntime(candidate.name)
		switch {
		case errors.Is(err, store.ErrNotFound):
			missing = append(missing, candidate)
		case err != nil:
			return fmt.Errorf("read default runtime %q: %w", candidate.name, err)
		}
	}
	if len(missing) == 0 {
		return ctx.Err()
	}

	probeCtx, cancel := context.WithTimeout(ctx, discoveryTimeout)
	defer cancel()
	found := make([]bool, len(missing))
	var probes sync.WaitGroup
	for index, candidate := range missing {
		probes.Go(func() {
			started := time.Now()
			_, err := candidate.discover(probeCtx, agent.DiscoverOptions{})
			if err == nil {
				err = probeCtx.Err()
			}
			found[index] = err == nil
			if err != nil && ctx.Err() == nil {
				logDiscoverySkip(probeCtx, candidate.name, err, time.Since(started))
			}
		})
	}
	probes.Wait()

	for index, candidate := range missing {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !found[index] {
			continue
		}
		declaration := RuntimeDeclaration{Name: candidate.name, Type: candidate.name, Config: runtime.Config{}}
		_, err := records.CreateRuntime(resource.Runtime{
			Metadata: resource.Metadata{Name: candidate.name},
			Spec:     declaration.spec(),
		})
		if errors.Is(err, store.ErrConflict) {
			if _, readErr := records.GetRuntime(candidate.name); readErr == nil {
				continue
			} else if !errors.Is(readErr, store.ErrNotFound) {
				err = readErr
			}
		}
		if err != nil {
			return fmt.Errorf("create default runtime %q: %w", candidate.name, err)
		}
	}
	return ctx.Err()
}

func logDiscoverySkip(ctx context.Context, name string, err error, elapsed time.Duration) {
	level, reason := slog.LevelWarn, "discovery_failed"
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		reason = "discovery_timeout"
	case errors.Is(err, os.ErrNotExist):
		level, reason = slog.LevelDebug, "discovery_not_installed"
	default:
		if classified, ok := errors.AsType[*agent.Error](err); ok {
			reason = classified.Reason
		}
	}
	slog.Log(ctx, level, "Default runtime discovery skipped", "runtime", name, "reason", reason, "elapsed", elapsed)
}

func startRuntimeDiscovery(parent context.Context, scan func(context.Context) error) func() {
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	timer := time.NewTimer(discoveryInterval)
	go func() {
		defer close(done)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			if ctx.Err() != nil {
				return
			}
			if err := scan(ctx); err != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "Default runtime discovery round failed", "error", err)
			}
			timer.Reset(discoveryInterval)
		}
	}()
	return func() {
		cancel()
		<-done
	}
}
