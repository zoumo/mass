package dws_test

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zoumo/mass/superagent/triggers/internal/coreclient"
	"github.com/zoumo/mass/superagent/triggers/internal/triggertest"
)

func TestDWSQueueRestartWaitsForCapacityWhileReconcilingReceipts(t *testing.T) {
	const capacity = 100
	for _, pending := range []int{capacity, capacity + 1} {
		t.Run(fmt.Sprintf("pending-%d", pending), func(t *testing.T) {
			t.Parallel()
			f := newEgressFixture(t, false)
			f.feed(1, "ask", "self", "request")
			first := f.trigger(f.Endpoint)
			id := f.reply("ask", "answer")
			task := f.waitTask(id)

			const echo = "actual-echo"
			f.feed(2, echo, "self", "answer")
			for i := 1; i < capacity; i++ {
				f.feed(i+2, fmt.Sprintf("held-%d", i), "self", "potential echo")
			}
			expectProcessFailure(t, first, "buffer_full")

			db, err := sql.Open("sqlite", dwsStatePath(f.Dir))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if pending > capacity {
				// Older processes could leave more rows than the capacity allows.
				if _, err := db.ExecContext(t.Context(), `INSERT INTO dws_submissions (account_id,native_message_id,observed_at,payload)
					SELECT account_id,'legacy-overflow',observed_at,CAST(json_set(CAST(payload AS TEXT),
						'$.operationId','dws-message:legacy-overflow','$.message.sourceMessageId','legacy-overflow') AS BLOB)
					FROM dws_submissions WHERE native_message_id='held-1'`); err != nil {
					t.Fatalf("seed legacy overflow: %v", err)
				}
			}
			var stored int
			if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM dws_submissions WHERE failure IS NULL`).Scan(&stored); err != nil || stored != pending {
				t.Fatalf("before restart, SQLite has %d pending rows, want %d: %v", stored, pending, err)
			}

			feed := t.TempDir()
			f.feedIn(feed, 1, "new-after-restart", "self", "new input")
			queriesBefore := len(f.calls(true))
			restarted := f.triggerFeed(f.Endpoint, feed)
			statusURL := restarted.Endpoint(t, "statusEndpoint")
			triggertest.Wait(t, "receipt polling with a full held queue", func() bool {
				s := snapshot(t, statusURL)
				// An extra self input would also be held, so any growth persists.
				if s.Backlog > pending {
					t.Fatalf("backlog grew from %d to %d while waiting for receipt: %+v", pending, s.Backlog, s)
				}
				return s.Held == pending && len(f.calls(true)) >= queriesBefore+2
			})
			if s := snapshot(t, statusURL); s.Backlog != pending || s.Held != pending ||
				s.ReadyConsumers != 0 || s.Connection != "recovering" {
				t.Fatalf("saturated Trigger did not wait for capacity: %+v", s)
			}
			for _, args := range f.calls(true)[queriesBefore:] {
				if len(args) < 3 || args[1] != "--open-task-id" || args[2] != task {
					t.Fatalf("restart queried a different task: %v", args)
				}
			}

			f.settle(task, fixtureSelfConversation, echo)
			triggertest.Wait(t, "original task settled", func() bool { return f.outbox(id).Status == "sent" })
			f.assertLocalEcho(echo, "outbound_echo")
			waitForAccepted(t, pending, func() int { return snapshot(t, statusURL).Accepted })
			triggertest.Wait(t, "capacity recovered and new input accepted", func() bool {
				s := snapshot(t, statusURL)
				return s.ConsumerReady && s.Accepted == pending && s.Backlog == 0
			})
			f.AssertRouted(f.message("new-after-restart"), 1)
			if result := f.outbox(id); result.Receipt == nil || result.Receipt.TaskID != task || len(f.calls(false)) != 1 {
				t.Fatalf("restart changed the original send or sent again: %+v", result)
			}
			triggertest.Terminate(t, restarted)
		})
	}
}

func TestDWSQueueRestartsAfterOutageInOrder(t *testing.T) {
	triggertest.CorePath(t)
	addr := triggertest.FreeAddress(t)
	coreDir := t.TempDir()
	database := dwsStatePath(t.TempDir())
	configure := func(c *dwsConfig) { c.DatabasePath = database }
	first := event("one", "first")
	first["event_id"] = "original-envelope"
	duplicate := event("one", "first")
	duplicate["event_id"] = "new-envelope"
	trigger, status := triggerStart(t, "http://"+addr, events(t, first, duplicate, event("two", "second")), "", configure)
	triggertest.Wait(t, "durable offline queue", func() bool {
		s := snapshot(t, status)
		return s.Backlog == 2 && s.Duplicates == 1 && s.LastError == "core_unreachable_or_outcome_unknown"
	})
	killAdapter(t, trigger)
	db, err := sql.Open("sqlite", database)
	if err != nil {
		t.Fatal(err)
	}
	var originalPayload []byte
	err = db.QueryRowContext(t.Context(), `SELECT payload FROM dws_submissions ORDER BY sequence LIMIT 1`).Scan(&originalPayload)
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}
	core := coreStart(t, coreDir, addr)
	var mu sync.Mutex
	var submissions []coreclient.TriggerSubmission
	var bodies [][]byte
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/apis/core/v1/trigger-messages" {
			data, err := io.ReadAll(r.Body)
			var item coreclient.TriggerSubmission
			if err != nil || json.Unmarshal(data, &item) != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			submissions = append(submissions, item)
			bodies = append(bodies, data)
			mu.Unlock()
			r.Body = io.NopCloser(bytes.NewReader(data))
		}
		forwardDWSRequest(t, w, r, "http://"+addr, false)
	}))
	defer proxy.Close()
	restarted, recovered := triggerStart(t, proxy.URL, events(t, event("three", "third")), "", configure)
	triggertest.Wait(t, "recovered queue then new input", func() bool {
		s := snapshot(t, recovered)
		return s.ConsumerReady && s.Accepted == 3 && s.Backlog == 0
	})
	triggertest.Terminate(t, restarted)
	mu.Lock()
	got := submissions
	gotBodies := bodies
	mu.Unlock()
	want := []string{"one", "two", "three"}
	index := -1
	for i, submission := range got {
		if i > 0 && submission.OperationID == got[i-1].OperationID {
			if !bytes.Equal(gotBodies[i], gotBodies[i-1]) {
				t.Fatalf("retry changed submission %q", submission.OperationID)
			}
			continue
		}
		index++
		if index >= len(want) || submission.OperationID != "dws-message:"+want[index] || submission.Message.SourceMessageID != want[index] ||
			len(submission.Message.Content) != 1 || submission.Message.Content[0].Text == nil ||
			!strings.HasPrefix(submission.Message.Content[0].Text.Text, []string{"first", "second", "third"}[index]+"\n\nAuthor: self") {
			t.Fatalf("submission %d changed or arrived out of order: %+v", index, submission)
		}
	}
	if index != len(want)-1 {
		t.Fatalf("received %d distinct submissions, want %d", index+1, len(want))
	}
	var original struct {
		coreclient.TriggerSubmission
		ConversationID string `json:"conversationId"`
	}
	if err := json.Unmarshal(originalPayload, &original); err != nil {
		t.Fatal(err)
	}
	if original.ConversationID != fixtureSelfConversation {
		t.Fatalf("stored conversation: %q", original.ConversationID)
	}
	originalRequest, err := json.Marshal(original.TriggerSubmission)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(got[0].Message.Meta, []byte(`"eventId":"original-envelope"`)) ||
		!bytes.Equal(gotBodies[0], originalRequest) {
		t.Fatalf("redelivery changed the stored submission: %+v", got[0].Message)
	}
	if rows := triggertest.ReadMessages(t, "http://"+addr); len(rows) != 3 {
		t.Fatalf("Core admissions: %v", rows)
	}
	triggertest.Terminate(t, core)
}

func TestDWSDrainsExistingWirePayload(t *testing.T) {
	addr := triggertest.FreeAddress(t)
	core := coreStart(t, t.TempDir(), addr)
	c := dwsConfig{
		DatabasePath: dwsStatePath(t.TempDir()),
	}
	// Have the Trigger initialize the database before inserting a prepared row.
	bootstrap, _ := triggerStart(t, "http://"+addr, t.TempDir(), "feed", func(config *dwsConfig) {
		config.DatabasePath = c.DatabasePath
	})
	triggertest.Terminate(t, bootstrap)
	db, err := sql.Open("sqlite", c.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	// A prepared queue row includes adapter-only state outside the submission.
	const message = `{"operationId":"dws-message:prepared-local","message":{"sourceMessageId":"prepared-local","threadId":"dws:account:prepared:prepared-local","content":[{"type":"text","text":"Prepared before restart"}]}}`
	payload := []byte(strings.TrimSuffix(message, "}") + `,"conversationId":"prepared","rootMessageId":"prepared-local","prepared":true}`)
	_, err = db.ExecContext(t.Context(), `INSERT INTO dws_submissions (account_id,native_message_id,observed_at,payload) VALUES (?,?,?,?)`,
		"account", "prepared-local", time.Now().UTC().Format(time.RFC3339Nano), payload)
	closeErr := db.Close()
	if err != nil {
		t.Fatal(err)
	}
	if closeErr != nil {
		t.Fatal(closeErr)
	}

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == coreclient.TriggerMessagesPath {
			body, err := io.ReadAll(r.Body)
			if err != nil || string(body) != message ||
				r.Header.Get("X-Superagent-Source") != "dws" ||
				r.Header.Get("X-Superagent-Account-Id") != "account" {
				t.Error("queued request body or declared Trigger identity changed")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		forwardDWSRequest(t, w, r, "http://"+addr, false)
	}))
	defer proxy.Close()
	adapter, status := triggerStart(t, proxy.URL, events(t), "", func(config *dwsConfig) {
		config.DatabasePath = c.DatabasePath
	})
	triggertest.Wait(t, "existing queue submitted", func() bool {
		s := snapshot(t, status)
		return s.Accepted == 1 && s.Backlog == 0
	})
	rows := triggertest.ReadMessages(t, "http://"+addr)
	if len(rows) != 1 || rows[0]["source"] != "dws" || rows[0]["accountId"] != "account" ||
		rows[0]["sourceMessageId"] != "prepared-local" || messageText(rows[0]) != "Prepared before restart" {
		t.Fatalf("existing queued message was not admitted: %v", rows)
	}
	triggertest.Terminate(t, adapter)
	triggertest.Terminate(t, core)
}

func forwardDWSRequest(t *testing.T, w http.ResponseWriter, r *http.Request, target string, dropReceipt bool) {
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target+r.URL.RequestURI(), r.Body)
	if err != nil {
		t.Error(err)
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	req.Header = r.Header.Clone()
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	defer res.Body.Close()
	if dropReceipt {
		_, _ = io.Copy(io.Discard, res.Body)
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	maps.Copy(w.Header(), res.Header)
	w.WriteHeader(res.StatusCode)
	_, _ = io.Copy(w, res.Body)
}

func TestDWSQueueReplaysLostReceiptWithFeedback(t *testing.T) {
	f := newEgressFixture(t, false)
	database := dwsStatePath(f.Dir)
	configure := func(c *dwsConfig) { c.DatabasePath = database }
	offline := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer offline.Close()
	first := f.trigger(offline.URL, configure)
	firstStatus := first.Endpoint(t, "statusEndpoint")
	f.feed(1, "long-wait", "peer", "first queued")
	f.feed(2, "awaiting", "peer", "second queued")
	triggertest.Wait(t, "both messages stored while head is retrying", func() bool {
		s := snapshot(t, firstStatus)
		return s.Backlog == 2 && s.Accepted == 0
	})
	f.feedbackPhase(egressConversation, "long-wait", feedbackAwaiting)
	f.feedbackPhase(egressConversation, "awaiting", feedbackAwaiting)
	killAdapter(t, first)

	// Simulate a process stop between committing SQLite and saving feedback.
	feedbackPath := database + ".feedback.json"
	raw, err := os.ReadFile(feedbackPath)
	if err != nil {
		t.Fatal(err)
	}
	var feedback map[string]json.RawMessage
	if err := json.Unmarshal(raw, &feedback); err != nil {
		t.Fatal(err)
	}
	key := egressConversation + "\x00long-wait"
	var records map[string]json.RawMessage
	if err := json.Unmarshal(feedback["records"], &records); err != nil {
		t.Fatal(err)
	}
	observation := func(raw json.RawMessage) time.Time {
		var record struct {
			ObservedAt time.Time `json:"observedAt"`
		}
		if err := json.Unmarshal(raw, &record); err != nil {
			t.Fatal(err)
		}
		return record.ObservedAt
	}
	observed := observation(records[key])
	delete(records, key)
	feedback["records"], err = json.Marshal(records)
	if err != nil {
		t.Fatal(err)
	}
	raw, err = json.Marshal(feedback)
	if err != nil {
		t.Fatal(err)
	}
	triggertest.Write(t, feedbackPath, raw)
	lost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwardDWSRequest(t, w, r, f.Endpoint, r.Method == http.MethodPost && r.URL.Path == "/apis/core/v1/trigger-messages")
	}))
	defer lost.Close()
	emptyFeed := t.TempDir()
	interrupted := f.triggerFeed(lost.URL, emptyFeed, configure)
	interruptedStatus := interrupted.Endpoint(t, "statusEndpoint")
	// Capture the full message after the live Router has received the request.
	var original map[string]any
	triggertest.Wait(t, "original route request sent before replay", func() bool {
		original = f.message("long-wait")
		routing, _ := original["routing"].(map[string]any)
		return routing["requestStatus"] == "sent"
	})
	f.feedbackPhase(egressConversation, "long-wait", feedbackThinking)
	if local := snapshot(t, interruptedStatus); local.Backlog != 2 || local.ConsumerReady {
		t.Fatalf("admission advanced despite lost receipt: %+v", local)
	}
	killAdapter(t, interrupted)
	raw, err = os.ReadFile(feedbackPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &feedback); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(feedback["records"], &records); err != nil || !observation(records[key]).Equal(observed) {
		t.Fatalf("recovered feedback observation time changed: %v", err)
	}
	restarted := f.triggerFeed(f.Endpoint, emptyFeed, configure)
	recoveredStatus := restarted.Endpoint(t, "statusEndpoint")
	triggertest.Wait(t, "lost receipt replayed once with original IDs", func() bool {
		s := snapshot(t, recoveredStatus)
		return s.Backlog == 0 && s.Accepted == 2 && s.Duplicates == 1 && s.ConsumerReady
	})
	if got := f.message("long-wait"); !reflect.DeepEqual(got, original) {
		t.Fatalf("replay changed original Core message: %+v", got)
	}
	f.AssertRouted(original, 1)
	f.feedbackPhase(egressConversation, "awaiting", feedbackThinking)
	f.requireEmotion("long-wait", "思考")
	f.requireEmotion("awaiting", "思考")
}

func TestDWSQueueWriteFailurePreservesCommittedRow(t *testing.T) {
	addr := triggertest.FreeAddress(t)
	database := dwsStatePath(t.TempDir())
	delivery := filepath.Join(t.TempDir(), "deliver.ndjson")
	trigger, status := triggerStart(t, "http://"+addr, delivery, "await-file", func(c *dwsConfig) { c.DatabasePath = database })
	triggertest.Wait(t, "ready before storage fault", func() bool { return snapshot(t, status).ConsumerReady })
	db, err := sql.Open("sqlite", database)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(t.Context(), `CREATE TRIGGER fail_insert BEFORE INSERT ON dws_submissions
		WHEN NEW.native_message_id = 'write-fault'
		BEGIN SELECT RAISE(ABORT, 'fixture write fault'); END`); err != nil {
		t.Fatal(err)
	}
	source := events(t, event("committed", "persist this"), event("write-fault", "do not log this"))
	if err := os.Rename(source, delivery); err != nil {
		t.Fatal(err)
	}
	expectProcessFailure(t, trigger, "database_write_failed")
	if strings.Contains(trigger.Text(), "fixture write fault") || strings.Contains(trigger.Text(), "do not log this") {
		t.Fatal("storage failure was not sanitized")
	}
	var count, pending int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*), count(*) FILTER (WHERE failure IS NULL) FROM dws_submissions`).Scan(&count, &pending); err != nil || count != 1 || pending != 1 {
		t.Fatalf("atomic insert counts: %d rows, %d pending, %v", count, pending, err)
	}
	var observed string
	var payload []byte
	if err := db.QueryRowContext(t.Context(), `SELECT observed_at, payload FROM dws_submissions WHERE failure IS NULL`).Scan(&observed, &payload); err != nil {
		t.Fatal(err)
	}
	if _, err := time.Parse(time.RFC3339Nano, observed); err != nil {
		t.Fatal(err)
	}
	var row struct {
		coreclient.TriggerSubmission
		ConversationID string `json:"conversationId"`
	}
	if err := json.Unmarshal(payload, &row); err != nil || row.Message.SourceMessageID != "committed" ||
		row.OperationID != "dws-message:committed" || row.Message.ThreadID == "" ||
		len(row.Message.Content) == 0 || row.ConversationID != fixtureSelfConversation {
		t.Fatalf("committed row unavailable: %+v, %v", row, err)
	}
}

func TestDWSQueueRecoversAfterCoreCredentialRejection(t *testing.T) {
	const messageID = "credential-recovery"
	database := dwsStatePath(t.TempDir())
	var mu sync.Mutex
	var requests [][]byte
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == coreclient.OutboxMessagesPath:
			// Keep the outbox available to exercise the submission's 401 directly.
			_, _ = io.WriteString(w, `{"items":[]}`)
		case r.Method == http.MethodPost && r.URL.Path == coreclient.TriggerMessagesPath:
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			requests = append(requests, body)
			mu.Unlock()
			if r.Header.Get("Authorization") != "Bearer "+triggertest.Token {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":{"code":"unauthorized","retryable":false}}`)
				return
			}
			_ = json.NewEncoder(w).Encode(coreclient.Receipt{
				Status: "accepted", MessageID: "core-message", ThreadID: fixtureSelfThreadPrefix + messageID,
				AcceptedAt: time.Now().UTC().Format(time.RFC3339Nano),
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer core.Close()

	staleCredentials := func(c *dwsConfig) {
		c.DatabasePath = database
		c.FixtureToken = strings.Repeat("x", 32)
	}
	failed, _ := triggerStart(t, core.URL, events(t, event(messageID, "preserve this")), "", staleCredentials)
	expectProcessFailure(t, failed, "unauthorized")
	db, err := sql.Open("sqlite", database)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var failure sql.NullString
	if err := db.QueryRowContext(t.Context(), `SELECT failure FROM dws_submissions WHERE native_message_id=?`, messageID).
		Scan(&failure); err != nil || failure.Valid {
		t.Fatalf("after Core HTTP 401, want a pending row with NULL failure, got %+v: %v", failure, err)
	}
	waitFeedbackPhase(t, database, fixtureSelfConversation, messageID, feedbackAwaiting)
	if !strings.Contains(failed.Text(), `"stopReason":"core_unauthorized"`) {
		t.Fatalf("missing authentication stop diagnostic:\n%s", failed.Text())
	}

	// With stale credentials, recovery must stop before starting a subscription.
	restarted, _ := triggerStart(t, core.URL, events(t, event("new-input", "do not admit")), "", staleCredentials)
	expectProcessFailure(t, restarted, `"stopReason":"core_unauthorized"`)
	if strings.Contains(restarted.Text(), `"event":"consumer_ready"`) {
		t.Fatalf("subscription started before Core credentials recovered:\n%s", restarted.Text())
	}
	var rows int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM dws_submissions`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("SQLite queue has %d rows after the second HTTP 401, want 1: %v", rows, err)
	}

	// No native redelivery is available on the restart with restored credentials.
	recovered, status := triggerStart(t, core.URL, "", "", func(c *dwsConfig) { c.DatabasePath = database })
	triggertest.Wait(t, "queued input accepted and subscription resumed", func() bool {
		s := snapshot(t, status)
		return s.ConsumerReady && s.Accepted == 1 && s.Backlog == 0 && s.PermanentFailures == 0 && s.Rejected == 0
	})
	triggertest.Terminate(t, recovered)
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 3 || !bytes.Equal(requests[0], requests[1]) || !bytes.Equal(requests[0], requests[2]) {
		t.Fatalf("want three byte-identical Core submissions, got %q", requests)
	}
	var submitted coreclient.TriggerSubmission
	if err := json.Unmarshal(requests[0], &submitted); err != nil ||
		submitted.OperationID != "dws-message:"+messageID || submitted.Message.SourceMessageID != messageID {
		t.Fatalf("unexpected Core submission identity: %+v, %v", submitted, err)
	}
	t.Logf("two HTTP 401 responses retained the pending input; restored credentials replayed %q with the original payload", submitted.OperationID)
}

func TestDWSQueueRetainsPermanentFailure(t *testing.T) {
	t.Run("forbidden", func(t *testing.T) {
		assertDWSQueueRetainsPermanentFailure(t, http.StatusForbidden, "forbidden")
	})
	t.Run("invalid_argument", func(t *testing.T) {
		assertDWSQueueRetainsPermanentFailure(t, http.StatusBadRequest, "invalid_argument")
	})
}

func assertDWSQueueRetainsPermanentFailure(t *testing.T, httpStatus int, code string) {
	t.Helper()
	database := dwsStatePath(t.TempDir())
	feedbackPath := database + ".feedback.json"
	beforeRejection := make(chan []byte, 1)
	var receiptReads atomic.Int32
	rejecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == coreclient.TriggerMessagesPath && r.URL.Query().Get("sourceMessageId") == "rejected" {
			receiptReads.Add(1)
		}
		if r.Method == http.MethodPost && r.URL.Path == coreclient.TriggerMessagesPath {
			raw, err := os.ReadFile(feedbackPath)
			if err != nil {
				t.Error(err)
			}
			beforeRejection <- raw
			w.WriteHeader(httpStatus)
			_, _ = fmt.Fprintf(w, `{"error":{"code":%q,"retryable":false}}`, code)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer rejecting.Close()
	configure := func(c *dwsConfig) { c.DatabasePath = database }
	trigger, _ := triggerStart(t, rejecting.URL, events(t, event("rejected", "retain this")), "", configure)
	expectProcessFailure(t, trigger, "core_rejected_"+code)
	if !strings.Contains(trigger.Text(), `"permanentFailures":1`) {
		t.Fatalf("permanent failures absent from status: %s", trigger.Text())
	}
	db, err := sql.Open("sqlite", database)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var pending int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM dws_submissions WHERE failure IS NULL`).Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("failed row remains at the pending head: %d, %v", pending, err)
	}
	var failure string
	var payload []byte
	if err := db.QueryRowContext(t.Context(), `SELECT failure, payload FROM dws_submissions`).Scan(&failure, &payload); err != nil ||
		failure != code || !bytes.Contains(payload, []byte("retain this")) {
		t.Fatalf("permanent queue record: %q, %s, %v", failure, payload, err)
	}
	waitFeedbackPhase(t, database, fixtureSelfConversation, "rejected", "suppressed")

	// Restore the feedback file from before the rejection, as if the Trigger
	// stopped between committing the queue failure and saving feedback.
	triggertest.Write(t, feedbackPath, <-beforeRejection)
	waitFeedbackPhase(t, database, fixtureSelfConversation, "rejected", feedbackAwaiting)
	receiptReads.Store(0)
	restarted, status := triggerStart(t, rejecting.URL, events(t, event("rejected", "retain this")), "", configure)
	triggertest.Wait(t, "redelivered permanently rejected input uses existing row", func() bool {
		s := snapshot(t, status)
		return s.ConsumerReady && s.Backlog == 0 && s.PermanentFailures == 1 && s.Duplicates == 1
	})
	waitFeedbackPhase(t, database, fixtureSelfConversation, "rejected", "suppressed")
	triggertest.Terminate(t, restarted)
	if got := receiptReads.Load(); got != 0 {
		t.Fatalf("permanently rejected message received %d receipt lookups after restart", got)
	}
}
