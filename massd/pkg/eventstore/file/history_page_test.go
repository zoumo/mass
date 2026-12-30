package file

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

func TestHistoryDescendingSnapshotAndCatchUp(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })

	facts := make([]events.SessionEvent, 9)
	for i, id := range []int{80, 10, 60, 20, 90, 30, 70, 50, 40} {
		facts[i] = historyFact(t, "ordered", id, historyMessage())
	}
	_, err = st.Append("ordered", facts[:4])
	require.NoError(t, err)

	awaitProjected(t, st, "ordered", facts[3].EventID)
	snapshot, err := st.readHistory("ordered", store.HistoryQuery{Order: store.HistoryOrderDesc, Limit: 2}, maxHistoryRows, maxHistoryBytes)
	require.NoError(t, err)
	_, err = st.Append("ordered", facts[4:])
	require.NoError(t, err)
	first, err := snapshot.decode()
	require.NoError(t, err)
	requireHistoryIDs(t, first, facts[3], facts[2])
	require.Equal(t, &facts[3].EventID, first.SyncedEventID)
	require.NotEmpty(t, first.Next)
	require.NotEmpty(t, first.ResumeAfter)

	awaitProjected(t, st, "ordered", facts[8].EventID)
	defaultPage := readHistoryPage(t, st, "ordered", store.HistoryQuery{Limit: 1})
	requireHistoryIDs(t, defaultPage, facts[0])
	require.Empty(t, defaultPage.ResumeAfter)
	raw, err := base64.RawURLEncoding.DecodeString(defaultPage.Next)
	require.NoError(t, err)
	require.Greater(t, len(raw), sha256.Size)
	require.JSONEq(t, `{"session":"ordered","types":null,"position":1,"order":"asc"}`, string(raw[sha256.Size:]))

	require.NoError(t, st.Close())
	require.NoError(t, os.Remove(filepath.Join(dir, "history.sqlite")))
	rebuilt, err := Open(dir, false)
	require.NoError(t, err)
	st = rebuilt
	awaitProjected(t, st, "ordered", facts[8].EventID)

	older := readHistoryPage(t, st, "ordered", store.HistoryQuery{Order: store.HistoryOrderDesc, After: first.Next, Limit: 2})
	requireHistoryIDs(t, older, facts[1], facts[0])
	require.Equal(t, &facts[8].EventID, older.SyncedEventID)
	require.Empty(t, older.Next)
	require.Empty(t, older.ResumeAfter)
	defaultNext := readHistoryPage(t, st, "ordered", store.HistoryQuery{Order: store.HistoryOrderAsc, After: defaultPage.Next, Limit: 1})
	requireHistoryIDs(t, defaultNext, facts[1])
	require.NotEmpty(t, defaultNext.ResumeAfter)

	after := first.ResumeAfter
	for _, want := range [][]events.SessionEvent{facts[4:6], facts[6:8], facts[8:]} {
		page := readHistoryPage(t, st, "ordered", store.HistoryQuery{Order: store.HistoryOrderAsc, After: after, Limit: 2})
		requireHistoryIDs(t, page, want...)
		require.Equal(t, &facts[8].EventID, page.SyncedEventID)
		if len(want) == 2 {
			require.NotEmpty(t, page.Next)
		} else {
			require.Empty(t, page.Next)
		}
		require.NotEmpty(t, page.ResumeAfter)
		after = page.ResumeAfter
	}
	tail := readHistoryPage(t, st, "ordered", store.HistoryQuery{Order: store.HistoryOrderAsc, After: after})
	requireHistoryIDs(t, tail)
	require.Empty(t, tail.Next)
	require.Equal(t, after, tail.ResumeAfter)

	for _, tc := range []struct {
		name    string
		session string
		query   store.HistoryQuery
	}{
		{"invalid order", "ordered", store.HistoryQuery{Order: "newest"}},
		{"invalid cursor", "ordered", store.HistoryQuery{After: "not-a-cursor"}},
		{"desc cursor with explicit asc", "ordered", store.HistoryQuery{Order: store.HistoryOrderAsc, After: first.Next}},
		{"desc cursor with omitted order", "ordered", store.HistoryQuery{After: first.Next}},
		{"asc resume with desc", "ordered", store.HistoryQuery{Order: store.HistoryOrderDesc, After: first.ResumeAfter}},
		{"other session", "other", store.HistoryQuery{Order: store.HistoryOrderAsc, After: first.ResumeAfter}},
		{"other filter", "ordered", store.HistoryQuery{Order: store.HistoryOrderAsc, After: first.ResumeAfter, Types: []string{"agent.message"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page, err := st.ListHistory(tc.session, tc.query)
			require.ErrorIs(t, err, runtime.ErrInvalidArgument)
			require.Zero(t, page)
		})
	}
}

