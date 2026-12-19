package service

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/store"
	eventfile "github.com/zoumo/mass/massd/pkg/eventstore/file"
)

func TestHistorySurvivesKillBeforePublication(t *testing.T) {
	const child = "MASS_TEST_HISTORY_PREPUBLICATION_KILL"
	const eventID = "3175b847-d4bf-43ea-84a3-b148717456dc"
	if dir := os.Getenv(child); dir != "" {
		h, err := eventfile.Open(dir, false)
		require.NoError(t, err)
		source := events.NewSource()
		session := resource.Session{Metadata: resource.Metadata{Namespace: "default", Name: "demo"}, Status: resource.SessionStatus{SessionID: "native"}}
		event, err := events.NewEvent(events.EventBase{
			SessionID: "native", SessionName: "demo", Namespace: "default", ItemID: "message",
			EventID: eventID, Time: time.Now().UTC(),
		}, events.AgentMessage{MessageID: "message", Content: []events.ContentBlock{events.Text("saved before publication")}}, source)
		require.NoError(t, err)
		stop := make(chan struct{})
		history := retryHistory{EventStore: h, append: func(id string, batch []events.SessionEvent) (*string, error) {
			last, err := h.Append(id, batch)
			if err != nil {
				return nil, err
			}
			// Signal from inside Append after the real WAL acknowledged it
			// but before Service is allowed to call any publisher.
			if err := os.WriteFile(filepath.Join(dir, "committed"), []byte(eventID), 0o600); err != nil {
				return nil, err
			}
			<-stop
			return last, nil
		}}
		svc := NewWithOptions(nil, history, nil, Options{})
		l := &lane{session: session, source: source, queue: newDeliveryQueue(1), done: make(chan struct{})}
		l.queue.push(delivery{item: events.StreamItem{Event: event}})
		l.queue.close()
		svc.process(t.Context(), &runBinding{}, l)
		t.Fatal("the child must be killed before publication")
	}

	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	bin, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.CommandContext(ctx, bin, "-test.run=^TestHistorySurvivesKillBeforePublication$")
	cmd.Env = append(os.Environ(), child+"="+dir)
	require.NoError(t, cmd.Start())
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	require.Eventually(t, func() bool {
		ready, err := os.ReadFile(filepath.Join(dir, "committed"))
		return err == nil && string(ready) == eventID
	}, 6*time.Second, 10*time.Millisecond)
	require.NoError(t, cmd.Process.Kill())
	var killed *exec.ExitError
	require.ErrorAs(t, cmd.Wait(), &killed)

	reopened, err := eventfile.Open(dir, false)
	require.NoError(t, err)
	defer reopened.Close()
	e, err := reopened.ReadCommitted("native", 1)
	require.NoError(t, err)
	require.Equal(t, eventID, e.EventID)
	require.Eventually(t, func() bool {
		page, err := reopened.ListHistory("native", store.HistoryQuery{Order: store.HistoryOrderAsc})
		return err == nil && len(page.Events) == 1 && page.Events[0].EventID == eventID && page.SyncedEventID != nil && *page.SyncedEventID == eventID
	}, 5*time.Second, 10*time.Millisecond)
}
