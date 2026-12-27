package watchdog_test

import (
	"bufio"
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

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/tests/testdata/integration/clipeer"
	"github.com/zoumo/mass/superagent/integration/testsupport/watchdogfixture"
	"github.com/zoumo/mass/superagent/watchdog"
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
	mass, peerDir, log := independentPeer(t, "suspected_missed_acceptance")
	core := watchdogfixture.StartEvidenceCore(t, mass.Endpoint, mass.TokenFile)
	component := watchdogfixture.StartIndependent(t, watchdogStateDir(t), core, mass.Endpoint, mass.TokenFile, 0)
	require.Nil(t, independentStatus(t, component).Latest)
	watchdogfixture.SeedReplies(t, core.DB)

	for range 2 {
		result := component.RunOnce(t)
		require.Equal(t, "finding", result.Status, "%+v", result)
		require.Equal(t, "suspected_missed_acceptance", result.Reason)

		require.Equal(t, "mass-i1-t10", result.TicketID)
		require.Equal(t, "mass-i1", result.IssueID)

		require.Equal(t, "evt-9", result.EventID)
		require.WithinDuration(t, result.ObservedAt.Add(-2*time.Hour), result.SentAt, 10*time.Second)
		require.Equal(t, "Review the fixture reply.", result.Recommendation)
		require.False(t, result.ReleaseUnconfirmed)
	}

	turns := readPeerEvents(log)
	require.Len(t, turns, 2)
	require.NotEqual(t, turns[0].SessionID, turns[1].SessionID)
	for _, turn := range turns {
		require.Equal(t, os.Getpid(), turn.ParentPID, "the fixture MASS owner launches the native process")
		assertWatchdogPrompt(t, turn)
		require.NoDirExists(t, turn.Cwd)
	}
	watchdogfixture.AssertReleased(t, []int{turns[0].PID, turns[1].PID}, 2)
	require.FileExists(t, filepath.Join(peerDir, "mode"))

	sessions := watchdogSessions(t, mass)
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
	mass, peerDir, log := independentPeer(t, "unexpected")
	core := watchdogfixture.StartEvidenceCore(t, mass.Endpoint, mass.TokenFile)
	component := watchdogfixture.StartIndependent(t, watchdogStateDir(t), core, mass.Endpoint, mass.TokenFile, 0)
	db := core.DB
	result := component.RunOnce(t)
	require.Equal(t, "no_finding", result.Status)
	require.Equal(t, "no_candidate", result.Reason)
	require.Empty(t, watchdogSessions(t, mass).Items)
	require.NoFileExists(t, log)

	watchdogfixture.SeedReplies(t, db)
	_, err := db.ExecContext(t.Context(), `UPDATE internal_events SET delivery_status='pending',sent_at=NULL WHERE event_id IN ('evt-8', 'evt-9')`)
	require.NoError(t, err)
	result = component.RunOnce(t)
	require.Equal(t, "no_candidate", result.Reason, "pending work, blocked, accepted, canceled, too recent, pending and wrong Issue deliveries are ineligible")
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
			result := component.RunOnce(t)
			require.Equal(t, scenario.status, result.Status, "%+v", result)
			require.Equal(t, scenario.reason, result.Reason)
			require.False(t, result.ReleaseUnconfirmed)
			require.Equal(t, "evt-8", result.EventID)
		})
	}
}

func TestWatchdogTimeoutClosesSession(t *testing.T) {
	mass, _, log := independentPeer(t, "hang")
	core := watchdogfixture.StartEvidenceCore(t, mass.Endpoint, mass.TokenFile)
	component := watchdogfixture.StartIndependent(t, watchdogStateDir(t), core, mass.Endpoint, mass.TokenFile, 0)
	watchdogfixture.SeedReplies(t, core.DB)

	result := component.RunOnce(t, 4*time.Second)
	require.Equal(t, "incomplete", result.Status)
	require.Equal(t, "timed_out", result.Reason)
	require.False(t, result.ReleaseUnconfirmed)
	turns := readPeerEvents(log)
	require.Len(t, turns, 1)
	watchdogfixture.AssertReleased(t, []int{turns[0].PID}, 1)
	require.NoDirExists(t, turns[0].Cwd)
	sessions := watchdogSessions(t, mass)
	require.Len(t, sessions.Items, 1)
	require.Equal(t, resource.SessionReasonOwnerReleased, sessions.Items[0].Status.Reason)
}

func TestWatchdogPeriodicRoundsReleaseMASS(t *testing.T) {
	mass, _, log := independentPeer(t, "suspected_missed_acceptance")
	core := watchdogfixture.StartEvidenceCore(t, mass.Endpoint, mass.TokenFile)
	watchdogfixture.SeedReplies(t, core.DB)
	component := watchdogfixture.StartIndependent(t, watchdogStateDir(t), core, mass.Endpoint, mass.TokenFile, time.Second)
	snapshot := waitIndependentStatus(t, component, 15*time.Second, func(status watchdog.Status) bool {
		return status.Latest != nil && status.Latest.Status == "finding"
	})
	require.True(t, snapshot.Periodic)
	require.Equal(t, "evt-9", snapshot.Latest.EventID)
	turn := awaitWatchdogPeerTurn(t, log)
	assertWatchdogPrompt(t, turn)
	stopWatchdog(t, component)
	assertReleasedSession(t, mass, turn.SessionID)
	require.NoDirExists(t, turn.Cwd)
	count := len(readPeerEvents(log))
	require.Never(t, func() bool { return len(readPeerEvents(log)) > count }, 1500*time.Millisecond, 50*time.Millisecond)
}

func awaitWatchdogPeerTurn(t *testing.T, log string) peerEvent {
	t.Helper()
	var turns []peerEvent
	require.Eventually(t, func() bool {
		turns = readPeerEvents(log)
		return len(turns) != 0
	}, 8*time.Second, 25*time.Millisecond)
	return turns[0]
}

func watchdogSessions(t *testing.T, mass *watchdogfixture.DedicatedMASS) resource.SessionPage {
	t.Helper()
	c, err := client.New(mass.Endpoint, mass.Token, client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: 16})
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
	require.Contains(t, string(turn.Prompt), `\"delivery\":`)
	require.Contains(t, string(turn.Prompt), `\"recentIssueActivity\":`)
	require.Contains(t, string(turn.Prompt), `\"reply\":\"Fixture output checked.\"`)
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
			reply := clipeer.StartupReply(subtype, frame["request_id"])
			if servers, ok := request["mcpServers"].(map[string]any); subtype == "initialize" && ok && len(servers) > 0 {
				reply = clipeer.MCPInitializeReply(frame["request_id"])
			}
			if err := out.Encode(reply); err != nil {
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
		"outcome": mode, "judgment": "Fixture assessment.", "recommendation": "Review the fixture reply.",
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
