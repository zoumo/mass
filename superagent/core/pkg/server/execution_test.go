package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

const allEventSequences = math.MaxInt64

func testStoreConfig(t *testing.T) Config {
	t.Helper()
	config, err := loadCoreYAMLForTest(filepath.Join(t.TempDir(), "core.yaml"), strings.NewReader("{}"))
	require.NoError(t, err)
	return config
}

type bindingOwnerQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func addBindingOwner(ctx context.Context, t testing.TB, db bindingOwnerQueryer, parentID, key string) string {
	t.Helper()
	kind := "issue"
	if parentID != "" {
		kind = "ticket"
	}
	var id string
	err := db.QueryRowContext(ctx, `INSERT INTO work_items(type,parent_id,title,workspace,status,revision,creation_key,created_at,updated_at)
 VALUES (?1,NULLIF(?2,''),'','','active',1,?3,?4,?4) RETURNING id`, kind, parentID, key, model.Now()).Scan(&id)
	require.NoError(t, err)
	return id
}

func TestCoordinateScansImmediatelyAndOncePerSecond(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		config := testStoreConfig(t)
		store, err := OpenStore(ctx, config, TelemetryOptions{})
		require.NoError(t, err)
		defer func() { require.NoError(t, store.Close()) }()

		tx, err := store.beginTx(ctx, nil)
		require.NoError(t, err)
		defer tx.Rollback()
		var router sessionpkg.SessionBinding
		require.NoError(t, readJSON(ctx, tx, "SELECT body FROM session_bindings WHERE role='router'", &router))
		router.State, router.SessionID, router.SessionUID = "ready", "native", "uid"
		require.NoError(t, saveBinding(ctx, tx, router))
		_, err = tx.ExecContext(ctx, `INSERT INTO internal_events
 (event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status)
 VALUES('unconfirmed','binding_recovered','core','core','router','router',?,1,'dispatching')`, model.Now())
		require.NoError(t, err)
		require.NoError(t, tx.Commit())

		config.Massd = &MassdConfig{}
		server := &Server{store: store, config: config, executionDone: make(chan struct{})}
		life, cancel := context.WithCancel(ctx)
		go server.coordinate(life)
		defer func() {
			cancel()
			<-server.executionDone
		}()
		synctest.Wait()
		current, _, err := store.bindingCredentials(ctx, router.ID)
		require.NoError(t, err)
		require.Equal(t, "dispatch_selection_unavailable", current.LastError)
		require.Equal(t, after(time.Second), current.NextAttemptAt)

		current.LastError, current.NextAttemptAt = "", ""
		require.NoError(t, store.updateBinding(ctx, current))
		time.Sleep(time.Second - time.Nanosecond)
		synctest.Wait()
		current, _, err = store.bindingCredentials(ctx, router.ID)
		require.NoError(t, err)
		require.Empty(t, current.LastError)

		time.Sleep(time.Nanosecond)
		synctest.Wait()
		current, _, err = store.bindingCredentials(ctx, router.ID)
		require.NoError(t, err)
		require.Equal(t, "dispatch_selection_unavailable", current.LastError)
		require.Equal(t, after(time.Second), current.NextAttemptAt)
	})
}

func TestCoordinateRecoveryWaitsForTicketCapacity(t *testing.T) {
	for _, scenario := range []string{"before-expiry", "at-expiry", "after-expiry", "scan-race", "cancel", "deadline-changed", "binding-replaced", "stop", "session-busy"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				config := testStoreConfig(t)
				config.Massd = &MassdConfig{}
				store, err := OpenStore(t.Context(), config, TelemetryOptions{})
				require.NoError(t, err)
				defer func() { require.NoError(t, store.Close()) }()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()

				const bindingID = "recovering"
				issueID := addBindingOwner(ctx, t, store.database(), "", "issue")
				ticketID := addBindingOwner(ctx, t, store.database(), issueID, "ticket")
				binding := sessionpkg.SessionBinding{
					ID: bindingID, Role: "ticket", OwnerID: ticketID, IssueID: issueID, TicketID: ticketID,
					Namespace: "fixture", Name: bindingID, State: "pending", Generation: 1,
					SessionID: "native", SessionUID: "fixture/recovering", PreparationStarted: true,
					Recovery: &sessionpkg.Recovery{
						ID: "resume", Status: "observing", ResumeStartedAt: after(-8990 * time.Millisecond),
						SessionID: "native", SessionUID: "fixture/recovering",
					},
				}
				body, err := json.Marshal(binding)
				require.NoError(t, err)
				_, err = store.database().ExecContext(ctx, `
 INSERT INTO session_bindings(id,role,owner_id,generation,created_at,token,state,body)
 VALUES(?,'ticket',?,1,'now','token','pending',?)`, bindingID, ticketID, body)
				require.NoError(t, err)

				readBinding := func() sessionpkg.SessionBinding {
					current, _, err := store.bindingCredentials(t.Context(), bindingID)
					require.NoError(t, err)
					return current
				}
				server := &Server{store: store, config: config}
				lane := reconciliationLane{kind: 1, slots: make(chan struct{}, 4)}
				var running sync.WaitGroup
				server.coordinatePage(ctx, &running, &lane, allEventSequences)
				synctest.Wait()
				due := after(2 * time.Second)
				require.Equal(t, due, readBinding().NextAttemptAt)
				require.Empty(t, lane.slots)
				for range cap(lane.slots) {
					lane.slots <- struct{}{}
				}
				time.Sleep(2 * time.Second)
				synctest.Wait()
				require.Len(t, lane.slots, 4)
				require.Equal(t, due, readBinding().NextAttemptAt)
				_, owned := server.bindingOperations.Load(bindingID)
				require.False(t, owned, "waiting must not reserve the binding")

				delay := 310 * time.Millisecond
				switch scenario {
				case "at-expiry":
					delay = 1010 * time.Millisecond
				case "after-expiry":
					delay = 1030 * time.Millisecond
				case "cancel":
					cancel()
				case "deadline-changed":
					current := readBinding()
					due = after(time.Minute)
					current.NextAttemptAt = due
					require.NoError(t, store.updateBinding(ctx, current))
				case "binding-replaced":
					_, err := store.database().ExecContext(ctx, `
 UPDATE session_bindings SET state='revoked',
 body=json_set(body,'$.state','revoked','$.retiredAt',?,'$.retiredReason','replaced') WHERE id=?`, model.Now(), bindingID)
					require.NoError(t, err)
				case "stop":
					_, err := store.database().ExecContext(ctx, `
 UPDATE session_bindings SET body=json_set(body,'$.stop',json_object('status','requested','requestedAt',?)) WHERE id=?`, model.Now(), bindingID)
					require.NoError(t, err)
				case "session-busy":
					unlock, locked := store.trySessionLifecycle(binding.SessionUID)
					require.True(t, locked)
					defer unlock()
				}
				time.Sleep(delay)
				if scenario == "cancel" {
					done := make(chan struct{})
					go func() {
						running.Wait()
						close(done)
					}()
					synctest.Wait()
					select {
					case <-done:
					default:
						t.Error("shutdown waited for a Ticket slot")
					}
				}
				<-lane.slots
				if scenario == "scan-race" {
					server.coordinatePage(ctx, &running, &lane, allEventSequences)
				}
				synctest.Wait()
				current := readBinding()
				require.Len(t, lane.slots, 3)
				switch scenario {
				case "before-expiry", "scan-race":
					require.Equal(t, "session_prepare_unavailable", current.LastError)
					require.Equal(t, after(2*time.Second), current.NextAttemptAt)
				case "at-expiry", "after-expiry":
					require.Equal(t, "session_prepare_unavailable:operator_review_required", current.LastError)
					require.Equal(t, after(15*time.Second), current.NextAttemptAt)
				case "stop":
					require.NotNil(t, current.Stop)
					require.Equal(t, "unavailable", current.Stop.ErrorCode)
					require.NotEmpty(t, current.Stop.DispatchedAt)
					require.NotEmpty(t, current.Stop.ObservedAt)
					require.Equal(t, due, current.NextAttemptAt)
				default:
					require.Equal(t, due, current.NextAttemptAt)
				}
				cancel()
				running.Wait()
				_, owned = server.bindingOperations.Load(bindingID)
				require.False(t, owned)
			})
		})
	}
}

