package dws_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/zoumo/mass/superagent/triggers/internal/coreclient"
	"github.com/zoumo/mass/superagent/triggers/internal/triggertest"
)

func discussionMatch(c *dwsConfig) {
	prefix := "start "
	c.Direct.Match = []matchRule{{Prefix: &prefix}}
}

func writeDiscussionEvent(t *testing.T, dir string, n int, id, text, parent string) {
	t.Helper()
	value := event(id, text)
	value["type"] = directEvent
	value["conversation_id"] = egressConversation
	value["sender_open_dingtalk_id"] = "peer"
	value["sender"] = "Example Sender"
	if parent != "" {
		value["quoted_message"] = map[string]string{"message_id": parent}
	}
	triggertest.Write(t, filepath.Join(dir, fmt.Sprintf("event-%03d.json", n)), testMarshalMessage(t, value))
}

func writeDiscussionHistory(t *testing.T, dir, id, conversationID, parent string) {
	t.Helper()
	message := map[string]any{"messageId": id, "conversationId": conversationID}
	if parent != "" {
		message["quotedMessage"] = map[string]string{"messageId": parent, "conversationId": conversationID}
	}
	triggertest.Write(t, filepath.Join(dir, "history-"+id+".json"), testMarshalMessage(t, message))
}

func requireDiscussionMessages(t *testing.T, endpoint string, want map[string]string) []map[string]any {
	t.Helper()
	rows := triggertest.ReadMessages(t, endpoint)
	if len(rows) != len(want) {
		t.Fatalf("received %d messages, want %d: %+v", len(rows), len(want), rows)
	}
	for _, row := range rows {
		id, _ := row["sourceMessageId"].(string)
		thread, found := want[id]
		if !found || row["threadId"] != "dws:account:CID%3Aother-dm:"+thread {
			t.Fatalf("unexpected message Thread: %+v", row)
		}
	}
	return rows
}

