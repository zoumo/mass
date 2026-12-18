package file

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/wal"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/internal/fileio"
	"github.com/zoumo/mass/massd/pkg/store"
)

func walFact(t *testing.T, r identity, content string) events.SessionEvent {
	t.Helper()
	e, err := events.NewEvent(events.EventBase{
		EventID: uuid.NewString(), SessionID: r.SessionID, SessionName: r.Name,
		Namespace: r.Namespace, ItemID: "message", Time: time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC),
	}, events.AgentMessage{MessageID: "message", Content: []events.ContentBlock{events.Text(content)}}, events.Source{})
	require.NoError(t, err)
	return e
}

func encodeWALFact(t *testing.T, e events.SessionEvent) []byte {
	t.Helper()
	body, err := json.Marshal(e)
	require.NoError(t, err)
	return body
}

func walFrame(t *testing.T, e events.SessionEvent) []byte {
	t.Helper()
	body := encodeWALFact(t, e)
	return append(binary.AppendUvarint(nil, uint64(len(body))), body...)
}

func (w *sessionWAL) append(records []events.SessionEvent) (walPosition, error) {
	position, _, err := w.appendBatch(records, nil)
	return position, err
}

func expectWALRecords(t *testing.T, w *sessionWAL, records ...events.SessionEvent) {
	t.Helper()
	for i, want := range records {
		index := uint64(i) + 1
		got, body, err := w.read(index)
		require.NoError(t, err)
		require.Equal(t, want.EventID, got.EventID)
		require.Equal(t, encodeWALFact(t, want), body)
		byID, err := w.indexOf(want.EventID)
		require.NoError(t, err)
		require.Equal(t, index, byID)
	}
	_, _, err := w.read(uint64(len(records) + 1))
	require.ErrorIs(t, err, wal.ErrNotFound)
}

func TestWALSegmentBoundaries(t *testing.T) {
	r := identity{Namespace: "default", Name: "demo", SessionID: "native"}
	a, b, c := walFact(t, r, "a"), walFact(t, r, "b"), walFact(t, r, "c")
	large := walFact(t, r, strings.Repeat("x", 4096))
	frameSize := len(walFrame(t, a))
	for _, tc := range []struct {
		name     string
		limit    int
		batches  [][]events.SessionEvent
		segments [][]events.SessionEvent
	}{
		{"exact threshold", frameSize, [][]events.SessionEvent{{a}}, [][]events.SessionEvent{{a}, nil}},
		{"one byte below then rotate", frameSize + 1, [][]events.SessionEvent{{a}, {b}}, [][]events.SessionEvent{{a, b}, nil}},
		{"one record exceeds segment", frameSize, [][]events.SessionEvent{{large}}, [][]events.SessionEvent{{large}, nil}},
		{"one batch over multiple segments", frameSize, [][]events.SessionEvent{{a, b, c}}, [][]events.SessionEvent{{a}, {b}, {c}, nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			w, err := createSessionWAL(root, r, tc.limit)
			require.NoError(t, err)
			require.True(t, w.opts.NoSync)
			dirSyncs := 0
			w.syncDir = func(dir string) error {
				dirSyncs++
				return fileio.SyncDirectory(dir)
			}
			var all []events.SessionEvent
			for i, batch := range tc.batches {
				all = append(all, batch...)
				pos, err := w.append(batch)
				require.NoError(t, err)
				require.Equal(t, walPosition{uint64(len(all)), all[len(all)-1].EventID}, pos)
				if i == 0 && tc.limit == frameSize+1 {
					require.Zero(t, dirSyncs, "one byte below the target does not rotate")
				}
			}
			require.Equal(t, 1, dirSyncs, "one directory barrier per rotating batch")
			expectWALRecords(t, w, all...)
			dir, err := os.Stat(w.path)
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0o700), dir.Mode().Perm())
			children, err := os.ReadDir(w.path)
			require.NoError(t, err)
			require.Len(t, children, len(tc.segments)+1)
			require.Equal(t, walIdentityFile, children[len(tc.segments)].Name())
			start := 1
			for i, records := range tc.segments {
				require.Equal(t, fmt.Sprintf("%020d", start), children[i].Name())
				info, err := children[i].Info()
				require.NoError(t, err)
				require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
				got, err := os.ReadFile(filepath.Join(w.path, children[i].Name()))
				require.NoError(t, err)
				want := []byte{}
				for _, e := range records {
					want = append(want, walFrame(t, e)...)
				}
				require.Equal(t, want, got)
				start += len(records)
			}
			require.NoError(t, w.close())
			reopened, err := openSessionWAL(root, r, tc.limit)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reopened.close()) })
			expectWALRecords(t, reopened, all...)
		})
	}
}