func TestCoordinateTicketReplacementInOriginalRound(t *testing.T) {
	testCoordinateTicketReplacement(t, nil)
}

func TestCoordinateTicketReplacementResumeRetry(t *testing.T) {
	testCoordinateTicketReplacement(t, &offlineCreateRecovery{})
}

func testCoordinateTicketReplacement(t *testing.T, recovery *offlineCreateRecovery) {
	t.Helper()
	ctx := t.Context()
	server, peer, old := operatorBindingFixture(t, true)
	store := server.store
	peer.mu.Lock()
	key := old.Namespace + "/" + old.Name
	offline := peer.sessions[key]
	offline.Status.State, offline.Status.Reason = "offline", resource.SessionReasonRecoveryMissing
	peer.sessions[key] = offline
	peer.acceptPrompts = true
	peer.offlineCreate = recovery
	competingScan := func() {
		// A later scan sees the new binding while its Create or retry is in flight.
		var competing sync.WaitGroup
		other := reconciliationLane{kind: 1, slots: make(chan struct{}, 2)}
		server.coordinatePage(ctx, &competing, &other, store.internalEventScanEnd(ctx))
		competing.Wait()
	}
	if recovery == nil {
		peer.beforeCreate = competingScan
	}
	peer.mu.Unlock()
	require.NoError(t, store.resetReadyBindings(ctx))

	enqueue := func(id string, refs ...ticketpkg.EventReference) {
		t.Helper()
		tx, err := store.beginTx(ctx, nil)
		require.NoError(t, err)
		defer tx.Rollback()
		require.NoError(t, enqueueInternalEvent(ctx, tx, internalEvent{
			ID: id, Kind: ticketSessionUpdateKind, Content: ticketpkg.Markdown(id), Refs: refs,
			Sender: participant("issue", old.IssueID), Recipient: participant("ticket", old.OwnerID),
		}))
		require.NoError(t, tx.Commit())
	}
	enqueue("first-work")
	enqueue("second-work")
	round := store.internalEventScanEnd(ctx)
	// The late input and its reference must stay out of both the batch and the handoff summary.
	enqueue("late-work", ticketpkg.EventReference{Kind: "internal_event", ID: "late-ref"})

	lane := reconciliationLane{kind: 1, slots: make(chan struct{}, 1)}
	var running sync.WaitGroup
	scan := func(end int64) {
		t.Helper()
		server.coordinatePage(ctx, &running, &lane, end)
		running.Wait()
		require.Empty(t, lane.slots)
	}
	if recovery == nil {
		scan(round)
	} else {
		// No periodic scan. Take the only slot as the first attempt releases it.
		server.coordinatePage(ctx, &running, &lane, round)
		lane.slots <- struct{}{}
		retired, _, err := store.bindingCredentials(ctx, old.ID)
		require.NoError(t, err)
		require.NotNil(t, retired.Recovery)
		pending, _, err := store.bindingCredentials(ctx, retired.Recovery.ReplacementSessionBindingID)
		require.NoError(t, err)
		require.Equal(t, "pending", pending.State, pending.LastError)
		require.Equal(t, old.Generation+1, pending.Generation)
		require.NotEmpty(t, pending.SessionID)
		require.NotNil(t, pending.Recovery)
		require.NotEmpty(t, pending.Recovery.ResumeStartedAt)
		require.NotNil(t, pending.Recovery.Resume)
		require.Equal(t, "temporarily_unavailable", pending.Recovery.Resume.Classification)
		require.Equal(t, runtime.ResumeReasonCapacity, pending.Recovery.Resume.Reason)
		due, err := time.Parse(time.RFC3339Nano, pending.NextAttemptAt)
		require.NoError(t, err)
		target := resource.SessionRef{Namespace: pending.Namespace, Name: pending.Name}
		peer.mu.Lock()
		readback, firstResumes := recovery.readback, recovery.resumes
		recovery.onRetry = func() {
			if _, owned := server.bindingOperations.Load(pending.ID); !owned {
				t.Error("retry must own the replacement binding")
			}
			competingScan()
		}
		peer.mu.Unlock()
		require.Equal(t, resource.SessionRef{Namespace: pending.Namespace, Name: pending.Name}, readback)
		require.Equal(t, []resource.SessionRef{target}, firstResumes)
		_, busy := server.bindingOperations.Load(pending.ID)
		require.False(t, busy)
		// Another operation can own g1 throughout the retry of g2.
		_, busy = server.bindingOperations.LoadOrStore(old.ID, struct{}{})
		require.False(t, busy)
		<-lane.slots
		running.Wait()
		peer.mu.Lock()
		resumes, retriedAt := recovery.resumes, recovery.retryAt
		peer.mu.Unlock()
		t.Logf("g2=%s due=%s retry=%s resumes=%v", pending.ID, pending.NextAttemptAt, retriedAt.UTC().Format(time.RFC3339Nano), resumes)
		require.Equal(t, []resource.SessionRef{target, target}, resumes)
		require.False(t, retriedAt.Before(due))
		require.Empty(t, lane.slots)
		_, busy = server.bindingOperations.LoadAndDelete(old.ID)
		require.True(t, busy)
	}
	retired, _, err := store.bindingCredentials(ctx, old.ID)
	require.NoError(t, err)
	require.Equal(t, "revoked", retired.State)
	require.Equal(t, nativeSessionIsolated, retired.Close.Method)
	next, _, err := store.bindingCredentials(ctx, retired.Recovery.ReplacementSessionBindingID)
	require.NoError(t, err)
	require.Equal(t, old.ID, next.PreviousSessionBindingID)
	require.Equal(t, "ready", next.State, next.LastError)
	require.NotEqual(t, old.SessionUID, next.SessionUID)
	for _, id := range []string{old.ID, next.ID} {
		_, busy := server.bindingOperations.Load(id)
		require.False(t, busy)
	}
	check := func(id, status string, attempts int) string {
		t.Helper()
		var got, attempt string
		var count int
		require.NoError(t, store.database().QueryRowContext(ctx, `SELECT delivery_status,json_array_length(attempts),
 coalesce(attempts->>'$[0].id','') FROM internal_events WHERE event_id=?`, id).Scan(&got, &count, &attempt))
		require.Equal(t, status, got, id)
		require.Equal(t, attempts, count, id)
		return attempt
	}
	first := check("first-work", "sent", 1)
	require.NotEmpty(t, first)
	require.Equal(t, first, check("second-work", "sent", 1))
	checkSummary := func() {
		t.Helper()
		result, err := store.queryEvents(ctx, next, handoffEventID(next), eventListArgs{})
		require.NoError(t, err)
		raw, err := json.Marshal(result)
		require.NoError(t, err)
		require.Contains(t, string(raw), "## 接替说明")
		require.NotContains(t, string(raw), "late-work")
		require.NotContains(t, string(raw), "internal_info")
		var delivered bool
		require.NoError(t, store.database().QueryRowContext(ctx, `SELECT sent_at IS NOT NULL OR json_array_length(attempts)>0
 FROM internal_events WHERE event_id=?`, handoffEventID(next)).Scan(&delivered))
		require.False(t, delivered, "making the summary readable must not record delivery")
	}
	checkSummary()
	check("late-work", "pending", 0)

	// Retirement also schedules the predecessor's archive on the next scan.
	require.NotNil(t, retired.Archive)
	lane.slots = make(chan struct{}, 2)
	scan(store.internalEventScanEnd(ctx))
	require.NotEqual(t, first, check("late-work", "sent", 1))
	checkSummary()
	peer.mu.Lock()
	defer peer.mu.Unlock()
	require.Equal(t, 1, peer.creates)
	require.Equal(t, 2, peer.inputs)
	require.Len(t, peer.prompts, 2)
	require.NotEqual(t, old.SessionID, next.SessionID)
	target := resource.SessionRef{Namespace: next.Namespace, Name: next.Name}
	require.Equal(t, []resource.SessionRef{target, target}, peer.promptTargets)
	prompt := peer.prompts[0].Content[0].Text.Text
	require.NotContains(t, prompt, "## 接替说明")
	require.Contains(t, prompt, `"event_id":"first-work"`)
	require.Contains(t, prompt, `"event_id":"second-work"`)
	require.Less(t, strings.Index(prompt, "first-work"), strings.Index(prompt, "second-work"))
	require.NotContains(t, prompt, "late-work")
	require.NotContains(t, prompt, "late-ref")
	require.Contains(t, peer.prompts[1].Content[0].Text.Text, `"event_id":"late-work"`)
	require.Contains(t, peer.prompts[1].Content[0].Text.Text, "late-ref")
	require.NotContains(t, peer.prompts[1].Content[0].Text.Text, "## 接替说明")
}

