package componentintegration_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/trace"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
)

func newServiceTestClient(t *testing.T, url, token string) *client.Client {
	t.Helper()
	c, err := client.New(url, token, client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: 8})
	require.NoError(t, err)
	return c
}

func withServiceTestWriteTimeout(opts transport.Options) transport.Options {
	if opts.WriteTimeout <= 0 {
		opts.WriteTimeout = time.Second
	}
	return opts
}

type SessionWorkSuite struct {
	suite.Suite
	svc       *service.Service
	driver    *fixture.WorkDriver
	ref       resource.SessionRef
	telemetry *serviceTelemetryFixture
}

func (s *SessionWorkSuite) SetupTest() {
	s.telemetry = newServiceTelemetryFixture(s.T())
	var options service.Options
	s.telemetry.configure(&options)
	s.svc, s.driver, s.ref = fixture.OpenWorkSession(s.T(), options)
}

func (s *SessionWorkSuite) TestAbandonedWaitKeepsAcceptedInputOwnedByService() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := s.svc.SendPrompt(ctx, resource.SessionRef{Namespace: "one", Name: "demo"}, runtime.Input{Content: []events.ContentBlock{events.Text("hello")}})
		done <- err
	}()
	var owner context.Context
	select {
	case owner = <-s.driver.Entered:
	case <-time.After(time.Second):
		s.FailNow("input was not dispatched")
	}
	cancel()
	select {
	case err := <-done:
		var public *runtime.OperationError
		s.Require().ErrorAs(err, &public)
		s.Equal("outcome_unknown", public.Code)
	case <-time.After(time.Second):
		s.FailNow("caller wait did not end")
	}
	s.Require().NoError(owner.Err(), "request cancellation must not cancel the admitted native input")
	close(s.driver.Release)
	s.Equal(int32(1), s.driver.Calls.Load(), "no implicit resend")
}

func (s *SessionWorkSuite) TestReceiptPreservesUnknownFalseAndTrue() {
	close(s.driver.Release)
	input := (runtime.Input{Content: []events.ContentBlock{events.Text("hello")}}).WithID()
	receipt, err := s.svc.SendPrompt(context.Background(), s.ref, input)
	s.Require().NoError(err)
	raw, err := json.Marshal(receipt)
	s.Require().NoError(err)
	s.JSONEq(`{"submission":"work-1","inputId":"`+input.InputID+`","result":"applied","acceptance":{"sent":true,"nativeAccepted":false}}`, string(raw))
}
func TestSessionWorkSuite(t *testing.T) { suite.Run(t, new(SessionWorkSuite)) }

func (s *SessionWorkSuite) TestAnswerAndCancelOwnAdmittedOperationsAfterCallerLeaves() {
	s.driver.CancelBlock.Store(true)
	defer close(s.driver.Release)
	for _, operation := range []string{"answer", "cancel"} {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		var receipt runtime.CancelReceipt
		go func() {
			var err error
			if operation == "answer" {
				_, err = s.svc.AnswerInteraction(ctx, s.ref, "original-interaction", nil)
			} else {
				receipt, err = s.svc.Cancel(ctx, s.ref)
			}
			done <- err
		}()
		var owner context.Context
		select {
		case owner = <-s.driver.Entered:
		case <-time.After(time.Second):
			s.FailNow("operation was not dispatched")
		}
		cancel()
		select {
		case err := <-done:
			var public *runtime.OperationError
			s.Require().ErrorAs(err, &public)
			s.Equal("outcome_unknown", public.Code)
			if operation == "cancel" {
				s.Equal(runtime.Acceptance{}, receipt.Acceptance)
			}
		case <-time.After(time.Second):
			s.FailNow("caller wait did not end")
		}
		s.Require().NoError(owner.Err())
	}
}

func (s *SessionWorkSuite) TestWebSocketWaitCancellationStillPublishesCommittedEvent() {
	s.testRPCWaitCancellationStillPublishesCommittedEvent(false)
}

