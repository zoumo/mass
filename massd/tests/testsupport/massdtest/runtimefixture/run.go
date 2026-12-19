package runtimefixture

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/zoumo/mass/massd/pkg/runtime"
)

type Run struct {
	runtime.Core
	Current runtime.Session
}

func Start(t *testing.T, core runtime.Core) *Run {
	t.Helper()
	run := &Run{Core: core}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if run.Current != nil {
			assert.NoError(t, run.Current.Close(ctx))
		}
		assert.NoError(t, core.Stop(ctx))
	})
	return run
}

func (run *Run) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	session := run.NewSession(address)
	run.Current = session
	stream := session.Events()
	go func() {
		for {
			if _, err := stream.Next(context.WithoutCancel(ctx)); err != nil {
				return
			}
		}
	}()
	return session.Open(ctx, request)
}
