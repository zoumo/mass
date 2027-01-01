package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	rpc2 "github.com/sourcegraph/jsonrpc2"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

type subscribeResult struct {
	SubscriptionID string `json:"subscriptionId"`
}

type sessionEventNotification struct {
	SubscriptionID string              `json:"subscriptionId"`
	Event          events.SessionEvent `json:"event"`
}

type subscriptionClosedNotification struct {
	SubscriptionID string                  `json:"subscriptionId"`
	Error          *runtime.OperationError `json:"error,omitempty"`
}

type subscriptionMode uint8

const (
	subscriptionAll subscriptionMode = iota
	subscriptionChat
	subscriptionBusiness
)

// Subscription is one dedicated WebSocket observation with a bounded local
// queue. Next is the only consumer of that queue.
type Subscription struct {
	client *Client
	conn   *rpc2.Conn
	stream *rpcStream
	cancel context.CancelFunc
	mode   subscriptionMode
	v7     bool

	idReady  chan struct{}
	ready    sync.Once
	id       string
	setupErr error

	queueWait  time.Duration
	queueSpace chan struct{}

	mu               sync.Mutex
	queue            chan events.SessionEvent
	done             chan struct{}
	terminal         error
	finished         bool
	cleanServerClose bool

	closeOnce sync.Once
	closeErr  error
}

// Subscribe opens a new authenticated, initialized WebSocket and waits for the
// subscribe response before returning the observation.
func (c *Client) Subscribe(ctx context.Context, ref resource.SessionRef) (*Subscription, error) {
	return c.subscribe(ctx, ref, subscriptionAll)
}

func (c *Client) SubscribeChat(ctx context.Context, ref resource.SessionRef) (*Subscription, error) {
	return c.subscribe(ctx, ref, subscriptionChat)
}

// SubscribeBusiness excludes standalone native observations from the local
// queue and retains native data attached to business events.
func (c *Client) SubscribeBusiness(ctx context.Context, ref resource.SessionRef) (*Subscription, error) {
	return c.subscribe(ctx, ref, subscriptionBusiness)
}

func (c *Client) subscribe(ctx context.Context, ref resource.SessionRef, mode subscriptionMode) (_ *Subscription, resultErr error) {
	return c.subscribeVersion(ctx, ref, mode, false)
}

func (c *Client) subscribeVersion(ctx context.Context, ref resource.SessionRef, mode subscriptionMode, v7 bool) (_ *Subscription, resultErr error) {
	var params any
	pending := mode == subscriptionChat
	if v7 {
		target, err := encodeSessionRefV7(ref)
		if err != nil {
			return nil, err
		}
		params = struct {
			SessionRef          sessionRefV7 `json:"sessionRef"`
			PendingInteractions bool         `json:"pendingInteractions,omitempty"`
		}{target, pending}
	} else if err := validateSessionRef(ref); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	subscription := &Subscription{
		client:  c,
		mode:    mode,
		v7:      v7,
		idReady: make(chan struct{}),
		queue:   make(chan events.SessionEvent, c.subscriptionQueueCapacity),
		done:    make(chan struct{}),
	}
	if pending && c.chatSubscriptionQueueWait > 0 {
		subscription.queueWait = c.chatSubscriptionQueueWait
		subscription.queueSpace = make(chan struct{}, 1)
	}
	conn, stream, cancel, err := c.dial(ctx, clientHandler{subscription: subscription})
	if err != nil {
		return nil, err
	}
	subscription.conn = conn
	subscription.stream = stream
	subscription.cancel = cancel

	if !c.registerSubscription(subscription) {
		subscription.failSetup(errors.New("WebSocket client is closed"))
		_ = subscription.closeTransport()
		return nil, errors.New("WebSocket client is closed")
	}
	defer func() {
		if resultErr != nil {
			subscription.finish(resultErr)
			_ = subscription.closeTransport()
		}
	}()

	go func() {
		<-conn.DisconnectNotify()
		subscription.connectionLost()
	}()

	if err := c.initializeConnection(ctx, conn, stream, nil, nil, false); err != nil {
		subscription.failSetup(err)
		return nil, err
	}

	var raw json.RawMessage
	legacyParams := struct {
		Session             resource.SessionRef `json:"session"`
		PendingInteractions bool                `json:"pendingInteractions,omitempty"`
	}{Session: ref, PendingInteractions: pending}
	if !v7 {
		params = legacyParams
	}
	err = conn.Call(ctx, "session/subscribe", params, &raw, stream.callOptions(ctx)...)
	if rpcErr, ok := errors.AsType[*rpc2.Error](err); !v7 && pending && ok && rpcErr.Code == rpc2.CodeInvalidParams && ctx.Err() == nil {
		// Older v1 servers reject the extra field before reserving a subscription.
		legacyParams.PendingInteractions = false
		err = conn.Call(ctx, "session/subscribe", legacyParams, &raw, stream.callOptions(ctx)...)
	}
	if err != nil {
		err = c.callError(ctx, stream, err)
		subscription.failSetup(err)
		return nil, err
	}
	var subscribed subscribeResult
	if err := rpcwire.DecodeStrict(raw, &subscribed); err != nil || subscribed.SubscriptionID == "" {
		subscription.failSetup(errors.New("invalid session/subscribe result"))
		return nil, errors.New("invalid session/subscribe result")
	}
	subscription.id = subscribed.SubscriptionID
	subscription.ready.Do(func() { close(subscription.idReady) })
	return subscription, nil
}