func (s *SessionWorkSuite) TestInProcessWaitCancellationStillPublishesCommittedEvent() {
	s.testRPCWaitCancellationStillPublishesCommittedEvent(true)
}

func (s *SessionWorkSuite) testRPCWaitCancellationStillPublishesCommittedEvent(inProcess bool) {
	h, err := transport.New(s.svc, withServiceTestWriteTimeout(transport.Options{
		Token: "test-token", TracerProvider: s.telemetry.traces, MeterProvider: s.telemetry.meters,
	}))
	s.Require().NoError(err)
	s.T().Cleanup(h.Shutdown)
	var connect func() *client.Client
	if inProcess {
		connect = func() *client.Client {
			c, err := client.NewInProcess(h.Connect, client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: 8})
			s.Require().NoError(err)
			return c
		}
	} else {
		server := httptest.NewServer(h)
		s.T().Cleanup(server.Close)
		connect = func() *client.Client {
			return newServiceTestClient(s.T(), "ws"+strings.TrimPrefix(server.URL, "http")+"/jsonrpc", "test-token")
		}
	}
	c := connect()
	s.T().Cleanup(func() { s.Require().NoError(c.Close()) })
	observed, cancelObserve := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelObserve()
	wireRef := resource.SessionRef{Namespace: "one", Name: "demo"}
	watch, err := c.Subscribe(observed, wireRef)
	s.Require().NoError(err)
	defer watch.Close()
	event, err := events.NewEvent(events.EventBase{EventID: "01234567-89ab-4cde-8fab-0123456789ab", Namespace: "one", SessionName: "demo", SessionID: "original", ItemID: "after-disconnect", Time: time.Now()}, events.AgentMessage{MessageID: "after-disconnect", Content: []events.ContentBlock{events.Text("completed after caller left")}}, s.driver.Source)
	s.Require().NoError(err)
	s.driver.OnFinish = func() error { return s.driver.Pipe.Send(context.Background(), event) }
	waiting, cancelWait := context.WithCancel(context.Background())
	defer cancelWait()
	done := make(chan error, 1)
	go func() {
		done <- fixture.DiscardResult(c.SendPromptV7(waiting, wireRef, (runtime.PromptInput{Content: []events.ContentBlock{events.Text("hello")}}).WithID(), nil))
	}()
	var owner context.Context
	select {
	case owner = <-s.driver.Entered:
	case <-observed.Done():
		s.FailNow("request not admitted")
	}
	inflight := func() map[string]int64 {
		sum := s.telemetry.metric(s.T(), "mass.rpc.inflight").(metricdata.Sum[int64])
		points := make(map[string]int64, len(sum.DataPoints))
		for _, point := range sum.DataPoints {
			method, _ := point.Attributes.Value("rpc.method")
			points[method.AsString()] = point.Value
		}
		return points
	}
	s.EqualValues(1, inflight()["session/prompt"])
	reader := connect()
	s.T().Cleanup(func() { s.Require().NoError(reader.Close()) })
	var current rpcwire.SessionV7
	s.Require().NoError(fixture.SaveResult(&current)(reader.GetSessionV7(observed, wireRef)))
	s.Equal("original", current.Status.Agent.SessionID)
	s.Equal(wireRef.Namespace, current.Metadata.Namespace)
	s.Equal(wireRef.Name, current.Metadata.Name)
	s.EqualValues(1, inflight()["session/prompt"])
	cancelWait()
	select {
	case err := <-done:
		var public *runtime.OperationError
		s.Require().ErrorAs(err, &public)
		s.Equal("outcome_unknown", public.Code)
		s.Equal("operation_unconfirmed", public.Reason)
	case <-observed.Done():
		s.FailNow("RPC wait did not end")
	}
	s.Require().NoError(owner.Err())
	s.Empty(s.telemetry.spans("mass.session.prompt"), "canceling the caller must leave the owner span open")
	close(s.driver.Release)
	event, err = watch.Next(observed)
	s.Require().NoError(err)
	s.Equal(fixture.ScopedItemID("original", "after-disconnect"), event.ItemID)
	page := fixture.AwaitHistory(s.T(), event.EventID, func(page *store.HistoryPage) error {
		var err error
		*page, err = s.svc.ListHistoryEvents(s.ref, store.HistoryQuery{})
		return err
	})
	s.Require().Len(page.Events, 1)
	s.Equal("agent.message", page.Events[0].Type())
	s.Equal(int32(1), s.driver.Calls.Load())
	s.Require().Eventually(func() bool {
		return len(s.telemetry.spans("mass.session.prompt")) == 1 && len(s.telemetry.spans("session/prompt")) == 1
	}, time.Second, time.Millisecond)
	settled := s.telemetry.spans("mass.session.prompt")[0]
	s.Equal(trace.SpanContextFromContext(owner), settled.SpanContext())
	s.Equal(s.telemetry.spans("session/prompt")[0].SpanContext(), settled.Parent())
	s.Contains(settled.Attributes(), attribute.String("outcome", "success"))
	s.Zero(inflight()["session/prompt"])
	s.Zero(inflight()["session/get"])
}

