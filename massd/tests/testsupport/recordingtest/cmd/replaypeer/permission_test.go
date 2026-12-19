package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
)

func TestPermissionResolutionWaitsForReceipt(t *testing.T) {
	const request = "{\"method\":\"item/fileChange/requestApproval\",\"id\":0}\n"
	const resolved = "{\"method\":\"serverRequest/resolved\",\"params\":{\"requestId\":0}}\n"

	for _, tc := range []struct {
		name   string
		cancel bool
	}{
		{name: "receipt releases unchanged frame"},
		{name: "cancellation cannot release frame", cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "permission-receipt")
			synctest.Test(t, func(t *testing.T) {
				output := make(permissionFrames, 2)
				writer := newPermissionResolutionWriter(t.Context(), output, path)
				defer writer.Close()
				size, err := writer.Write([]byte(request))
				require.NoError(t, err)
				require.Equal(t, len(request), size)
				require.True(t, bytes.Equal([]byte(request), <-output), "request bytes changed")
				result := make(chan error, 1)
				go func() {
					_, err := writer.Write([]byte(resolved))
					result <- err
				}()
				synctest.Wait()
				require.Empty(t, result)
				require.Empty(t, output)
				if tc.cancel {
					require.NoError(t, writer.Close())
					require.ErrorIs(t, <-result, context.Canceled)
					require.Empty(t, output)
					return
				}
				require.NoError(t, os.WriteFile(path, nil, 0o600))
				require.NoError(t, <-result)
				require.True(t, bytes.Equal([]byte(resolved), <-output), "resolution bytes changed")
				_, err = writer.Write([]byte(resolved))
				require.ErrorContains(t, err, "unexpected second permission resolution")
				require.Empty(t, output)
			})
		})
	}
}

type permissionFrames chan []byte

func (frames permissionFrames) Write(frame []byte) (int, error) {
	frames <- bytes.Clone(frame)
	return len(frame), nil
}

func (permissionFrames) Close() error { return nil }