func TestWALIdentityAndIdempotence(t *testing.T) {
	r := identity{Namespace: "default", Name: "demo", SessionID: "native"}
	root := t.TempDir()
	first, second := walFact(t, r, "1"), walFact(t, r, "2")
	conflicting := second
	conflicting.Time = conflicting.Time.Add(time.Second)
	wrong := second
	wrong.Namespace = "other"
	w, err := createSessionWAL(root, r, 0)
	require.NoError(t, err)
	_, err = w.append([]events.SessionEvent{first, wrong})
	require.ErrorContains(t, err, "identity mismatch")
	_, err = w.append([]events.SessionEvent{first, second, conflicting})
	require.ErrorContains(t, err, "content conflict")
	pos, err := w.confirmed()
	require.NoError(t, err)
	require.Equal(t, walPosition{}, pos)
	pos, err = w.append([]events.SessionEvent{first, first, second})
	require.NoError(t, err)
	require.Equal(t, walPosition{2, second.EventID}, pos)
	require.NoError(t, w.close())

	w, err = openSessionWAL(root, r, 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, w.close()) })
	pos, err = w.append([]events.SessionEvent{first, second})
	require.NoError(t, err)
	require.Equal(t, walPosition{2, second.EventID}, pos)
	_, err = w.append([]events.SessionEvent{conflicting})
	require.ErrorContains(t, err, "content conflict")
	expectWALRecords(t, w, first, second)
	w.syncDir = func(string) error { return errors.New("ordinary append should not sync the segment directory") }
	third := walFact(t, r, "3")
	pos, err = w.append([]events.SessionEvent{third})
	require.NoError(t, err)
	require.Equal(t, walPosition{3, third.EventID}, pos)
}

func TestWALBatchFailureSettlesOnlyOriginalRetry(t *testing.T) {
	for _, mode := range []string{"write before data", "ambiguous result after full write", "directory sync", "rotate after prefix"} {
		t.Run(mode, func(t *testing.T) {
			r := identity{Namespace: "default", Name: "demo", SessionID: "native"}
			old, first, second := walFact(t, r, "old"), walFact(t, r, "first"), walFact(t, r, "second")
			w, err := createSessionWAL(t.TempDir(), r, len(walFrame(t, old))+len(walFrame(t, first)))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, w.close()) })
			_, err = w.append([]events.SessionEvent{old})
			require.NoError(t, err)
			failure := errors.New("injected failure")
			switch mode {
			case "write before data":
				w.writeBatch = func(*wal.Log, *wal.Batch) error { return failure }
			case "ambiguous result after full write":
				w.writeBatch = func(log *wal.Log, batch *wal.Batch) error {
					require.NoError(t, log.WriteBatch(batch))
					return failure
				}
			case "directory sync":
				w.syncDir = func(string) error { return failure }
			case "rotate after prefix":
				// Use the real library: closing the old segment works, but
				// opening its successor fails. The second record is unwritten.
				require.NoError(t, os.Mkdir(filepath.Join(w.path, fmt.Sprintf("%020d", 3)), 0o700))
			}
			failed, err := w.append([]events.SessionEvent{first, second})
			require.Equal(t, walPosition{}, failed)
			require.ErrorIs(t, err, store.ErrReplicaNotReady)
			require.ErrorContains(t, err, "outcome_unknown")
			if mode == "rotate after prefix" {
				require.ErrorContains(t, err, "WAL WriteBatch")
				require.NoError(t, os.Remove(filepath.Join(w.path, fmt.Sprintf("%020d", 3))))
				body, err := os.ReadFile(filepath.Join(w.path, firstWALSegment))
				require.NoError(t, err)
				require.Equal(t, append(walFrame(t, old), walFrame(t, first)...), body)
			} else {
				require.ErrorIs(t, err, failure)
			}
			_, err = w.confirmed()
			require.ErrorIs(t, err, store.ErrReplicaNotReady)
			_, _, err = w.read(1)
			require.ErrorIs(t, err, store.ErrReplicaNotReady)
			_, err = w.append([]events.SessionEvent{second, first})
			require.ErrorContains(t, err, "retry must match")
			_, err = w.append([]events.SessionEvent{first})
			require.ErrorContains(t, err, "retry must match")
			w.writeBatch, w.syncDir = (*wal.Log).WriteBatch, fileio.SyncDirectory
			done, err := w.append([]events.SessionEvent{old, first, second})
			require.NoError(t, err)
			require.Equal(t, walPosition{3, second.EventID}, done)
			expectWALRecords(t, w, old, first, second)
		})
	}
}

