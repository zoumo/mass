package file

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/wal"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/store"
)

func TestWALIndexScale(t *testing.T) {
	const batchSize = 64
	firstCount, lastCount := 1024, 16_384
	if os.Getenv("MASS_TEST_EVENTSTORE_SCALE") == "1" {
		firstCount, lastCount = 4096, 65_536
	}
	root := t.TempDir()
	r := identity{Namespace: "default", Name: "demo", SessionID: "native"}
	first := walFact(t, r, "fixed-size payload")
	segmentSize := len(walFrame(t, first)) * 1024
	w, err := createSessionWAL(root, r, segmentSize)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, w.close()) })
	batch := make([]events.SessionEvent, batchSize)
	var count int
	step := func(to int) {
		t.Helper()
		var times []time.Duration
		for count < to {
			for i := range batch {
				batch[i] = first
				batch[i].EventID = uuid.NewString()
			}
			if count == 0 {
				batch[0] = first
			}
			start := time.Now()
			position, err := w.append(batch)
			times = append(times, time.Since(start))
			require.NoError(t, err)
			count += len(batch)
			require.EqualValues(t, count, position.index)
		}
		slices.Sort(times)
		t.Logf("append through %d: %d records/batch, p50=%s p99=%s", to, batchSize, times[len(times)/2], times[(len(times)-1)*99/100])
	}
	heap := func() int64 {
		t.Helper()
		require.NoError(t, w.log.ClearCache())
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		runtime.KeepAlive(w)
		return int64(m.HeapAlloc)
	}
	reopen := func() int64 {
		t.Helper()
		require.NoError(t, w.close())
		start := time.Now()
		reopened, err := openSessionWAL(root, r, segmentSize)
		require.NoError(t, err)
		w = reopened
		t.Logf("rescan %d records: %s", count, time.Since(start))
		return heap()
	}
	step(firstCount)
	smallActive := heap()
	smallStartup := reopen()
	step(lastCount)
	bigActive := heap()
	bigStartup := reopen()

	t.Logf("retained heap %d -> %d records: active %+d bytes, rescan %+d bytes",
		firstCount, lastCount, bigActive-smallActive, bigStartup-smallStartup)
	require.Less(t, bigActive-smallActive, int64(1<<20), "active WAL index heap grows with history")
	require.Less(t, bigStartup-smallStartup, int64(1<<20), "scanned WAL index heap grows with history")
	position, err := w.indexOf(first.EventID)
	require.NoError(t, err)
	require.EqualValues(t, 1, position)
	require.NoError(t, w.close())

	// Inject a duplicate from the first segment into the last one. A restart
	// must detect it even though the two frames are far apart.
	path := filepath.Join(w.path, fmt.Sprintf("%020d", lastCount+1))
	duplicate := walFrame(t, first)
	require.NoError(t, os.WriteFile(path, duplicate, 0o600))
	_, err = openSessionWAL(root, r, segmentSize)
	require.ErrorContains(t, err, "duplicate event ID")
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, duplicate, got)
}

func TestWALIndexWithLaggingAndRebuiltProjection(t *testing.T) {
	const count = 1024
	dir := t.TempDir()
	st, err := Open(dir, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	release := holdProjectionWriter(t, dir)
	t.Cleanup(func() {
		if release != nil {
			release()
		}
	})
	r := identity{Namespace: "default", Name: "demo", SessionID: "native"}
	first := walFact(t, r, "first")
	for i := range count {
		e := first
		if i > 0 {
			e.EventID = uuid.NewString()
		}
		added, err := st.AppendLive(r.SessionID, []events.SessionEvent{e})
		require.NoError(t, err)
		require.Contains(t, added, e.EventID)
	}
	require.NoError(t, st.FlushHistory(r.SessionID))
	checkFirst := func(st *Store) {
		t.Helper()
		position, err := st.CommittedPosition(r.SessionID, first.EventID)
		require.NoError(t, err)
		require.EqualValues(t, 1, position)
		added, err := st.AppendLive(r.SessionID, []events.SessionEvent{first})
		require.NoError(t, err)
		require.Empty(t, added)
		conflict := first
		conflict.Time = conflict.Time.Add(time.Second)
		_, err = st.AppendLive(r.SessionID, []events.SessionEvent{conflict})
		require.ErrorContains(t, err, "content conflict")
	}
	progress, err := st.GetSyncProgress(r.SessionID)
	require.NoError(t, err)
	require.Nil(t, progress)
	checkFirst(st)
	last := walFact(t, r, "last")
	added, err := st.AppendLive(r.SessionID, []events.SessionEvent{first, last, last})
	require.NoError(t, err)
	require.Equal(t, map[string]struct{}{last.EventID: {}}, added)
	release()
	release = nil
	require.NoError(t, st.Close())
	require.NoError(t, os.Remove(filepath.Join(dir, "history.sqlite")))

	rebuilt, err := Open(dir, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rebuilt.Close()) })
	checkFirst(rebuilt)
	end, err := rebuilt.CommittedPosition(r.SessionID, last.EventID)
	require.NoError(t, err)
	require.EqualValues(t, count+1, end)
	awaitProjected(t, rebuilt, r.SessionID, last.EventID)
}

func TestWALIndexWriteFailureSettlesOriginalBatch(t *testing.T) {
	r := identity{Namespace: "default", Name: "demo", SessionID: "native"}
	w, err := createSessionWAL(t.TempDir(), r, 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, w.close()) })
	old, first, second := walFact(t, r, "old"), walFact(t, r, "first"), walFact(t, r, "second")
	_, err = w.append([]events.SessionEvent{old})
	require.NoError(t, err)
	w.writeBatch = func(log *wal.Log, batch *wal.Batch) error {
		if err := log.WriteBatch(batch); err != nil {
			return err
		}
		return w.index.file.Close()
	}
	_, err = w.append([]events.SessionEvent{first, second})
	require.ErrorIs(t, err, store.ErrReplicaNotReady)
	_, err = w.append([]events.SessionEvent{second})
	require.ErrorContains(t, err, "retry must match")
	w.writeBatch = (*wal.Log).WriteBatch
	position, written, err := w.appendBatch([]events.SessionEvent{old, first, second}, nil)
	require.NoError(t, err)
	require.Equal(t, walPosition{3, second.EventID}, position)
	require.Len(t, written, 2)
	require.Equal(t, first.EventID, written[0].id)
	require.Equal(t, second.EventID, written[1].id)
	expectWALRecords(t, w, old, first, second)
}
