package transport

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"sync"

	"github.com/google/uuid"
	rpc2 "github.com/sourcegraph/jsonrpc2"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
)

type subscribedRPC struct {
	SubscriptionID string `json:"subscriptionId"`
}

type subscribeRPCParams struct {
	Session             json.RawMessage `json:"session"`
	PendingInteractions json.RawMessage `json:"pendingInteractions"`
}

func decodeSubscribeParams(raw *json.RawMessage) (resource.SessionRef, bool, error) {
	var params subscribeRPCParams
	if decodeRPCParams(raw, &params) != nil {
		return resource.SessionRef{}, false, errInvalidRPCParams
	}
	ref, err := decodeSessionRef(params.Session)
	if err != nil {
		return resource.SessionRef{}, false, err
	}
	pending, err := decodeOptionalValue[bool](params.PendingInteractions)
	return ref, pending != nil && *pending, err
}

func decodeSubscribeV7Params(raw *json.RawMessage) (resource.SessionRef, bool, error) {
	var params struct {
		sessionRefV7Params
		PendingInteractions json.RawMessage `json:"pendingInteractions"`
	}
	if decodeFixedObject(raw, &params) != nil {
		return resource.SessionRef{}, false, errInvalidRPCParams
	}
	ref, err := decodeSessionV7Ref(params.SessionRef)
	if err != nil {
		return resource.SessionRef{}, false, err
	}
	pending, err := decodeOptionalValue[bool](params.PendingInteractions)
	return ref, pending != nil && *pending, err
}

type sessionEventRPC struct {
	SubscriptionID string              `json:"subscriptionId"`
	Event          events.SessionEvent `json:"event"`
}

type subscriptionClosedRPC struct {
	SubscriptionID string                  `json:"subscriptionId"`
	Error          *runtime.OperationError `json:"error,omitempty"`
}

type unsubscribeRPCParams struct {
	SubscriptionID *string `json:"subscriptionId"`
}

type rpcSubscription struct {
	id    string
	owner *rpcConnection
	conn  *rpc2.Conn
	v7    bool

	ready     chan struct{}
	readyOnce sync.Once
	startErr  error

	mu       sync.Mutex
	sub      *service.Subscription
	chat     *service.ChatSubscription
	aborted  bool
	shutdown error
	counted  bool

	stop chan rpcSubscriptionStop
	done chan struct{}
}

type rpcSubscriptionStop struct {
	ack   chan struct{}
	cause error
}

func subscriptionAlreadyActive() *Error {
	return &Error{
		Code:    "conflict",
		Reason:  "subscription_already_active",
		Message: "Connection already has an active subscription",
	}
}

func decodeSubscriptionID(raw *json.RawMessage) (string, error) {
	var params unsubscribeRPCParams
	if decodeRPCParams(raw, &params) != nil || params.SubscriptionID == nil {
		return "", errInvalidRPCParams
	}
	return *params.SubscriptionID, nil
}

func decodeSubscriptionV7ID(raw *json.RawMessage) (string, error) {
	var params unsubscribeRPCParams
	if decodeFixedObject(raw, &params) != nil || params.SubscriptionID == nil || *params.SubscriptionID == "" {
		return "", errInvalidRPCParams
	}
	return *params.SubscriptionID, nil
}

func (c *rpcConnection) reserveSubscription(conn *rpc2.Conn, v7 bool) (*rpcSubscription, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.disconnected || c.subscription != nil {
		return nil, false
	}
	c.nextSubscription++
	s := &rpcSubscription{
		id:    strconv.FormatUint(c.nextSubscription, 10),
		owner: c,
		conn:  conn,
		v7:    v7,
		ready: make(chan struct{}),
		stop:  make(chan rpcSubscriptionStop),
		done:  make(chan struct{}),
	}
	c.subscription = s
	return s, true
}

func (c *rpcConnection) releaseSubscription(ctx context.Context, s *rpcSubscription) {
	c.mu.Lock()
	if c.subscription == s {
		c.subscription = nil
		if s.counted {
			c.endpoint.telemetry.subscriptions.Add(ctx, -1)
		}
	}
	c.mu.Unlock()
	c.maybeDrained()
}

func (c *rpcConnection) disconnect() {
	c.mu.Lock()
	c.disconnected = true
	s := c.subscription
	c.mu.Unlock()
	c.maybeDrained()
	if s != nil {
		s.abort()
	}
}

