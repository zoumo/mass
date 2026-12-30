package corefixture

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

const (
	pressureIngress = "/apis/core/v1/trigger-messages"
	PressureThread  = "fixture/pressure"
	probeThread     = "fixture/independent"
)

type DispatchPressure struct {
	T              *testing.T
	client         *http.Client
	fixture        *Fixture
	Process        *Process
	boundary       *RouteBoundary
	router         sessionpkg.SessionBinding
	routerNativeID string
	issue          sessionpkg.SessionBinding
	Pressured      atomic.Bool
	Rejected       atomic.Int64
	Cleaned        bool
}

func NewDispatchPressure(t *testing.T, executable string) *DispatchPressure {
	t.Helper()
	test := &DispatchPressure{T: t}
	t.Cleanup(func() {
		if test.fixture == nil || test.boundary == nil {
			return
		}
		_, err := os.Stat(test.fixture.Dir)
		require.ErrorIs(t, err, os.ErrNotExist, "Core temporary directory")
		endpoints := []string{test.boundary.URL}
		if test.Process != nil {
			require.True(t, test.Process.Stopped, "Core stop was not verified")
			require.ErrorIs(t, syscall.Kill(test.Process.Cmd.Process.Pid, 0), syscall.ESRCH, "Core PID still exists")
			endpoints = append(endpoints, test.Process.Endpoint)
		}
		dialer := net.Dialer{Timeout: time.Second}
		for _, address := range endpoints {
			endpoint, err := url.Parse(address)
			require.NoError(t, err)
			conn, err := dialer.DialContext(context.Background(), "tcp", endpoint.Host)
			if err == nil {
				_ = conn.Close()
				t.Fatalf("listener %s still reachable after cleanup", address)
			}
			require.ErrorIs(t, err, syscall.ECONNREFUSED, "listener %s", address)
		}
		test.Cleaned = test.Process != nil
	})
	test.boundary = NewRouteBoundary(t)
	test.fixture = New(t)
	test.fixture.Executable = executable
	test.fixture.ConfigureExecution(test.boundary.URL)
	test.Process = test.fixture.Start()
	test.client = &http.Client{Transport: &http.Transport{}, Timeout: 10 * time.Second}
	t.Cleanup(test.client.CloseIdleConnections)
	test.router = WaitBinding(t, test.Process, "router", "", "ready")
	test.routerNativeID = test.boundary.NativeID(t, test.router.SessionID)
	setup := test.Burst("setup-issue", probeThread, "set up the independent Issue", 1)[0]
	WaitRouteStatus(t, test.Process, setup.receipt.EventID, "sent")
	decision := Decide(t, test.Process, RoleToken(t, test.fixture, test.router),
		NewRoute("pressure-independent", test.fixture.Dir, setup.receipt))
	issueID := decision.Targets[0].IssueID
	test.issue = WaitBinding(t, test.Process, "issue", issueID, "ready")
	WaitDelivered(t, test.Process, setup.receipt.MessageID, "issue", issueID)

	driver := test.boundary.Driver
	driver.Mu.Lock()
	driver.rejectPrompt = func(session string) error {
		if session == test.routerNativeID && test.Pressured.Load() {
			test.Rejected.Add(1)
			return runtime.Exhausted("session_delivery_overloaded")
		}
		return nil
	}
	driver.Mu.Unlock()
	return test
}

type PressureMessage struct {
	sourceID string
	Started  time.Time
	Admitted time.Time
	receipt  model.Receipt
	Sent     time.Time
}

func (test *DispatchPressure) Burst(prefix, thread, payload string, concurrency int) []PressureMessage {
	test.T.Helper()
	messages := make([]PressureMessage, concurrency)
	errs := make([]error, concurrency)
	var group sync.WaitGroup
	for i := range messages {
		group.Go(func() {
			id := prefix + "-" + strconv.Itoa(i)
			messages[i], errs[i] = test.submit(test.T.Context(), id, thread, payload)
		})
	}
	group.Wait()
	for _, err := range errs {
		require.NoError(test.T, err)
	}
	return messages
}

