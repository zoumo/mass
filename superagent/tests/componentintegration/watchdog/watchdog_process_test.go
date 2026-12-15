package watchdog_test

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/client"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/tests/testdata/integration/clipeer"
	"github.com/zoumo/mass/superagent/internal/watchdogfixture"
	"github.com/zoumo/mass/superagent/pkg/core"
)

const watchdogNamespace = "superagent-watchdog"

func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "claude" {
		if clipeer.Version() {
			return
		}
		if err := claudePeer(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	os.Exit(m.Run())
}

func TestWatchdogProcess(t *testing.T) {
	binary := watchdogfixture.BuildSuperagent(t)
	peerDir, log := peerFixture(t, "suspected_missed_acceptance")
	endpoint, token, db := watchdogfixture.StartCore(t, false)
	require.Equal(t, core.WatchdogSnapshot{}, readWatchdogSnapshot(t, endpoint))
	watchdogfixture.SeedReports(t, db)

	// A reopened Ticket keeps its earlier acceptance while awaiting a new one.
	_, err := db.ExecContext(t.Context(), `UPDATE tickets SET body=json_set(body,
 '$.completion',json_object('reason','Accepted before reopening','completedAt',created_at),
 '$.reopening',json_object('reason','Recheck the outcome','at',created_at))
 WHERE id='mass-i1-t9'`)
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, endpoint+core.APIPrefix+"/tickets/mass-i1-t9?view=summary", http.NoBody)
	require.NoError(t, err)
	response, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	var summary core.TicketSummary
	require.NoError(t, json.NewDecoder(response.Body).Decode(&summary))
	require.Equal(t, "active", summary.Status)
	require.False(t, summary.Completed)

	for range 2 {
		result := watchdogfixture.RunCLI(t, binary, endpoint, token)
		require.Equal(t, "finding", result.Status, "%+v", result)
		require.Equal(t, "suspected_missed_acceptance", result.Reason)
		require.Equal(t, "mass-i1-t9-r1", result.ReportID, "over 50 earlier notifications are ineligible")
		require.Equal(t, "mass-i1-t9", result.TicketID)
		require.Equal(t, "mass-i1", result.IssueID)
		require.Equal(t, 1, result.GoalRevision)
		require.Equal(t, "evt-9", result.EventID)
		require.WithinDuration(t, result.ObservedAt.Add(-2*time.Hour), result.SentAt, 10*time.Second)
		require.Equal(t, "Review the fixture report.", result.Recommendation)
		require.False(t, result.ReleaseUnconfirmed)
	}

	turns := readPeerEvents(log)
	require.Len(t, turns, 2)
	require.NotEqual(t, turns[0].SessionID, turns[1].SessionID)
	for _, turn := range turns {
		require.Equal(t, os.Getpid(), turn.ParentPID, "Core owns the native process")
		assertWatchdogPrompt(t, turn)
		require.NoDirExists(t, turn.Cwd)
	}
	watchdogfixture.AssertReleased(t, []int{turns[0].PID, turns[1].PID}, 2)
	require.FileExists(t, filepath.Join(peerDir, "mode"))

	sessions := watchdogSessions(t, endpoint, token)
	require.Len(t, sessions.Items, 2)
	for _, session := range sessions.Items {
		require.Equal(t, "claude", session.Spec.RuntimeRef)
		require.NotNil(t, session.Spec.Config)
		require.Empty(t, session.Spec.Config.Model)
		require.Equal(t, "offline", string(session.Status.State))
		require.Equal(t, resource.SessionReasonOwnerReleased, session.Status.Reason)
	}
}

func TestWatchdogOutcomes(t *testing.T) {
	binary := watchdogfixture.BuildSuperagent(t)
	peerDir, log := peerFixture(t, "unexpected")
	endpoint, token, db := watchdogfixture.StartCore(t, false)
	result := watchdogfixture.RunCLI(t, binary, endpoint, token)
	require.Equal(t, "no_finding", result.Status)
	require.Equal(t, "no_candidate", result.Reason)
	require.Empty(t, watchdogSessions(t, endpoint, token).Items)
	require.NoFileExists(t, log)

	watchdogfixture.SeedReports(t, db)
	_, err := db.ExecContext(t.Context(), `UPDATE internal_events SET delivery_status='pending',sent_at=NULL WHERE event_id IN ('evt-8', 'evt-9')`)
	require.NoError(t, err)
	result = watchdogfixture.RunCLI(t, binary, endpoint, token)
	require.Equal(t, "no_candidate", result.Reason, "old goal, blocker, accepted, canceled, too recent, pending and wrong Issue deliveries are ineligible")
	require.NoFileExists(t, log)
	_, err = db.ExecContext(t.Context(), `UPDATE internal_events SET delivery_status='sent',sent_at=? WHERE event_id='evt-8'`, time.Now().UTC().Add(-90*time.Minute).Format(time.RFC3339Nano))
	require.NoError(t, err)

	for _, scenario := range []struct {
		mode, status, reason string
	}{
		{"normal_waiting", "no_finding", "normal_waiting"},
		{"late-init", "no_finding", "normal_waiting"},
		{"insufficient_evidence", "incomplete", "insufficient_evidence"},
		{"invalid", "incomplete", "invalid_output"},
		{"error", "incomplete", "agent_failed"},
	} {
		t.Run(scenario.mode, func(t *testing.T) {
			writePeerMode(t, peerDir, scenario.mode)
			result := watchdogfixture.RunCLI(t, binary, endpoint, token)
			require.Equal(t, scenario.status, result.Status, "%+v", result)
			require.Equal(t, scenario.reason, result.Reason)
			require.False(t, result.ReleaseUnconfirmed)
			require.Equal(t, "evt-8", result.EventID)
		})
	}
}