func TestEventCandidates(t *testing.T) {
	ctx := t.Context()
	store, err := OpenStore(t.Context(), testStoreConfig(t), TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	var routerBindingID string
	require.NoError(t, store.database().QueryRowContext(ctx, "SELECT id FROM session_bindings WHERE role='router'").Scan(&routerBindingID))
	candidates := func() []eventCandidate {
		list := store.eventCandidates(ctx, 0, reconciliationPageSize, 0, allEventSequences)
		for index := range list {
			list[index].seq = 0
		}
		return list
	}
	require.Equal(t, []eventCandidate{{id: routerBindingID, role: "router"}}, candidates())

	var issues, tickets [5]string
	for i := range issues {
		issues[i] = addBindingOwner(ctx, t, store.database(), "", fmt.Sprintf("issue-%d", i+1))
		tickets[i] = addBindingOwner(ctx, t, store.database(), issues[i], fmt.Sprintf("ticket-%d", i+1))
	}
	for _, binding := range []struct {
		id, role, owner, state, due, body string
		generation                        int
	}{
		{"old-issue", "issue", issues[0], "revoked", "", `{}`, 1},
		{"current-issue", "issue", issues[0], "ready", "", `{}`, 2},
		{"stop-only", "ticket", tickets[0], "revoked", "", `{"stop":{"status":"requested"}}`, 1},
		{"future", "ticket", tickets[1], "pending", after(time.Hour), `{}`, 1},
		{"old-ticket", "ticket", tickets[2], "revoked", "", `{}`, 1},
		{"current-ticket", "ticket", tickets[2], "ready", "", `{}`, 2},
		{"ready-ticket", "ticket", tickets[3], "ready", "", `{"stop":{"status":"requested"}}`, 1},
		{"ticket-with-input", "ticket", tickets[4], "ready", "", `{}`, 1},
		{"sent-issue", "issue", issues[1], "ready", "", `{}`, 1},
		{"due", "issue", issues[2], "pending", after(-time.Hour), `{}`, 1},
		{"first-attempt", "issue", issues[3], "pending", "", `{}`, 1},
		{"finished-stop", "issue", issues[4], "revoked", "", `{"stop":{"status":"observed"}}`, 1},
	} {
		var facts map[string]any
		require.NoError(t, json.Unmarshal([]byte(binding.body), &facts))
		if binding.state == "revoked" {
			facts["retiredAt"], facts["retiredReason"] = model.Now(), "replaced"
		}
		if binding.state == "ready" {
			facts["sessionId"], facts["sessionUid"] = binding.id, binding.id
		}
		raw, err := json.Marshal(facts)
		require.NoError(t, err)
		_, err = store.database().ExecContext(ctx, `INSERT INTO session_bindings
 (id,role,owner_id,state,next_attempt_at,body,generation,created_at,token) VALUES(?,?,?,?,?,?,?,?,?)`,
			binding.id, binding.role, binding.owner, binding.state, binding.due, string(raw), binding.generation, model.Now(), binding.id)
		require.NoError(t, err)
	}
	_, err = store.database().ExecContext(ctx, "UPDATE session_bindings SET state='ready',body=json_set(body,'$.sessionId','r','$.sessionUid','r') WHERE id=?", routerBindingID)
	require.NoError(t, err)
	for _, event := range []struct {
		id, status string
		recipient  eventIdentity
	}{
		{"issue-pending", "pending", eventIdentity{Kind: "issue", IssueID: issues[0]}},
		{"issue-dispatching", "dispatching", eventIdentity{Kind: "issue", IssueID: issues[0]}},
		{"retired-input", "dispatching", eventIdentity{Kind: "ticket", TicketID: "old-ticket"}},
		{"ticket-owner-id", "pending", eventIdentity{Kind: "ticket", TicketID: tickets[2]}},
		{"current-input", "pending", eventIdentity{Kind: "ticket", TicketID: tickets[3]}},
		{"ticket-retry", "dispatching", eventIdentity{Kind: "ticket", TicketID: tickets[4]}},
		{"router-input", "dispatching", eventIdentity{Kind: "router"}},
		{"router-queued", "pending", eventIdentity{Kind: "router"}},
		{"settled-input", "sent", eventIdentity{Kind: "issue", IssueID: issues[1]}},
		{"superseded-input", "superseded", eventIdentity{Kind: "issue", IssueID: issues[1]}},
		{"wrong-role", "pending", eventIdentity{Kind: "issue", IssueID: tickets[2]}},
		{"future-input", "pending", eventIdentity{Kind: "ticket", TicketID: tickets[1]}},
	} {
		_, err = store.database().ExecContext(ctx, `INSERT INTO internal_events
 (event_id,kind,requires_delivery,delivery_status,sender_kind,sender_id,receiver_kind,receiver_id,created_at) VALUES(?,'context_supplement',1,?,'core','core',?,?,?)`,
			event.id, event.status, event.recipient.Kind, event.recipient.id(), model.Now())
		require.NoError(t, err)
	}

	require.Equal(t, []eventCandidate{
		{id: routerBindingID, role: "router"},
		{id: "current-issue", role: "issue"},
		{id: "stop-only", role: "ticket", stop: true},
		{id: "current-ticket", role: "ticket"},
		{id: "ready-ticket", role: "ticket", stop: true},
		{id: "ticket-with-input", role: "ticket"},
		{id: "due", role: "issue"},
		{id: "first-attempt", role: "issue"},
	}, candidates())

	router := eventCandidate{id: routerBindingID, role: "router"}
	_, err = store.database().ExecContext(ctx, "UPDATE session_bindings SET state='pending',next_attempt_at=? WHERE id=?", after(time.Hour), routerBindingID)
	require.NoError(t, err)
	require.NotContains(t, candidates(), router)
	_, err = store.database().ExecContext(ctx, "UPDATE session_bindings SET state='ready',owner_id='other' WHERE id=?", routerBindingID)
	require.Error(t, err)
	require.NotContains(t, candidates(), router)
	_, err = store.database().ExecContext(ctx, "UPDATE session_bindings SET state='ready',next_attempt_at='' WHERE id=?", routerBindingID)
	require.NoError(t, err)

	_, err = store.database().ExecContext(ctx, "UPDATE internal_events SET delivery_status='sent' WHERE delivery_status IN ('pending','dispatching')")
	require.NoError(t, err)
	require.Equal(t, []eventCandidate{
		{id: "stop-only", role: "ticket", stop: true},
		{id: "ready-ticket", role: "ticket", stop: true},
		{id: "due", role: "issue"},
		{id: "first-attempt", role: "issue"},
	}, candidates())

	rows, err := store.database().QueryContext(ctx, "EXPLAIN QUERY PLAN "+eventCandidatesSQL, model.Now(), 0, reconciliationPageSize, 0, after(-stopReadbackDelay), allEventSequences)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var plan []string
	for rows.Next() {
		var id, parent, aux int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &aux, &detail))
		plan = append(plan, detail)
	}
	require.NoError(t, rows.Err())
	details := strings.Join(plan, "\n")
	require.NotContains(t, details, "\nSCAN b")
	require.NotContains(t, details, "\nSCAN internal_events")
	for _, access := range []string{
		"session_bindings_pending (next_attempt_at<?)",
		"session_bindings_archive",
		"internal_events_pending (receiver_kind=? AND receiver_id=? AND seq<?)",
		"internal_events_pending (receiver_kind=?)",
		"current_session_per_owner (role=? AND owner_id=?)",
		"SCAN session_bindings USING INDEX session_bindings_stop",
		"SCAN session_bindings USING INDEX session_bindings_stop_readback",
		"SCAN c\nSEARCH b USING INDEX",
	} {
		require.Contains(t, details, access)
	}
}