func (test *DispatchPressure) submit(ctx context.Context, id, thread, payload string) (PressureMessage, error) {
	message := PressureMessage{sourceID: id, Started: time.Now()}
	body, err := json.Marshal(model.SubmitTriggerMessageRequest{OperationID: id, Message: model.TriggerMessage{
		RoutingPolicy: "direct", SourceMessageID: id, ThreadID: thread, Content: []events.ContentBlock{events.Text(payload)},
	}})
	if err != nil {
		return message, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, test.Process.Endpoint+pressureIngress, bytes.NewReader(body))
	if err != nil {
		return message, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+test.fixture.Token)
	SetTriggerHeaders(req, TriggerSource)
	resp, err := test.client.Do(req)
	if err != nil {
		return message, fmt.Errorf("submit %s: %w", id, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	message.Admitted = time.Now()
	if err != nil {
		return message, err
	}
	if resp.StatusCode != http.StatusOK {
		return message, fmt.Errorf("submit %s: HTTP %d: %s", id, resp.StatusCode, raw)
	}
	receipt := &message.receipt
	if err := json.Unmarshal(raw, receipt); err != nil {
		return message, err
	}
	if receipt.Status != "accepted" || receipt.Duplicate || receipt.MessageID == "" ||
		receipt.EventID == "" || receipt.ThreadID != thread {
		return message, fmt.Errorf("invalid receipt for %s: %+v", id, *receipt)
	}
	return message, nil
}

type pressureEvent struct {
	ObservedRoutingEvent
	SentAt *time.Time `json:"sentAt"`
}

func (test *DispatchPressure) Backlog(groups ...[]PressureMessage) int {
	test.T.Helper()
	require.Eventually(test.T, func() bool { return test.Rejected.Load() > 0 }, 15*time.Second, 20*time.Millisecond,
		"controlled MASS peer did not reject a Router dispatch")
	count := 0
	for _, messages := range groups {
		for _, message := range messages {
			test.verifyReceipt(message)
			event := ReadRecord[pressureEvent](test.T, test.Process, "internal-events/"+message.receipt.EventID)
			require.Contains(test.T, []string{"pending", "dispatching"}, event.Status, "event %s", event.ID)
			require.Nil(test.T, event.SentAt, "event %s", event.ID)
			require.Equal(test.T, "router", event.Recipient.Kind)
			count++
		}
	}
	return count
}

func (test *DispatchPressure) CheckIndependent(prefix string) {
	test.T.Helper()
	probe := test.Burst(prefix, probeThread, "independent work", 1)[0]
	event := WaitRouteStatus(test.T, test.Process, probe.receipt.EventID, "sent")
	require.Equal(test.T, "issue", event.Recipient.Kind)
	require.Equal(test.T, test.issue.OwnerID, event.Recipient.IssueID)
}

func (test *DispatchPressure) verifyReceipt(message PressureMessage) {
	test.T.Helper()
	path := pressureIngress + "?sourceMessageId=" + url.QueryEscape(message.sourceID)
	code, raw := Request(test.T, http.MethodGet, test.Process.Endpoint, path, test.fixture.Token, nil, TriggerSource)
	require.Equal(test.T, http.StatusOK, code, "%s", raw)
	var receipt model.Receipt
	require.NoError(test.T, json.Unmarshal(raw, &receipt))
	require.Equal(test.T, message.receipt, receipt)
}

func (test *DispatchPressure) VerifySettled(groups [][]PressureMessage) {
	test.T.Helper()
	pending := make(map[string]*PressureMessage)
	for _, messages := range groups {
		for i := range messages {
			message := &messages[i]
			id := message.receipt.EventID
			require.NotContains(test.T, pending, id)
			pending[id] = message
		}
	}
	deadline := time.Now().Add(15 * time.Second)
	for len(pending) > 0 {
		for id, message := range pending {
			event := ReadRecord[pressureEvent](test.T, test.Process, "internal-events/"+id)
			if event.Status == "sent" {
				require.NotNil(test.T, event.SentAt, "event %s", id)
				require.Equal(test.T, "router", event.Recipient.Kind)
				require.False(test.T, event.SentAt.Before(message.Started), "event %s settled before submit", id)
				message.Sent = *event.SentAt
				delete(pending, id)
			}
		}
		require.False(test.T, len(pending) > 0 && time.Now().After(deadline),
			"%d accepted events did not settle", len(pending))
		if len(pending) > 0 {
			time.Sleep(25 * time.Millisecond)
		}
	}

	driver := test.boundary.Driver
	driver.Mu.Lock()
	inputs := append([]runtime.Input(nil), driver.Inputs[test.routerNativeID]...)
	driver.Mu.Unlock()
	seen := make(map[string]int)
	for _, input := range inputs {
		fenced, ok := strings.CutPrefix(input.Content[0].Text.Text, "# Router Session 输入\n\n```json\n")
		require.True(test.T, ok, "missing Router Session Markdown header")
		header, _, ok := strings.Cut(fenced, "\n```\n")
		require.True(test.T, ok, "missing closing JSON fence")
		var batch struct {
			Events []struct {
				ID string `json:"event_id"`
			} `json:"events"`
		}
		require.NoError(test.T, json.Unmarshal([]byte(header), &batch))
		for _, event := range batch.Events {
			seen[event.ID]++
		}
	}
	for _, messages := range groups {
		for _, message := range messages {
			test.verifyReceipt(message)
			require.Equal(test.T, 1, seen[message.receipt.EventID], "accepted deliveries of %s", message.receipt.EventID)
		}
	}
}
