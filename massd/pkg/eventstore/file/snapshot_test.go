package file_test

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/eventstore/file"
	"github.com/zoumo/mass/massd/pkg/store"
)

func firstSegment(dir, namespace, name, id string) string {
	return filepath.Join(dir, "sessions", namespace, name, "eventlogs", base64.RawURLEncoding.EncodeToString([]byte(id)),
		"events.jsonl.wal", "00000000000000000001")
}

func readBytes(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	return raw
}

func awaitPage(t *testing.T, st *file.Store, id, last string) {
	t.Helper()
	require.Eventually(t, func() bool {
		got, err := st.GetSyncProgress(id)
		return err == nil && got != nil && *got == last
	}, 5*time.Second, 5*time.Millisecond, "SQL did not reach %s for %s", last, id)
}

func TestReadonlyMissingProjectionDoesNotRebuild(t *testing.T) {
	st, dir := open(t)
	require.NoError(t, st.Close())
	db := filepath.Join(dir, "history.sqlite")
	require.NoError(t, os.Remove(db))
	reader, err := file.Open(dir, true)
	require.Nil(t, reader)
	require.ErrorIs(t, err, store.ErrReplicaNotReady)
	require.NoFileExists(t, db)
	require.NoFileExists(t, db+"-journal")
	require.NoFileExists(t, db+"-wal")
	require.NoFileExists(t, db+"-shm")
}