func (c *rpcConnection) subscriptionByID(id string) *rpcSubscription {
	c.mu.Lock()
	s := c.subscription
	c.mu.Unlock()
	if s == nil || s.id != id {
		return nil
	}
	<-s.ready
	if s.startErr != nil || s.subscription() == nil {
		return nil
	}
	return s
}

func (c *rpcConnection) dispatchSubscribe(
	ctx context.Context,
	conn *rpc2.Conn,
	req *rpc2.Request,
	ref resource.SessionRef,
	pending bool,
	s *rpcSubscription,
) {
	if c.api == nil {
		c.failSubscription(ctx, s)
		replyInternalError(ctx, conn, req.ID)
		return
	}
	if !s.v7 && pending && ref.SessionID == "" {
		c.failSubscription(ctx, s)
		replyServiceError(ctx, conn, req.ID, runtime.InvalidArgument("chat subscription requires a Session ID"))
		return
	}
	var sub *service.Subscription
	var err error
	if pending {
		s.chat, err = c.api.SubscribeChatEvents(ref)
		if err == nil {
			sub = s.chat.Subscription
		}
	} else {
		sub, err = c.api.SubscribeEvents(ref)
	}
	if err != nil {
		c.failSubscription(ctx, s)
		replyServiceError(ctx, conn, req.ID, err)
		return
	}
	if !s.setSubscription(sub) {
		observeRPCOutcome(ctx, "canceled")
		c.releaseSubscription(ctx, s)
		s.finish()
		return
	}

	response := &rpc2.Response{ID: req.ID}
	if err := response.SetResult(subscribedRPC{SubscriptionID: s.id}); err != nil {
		c.failSubscription(ctx, s)
		replyInternalError(ctx, conn, req.ID)
		return
	}
	// This write completes before the forwarder is started, so no event for
	// this subscription can overtake its successful response.
	if err := sendRPCResponse(ctx, conn, response); err != nil {
		c.failSubscription(ctx, s)
		return
	}
	if c.endpoint != nil && c.endpoint.telemetry != nil {
		c.endpoint.telemetry.subscriptions.Add(ctx, 1)
		s.counted = true
	}
	s.readyOnce.Do(func() { close(s.ready) })
	go s.forward(context.WithoutCancel(ctx))
}

func (c *rpcConnection) failSubscription(ctx context.Context, s *rpcSubscription) {
	s.fail(nil)
	c.releaseSubscription(ctx, s)
	s.finish()
}

func (c *rpcConnection) dispatchUnsubscribe(
	ctx context.Context,
	conn *rpc2.Conn,
	req *rpc2.Request,
	id string,
) {
	s := c.subscriptionByID(id)
	if s == nil {
		c.replyNull(ctx, conn, req.ID)
		return
	}

	ack := make(chan struct{})
	select {
	case s.stop <- rpcSubscriptionStop{ack: ack}:
		<-ack
		<-s.done
	case <-s.done:
	}
	c.replyNull(ctx, conn, req.ID)
}

func (c *rpcConnection) replyNull(ctx context.Context, conn *rpc2.Conn, id rpc2.ID) {
	response := &rpc2.Response{ID: id}
	if err := response.SetResult(nil); err != nil {
		return
	}
	_ = sendRPCResponse(ctx, conn, response)
}

func (s *rpcSubscription) forward(ctx context.Context) {
	sub := s.subscription()
	if sub == nil {
		s.owner.releaseSubscription(ctx, s)
		s.finish()
		return
	}
	defer func() {
		s.owner.releaseSubscription(ctx, s)
		s.finish()
	}()
	defer s.abort()

	if s.chat != nil {
		for _, event := range s.chat.TakeInitial() {
			if err := sub.Err(); err != nil {
				s.sendClosed(ctx, err)
				return
			}
			if !s.forwardEvent(ctx, event.WithoutNative()) {
				return
			}
		}
	}
	for {
		select {
		case request := <-s.stop:
			s.abort()
			for event := range sub.Events() {
				if !s.forwardEvent(ctx, event) {
					close(request.ack)
					return
				}
			}
			cause := request.cause
			if cause == nil {
				cause = sub.Err()
			}
			s.sendClosed(ctx, cause)
			close(request.ack)
			return
		case event, ok := <-sub.Events():
			if !ok {
				cause := sub.Err()
				if shutdown := s.shutdownCause(); shutdown != nil {
					cause = shutdown
				}
				s.sendClosed(ctx, cause)
				return
			}
			if !s.forwardEvent(ctx, event) {
				return
			}
		}
	}
}