func (s *SessionWorkSuite) TestCancelAcknowledgmentDoesNotTerminateObservedWork() {
	s.driver.CancelBlock.Store(true)
	observation, err := s.svc.SubscribeEvents(s.ref)
	s.Require().NoError(err)
	defer observation.Close()
	state := events.Running
	event, err := events.NewEvent(events.EventBase{EventID: "01234567-89ab-4cde-8fab-0123456789ac", Namespace: "one", SessionName: "demo", SessionID: "original", Time: time.Now()}, events.StateUpdate{State: state}, s.driver.Source)
	s.Require().NoError(err)
	s.Require().NoError(s.driver.Pipe.Send(context.Background(), event))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err = nextSubscription(observation, ctx)
	s.Require().NoError(err)
	close(s.driver.Release)
	receipt, err := s.svc.Cancel(ctx, s.ref)
	s.Require().NoError(err)
	s.Equal("controlAcknowledged", receipt.Result)
	s.Require().Eventually(func() bool {
		current, err := s.svc.GetSession(s.ref)
		return err == nil && current.Status.State == events.Running
	}, time.Second, time.Millisecond)
}

func (s *SessionWorkSuite) TestOfflineWorkIsRejectedWithoutDriverDispatch() {
	_, err := s.svc.CloseSession(context.Background(), s.ref)
	s.Require().NoError(err)
	_, err = s.svc.SendPrompt(context.Background(), s.ref, runtime.Input{Content: []events.ContentBlock{events.Text("hello")}})
	s.Require().ErrorIs(err, runtime.ErrFailedPrecondition)
	_, err = s.svc.AnswerInteraction(context.Background(), s.ref, "old-interaction", nil)
	s.Require().ErrorIs(err, runtime.ErrFailedPrecondition)
	_, err = s.svc.Cancel(context.Background(), s.ref)
	s.Require().ErrorIs(err, runtime.ErrFailedPrecondition)
	s.Zero(s.driver.Calls.Load())
}

func (s *SessionWorkSuite) TestCloseWaitsForOriginalAnswerAndCancelDispatch() {
	s.driver.CancelBlock.Store(true)
	for _, operation := range []string{"answer", "cancel"} {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			var err error
			if operation == "answer" {
				_, err = s.svc.AnswerInteraction(ctx, s.ref, "old", nil)
			} else {
				_, err = s.svc.Cancel(ctx, s.ref)
			}
			done <- err
		}()
		select {
		case <-s.driver.Entered:
		case <-time.After(time.Second):
			s.FailNow("work not admitted")
		}
		cancel()
		s.Require().Error(<-done)
	}
	closed := make(chan error, 1)
	go func() { _, err := s.svc.CloseSession(context.Background(), s.ref); closed <- err }()
	select {
	case err := <-closed:
		s.Fail("close completed with old dispatch outstanding", "%v", err)
		close(s.driver.Release)
		return
	case <-time.After(100 * time.Millisecond):
	}
	s.driver.CancelBlock.Store(false)
	close(s.driver.Release)
	s.Require().NoError(<-closed)
}
