package service_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/integration/testsupport/massdtest"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
)

func TestArchivedIsNotASessionState(t *testing.T) {
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })

	svc := service.NewWithOptions(
		st.Meta, st.Events, nil,
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	_, err = svc.ListSessions(resource.SessionQuery{State: events.SessionState("archived")})
	require.ErrorIs(t, err, runtime.ErrInvalidArgument)
}
