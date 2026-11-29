package otlpexport

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTelemetryShutdownBudget(t *testing.T) {
	// Both signal providers must receive the same deadline while the first
	// provider is still blocked flushing.
	deadlines := make(chan time.Time, 2)
	release := make(chan struct{})
	shutdown := func(ctx context.Context) error {
		deadline, _ := ctx.Deadline()
		deadlines <- deadline
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	providers := &Providers{shutdowns: []func(context.Context) error{shutdown, shutdown}}
	start := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), ShutdownTimeout)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- providers.Shutdown(ctx) }()
	first := waitDeadline(t, ctx, deadlines)
	second := waitDeadline(t, ctx, deadlines)
	close(release)
	require.NoError(t, <-done)
	require.Equal(t, first, second)
	require.WithinDuration(t, start.Add(5*time.Second), first, time.Second)
}

func waitDeadline(t *testing.T, ctx context.Context, deadlines <-chan time.Time) time.Time {
	t.Helper()
	select {
	case deadline := <-deadlines:
		return deadline
	case <-ctx.Done():
		t.Fatal("provider shutdown was not called within the shared budget")
		return time.Time{}
	}
}