func (s *rpcSubscription) forwardEvent(ctx context.Context, event events.SessionEvent) bool {
	if s.chat != nil {
		deliver, err := s.chat.Deliver(event)
		if err != nil {
			s.sendClosed(ctx, err)
			return false
		}
		if !deliver {
			if event.Native == nil {
				return true
			}
			// Keep the live input observable if the interaction is already
			// settled or was sent in the pending snapshot.
			base := event.EventBase
			base.EventID = uuid.NewString()
			base.ItemID = ""
			event, err = events.NewEvent(base, events.NativeEventPayload{Reason: agent.NativeEventConsumed}, event.Source())
			if err != nil {
				s.sendClosed(ctx, err)
				return false
			}
		}
	}
	if err := s.notifyEvent(ctx, event); err != nil {
		if errors.Is(err, rpcwire.ErrLossyJSON) {
			s.sendClosed(ctx, err)
		} else {
			_ = s.conn.Close()
		}
		return false
	}
	return true
}

func (s *rpcSubscription) markShutdown(cause error) {
	s.mu.Lock()
	s.shutdown = cause
	s.mu.Unlock()
}

func (s *rpcSubscription) shutdownCause() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shutdown
}

func (s *rpcSubscription) notifyEvent(ctx context.Context, event events.SessionEvent) error {
	if event.Native != nil && !event.Native.Raw.IsValid() {
		native := *event.Native
		if err := native.Validate(); err != nil {
			return rpcwire.ErrLossyJSON
		}
		var object map[string]any
		if err := rpcwire.DecodeStrict(native.Raw, &object); err != nil {
			return err
		}
		raw, err := json.Marshal(object)
		if err != nil {
			return err
		}
		native.Raw = raw
		event.Native = &native
	}
	if s.v7 {
		params := struct {
			SubscriptionID string  `json:"subscriptionId"`
			Event          eventV7 `json:"event"`
		}{s.id, eventV7{event}}
		if err := rpcwire.ValidateLossless(params); err != nil {
			return err
		}
		return s.conn.Notify(ctx, "session/event", params)
	}
	event.Agent = nil
	params := sessionEventRPC{
		SubscriptionID: s.id,
		Event:          event,
	}
	if err := rpcwire.ValidateLossless(params); err != nil {
		return err
	}
	if err := rpcwire.ValidateLossless(event.Payload()); err != nil {
		return err
	}
	return s.conn.Notify(ctx, "session/event", params)
}

func (s *rpcSubscription) abort() {
	s.mu.Lock()
	s.aborted = true
	sub := s.sub
	s.mu.Unlock()
	if sub != nil {
		_ = sub.Close()
	}
	s.readyOnce.Do(func() { close(s.ready) })
}

func (s *rpcSubscription) fail(err error) {
	s.mu.Lock()
	s.aborted = true
	sub := s.sub
	s.mu.Unlock()
	if sub != nil {
		_ = sub.Close()
	}
	s.startErr = err
	s.readyOnce.Do(func() { close(s.ready) })
}

func (s *rpcSubscription) setSubscription(sub *service.Subscription) bool {
	s.mu.Lock()
	if s.aborted {
		s.mu.Unlock()
		_ = sub.Close()
		return false
	}
	s.sub = sub
	s.mu.Unlock()
	return true
}

func (s *rpcSubscription) subscription() *service.Subscription {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sub
}

func (s *rpcSubscription) finish() {
	close(s.done)
	s.owner.maybeDrained()
}

func (s *rpcSubscription) sendClosed(ctx context.Context, cause error) {
	notification := subscriptionClosedRPC{SubscriptionID: s.id}
	if cause != nil {
		public, ok := publicError(cause)
		if !ok {
			public = &Error{
				Code:    "internal",
				Reason:  "event_delivery_failed",
				Message: "Event delivery failed",
			}
		}
		notification.Error = public
	}
	if rpcwire.ValidateLossless(notification) != nil {
		notification.Error = &Error{
			Code:    "internal",
			Reason:  "event_delivery_failed",
			Message: "Event delivery failed",
		}
	}
	if err := s.conn.Notify(ctx, "subscription/closed", notification); err != nil {
		_ = s.conn.Close()
	}
}