func TestManagedRouterRequiresExplicitRuntime(t *testing.T) {
	for _, test := range []struct {
		name, yaml string
		managed    bool
		creates    int
	}{
		{"zero configuration", "{}", true, 0},
		{"workspace only", "sessions: {router: {workspace: router-workspace}}", true, 0},
		{"explicit runtime", "sessions: {router: {runtimeRef: claude}}", true, 1},
		{"standalone default", "{}", false, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			coreDir := filepath.Join(dir, "core")
			configPath := filepath.Join(coreDir, "core.yaml")
			var config Config
			if test.managed {
				config, err = LoadSupervisorConfig(configPath, strings.NewReader(test.yaml),
					"http://127.0.0.1:24370", coreDir, "test-generation")
			} else {
				config, err = loadCoreYAMLForTest(configPath, strings.NewReader(test.yaml))
			}
			require.NoError(t, err)
			peer := newBindingCreationPeer(t, &config)
			server, binding := openCreationRecoveryStore(t, config)
			t.Cleanup(func() { require.NoError(t, server.store.Close()) })
			ctx := t.Context()
			candidates := server.store.eventCandidates(ctx, 0, reconciliationPageSize, 0, allEventSequences)
			require.Len(t, candidates, 1)
			require.Equal(t, binding.ID, candidates[0].id)
			server.coordinateBinding(ctx, bindingAttempt{id: binding.ID}, allEventSequences)

			current, _, err := server.store.bindingCredentials(ctx, binding.ID)
			require.NoError(t, err)
			peer.mu.Lock()
			defer peer.mu.Unlock()
			require.Equal(t, test.creates, peer.creates)
			require.Zero(t, peer.inputs)
			if test.creates == 0 {
				require.Equal(t, "pending", current.State)
				require.False(t, current.PreparationStarted)
				require.Empty(t, current.SessionUID)
			} else {
				require.Equal(t, "ready", current.State)
				require.Equal(t, current.Namespace+"/"+current.Name, current.SessionUID)
			}
		})
	}
}