func (c *Client) registerSubscription(s *Subscription) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	c.observations[s] = struct{}{}
	return true
}

func (c *Client) unregisterSubscription(s *Subscription) {
	c.mu.Lock()
	delete(c.observations, s)
	c.mu.Unlock()
}

func (s *Subscription) failSetup(err error) {
	s.setupErr = err
	s.ready.Do(func() { close(s.idReady) })
}

// Next returns the next ordered event. A clean subscription/closed is io.EOF.
// EOF without that notification is reported as an abnormal termination.
func (s *Subscription) Next(ctx context.Context) (events.SessionEvent, error) {
	for {
		select {
		case event := <-s.queue:
			return s.dequeued(event)
		default:
		}
		select {
		case event := <-s.queue:
			return s.dequeued(event)
		case <-ctx.Done():
			return events.SessionEvent{}, ctx.Err()
		case <-s.done:
			select {
			case event := <-s.queue:
				return s.dequeued(event)
			default:
				return events.SessionEvent{}, s.Err()
			}
		}
	}
}

func (s *Subscription) dequeued(event events.SessionEvent) (events.SessionEvent, error) {
	if s.queueSpace != nil {
		select {
		case s.queueSpace <- struct{}{}:
		default:
		}
	}
	return event, nil
}

// Err returns the fixed terminal cause, or nil while the observation is active.
func (s *Subscription) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.terminal
}

// Unsubscribe asks the server to finish forwarding accepted events. A nil
// result confirms a clean subscription/closed notification. The existing
// Next consumer must still read through io.EOF to process the queued events.
// On failure the caller should Close the observation.
func (s *Subscription) Unsubscribe(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.Err(); err != nil {
		return err
	}
	params := subscribeResult{SubscriptionID: s.id}
	err := s.conn.Call(ctx, "session/unsubscribe", params, nil, s.stream.callOptions(ctx)...)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// The ordered closed notification precedes the reply. Its handler can
	// release the connection before Call receives the reply.
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cleanServerClose {
		return nil
	}
	if s.terminal != nil {
		return s.terminal
	}
	if err != nil {
		return s.client.callError(ctx, s.stream, err)
	}
	return errors.New("session/unsubscribe returned without subscription/closed")
}

// Close releases only this observation's connection. It does not send any
// Session close or cancel command.
func (s *Subscription) Close() error {
	s.finish(io.EOF)
	return s.closeTransport()
}

func (s *Subscription) closeTransport() error {
	s.closeOnce.Do(func() {
		if s.cancel != nil {
			s.cancel()
		}
		if s.conn != nil {
			if err := s.conn.Close(); !errors.Is(err, rpc2.ErrClosed) {
				s.closeErr = err
			}
		}
		if s.client != nil {
			s.client.unregisterSubscription(s)
		}
	})
	return s.closeErr
}