func TestWALOpenPreservesCorruptEvidence(t *testing.T) {
	for _, damage := range []string{"short header", "short body", "gap", "duplicate", "wrong identity", "truncation marker"} {
		t.Run(damage, func(t *testing.T) {
			r := identity{Namespace: "default", Name: "demo", SessionID: "native"}
			root := t.TempDir()
			w, err := createSessionWAL(root, r, 0)
			require.NoError(t, err)
			first := walFact(t, r, "first")
			_, err = w.append([]events.SessionEvent{first})
			require.NoError(t, err)
			require.NoError(t, w.close())
			path := filepath.Join(w.path, firstWALSegment)
			data := walFrame(t, first)
			switch damage {
			case "short header":
				data = append(data, 0x80)
			case "short body":
				data = append(data, 0x02, '{')
			case "gap":
				path, data = filepath.Join(w.path, fmt.Sprintf("%020d", 3)), nil
			case "duplicate":
				data = append(data, data...)
			case "wrong identity":
				mismatch := first
				mismatch.SessionName = "other"
				data = walFrame(t, mismatch)
			case "truncation marker":
				path = filepath.Join(w.path, firstWALSegment+".START")
			}
			require.NoError(t, os.WriteFile(path, data, 0o600))
			_, err = openSessionWAL(root, r, 0)
			require.ErrorIs(t, err, errWALCorrupt)
			saved, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, string(data), string(saved), "corrupt bytes must not be changed")
		})
	}
}

func TestWALOpenDoesNotReplaceMissingAuthority(t *testing.T) {
	r := identity{Namespace: "default", Name: "demo", SessionID: "native"}
	root := t.TempDir()
	binding, err := walBinding(root, r, true)
	require.NoError(t, err)
	require.NoError(t, fileio.AtomicFile(filepath.Join(binding, "identity.json"), r))
	_, err = openSessionWAL(root, r, 0)
	require.ErrorIs(t, err, errWALCorrupt)
	_, err = os.Stat(filepath.Join(binding, firstWALSegment))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestWALRetryRejectsChangedConfirmedPrefix(t *testing.T) {
	r := identity{Namespace: "default", Name: "demo", SessionID: "native"}
	w, err := createSessionWAL(t.TempDir(), r, 0)
	require.NoError(t, err)
	old, next := walFact(t, r, "original"), walFact(t, r, "next")
	prefix := make([]events.SessionEvent, 1024)
	prefix[0] = old
	for i := 1; i < len(prefix); i++ {
		prefix[i] = old
		prefix[i].EventID = uuid.NewString()
	}
	_, err = w.append(prefix)
	require.NoError(t, err)
	w.writeBatch = func(*wal.Log, *wal.Batch) error { return errors.New("injected failure") }
	_, err = w.append([]events.SessionEvent{next})
	require.ErrorIs(t, err, store.ErrReplicaNotReady)

	changed := old
	changed.Time = changed.Time.Add(time.Second)
	path := filepath.Join(w.path, firstWALSegment)
	damaged := walFrame(t, changed)
	for _, e := range prefix[1:] {
		damaged = append(damaged, walFrame(t, e)...)
	}
	require.NoError(t, os.WriteFile(path, damaged, 0o600))
	w.writeBatch = (*wal.Log).WriteBatch
	_, err = w.append([]events.SessionEvent{next})
	require.ErrorIs(t, err, errWALCorrupt)
	require.ErrorContains(t, err, "confirmed WAL prefix changed")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, damaged, data)
	require.ErrorIs(t, w.close(), store.ErrReplicaNotReady)
}