func TestBindingMatchesIgnoresOnlyConfirmedLiveConfig(t *testing.T) {
	base := resource.SessionSpec{
		RuntimeRef:   "agent",
		Cwd:          "/work",
		SystemPrompt: "role prompt",
		Config:       &runtime.InitialSessionConfig{Model: "initial/model", Effort: "initial/effort", PermissionPreset: agent.PermissionPreset("manualReview")},
		Tools:        &runtime.ToolOptions{RestrictLocal: new(true)},
		MCPServers:   &[]runtime.MCPServer{{Name: "test"}},
	}
	binding := sessionpkg.SessionBinding{
		Namespace: "one", Name: "agent", SessionUID: "one/agent", SessionID: "session-1",
		RuntimeRef: base.RuntimeRef, IdentityDigest: sessionpkg.SpecDigest(base, true),
	}
	session := resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "agent", UID: "uid-1"},
		Spec:     base,
		Status:   resource.SessionStatus{NativeID: "session-1"},
	}
	clone := func(session resource.Session) resource.Session {
		copied := session
		spec := *session.Spec.Config
		copied.Spec.Config = &spec
		return copied
	}
	tests := []struct {
		name    string
		binding sessionpkg.SessionBinding
		session resource.Session
		match   bool
	}{
		{name: "confirmed live model and effort", binding: binding, session: func() resource.Session {
			found := clone(session)
			found.Spec.Config.Model = "live/model"
			found.Spec.Config.Effort = "live/effort"
			return found
		}(), match: true},
		{name: "unconfirmed live model differs", binding: sessionpkg.SessionBinding{Namespace: "one", Name: "agent"}, session: func() resource.Session {
			found := clone(session)
			found.Spec.Config.Model = "live/model"
			return found
		}(), match: false},
		{name: "archive visibility differs", binding: binding, session: func() resource.Session {
			found := session
			found.Spec.Archived = true
			return found
		}(), match: true},
		{name: "permission preset differs", binding: binding, session: func() resource.Session {
			found := clone(session)
			found.Spec.Config.PermissionPreset = agent.PermissionPreset("fullAccess")
			return found
		}(), match: false},
		{name: "system prompt differs", binding: binding, session: func() resource.Session {
			found := session
			found.Spec.SystemPrompt = "other prompt"
			return found
		}(), match: false},
		{name: "tools differ", binding: binding, session: func() resource.Session {
			found := session
			found.Spec.Tools = &runtime.ToolOptions{DisableSubagents: new(true)}
			return found
		}(), match: false},
		{name: "mcp servers differ", binding: binding, session: func() resource.Session {
			found := session
			found.Spec.MCPServers = &[]runtime.MCPServer{{Name: "other"}}
			return found
		}(), match: false},
		{name: "cwd differs", binding: binding, session: func() resource.Session {
			found := session
			found.Spec.Cwd = "/other"
			return found
		}(), match: false},
		{name: "runtime ref differs", binding: binding, session: func() resource.Session {
			found := session
			found.Spec.RuntimeRef = "other"
			return found
		}(), match: false},
		{name: "additional dirs differ", binding: binding, session: func() resource.Session {
			found := session
			found.Spec.AdditionalDirs = []string{"/other"}
			return found
		}(), match: false},
		{name: "namespace differs", binding: binding, session: func() resource.Session {
			found := session
			found.Metadata.Namespace = "other"
			return found
		}(), match: false},
		{name: "name differs", binding: binding, session: func() resource.Session {
			found := session
			found.Metadata.Name = "other"
			return found
		}(), match: false},
		{name: "internal uid does not affect identity", binding: binding, session: func() resource.Session {
			found := session
			found.Metadata.UID = "uid-2"
			return found
		}(), match: true},
		{name: "native session id differs", binding: binding, session: func() resource.Session {
			found := session
			found.Status.NativeID = "session-2"
			return found
		}(), match: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.match, sessionpkg.BindingMatches(test.binding, test.session))
		})
	}
	withoutInitialConfig := base
	withoutInitialConfig.Config = nil
	binding.IdentityDigest = sessionpkg.SpecDigest(withoutInitialConfig, true)
	session.Spec.Config = &runtime.InitialSessionConfig{Model: "live/model", Effort: "live/effort"}
	require.True(t, sessionpkg.BindingMatches(binding, session))
	binding.SessionUID = ""
	require.False(t, sessionpkg.BindingMatches(binding, session))
}

func TestTicketPreviousBindingWithoutClose(t *testing.T) {
	ctx := t.Context()
	config := testStoreConfig(t)
	s, err := OpenStore(ctx, config, TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	ticket := ticketpkg.Ticket{ID: "mass-i1-t2", IssueID: "mass-i1", CreatedAt: model.Now(), Revision: 1, Status: "active", Workspace: t.TempDir()}
	tx, err := s.database().BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `INSERT INTO work_items(type,parent_id,title,workspace,status,revision,created_at,updated_at,creation_key)
 VALUES('issue',NULL,'','','active',1,?1,?1,'issue'),
 ('ticket','mass-i1','',?2,'active',1,?1,?1,'ticket')`, ticket.CreatedAt, ticket.Workspace)
	require.NoError(t, err)
	owner := sessionpkg.SessionBinding{Role: "issue", OwnerID: ticket.IssueID}
	b, err := s.createTicketBinding(ctx, tx, ticket, config.Sessions.Issue)
	require.NoError(t, err)
	ticket.CurrentSessionBindingID = b.ID
	b.SessionID, b.SessionUID, b.PreparationStarted = "session", "uid", true
	var token string
	require.NoError(t, tx.QueryRowContext(ctx, "SELECT token FROM session_bindings WHERE id=?", b.ID).Scan(&token))
	for i := range 10 {
		b.State, b.HandoffPending = "ready", false
		require.NoError(t, saveBinding(ctx, tx, b))
		_, err = s.ticket.Finish(ctx, tx, &ticket, "completed", ticketpkg.Markdown("accepted"))
		require.NoError(t, err)
		changed := ticket
		changed.Workspace = "/other"
		_, err = s.startTicketBinding(ctx, tx, changed, "wrong")
		require.Equal(t, "failed_precondition", errorCode(err))
		event := model.NewID("dispatch")
		receipt, dispatch, err := s.ticket.ApplyCommand(ctx, tx, ticketBindingFromCore(owner), issuepkg.Issue{}, event, "reopen_ticket", ticketpkg.CreateTicketRequest{}, ticketpkg.TicketRequest{
			TicketID: ticket.ID, ExpectedRevision: ticket.Revision, Content: ticketpkg.Markdown("continue"),
		})
		require.NoError(t, err, "reopen must reuse the current binding")
		require.Equal(t, ticketSessionStarted, dispatch.Kind)
		require.NotNil(t, receipt.SessionBinding)
		reopened := coreBindingFromTicket(*receipt.SessionBinding)
		ticket = receipt.Ticket
		require.Equal(t, "active", ticket.Status)
		require.Equal(t, b.ID, ticket.CurrentSessionBindingID)
		require.Equal(t, "session", reopened.SessionID)
		require.Equal(t, "uid", reopened.SessionUID)
		require.True(t, reopened.HandoffPending, "writer release still required")
		require.Equal(t, b.ID, reopened.ID, "stable binding on reopen %d", i)
		require.Equal(t, event, reopened.StartEventID)
		var count int
		require.NoError(t, tx.QueryRowContext(ctx, "SELECT count(*) FROM session_bindings WHERE role='ticket' AND session_uid='uid' AND token=?", token).Scan(&count))
		require.Equal(t, 1, count)
		b = reopened
	}
}