func TestHistoryResumeFromEmptyAndFilteredTail(t *testing.T) {
	st, err := Open(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	const session = "filtered"

	filter := []string{"agent.message", "agent.message"}
	first := readHistoryPage(t, st, session, store.HistoryQuery{Order: store.HistoryOrderDesc, Types: filter})
	requireHistoryIDs(t, first)
	require.Nil(t, first.SyncedEventID)
	require.Empty(t, first.Next)
	require.NotEmpty(t, first.ResumeAfter)

	filter = []string{"agent.message"}
	empty := readHistoryPage(t, st, session, store.HistoryQuery{Order: store.HistoryOrderAsc, Types: filter, After: first.ResumeAfter})
	requireHistoryIDs(t, empty)
	require.Equal(t, first.ResumeAfter, empty.ResumeAfter)

	message := historyFact(t, session, 1, historyMessage())
	nonmatching := historyFact(t, session, 2, agent.DialogueUser{
		Key: "user", Root: "root", Source: agent.DialogueUserSourceLocal, Kind: agent.DialogueUserKindHuman,
		Content: []events.ContentBlock{events.Text("user")},
	})
	_, err = st.Append(session, []events.SessionEvent{message, nonmatching})
	require.NoError(t, err)
	awaitProjected(t, st, session, nonmatching.EventID)
	page := readHistoryPage(t, st, session, store.HistoryQuery{Order: store.HistoryOrderAsc, Types: filter, After: empty.ResumeAfter, Limit: 1})
	requireHistoryIDs(t, page, message)
	require.Equal(t, &nonmatching.EventID, page.SyncedEventID)
	require.Empty(t, page.Next)
	latest := readHistoryPage(t, st, session, store.HistoryQuery{Order: store.HistoryOrderDesc, Types: filter})
	requireHistoryIDs(t, latest, message)
	require.NotEmpty(t, latest.ResumeAfter)
	require.Equal(t, latest.ResumeAfter, page.ResumeAfter)

	moreNonmatching := historyFact(t, session, 3, nonmatching.Payload())
	_, err = st.Append(session, []events.SessionEvent{moreNonmatching})
	require.NoError(t, err)
	awaitProjected(t, st, session, moreNonmatching.EventID)
	skipped := readHistoryPage(t, st, session, store.HistoryQuery{Order: store.HistoryOrderAsc, Types: filter, After: page.ResumeAfter})
	requireHistoryIDs(t, skipped)
	require.Equal(t, &moreNonmatching.EventID, skipped.SyncedEventID)
	require.Empty(t, skipped.Next)
	require.NotEmpty(t, skipped.ResumeAfter)
	require.NotEqual(t, page.ResumeAfter, skipped.ResumeAfter)

	last := historyFact(t, session, 4, historyMessage())
	_, err = st.Append(session, []events.SessionEvent{last})
	require.NoError(t, err)
	awaitProjected(t, st, session, last.EventID)
	tail := readHistoryPage(t, st, session, store.HistoryQuery{Order: store.HistoryOrderAsc, Types: filter, After: skipped.ResumeAfter})
	requireHistoryIDs(t, tail, last)
	require.Empty(t, tail.Next)
	require.NotEmpty(t, tail.ResumeAfter)

	mixed := readHistoryPage(t, st, session, store.HistoryQuery{
		Order: store.HistoryOrderDesc, Types: []string{"agent.message", events.DialogueUserType, "agent.message"}, Limit: 1,
	})
	requireHistoryIDs(t, mixed, last)
	require.NotEmpty(t, mixed.Next)
	older := readHistoryPage(t, st, session, store.HistoryQuery{
		Order: store.HistoryOrderDesc, Types: []string{events.DialogueUserType, "agent.message"}, After: mixed.Next,
	})
	requireHistoryIDs(t, older, moreNonmatching, nonmatching, message)
}

func readHistoryPage(t *testing.T, st *Store, session string, query store.HistoryQuery) store.HistoryPage {
	t.Helper()
	page, err := st.ListHistory(session, query)
	require.NoError(t, err)
	return page
}

func requireHistoryIDs(t *testing.T, page store.HistoryPage, want ...events.SessionEvent) {
	t.Helper()
	ids := func(facts []events.SessionEvent) []string {
		out := make([]string, 0, len(facts))
		for _, fact := range facts {
			out = append(out, fact.EventID)
		}
		return out
	}
	require.Equal(t, ids(want), ids(page.Events))
}

func historyFact(t *testing.T, session string, id int, payload events.Payload) events.SessionEvent {
	t.Helper()
	fact, err := events.NewEvent(events.EventBase{
		EventID: fmt.Sprintf("00000000-0000-4000-8000-%012d", id), Namespace: "default", SessionName: session,
		SessionID: session, Time: time.Unix(100, 0).UTC(), ItemID: fmt.Sprintf("history-%d", id),
	}, payload, events.NewSource())
	require.NoError(t, err)
	return fact
}

func historyMessage() events.AgentMessage {
	return events.AgentMessage{MessageID: "history", Content: []events.ContentBlock{events.Text("history")}}
}

func TestHistorySnapshotCapacityAndAppend(t *testing.T) {
	st, err := Open(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })

	event := func(session, text string) events.SessionEvent {
		e, err := events.NewEvent(events.EventBase{
			EventID: uuid.NewString(), Namespace: "default", SessionName: session,
			SessionID: session, Time: time.Now().UTC(), ItemID: uuid.NewString(),
		}, events.AgentMessage{MessageID: "message", Content: []events.ContentBlock{events.Text(text)}}, events.NewSource())
		require.NoError(t, err)
		return e
	}
	one, two, three := event("export", "one"), event("export", "two"), event("export", "three")
	_, err = st.Append("export", []events.SessionEvent{one, two, three})
	require.NoError(t, err)
	awaitProjected(t, st, "export", three.EventID)
	q := store.HistoryQuery{Limit: 2}
	snap, err := st.readHistory("export", q, 2, maxHistoryBytes)
	require.NoError(t, err)
	require.Len(t, snap.payloads, 2)

	// The raw page is still waiting to be decoded. Writers can commit and the
	// original page will retain the cursor and progress of its own snapshot.
	other := event("other", "independent append")
	progress, err := st.Append("other", []events.SessionEvent{other})
	require.NoError(t, err)
	require.Equal(t, &other.EventID, progress)
	four := event("export", "four")
	_, err = st.Append("export", []events.SessionEvent{four})
	require.NoError(t, err)
	awaitProjected(t, st, "export", four.EventID)
	pageBytes := int64(len(snap.payloads[0]) + len(snap.payloads[1]))
	page, err := snap.decode()
	require.NoError(t, err)
	require.Equal(t, one.EventID, page.Events[0].EventID)
	require.Equal(t, two.EventID, page.Events[1].EventID)
	require.Equal(t, &three.EventID, page.SyncedEventID)
	require.NotEmpty(t, page.Next)

	_, err = st.readHistory("export", q, 2, pageBytes)
	require.NoError(t, err)
	for _, tc := range []struct {
		name  string
		rows  int
		bytes int64
	}{
		{"row capacity", 1, pageBytes},
		{"byte capacity", 2, pageBytes - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, order := range []string{"", store.HistoryOrderAsc, store.HistoryOrderDesc} {
				query := store.HistoryQuery{Order: order, Limit: 2}
				rejected, err := st.readHistory("export", query, tc.rows, tc.bytes)
				var op *runtime.OperationError
				require.ErrorAs(t, err, &op)
				require.Equal(t, "resource_exhausted", op.Code)
				require.Equal(t, "history_page_capacity", op.Reason)
				require.Empty(t, rejected.payloads)
				require.Empty(t, rejected.next)
				require.Empty(t, rejected.resumeAfter)
			}
		})
	}

	// Even an event larger than the byte budget can be exported on its own.
	tail, err := st.readHistory("export", store.HistoryQuery{After: page.Next, Limit: 1}, 1, 1)
	require.NoError(t, err)
	retry, err := tail.decode()
	require.NoError(t, err)
	require.Len(t, retry.Events, 1)
	require.Equal(t, three.EventID, retry.Events[0].EventID)
	require.NotEmpty(t, retry.Next)

	// A large requested limit with only one matching event still fits.
	last, err := st.readHistory("export", store.HistoryQuery{After: retry.Next, Limit: 100}, 1, 1)
	require.NoError(t, err)
	end, err := last.decode()
	require.NoError(t, err)
	require.Len(t, end.Events, 1)
	require.Equal(t, four.EventID, end.Events[0].EventID)
	require.Equal(t, &four.EventID, end.SyncedEventID)
	require.Empty(t, end.Next)

	progress, err = st.Append("other", []events.SessionEvent{event("other", "after capacity error")})
	require.NoError(t, err)
	require.NotNil(t, progress)
}
