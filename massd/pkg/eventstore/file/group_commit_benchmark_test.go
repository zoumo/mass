package file_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	eventfile "github.com/zoumo/mass/massd/pkg/eventstore/file"
	"github.com/zoumo/mass/massd/pkg/store"
)

func BenchmarkGroupCommit(b *testing.B) {
	const session = "bench"
	const block = 8
	for _, group := range []int{1, 2, 4, 8} {
		b.Run(fmt.Sprintf("batch-%d", group), func(b *testing.B) {
			dir := b.TempDir()
			s, err := eventfile.Open(dir, false)
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, s.Close()) })
			text := strings.Repeat("msg.", 2048)
			records := make([]events.SessionEvent, block*(b.N+1))
			for i := range records {
				item := fmt.Sprintf("message-%d", i)
				records[i], err = events.NewEvent(events.EventBase{SessionID: session, Namespace: "default", SessionName: "demo", EventID: uuid.NewString(), ItemID: item, Time: time.Now()}, events.AgentMessage{MessageID: item, Content: []events.ContentBlock{events.Text(text)}}, events.Source{})
				require.NoError(b, err)
			}
			_, err = s.Append(session, records[:block])
			require.NoError(b, err)
			b.ResetTimer()
			for i := block; i < len(records); i += group {
				if _, err = s.Append(session, records[i:i+group]); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
			require.NoError(b, s.Close())
			s, err = eventfile.Open(dir, true)
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, s.Close()) })
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*block), "ns/fact")
			reading := store.HistoryQuery{Limit: 100}
			next := 0
			for {
				page, err := s.ListHistory(session, reading)
				require.NoError(b, err)
				require.NotNil(b, page.SyncedEventID)
				require.Equal(b, records[len(records)-1].EventID, *page.SyncedEventID)
				for _, observed := range page.Events {
					require.Less(b, next, len(records))
					require.Equal(b, records[next].EventID, observed.EventID)
					next++
				}
				if page.Next == "" {
					break
				}
				reading.After = page.Next
			}
			require.Equal(b, len(records), next)
		})
	}
}