func TestWatchdogTimeoutClosesSession(t *testing.T) {
	binary := watchdogfixture.BuildSuperagent(t)
	_, log := peerFixture(t, "hang")
	endpoint, token, db := watchdogfixture.StartCore(t, false)
	watchdogfixture.SeedReports(t, db)

	result := watchdogfixture.RunCLI(t, binary, endpoint, token, "--timeout=4s")
	require.Equal(t, "incomplete", result.Status)
	require.Equal(t, "timed_out", result.Reason)
	require.False(t, result.ReleaseUnconfirmed)
	turns := readPeerEvents(log)
	require.Len(t, turns, 1)
	watchdogfixture.AssertReleased(t, []int{turns[0].PID}, 1)
	require.NoDirExists(t, turns[0].Cwd)
	sessions := watchdogSessions(t, endpoint, token)
	require.Len(t, sessions.Items, 1)
	require.Equal(t, resource.SessionReasonOwnerReleased, sessions.Items[0].Status.Reason)
}

func TestWatchdogRequiresOperatorAndEmbeddedMassd(t *testing.T) {
	endpoint, tokenFile, _ := watchdogfixture.StartCore(t, true)
	operator, err := core.ReadOperatorToken(tokenFile)
	require.NoError(t, err)
	for _, tc := range []struct {
		name, token, origin string
		status              int
	}{
		{name: "missing credential", status: http.StatusUnauthorized},
		{name: "browser", token: operator, origin: endpoint, status: http.StatusForbidden},
		{name: "external MASS", token: operator, status: http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint+core.WatchdogCheckPath, http.NoBody)
			require.NoError(t, err)
			if tc.token != "" {
				request.Header.Set("Authorization", "Bearer "+tc.token)
			}
			if tc.origin != "" {
				request.Header.Set("Origin", tc.origin)
			}
			response, err := http.DefaultClient.Do(request)
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())
			require.Equal(t, tc.status, response.StatusCode)
		})
	}
}

func watchdogSessions(t *testing.T, endpoint, tokenFile string) resource.SessionPage {
	t.Helper()
	token, err := core.ReadOperatorToken(tokenFile)
	require.NoError(t, err)
	c, err := client.New("ws"+strings.TrimPrefix(endpoint, "http")+core.MassdMountPath+rpcwire.WebSocketPath, token,
		client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: 16})
	require.NoError(t, err)
	defer c.Close()
	var page resource.SessionPage
	require.NoError(t, c.ListSessions(t.Context(), resource.SessionQuery{Namespace: watchdogNamespace}, &page))
	return page
}

type peerEvent struct {
	PID       int
	ParentPID int
	SessionID string
	Cwd       string
	Args      []string
	Prompt    json.RawMessage
}

func assertWatchdogPrompt(t *testing.T, turn peerEvent) {
	t.Helper()
	for _, arg := range turn.Args {
		require.False(t, strings.HasPrefix(arg, "--model"), arg)
		require.False(t, strings.HasPrefix(arg, "--json-schema"), arg)
	}
	require.Contains(t, string(turn.Prompt), "with exactly three string fields: outcome, judgment, and recommendation.")
	require.Contains(t, string(turn.Prompt), `\"notification\":`)
	require.Contains(t, string(turn.Prompt), `\"recentIssueActivity\":`)
	require.Contains(t, string(turn.Prompt), `\"reportId\":\"mass-i1-t9-r1\"`)
}