func (s *Subscription) handle(req *rpc2.Request) {
	if !req.Notif {
		return
	}
	<-s.idReady
	if s.setupErr != nil {
		return
	}
	switch req.Method {
	case "session/event":
		var notification sessionEventNotification
		if req.Params == nil {
			s.protocolFailure("invalid session/event notification")
			return
		}
		if err := s.decodeEvent(*req.Params, &notification); err != nil {
			if errors.Is(err, events.ErrLegacyEventSchema) {
				s.finish(err)
				return
			}
			s.protocolFailure("invalid session/event notification")
			return
		}
		if notification.SubscriptionID != s.id {
			s.protocolFailure("invalid session/event notification")
			return
		}
		if s.mode == subscriptionBusiness && notification.Event.Type() == string(agent.EventSessionNativeEvent) {
			return
		}
		s.enqueue(notification.Event)
	case "subscription/closed":
		var notification subscriptionClosedNotification
		if req.Params == nil || rpcwire.DecodeStrict(*req.Params, &notification) != nil ||
			notification.SubscriptionID != s.id {
			s.protocolFailure("invalid subscription/closed notification")
			return
		}
		if notification.Error != nil {
			s.finishFromServer(notification.Error)
		} else {
			s.finishFromServer(io.EOF)
		}
	default:
		s.protocolFailure("unexpected server notification")
	}
}

func (s *Subscription) decodeEvent(raw json.RawMessage, notification *sessionEventNotification) error {
	if !s.v7 {
		return rpcwire.DecodeStrict(raw, notification)
	}
	var wire struct {
		SubscriptionID string          `json:"subscriptionId"`
		Event          json.RawMessage `json:"event"`
	}
	if err := rpcwire.DecodeStrict(raw, &wire); err != nil {
		return err
	}
	event, err := decodeSessionEventV7(wire.Event)
	*notification = sessionEventNotification{SubscriptionID: wire.SubscriptionID, Event: event}
	return err
}

func (s *Subscription) enqueue(event events.SessionEvent) {
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	s.mu.Lock()
	for !s.finished {
		select {
		case s.queue <- event:
			s.mu.Unlock()
			return
		default:
		}
		if s.queueSpace == nil {
			break
		}
		s.mu.Unlock()
		if timer == nil {
			timer = time.NewTimer(s.queueWait)
		}
		select {
		case <-s.done:
			return
		case <-s.queueSpace:
			s.mu.Lock()
			continue
		case <-timer.C:
			s.mu.Lock()
		}
		break
	}
	if !s.finished {
		s.setFinishedLocked(&runtime.OperationError{
			Code:    "resource_exhausted",
			Reason:  "slow_subscriber",
			Message: "Client subscription queue capacity exceeded",
		})
	}
	s.mu.Unlock()
	go func() { _ = s.closeTransport() }()
}

func (s *Subscription) finish(err error) {
	s.mu.Lock()
	s.setFinishedLocked(err)
	s.mu.Unlock()
}

func (s *Subscription) finishFromServer(err error) {
	s.mu.Lock()
	if !s.finished {
		s.cleanServerClose = errors.Is(err, io.EOF)
		s.setFinishedLocked(err)
	}
	s.mu.Unlock()
	go func() { _ = s.closeTransport() }()
}

func (s *Subscription) setFinishedLocked(err error) {
	if s.finished {
		return
	}
	s.finished = true
	s.terminal = err
	close(s.done)
}

func (s *Subscription) connectionLost() {
	if s.Err() != nil {
		return
	}
	if profileErr := s.stream.ProtocolError(); profileErr != nil {
		s.finish(profileErr)
		return
	}
	s.finish(fmt.Errorf("WebSocket observation ended without subscription/closed: %w", io.ErrUnexpectedEOF))
}

func (s *Subscription) protocolFailure(message string) {
	s.finish(errors.New(message))
	go func() { _ = s.closeTransport() }()
}
