package transport

import (
	"io"
	"testing"
	"time"

	rpc2 "github.com/sourcegraph/jsonrpc2"
	"github.com/stretchr/testify/require"

	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func TestRPCConnectionDuplicateInflightID(t *testing.T) {
	connection := &rpcConnection{inflight: map[string]struct{}{}}
	require.True(t, connection.begin("id"))
	require.False(t, connection.begin("id"))
	connection.end("id")
	require.True(t, connection.begin("id"))
}

type rejectResponseWrites struct{ rpc2.ObjectStream }

func (rejectResponseWrites) WriteObject(any) error { return io.ErrClosedPipe }

func TestRPCServiceErrorWriteFailureAttemptsSanitizedFallback(t *testing.T) {
	_, stream, err := rpcwire.NewInProcessPair(time.Second, time.Second)
	require.NoError(t, err)
	var attempts []*rpc2.Response
	conn := rpc2.NewConn(t.Context(), rejectResponseWrites{stream}, discardRPCHandler{},
		rpc2.OnSend(func(_ *rpc2.Request, response *rpc2.Response) {
			attempts = append(attempts, response)
		}))
	t.Cleanup(func() { _ = conn.Close() })

	id := rpc2.ID{Str: "runtime-request", IsString: true}
	replyServiceError(t.Context(), conn, id, runtime.InvalidArgument("invalid runtime"))

	require.Len(t, attempts, 2)
	require.NotNil(t, attempts[0].Error)
	require.Equal(t, rpcwire.CodeServiceError, attempts[0].Error.Code)
	require.Equal(t, id, attempts[1].ID)
	require.Equal(t, &rpc2.Error{Code: rpc2.CodeInternalError, Message: "Internal error"}, attempts[1].Error)
}