func peerFixture(t *testing.T, mode string) (string, string) {
	t.Helper()
	peerDir := t.TempDir()
	executable, err := os.Executable()
	require.NoError(t, err)
	require.NoError(t, os.Symlink(executable, filepath.Join(peerDir, "claude")))
	t.Setenv("PATH", peerDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("WATCHDOG_CLAUDE_PEER_DIR", peerDir)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	writePeerMode(t, peerDir, mode)
	return peerDir, filepath.Join(peerDir, "turns.jsonl")
}

func writePeerMode(t *testing.T, peerDir, mode string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(peerDir, "mode"), []byte(mode), 0o600))
}

func readPeerEvents(log string) []peerEvent {
	data, _ := os.ReadFile(log)
	var events []peerEvent
	for line := range strings.SplitSeq(string(data), "\n") {
		var event peerEvent
		if json.Unmarshal([]byte(line), &event) == nil {
			events = append(events, event)
		}
	}
	return events
}

func claudePeer() error {
	dir := os.Getenv("WATCHDOG_CLAUDE_PEER_DIR")
	if dir == "" {
		return errors.New("missing watchdog peer directory")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	id := uuid.NewString()
	for _, arg := range os.Args[1:] {
		if value, ok := strings.CutPrefix(arg, "--session-id="); ok {
			id = value
		}
	}
	out := json.NewEncoder(os.Stdout)
	state := func(value string) error {
		return out.Encode(map[string]any{"type": "system", "subtype": "session_state_changed", "session_id": id, "state": value})
	}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	for scanner.Scan() {
		var frame map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &frame); err != nil {
			return err
		}
		switch frame["type"] {
		case "control_request":
			request := frame["request"].(map[string]any)
			if reply, ok := clipeer.ClaimReply(frame, id); ok {
				cwd = request["cwd"].(string)
				if err := out.Encode(reply); err != nil {
					return err
				}
				continue
			}
			if reply, ok := clipeer.StatusReply(frame, id, cwd); ok {
				if err := out.Encode(reply); err != nil {
					return err
				}
				continue
			}
			subtype := request["subtype"].(string)
			if err := out.Encode(clipeer.StartupReply(subtype, frame["request_id"])); err != nil {
				return err
			}
			if subtype == "initialize" {
				if err := out.Encode(map[string]any{
					"type": "system", "subtype": "init", "session_id": id, "cwd": cwd, "tools": []string{},
					"claude_code_version": clipeer.VersionNumber,
				}); err != nil {
					return err
				}
				if err := state("idle"); err != nil {
					return err
				}
			}
		case "user":
			mode, err := os.ReadFile(filepath.Join(dir, "mode"))
			if err != nil {
				return err
			}
			if err := recordPeerTurn(dir, id, cwd, scanner.Bytes()); err != nil {
				return err
			}
			if err := state("running"); err != nil {
				return err
			}
			switch string(mode) {
			case "hang":
				continue
			case "late-init":
				// A versionless startup frame reports a relationship gap
				// after the prompt subscription is active.
				if err := out.Encode(map[string]any{"type": "system", "subtype": "init", "session_id": id, "cwd": cwd}); err != nil {
					return err
				}
				mode = []byte("normal_waiting")
			case "gated-invalid":
				for {
					if _, err := os.Stat(filepath.Join(dir, "release")); err == nil {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			if err := emitPeerResult(out, id, frame["uuid"], string(mode)); err != nil {
				return err
			}
			if err := state("idle"); err != nil {
				return err
			}
		}
	}
	return scanner.Err()
}

func recordPeerTurn(dir, id, cwd string, input []byte) error {
	f, err := os.OpenFile(filepath.Join(dir, "turns.jsonl"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	return json.NewEncoder(f).Encode(peerEvent{PID: os.Getpid(), ParentPID: os.Getppid(), SessionID: id, Cwd: cwd, Args: os.Args[1:], Prompt: input})
}

func emitPeerResult(out *json.Encoder, id string, link any, mode string) error {
	data, err := json.Marshal(map[string]string{
		"outcome": mode, "judgment": "Fixture assessment.", "recommendation": "Review the fixture report.",
	})
	if err != nil {
		return err
	}
	text := string(data)
	if mode == "invalid" || mode == "gated-invalid" {
		text = "invalid Watchdog result"
	}
	// A complete assistant message can have multiple text blocks.
	mid := len(text) / 2
	message := map[string]any{
		"id": "fixture-final", "role": "assistant", "content": []any{
			map[string]any{"type": "text", "text": text[:mid], "apiBlockIndex": 0},
			map[string]any{"type": "text", "text": text[mid:], "apiBlockIndex": 1},
		},
	}
	if err := out.Encode(map[string]any{
		"type": "assistant", "session_id": id, "user_message_uuid": link, "message": message,
	}); err != nil {
		return err
	}
	return out.Encode(map[string]any{
		"type": "result", "subtype": "success", "is_error": mode == "error", "session_id": id, "user_message_uuid": link, "uuid": uuid.NewString(),
	})
}