func TestRoleSessionMCPServers(t *testing.T) {
	config := testStoreConfig(t)
	config.ExternalURL = "https://core.example.com/"
	thirdParty := runtime.MCPServer{Name: "search", Type: runtime.MCPTransportHTTP, URL: "https://search.example.com"}
	for _, role := range []string{"router", "issue", "ticket"} {
		t.Run(role, func(t *testing.T) {
			binding := sessionpkg.SessionBinding{ID: role + "-binding", Role: role, Namespace: "test", Name: role, Generation: 1}
			var spec resource.SessionSpec
			spec.MCPServers = &[]runtime.MCPServer{thirdParty, {Name: "superagent-ticket"}, {Name: "superagent-router"}, {Name: "superagent-issue"}, {Name: "cua-mcp"}}
			require.NoError(t, config.applySessionTools(binding, &spec))
			require.True(t, config.matchesSessionTools(binding, spec))
			require.Len(t, *spec.MCPServers, 1)
			server := (*spec.MCPServers)[0]
			require.Equal(t, "superagent-"+role, server.Name)
			require.Equal(t, "https://core.example.com/apis/mcp/"+role, server.URL)
			require.Equal(t, config.credentialPath(binding), server.Headers[0].ValueFrom.FileKeyRef.Path)
			defaults := runtime.SessionDefaults{MCPServers: &[]runtime.MCPServer{{Name: server.Name, Type: runtime.MCPTransportHTTP, URL: "https://other.example.com"}, thirdParty}}
			effective := defaults.ResolveSessionSpec(spec.SessionSpec)
			require.Equal(t, []runtime.MCPServer{server, thirdParty}, *effective.MCPServers)
			*spec.MCPServers = append(*spec.MCPServers, thirdParty)
			require.False(t, config.matchesSessionTools(binding, spec))
			*spec.MCPServers = (*spec.MCPServers)[:1]
			binding.Generation++
			require.False(t, config.matchesSessionTools(binding, spec))
		})
	}
	_, err := makeSpec(config, sessionpkg.SessionBinding{Role: "unknown"})
	require.Error(t, err)
}

func TestIssuePromptDefinesIssuerTicketBoundary(t *testing.T) {
	prompt := bindingSystemPrompt(sessionpkg.SessionBinding{Role: "issue", OwnerID: "mass-i1"})

	for _, expected := range []string{
		"You are the Issuer",
		"Engineering implementation, tests, builds, lint, code review and independent acceptance are performed by Tickets.",
		"confirm the receipt and dispatch result",
		"After dispatch, rely on system events to drive further progress.",
		"While waiting, preserve the current coordination state.",
		"Do not actively query execution progress, impose an artificial wait, repeat the same reminder or change the Issue status because a reply is temporarily absent.",
		"When a relevant Ticket reply, failure or blocked event arrives, resume coordination, read the necessary state and decide the next step.",
		"A Ticket execution failure or blocked report must come from the Ticket or a system notification with evidence.",
		"Silence alone never establishes either state.",
		"The Issuer may use block_ticket, cancel_ticket, complete_ticket or reopen_ticket for an explicit lifecycle decision",
		"dispatch a separate acceptance Ticket and wait for its report",
		"do not execute engineering acceptance yourself",
		"Issue completed means the overall requested outcome is covered",
	} {
		require.Contains(t, prompt, expected)
	}
	for _, forbidden := range []string{
		"Issuer runs the tests",
		"poll until the Ticket replies",
		"Do not call get_ticket, list_tickets, get_internal_event or list_internal_events",
		"Do not poll Ticket events, sleep to wait",
	} {
		require.NotContains(t, prompt, forbidden)
	}
}

func TestMCPOriginDefaultsToLoopback(t *testing.T) {
	config := Config{Listen: "0.0.0.0:24370"}
	endpoint, err := config.mcpOrigin()
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1:24370", endpoint)
}

