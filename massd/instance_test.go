package massd

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type closeCounter struct {
	closed int
	err    error
}

type delayedShutdown struct{}

func (*delayedShutdown) Shutdown(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func (c *closeCounter) Close() error {
	c.closed++
	return c.err
}

func TestStoreOwnershipRetainedForUnsettledService(t *testing.T) {
	first, second := &closeCounter{}, &closeCounter{}
	settled, err := settleService(t.Context(), &delayedShutdown{}, 20*time.Millisecond)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.False(t, settled)
	require.NoError(t, closeStores(settled, first, second))
	require.Zero(t, first.closed, "Store ownership must remain held while settlement is active")
	require.Zero(t, second.closed)

	require.NoError(t, closeStores(true, first, second))
	require.Equal(t, 1, first.closed)
	require.Equal(t, 1, second.closed)

	first.err = errors.New("first close failed")
	second.err = errors.New("second close failed")
	err = closeStores(true, first, second)
	require.ErrorContains(t, err, "first close failed")
	require.ErrorContains(t, err, "second close failed")
}
