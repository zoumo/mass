package core_test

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
	"github.com/zoumo/mass/superagent/pkg/core"
)

const (
	pressureIngress = "/apis/core/v1/trigger-messages"
	pressureThread  = "fixture/pressure"
	probeThread     = "fixture/independent"
)

func TestTriggerDispatchPressure(t *testing.T) {
	test := newDispatchPressure(t, "")
	test.pressured.Store(true)
	loaded := test.burst("pressure", pressureThread, strings.Repeat("x", 1024), 4)
	test.backlog(loaded)
	test.checkIndependent("during-pressure")
	test.pressured.Store(false)
	recovered := test.burst("after-pressure", pressureThread, "new work", 1)
	test.verifySettled([][]pressureMessage{loaded, recovered})
}

type dispatchPressure struct {
	t         *testing.T
	client    *http.Client
	fixture   *fixture
	process   *process
	boundary  *routeBoundary
	router    core.SessionBinding
	topic     core.SessionBinding
	pressured atomic.Bool
	rejected  atomic.Int64
	cleaned   bool
}

func newDispatchPressure(t *testing.T, executable string) *dispatchPressure {
	t.Helper()
	test := &dispatchPressure{t: t}
	t.Cleanup(func() {
		if test.fixture == nil || test.boundary == nil {
			return
		}
		_, err := os.Stat(test.fixture.dir)
		require.ErrorIs(t, err, os.ErrNotExist, "Core temporary directory")
		endpoints := []string{test.boundary.url}
		if test.process != nil {
			require.True(t, test.process.stopped, "Core stop was not verified")
			require.ErrorIs(t, syscall.Kill(test.process.cmd.Process.Pid, 0), syscall.ESRCH, "Core PID still exists")
			endpoints = append(endpoints, test.process.endpoint)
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
		test.cleaned = test.process != nil
	})
	test.boundary = newRouteBoundary(t)
	test.fixture = fixtureAt(t)
	test.fixture.executable = executable
	test.fixture.execution(test.boundary)
	test.process = test.fixture.start()
	test.client = &http.Client{Transport: &http.Transport{}, Timeout: 10 * time.Second}
	t.Cleanup(test.client.CloseIdleConnections)
	test.router = waitBinding(t, test.process, "router", "", "ready")
	setup := test.burst("setup-topic", probeThread, "set up the independent Topic", 1)[0]
	waitRouteStatus(t, test.process, setup.receipt.EventID, "sent")
	decision := decide(t, test.process, roleToken(t, test.fixture, test.router),
		newRoute("pressure-independent", []string{setup.receipt.MessageID}, test.fixture.dir))
	topicID := decision.Targets[0].TopicID
	test.topic = waitBinding(t, test.process, "topic", topicID, "ready")
	waitDelivered(t, test.process, setup.receipt.MessageID, "topic", topicID)

	driver := test.boundary.driver
	driver.mu.Lock()
	driver.rejectPrompt = func(session string) error {
		if session == test.router.SessionID && test.pressured.Load() {
			test.rejected.Add(1)
			return runtime.Exhausted("session_delivery_overloaded")
		}
		return nil
	}
	driver.mu.Unlock()
	return test
}

type pressureMessage struct {
	sourceID string
	started  time.Time
	admitted time.Time
	receipt  core.Receipt
	sent     time.Time
}

func (test *dispatchPressure) burst(prefix, thread, payload string, concurrency int) []pressureMessage {
	test.t.Helper()
	messages := make([]pressureMessage, concurrency)
	errs := make([]error, concurrency)
	var group sync.WaitGroup
	for i := range messages {
		group.Go(func() {
			id := prefix + "-" + strconv.Itoa(i)
			messages[i], errs[i] = test.submit(test.t.Context(), id, thread, payload)
		})
	}
	group.Wait()
	for _, err := range errs {
		require.NoError(test.t, err)
	}
	return messages
}

func (test *dispatchPressure) submit(ctx context.Context, id, thread, payload string) (pressureMessage, error) {
	message := pressureMessage{sourceID: id, started: time.Now()}
	body, err := json.Marshal(core.SubmitTriggerMessageRequest{OperationID: id, Message: core.TriggerMessage{
		SourceMessageID: id, ThreadID: thread, Content: []events.ContentBlock{events.Text(payload)},
	}})
	if err != nil {
		return message, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, test.process.endpoint+pressureIngress, bytes.NewReader(body))
	if err != nil {
		return message, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+test.fixture.token)
	setTriggerHeaders(req, fixtureTriggerSource)
	resp, err := test.client.Do(req)
	if err != nil {
		return message, fmt.Errorf("submit %s: %w", id, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	message.admitted = time.Now()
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
	observedRoutingEvent
	SentAt *time.Time `json:"sentAt"`
}

func (test *dispatchPressure) backlog(groups ...[]pressureMessage) int {
	test.t.Helper()
	require.Eventually(test.t, func() bool { return test.rejected.Load() > 0 }, 15*time.Second, 20*time.Millisecond,
		"controlled MASS peer did not reject a Router dispatch")
	count := 0
	for _, messages := range groups {
		for _, message := range messages {
			test.verifyReceipt(message)
			event := readRecord[pressureEvent](test.t, test.process, "internal-events/"+message.receipt.EventID)
			require.Contains(test.t, []string{"pending", "dispatching"}, event.Status, "event %s", event.ID)
			require.Nil(test.t, event.SentAt, "event %s", event.ID)
			require.Equal(test.t, "router", event.Recipient.Kind)
			count++
		}
	}
	return count
}

func (test *dispatchPressure) checkIndependent(prefix string) {
	test.t.Helper()
	probe := test.burst(prefix, probeThread, "independent work", 1)[0]
	event := waitRouteStatus(test.t, test.process, probe.receipt.EventID, "sent")
	require.Equal(test.t, "topic", event.Recipient.Kind)
	require.Equal(test.t, test.topic.OwnerID, event.Recipient.TopicID)
}

func (test *dispatchPressure) verifyReceipt(message pressureMessage) {
	test.t.Helper()
	path := pressureIngress + "?sourceMessageId=" + url.QueryEscape(message.sourceID)
	code, raw := request(test.t, http.MethodGet, test.process.endpoint, path, test.fixture.token, nil, fixtureTriggerSource)
	require.Equal(test.t, http.StatusOK, code, "%s", raw)
	var receipt core.Receipt
	require.NoError(test.t, json.Unmarshal(raw, &receipt))
	require.Equal(test.t, message.receipt, receipt)
}

func (test *dispatchPressure) verifySettled(groups [][]pressureMessage) {
	test.t.Helper()
	pending := make(map[string]*pressureMessage)
	for _, messages := range groups {
		for i := range messages {
			message := &messages[i]
			id := message.receipt.EventID
			require.NotContains(test.t, pending, id)
			pending[id] = message
		}
	}
	deadline := time.Now().Add(15 * time.Second)
	for len(pending) > 0 {
		for id, message := range pending {
			event := readRecord[pressureEvent](test.t, test.process, "internal-events/"+id)
			if event.Status == "sent" {
				require.NotNil(test.t, event.SentAt, "event %s", id)
				require.Equal(test.t, "router", event.Recipient.Kind)
				require.False(test.t, event.SentAt.Before(message.started), "event %s settled before submit", id)
				message.sent = *event.SentAt
				delete(pending, id)
			}
		}
		require.False(test.t, len(pending) > 0 && time.Now().After(deadline),
			"%d accepted events did not settle", len(pending))
		if len(pending) > 0 {
			time.Sleep(25 * time.Millisecond)
		}
	}

	driver := test.boundary.driver
	driver.mu.Lock()
	inputs := append([]runtime.Input(nil), driver.inputs[test.router.SessionID]...)
	driver.mu.Unlock()
	seen := make(map[string]int)
	for _, input := range inputs {
		var batch struct {
			Events []struct {
				ID string `json:"event_id"`
			} `json:"events"`
		}
		require.NoError(test.t, json.Unmarshal([]byte(input.Content[0].Text.Text), &batch))
		for _, event := range batch.Events {
			seen[event.ID]++
		}
	}
	for _, messages := range groups {
		for _, message := range messages {
			test.verifyReceipt(message)
			require.Equal(test.t, 1, seen[message.receipt.EventID], "accepted deliveries of %s", message.receipt.EventID)
		}
	}
}