func TestMarkdownPromptRouterRestart(t *testing.T) {
	config := testStoreConfig(t)
	config.ExternalURL = "https://core.example.com"
	store, err := OpenStore(t.Context(), config, TelemetryOptions{})
	require.NoError(t, err)
	receipt, err := store.routingService.SubmitTriggerMessage(t.Context(), delivery.Source{Source: "test", AccountID: "test"}, model.SubmitTriggerMessageRequest{
		OperationID: "submit-saved-message",
		Message: model.TriggerMessage{
			SourceMessageID: "saved-message",
			ThreadID:        "saved-thread",
			Content:         []events.ContentBlock{events.Text("saved message")},
		},
	})
	require.NoError(t, err)
	tx, err := store.database().BeginTx(t.Context(), nil)
	require.NoError(t, err)
	var binding sessionpkg.SessionBinding
	require.NoError(t, readJSON(t.Context(), tx, "SELECT body FROM session_bindings WHERE role='router'", &binding))
	spec, err := makeSpec(config, binding)
	require.NoError(t, err)
	require.Len(t, *spec.MCPServers, 1)
	require.Equal(t, runtime.MCPTransportHTTP, (*spec.MCPServers)[0].Type)
	require.Equal(t, "https://core.example.com/apis/mcp/router", (*spec.MCPServers)[0].URL)
	require.Equal(t, agent.PermissionPresetFullAccess, spec.Config.PermissionPreset)
	require.Equal(t, &runtime.ToolOptions{Elicitation: new(false)}, spec.Tools)
	require.Contains(t, spec.SystemPrompt, "deduplicate by event_id")
	_, err = tx.ExecContext(t.Context(), "UPDATE internal_events SET created_at=? WHERE event_id=?", time.Now().Add(-time.Minute).Format(time.RFC3339Nano), receipt.EventID)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	require.NoError(t, store.Close())

	reopened, err := OpenStore(t.Context(), config, TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	tx, err = reopened.database().BeginTx(t.Context(), nil)
	require.NoError(t, err)
	savedBinding, err := readBindingByID(t.Context(), tx, binding.ID)
	require.NoError(t, err)
	saved, err := makeSpec(config, savedBinding)
	require.NoError(t, err)
	require.Equal(t, spec, saved)
	binding.State, binding.SessionID, binding.SessionUID = "ready", "router", "router"
	require.NoError(t, saveBinding(t.Context(), tx, binding))
	require.NoError(t, tx.Commit())
	batch, err := reopened.selectInternalBatch(t.Context(), binding, allEventSequences)
	require.NoError(t, err)
	require.Len(t, batch.input.Content, 1)
	text := batch.input.Content[0].Text.Text
	require.Contains(t, text, receipt.EventID)
	require.Contains(t, text, receipt.MessageID)
	require.Contains(t, text, "saved message")
	require.Contains(t, text, "# Router")
}

func TestInternalBatchRejectsMissingBinding(t *testing.T) {
	store, err := OpenStore(t.Context(), testStoreConfig(t), TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	batch, err := store.selectInternalBatch(t.Context(), sessionpkg.SessionBinding{ID: "missing", Role: "router"}, allEventSequences)
	var rejection *model.Error
	require.ErrorAs(t, err, &rejection)
	require.Equal(t, "stale_binding", rejection.Code)
	require.Empty(t, batch)
}

func TestReconciliationRejectsUnclaimedInputFromOldIssueRevision(t *testing.T) {
	ctx := t.Context()
	store, err := OpenStore(ctx, testStoreConfig(t), TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	tx, err := store.beginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	issueID, err := store.issue.Create(ctx, tx, "revision-race", issuepkg.CreateRequest{Title: "Issue", Workspace: t.TempDir()}, model.Now())
	require.NoError(t, err)
	issue, err := issuepkg.Read(ctx, tx, issueID)
	require.NoError(t, err)
	binding, err := readBindingByID(ctx, tx, issue.SessionBindingID)
	require.NoError(t, err)
	binding.State, binding.SessionID, binding.SessionUID = "ready", "native", "uid"
	require.NoError(t, saveBinding(ctx, tx, binding))
	_, err = tx.ExecContext(ctx, `INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status)
 VALUES('recheck','binding_recovered','core','core','issue',?,? ,1,'pending')`, issueID, after(-time.Minute))
	require.NoError(t, err)
	require.NoError(t, tx.Commit())

	batch, err := store.selectInternalBatch(ctx, binding, allEventSequences)
	require.NoError(t, err)
	require.Len(t, batch.items, 1)
	_, err = store.issue.Mutate(ctx, issueBinding(binding), "retitle_issue", []byte(`{"operationId":"retitle","expectedRevision":1,"title":"Latest"}`))
	require.NoError(t, err)
	require.Equal(t, "conflict", errorCode(store.admitInternalBatch(ctx, binding, batch, "stale")))
	var attempts int
	require.NoError(t, store.database().QueryRowContext(ctx, "SELECT json_array_length(attempts) FROM internal_events WHERE event_id='recheck'").Scan(&attempts))
	require.Zero(t, attempts)

	batch, err = store.selectInternalBatch(ctx, binding, allEventSequences)
	require.NoError(t, err)
	require.Len(t, batch.items, 1)
	require.NoError(t, store.admitInternalBatch(ctx, binding, batch, "current"))
	_, err = store.issue.Mutate(ctx, issueBinding(binding), "retitle_issue", []byte(`{"operationId":"retitle-again","expectedRevision":2,"title":"Changed during delivery"}`))
	require.NoError(t, err)
	require.Equal(t, "conflict", errorCode(store.admitResumeInput(ctx, binding, batch, "current")))
}

func TestReconciliationLateReceiptOnlySettlesItsAttempt(t *testing.T) {
	ctx := t.Context()
	store, err := OpenStore(ctx, testStoreConfig(t), TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	_, err = store.database().ExecContext(ctx, `INSERT INTO internal_events
 (event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,attempts)
 VALUES('late','ticket_session_update','issue','mass-i1','ticket','mass-i1-t2',?,1,'dispatching',
 '[{"id":"original","bindingId":"old"},{"id":"current","bindingId":"new"}]')`, model.Now())
	require.NoError(t, err)
	batch := internalEventBatch{bindingID: "old", items: []internalEvent{{ID: "late"}}}
	for _, status := range []string{"delivered", "pending"} {
		require.NoError(t, store.finishInternalBatch(ctx, batch, sessionpkg.Attempt{ID: "original", Status: status}))
	}
	var status, original, current string
	require.NoError(t, store.database().QueryRowContext(ctx, `SELECT delivery_status,attempts->>'$[0].outcome',coalesce(attempts->>'$[1].outcome','')
 FROM internal_events WHERE event_id='late'`).Scan(&status, &original, &current))
	require.Equal(t, "dispatching", status)
	require.Equal(t, "delivered", original)
	require.Empty(t, current)
}

func TestClaudeRouterReplacementRespectsInputAndOwnership(t *testing.T) {
	for _, tc := range []struct {
		name, pendingState, wantError string
		changeBinding                 func(*sessionpkg.SessionBinding)
		changeAttempt                 func(*sessionpkg.SessionBinding)
	}{
		{name: "one successor under concurrent retries", pendingState: "pending"},
		{name: "unconfirmed input stays with original authority", pendingState: "dispatching"},
		{
			name: "unconfirmed previous owner", pendingState: "pending", wantError: "stale_binding",
			changeBinding: func(b *sessionpkg.SessionBinding) { b.PreviousOwnerUnknown = true },
		},
		{
			name: "different recovery operation", pendingState: "pending", wantError: "stale_binding",
			changeAttempt: func(b *sessionpkg.SessionBinding) { b.Recovery.ID = "different" },
		},
		{
			name: "different native identity", pendingState: "pending", wantError: "stale_binding",
			changeAttempt: func(b *sessionpkg.SessionBinding) { b.SessionUID = "different-uid" },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			config := testStoreConfig(t)
			store, err := OpenStore(t.Context(), config, TelemetryOptions{})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			tx, err := store.database().BeginTx(ctx, nil)
			require.NoError(t, err)
			defer tx.Rollback()
			var binding sessionpkg.SessionBinding
			require.NoError(t, readJSON(ctx, tx, "SELECT body FROM session_bindings WHERE role='router'", &binding))
			binding.SessionID, binding.SessionUID, binding.RuntimeType = "native", "uid", "claude"
			binding.Recovery = &sessionpkg.Recovery{ID: "pending", Status: "observing", SessionID: binding.SessionID, SessionUID: binding.SessionUID}
			if tc.changeBinding != nil {
				tc.changeBinding(&binding)
			}
			require.NoError(t, putJSON(ctx, tx, "UPDATE session_bindings SET body=?2 WHERE id=?1", binding, binding.ID))
			for _, id := range []string{"uncertain-or-pending", "already-sent"} {
				require.NoError(t, enqueueInternalEvent(ctx, tx, internalEvent{
					ID: id, Kind: delivery.RouteRequestKind,
					Sender: eventIdentity{Kind: "core"}, Recipient: eventIdentity{Kind: "router"},
					Refs: []ticketpkg.EventReference{{Kind: delivery.MessageRefKind, ID: "mass-m1"}},
				}))
			}
			_, err = tx.ExecContext(ctx, "UPDATE internal_events SET delivery_status=?, attempts=json_array(json_object('bindingId',?)) WHERE event_id='uncertain-or-pending'", tc.pendingState, binding.ID)
			require.NoError(t, err)
			_, err = tx.ExecContext(ctx, "UPDATE internal_events SET delivery_status='sent' WHERE event_id='already-sent'")
			require.NoError(t, err)
			require.NoError(t, tx.Commit())

			if tc.changeAttempt != nil {
				tc.changeAttempt(&binding)
			}
			release := sessionpkg.BindingClose{At: model.Now(), ResourceVersion: "released", Method: resource.SessionReasonRecoveryMissing}
			if tc.wantError != "" {
				require.Equal(t, tc.wantError, errorCode(store.replaceSession(ctx, binding, binding.Generation, release)))
			} else {
				results := make(chan string, 2)
				var workers sync.WaitGroup
				for range 2 {
					workers.Go(func() { results <- errorCode(store.replaceSession(ctx, binding, binding.Generation, release)) })
				}
				workers.Wait()
				require.ElementsMatch(t, []string{"", "stale_binding"}, []string{<-results, <-results})
			}

			var count int
			require.NoError(t, store.database().QueryRowContext(ctx, "SELECT COUNT(*) FROM session_bindings WHERE role='router'").Scan(&count))
			if tc.wantError != "" {
				require.Equal(t, 1, count)
			} else {
				require.Equal(t, 2, count)
				var next sessionpkg.SessionBinding
				read, err := store.database().BeginTx(ctx, nil)
				require.NoError(t, err)
				defer read.Rollback()
				require.NoError(t, readJSON(ctx, read, "SELECT body FROM session_bindings WHERE role='router' AND state='pending'", &next))
				require.NoError(t, read.Commit())
				require.Equal(t, binding.Generation+1, next.Generation)
				require.Equal(t, binding.ID, next.PreviousSessionBindingID, "successor lost previous binding")
				require.Empty(t, next.SessionID)
				require.False(t, next.HandoffPending)
				old, oldToken, err := store.bindingCredentials(ctx, binding.ID)
				require.NoError(t, err)
				current, nextToken, err := store.bindingCredentials(ctx, next.ID)
				require.NoError(t, err)
				require.Equal(t, "revoked", old.State)
				require.Equal(t, "pending", current.State)
				checkAuthority := func(token, expected string) {
					t.Helper()
					candidate, err := store.authenticateRole(ctx, "Bearer "+token)
					require.NoError(t, err)
					tx, err := store.database().BeginTx(ctx, nil)
					require.NoError(t, err)
					defer tx.Rollback()
					require.Equal(t, expected, errorCode(checkBinding(ctx, tx, candidate)))
				}
				checkAuthority(oldToken, "stale_binding")
				nextCandidate, err := store.authenticateRole(ctx, "Bearer "+nextToken)
				require.NoError(t, err)
				require.Equal(t, next.ID, nextCandidate.ID)
				require.Equal(t, "pending", nextCandidate.State)
			}
			var status string
			require.NoError(t, store.database().QueryRowContext(ctx, "SELECT delivery_status FROM internal_events WHERE event_id='uncertain-or-pending'").Scan(&status))
			if tc.pendingState == "dispatching" {
				require.Equal(t, "superseded", status)
			} else {
				require.Equal(t, tc.pendingState, status)
			}
			require.NoError(t, store.database().QueryRowContext(ctx, "SELECT delivery_status FROM internal_events WHERE event_id='already-sent'").Scan(&status))
			require.Equal(t, "sent", status)
		})
	}
}

func TestInternalEventRouterPreparationRetainsPriorUnsettledDispatch(t *testing.T) {
	ctx := t.Context()
	store, err := OpenStore(ctx, testStoreConfig(t), TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	tx, err := store.database().BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	var binding sessionpkg.SessionBinding
	require.NoError(t, readJSON(ctx, tx, "SELECT body FROM session_bindings WHERE role='router'", &binding))
	binding.State = "ready"
	binding.SessionID, binding.SessionUID = "native", "uid"
	require.NoError(t, saveBinding(ctx, tx, binding))
	for _, id := range []string{"previously-dispatched", "first-attempt"} {
		require.NoError(t, enqueueInternalEvent(ctx, tx, internalEvent{
			ID: id, Kind: "binding_recovered",
			Sender: eventIdentity{Kind: "core"}, Recipient: eventIdentity{Kind: "router"},
			InternalInfo: json.RawMessage(`{}`),
		}))
	}
	_, err = tx.ExecContext(ctx, `UPDATE internal_events SET delivery_status='dispatching',
 attempts=json_array(json_object('id','old','bindingId',?,'sessionId',?,'sessionUid',?,'inputHash','digest'))
 WHERE event_id='previously-dispatched'`, binding.ID, binding.SessionID, binding.SessionUID)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "UPDATE internal_events SET created_at=?", after(-time.Minute))
	require.NoError(t, err)
	require.NoError(t, tx.Commit())

	batch, err := store.selectInternalBatch(ctx, binding, allEventSequences)
	require.NoError(t, err)
	require.Len(t, batch.items, 1)
	require.Equal(t, "first-attempt", batch.items[0].ID)
	err = store.admitInternalBatch(ctx, binding, batch, "attempt-1")
	require.NoError(t, err)
	err = store.admitInternalBatch(ctx, binding, batch, "stale-attempt")
	require.Error(t, err)
	require.NoError(t, store.admitResumeInput(ctx, binding, batch, "attempt-1"))
	require.Equal(t, "stale_binding", errorCode(store.admitResumeInput(ctx, binding, batch, "attempt-1")))
	require.NoError(t, store.finishInternalBatch(ctx, batch, sessionpkg.Attempt{ID: "attempt-1", Status: "pending", ErrorCode: "unavailable"}))
	require.NoError(t, store.finishInternalBatch(ctx, batch, sessionpkg.Attempt{ID: "stale-attempt", Status: "delivered"}))
	var previous, first string
	require.NoError(t, store.database().QueryRowContext(ctx, "SELECT delivery_status FROM internal_events WHERE event_id='previously-dispatched'").Scan(&previous))
	require.NoError(t, store.database().QueryRowContext(ctx, "SELECT delivery_status FROM internal_events WHERE event_id='first-attempt'").Scan(&first))
	require.Equal(t, "dispatching", previous)
	require.Equal(t, "pending", first)
}

func TestIssueArchiveIgnoresLateInputReceipts(t *testing.T) {
	ctx := t.Context()
	store, err := OpenStore(ctx, testStoreConfig(t), TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	_, err = store.database().ExecContext(ctx, `INSERT INTO work_items(type,title,workspace,status,revision,created_at,updated_at,creation_key) VALUES('issue','','','completed',2,'now','now','key');
 INSERT INTO session_bindings(id,role,owner_id,generation,created_at,token,state,body)
 VALUES('current','issue','mass-i1',2,'now','unused','pending','{}');
 INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,attempts)
 VALUES('A','routed_message','core','','issue','mass-i1','now',1,'dispatching','[{"id":"old"}]'),
 ('B','routed_message','core','','issue','mass-i1','now',1,'dispatching','[{"id":"new"}]')`)
	require.NoError(t, err)
	settle := func(binding, event, attempt, want string) {
		t.Helper()
		batch := internalEventBatch{bindingID: binding, items: []internalEvent{{ID: event, Recipient: eventIdentity{Kind: "issue", IssueID: "mass-i1"}}}}
		require.NoError(t, store.finishInternalBatch(ctx, batch, sessionpkg.Attempt{ID: attempt, Status: "delivered"}))
		var operation string
		require.NoError(t, store.database().QueryRowContext(ctx, `SELECT coalesce(body->>'$.archive.operationId','') FROM session_bindings WHERE id='current'`).Scan(&operation))
		require.Equal(t, want, operation)
	}
	settle("retired", "A", "old", "")
	settle("current", "B", "stale", "")
	settle("current", "B", "new", "B:current")
	_, err = store.database().ExecContext(ctx, `UPDATE session_bindings SET body='{}' WHERE id='current'`)
	require.NoError(t, err)
	settle("current", "B", "new", "")
}