func TestWALUnboundCreationResumesOnlyEmptySegment(t *testing.T) {
	for _, hasRecords := range []bool{false, true} {
		r := identity{Namespace: "default", Name: "demo", SessionID: "native"}
		root := t.TempDir()
		binding, err := walBinding(root, r, true)
		require.NoError(t, err)
		var data []byte
		if hasRecords {
			data = walFrame(t, walFact(t, r, "history without identity"))
		}
		segment := filepath.Join(binding, firstWALSegment)
		require.NoError(t, os.WriteFile(segment, data, 0o600))
		w, err := createSessionWAL(root, r, 0)
		if hasRecords {
			require.ErrorContains(t, err, "unbound WAL contains history")
			_, err := os.Stat(filepath.Join(binding, "identity.json"))
			require.ErrorIs(t, err, os.ErrNotExist)
			still, err := os.ReadFile(segment)
			require.NoError(t, err)
			require.Equal(t, data, still)
			continue
		}
		require.NoError(t, err)
		expectWALRecords(t, w)
		require.NoError(t, w.close())
	}
}

func TestWALStartupClassifiesLegacyToolIDVsCorruptAndValid(t *testing.T) {
	rawFrame := func(body []byte) []byte {
		return append(binary.AppendUvarint(nil, uint64(len(body))), body...)
	}
	r := identity{Namespace: "default", Name: "demo", SessionID: "native"}

	for _, tc := range []struct {
		name       string
		body       []byte
		truncate   bool
		wantLegacy bool
	}{
		{
			name:       "removed activity envelope",
			body:       []byte(`{"eventId":"` + uuid.NewString() + `","namespace":"default","sessionName":"demo","sessionId":"native","time":"2026-10-20T00:00:00Z","itemId":"msg","work":{"id":"retired"},"type":"agent.message","payload":{"messageId":"msg","content":[{"type":"text","text":"result"}]}}`),
			wantLegacy: true,
		},
		{
			name:       "legacy tool call with id and identity",
			body:       []byte(`{"eventId":"` + uuid.NewString() + `","namespace":"default","sessionName":"demo","sessionId":"native","time":"2026-10-20T00:00:00Z","itemId":"tool","type":"agent.tool_call","payload":{"id":"tool-1","kind":"execute","toolName":"Bash","provider":"agent","rawInput":{}}}`),
			wantLegacy: true,
		},
		{
			name:       "legacy tool result with id and identity",
			body:       []byte(`{"eventId":"` + uuid.NewString() + `","namespace":"default","sessionName":"demo","sessionId":"native","time":"2026-10-20T00:00:00Z","itemId":"tool","type":"agent.tool_result","payload":{"id":"tool-1","kind":"execute","toolName":"Bash","provider":"agent","status":"completed"}}`),
			wantLegacy: true,
		},
		{
			name: "corrupt missing both id and toolCallId",
			body: []byte(`{"eventId":"` + uuid.NewString() + `","namespace":"default","sessionName":"demo","sessionId":"native","time":"2026-10-20T00:00:00Z","itemId":"tool","type":"agent.tool_call","payload":{"kind":"execute","toolName":"Bash","provider":"agent","rawInput":{}}}`),
		},
		{
			name: "corrupt empty toolCallId",
			body: []byte(`{"eventId":"` + uuid.NewString() + `","namespace":"default","sessionName":"demo","sessionId":"native","time":"2026-10-20T00:00:00Z","itemId":"tool","type":"agent.tool_call","payload":{"toolCallId":"","id":"tool-1","kind":"execute","toolName":"Bash","provider":"agent","rawInput":{}}}`),
		},
		{
			name: "corrupt numeric toolCallId",
			body: []byte(`{"eventId":"` + uuid.NewString() + `","namespace":"default","sessionName":"demo","sessionId":"native","time":"2026-10-20T00:00:00Z","itemId":"tool","type":"agent.tool_result","payload":{"toolCallId":42,"kind":"execute","toolName":"Bash","provider":"agent","status":"completed"}}`),
		},
		{
			name:     "truncated frame",
			truncate: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			st, err := Open(dir, false)
			require.NoError(t, err)
			require.NoError(t, st.Close())

			w, err := createSessionWAL(dir, r, 0)
			require.NoError(t, err)
			valid := walFact(t, r, "before")
			_, err = w.append([]events.SessionEvent{valid})
			require.NoError(t, err)
			require.NoError(t, w.close())

			segment := filepath.Join(w.path, firstWALSegment)
			data, err := os.ReadFile(segment)
			require.NoError(t, err)
			if tc.truncate {
				data = append(data, 0x05, '{', '"')
			} else {
				data = append(data, rawFrame(tc.body)...)
			}
			require.NoError(t, os.WriteFile(segment, data, 0o600))

			reopened, err := Open(dir, false)
			if reopened != nil {
				t.Cleanup(func() { _ = reopened.Close() })
			}
			require.Error(t, err)
			require.Nil(t, reopened)
			require.ErrorIs(t, err, errWALCorrupt)
			if tc.wantLegacy {
				require.ErrorIs(t, err, events.ErrLegacyEventSchema)
				preserved, readErr := os.ReadFile(segment)
				require.NoError(t, readErr)
				require.Equal(t, data, preserved)
			} else {
				require.NotErrorIs(t, err, events.ErrLegacyEventSchema)
			}
		})
	}

	t.Run("valid new tool call and tool result read normally", func(t *testing.T) {
		dir := t.TempDir()
		st, err := Open(dir, false)
		require.NoError(t, err)
		require.NoError(t, st.Close())

		w, err := createSessionWAL(dir, r, 0)
		require.NoError(t, err)
		var call, result events.SessionEvent
		callBody := []byte(`{"eventId":"` + uuid.NewString() + `","namespace":"default","sessionName":"demo","sessionId":"native","time":"2026-10-20T00:00:00Z","itemId":"tool","type":"agent.tool_call","payload":{"toolCallId":"tool-1","kind":"execute","toolName":"Bash","provider":"agent","rawInput":{}}}`)
		resultBody := []byte(`{"eventId":"` + uuid.NewString() + `","namespace":"default","sessionName":"demo","sessionId":"native","time":"2026-10-20T00:00:00Z","itemId":"tool","type":"agent.tool_result","payload":{"toolCallId":"tool-1","kind":"execute","toolName":"Bash","provider":"agent","status":"completed"}}`)
		require.NoError(t, events.DecodeSessionEvent(callBody, &call))
		require.NoError(t, events.DecodeSessionEvent(resultBody, &result))
		_, err = w.append([]events.SessionEvent{call, result})
		require.NoError(t, err)
		require.NoError(t, w.close())

		reopened, err := Open(dir, false)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, reopened.Close()) })
		awaitProjected(t, reopened, r.SessionID, result.EventID)
		page := readHistoryPage(t, reopened, r.SessionID, store.HistoryQuery{})
		require.Len(t, page.Events, 2)
		require.Equal(t, call.EventID, page.Events[0].EventID)
		require.Equal(t, result.EventID, page.Events[1].EventID)
	})
}