func TestDWSReplyDiscussionRecoversRootAndUsesLocalSuccess(t *testing.T) {
	t.Parallel()
	f := newEgressFixture(t, false)
	var ancestryReads atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Feedback may recover a submitted message's own receipt independently
		// of discussion lookup. Neither cold ancestor was submitted by this Trigger.
		id := r.URL.Query().Get("sourceMessageId")
		if r.Method == http.MethodGet && (id == "a" || id == "middle" || strings.Contains(r.URL.Path, "/threads/")) {
			ancestryReads.Add(1)
		}
		forwardDWSRequest(t, w, r, f.Endpoint, false)
	}))
	defer proxy.Close()

	writeDiscussionHistory(t, f.Dir, "a", egressConversation, "")
	writeDiscussionHistory(t, f.Dir, "middle", egressConversation, "a")
	writeDiscussionEvent(t, f.Dir, 1, "a", "background", "")
	writeDiscussionEvent(t, f.Dir, 2, "b", "start the work", "middle")
	first := f.trigger(proxy.URL, discussionMatch)
	status := first.Endpoint(t, "statusEndpoint")
	triggertest.Wait(t, "matched reply with an ignored root", func() bool {
		s := snapshot(t, status)
		return s.Accepted == 1 && s.Unmatched == 1 && s.Backlog == 0
	})
	requireDiscussionMessages(t, f.Endpoint, map[string]string{"b": "a"})
	triggertest.Terminate(t, first)

	feed := t.TempDir()
	writeDiscussionEvent(t, feed, 1, "b", "start the work", "middle")
	writeDiscussionEvent(t, feed, 2, "c", "收到", "b")
	writeDiscussionEvent(t, feed, 3, "d", "收到", "a")
	writeDiscussionEvent(t, feed, 4, "independent", "start another request", "")
	writeDiscussionEvent(t, feed, 5, "e", "收到", "independent")
	writeDiscussionEvent(t, feed, 6, "chatter", "收到", "")
	restarted := f.triggerFeed(proxy.URL, feed, discussionMatch)
	status = restarted.Endpoint(t, "statusEndpoint")
	triggertest.Wait(t, "local index inherited after restart", func() bool {
		s := snapshot(t, status)
		return s.Accepted == 4 && s.Duplicates == 1 && s.Unmatched == 1 && s.Backlog == 0
	})
	rows := requireDiscussionMessages(t, f.Endpoint, map[string]string{
		"b": "a", "c": "a", "d": "a", "independent": "independent", "e": "independent",
	})
	for _, row := range rows {
		if row["sourceMessageId"] != "c" {
			continue
		}
		content := row["content"].([]any)
		if len(content) != 2 || content[1].(map[string]any)["text"] != "Quoted message: b" ||
			messageText(row) != "收到\n\nAuthor: Example Sender (peer)\n\nSource time: 2026-11-15T16:45:43.211Z" {
			t.Fatalf("reply context was not preserved: %+v", row)
		}
	}
	data, err := os.ReadFile(filepath.Join(f.Dir, "history-calls.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	var calls []string
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	for decoder.More() {
		var id string
		if err := decoder.Decode(&id); err != nil {
			t.Fatal(err)
		}
		calls = append(calls, id)
	}
	if !slices.Equal(calls, []string{"middle", "a"}) || ancestryReads.Load() != 0 {
		t.Fatalf("unexpected lookup outside local history: DWS %v, Core %d", calls, ancestryReads.Load())
	}
}

func TestDWSReplyDiscussionWaitsForForwardingConfirmation(t *testing.T) {
	t.Parallel()
	f := newEgressFixture(t, false)
	var confirm atomic.Bool
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		drop := r.Method == http.MethodPost && r.URL.Path == coreclient.TriggerMessagesPath && !confirm.Load()
		forwardDWSRequest(t, w, r, f.Endpoint, drop)
	}))
	defer proxy.Close()
	writeDiscussionEvent(t, f.Dir, 1, "a", "start first", "")
	writeDiscussionEvent(t, f.Dir, 2, "b", "收到", "a")
	running := f.trigger(proxy.URL, discussionMatch)
	status := running.Endpoint(t, "statusEndpoint")
	triggertest.Wait(t, "root still awaiting a forwarding receipt", func() bool {
		s := snapshot(t, status)
		return s.Backlog == 2 && s.Accepted == 0 && s.Admission == "failed"
	})
	requireDiscussionMessages(t, f.Endpoint, map[string]string{"a": "a"})
	confirm.Store(true)
	triggertest.Wait(t, "root and reply confirmed", func() bool {
		s := snapshot(t, status)
		return s.Accepted == 2 && s.Duplicates == 1 && s.Backlog == 0
	})
	requireDiscussionMessages(t, f.Endpoint, map[string]string{"a": "a", "b": "a"})
}

func TestDWSReplyDiscussionRejectsUnprovenAncestry(t *testing.T) {
	t.Parallel()
	f := newEgressFixture(t, false)
	writeDiscussionHistory(t, f.Dir, "foreign", "other-conversation", "")
	writeDiscussionHistory(t, f.Dir, "loop", egressConversation, "loop")
	for i := range 16 {
		writeDiscussionHistory(t, f.Dir, fmt.Sprintf("depth-%d", i), egressConversation, fmt.Sprintf("depth-%d", i+1))
	}
	writeDiscussionHistory(t, f.Dir, "depth-16", egressConversation, "")
	writeDiscussionEvent(t, f.Dir, 1, "missing", "收到", "unknown")
	writeDiscussionEvent(t, f.Dir, 2, "different", "start independently", "foreign")
	writeDiscussionEvent(t, f.Dir, 3, "cyclic", "收到", "loop")
	writeDiscussionEvent(t, f.Dir, 4, "quote", "收到", "different")
	writeDiscussionEvent(t, f.Dir, 5, "too-deep", "start independently", "depth-0")
	running := f.trigger(f.Endpoint, discussionMatch)
	status := running.Endpoint(t, "statusEndpoint")
	triggertest.Wait(t, "unproven replies settled", func() bool {
		s := snapshot(t, status)
		return s.Accepted == 3 && s.Unmatched == 2 && s.Backlog == 0
	})
	requireDiscussionMessages(t, f.Endpoint, map[string]string{"different": "different", "quote": "different", "too-deep": "too-deep"})
	for _, reason := range []string{"quote_ancestor_unavailable", "quote_conversation_mismatch", "quote_cycle", "quote_depth_exceeded"} {
		if !strings.Contains(running.Text(), reason) {
			t.Fatalf("missing resolution outcome %q", reason)
		}
	}
}
