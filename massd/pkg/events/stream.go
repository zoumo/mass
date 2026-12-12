package events

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/internal/streamend"
)

// LoadControl travels only on the Session stream, in order with that load's facts.
type LoadControl struct {
	StreamRoute
	LoadID, Phase  string
	ResumedSession *ResumedSession
}

type ResumedSession struct {
	SessionID      string
	Capabilities   agent.Capabilities
	EffectiveTools agent.EffectiveTools
}

func (c LoadControl) Validate() error {
	if c.Namespace == "" || c.SessionName == "" || c.SessionID == "" || c.LoadID == "" || c.Source.run == "" || c.Source.Work() != "" {
		return errors.New("invalid history load source")
	}
	switch c.Phase {
	case "started", "native_completed":
		if c.ResumedSession == nil || c.ResumedSession.SessionID != c.SessionID {
			return errors.New("missing or mismatched resumed session")
		}
	case "failed", "canceled":
	default:
		return errors.New("invalid history load phase")
	}
	return nil
}

// StreamItem carries either a Session event or an internal load transition.
type StreamItem struct {
	Event   SessionEvent
	Control *LoadControl
}

// StreamRoute identifies the original Session and execution that own an item.
type StreamRoute struct {
	Namespace, SessionName, SessionID string
	Source                            Source
}

func (i StreamItem) Route() StreamRoute {
	if i.Control != nil {
		return i.Control.StreamRoute
	}
	e := i.Event
	return StreamRoute{Namespace: e.Namespace, SessionName: e.SessionName, SessionID: e.SessionID, Source: e.Source()}
}

// Stream delivers ordered Session items to a single consumer.
type Stream interface {
	Next(context.Context) (StreamItem, error)
}

type endState = streamend.State

type EventPipe struct {
	endState
	mu                          sync.Mutex
	queue                       []StreamItem
	admitted, delivered, routed uint64
	changed                     chan struct{}
	ended                       bool
	reading                     atomic.Bool
}

func NewEventPipe(capacity int) *EventPipe {
	if capacity < 1 {
		panic("event pipe capacity must be positive")
	}
	return &EventPipe{queue: make([]StreamItem, capacity), changed: make(chan struct{})}
}

func (p *EventPipe) signal() {
	close(p.changed)
	p.changed = make(chan struct{})
}

func (p *EventPipe) Send(ctx context.Context, e SessionEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cloned, err := e.Clone()
	if err != nil {
		return err
	}
	return p.enqueue(ctx, StreamItem{Event: cloned})
}

func (p *EventPipe) SendLoadControl(ctx context.Context, control LoadControl) error {
	if err := control.Validate(); err != nil {
		return err
	}
	if control.ResumedSession != nil {
		resumed := *control.ResumedSession
		resumed.Capabilities = resumed.Capabilities.Clone()
		control.ResumedSession = &resumed
	}
	return p.enqueue(ctx, StreamItem{Control: &control})
}

func (p *EventPipe) enqueue(ctx context.Context, item StreamItem) error {
	for {
		p.mu.Lock()
		if err := ctx.Err(); err != nil {
			p.mu.Unlock()
			return err
		}
		if p.ended {
			p.mu.Unlock()
			return errors.New("event stream ended")
		}
		capacity := uint64(len(p.queue))
		if p.admitted-p.delivered < capacity {
			p.queue[p.admitted%capacity] = item
			p.admitted++
			p.signal()
			p.mu.Unlock()
			return nil
		}
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (p *EventPipe) End(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.ended {
		streamend.End(&p.endState, err)
		p.ended = true
		p.signal()
	}
}

func (p *EventPipe) Next(ctx context.Context) (StreamItem, error) {
	if !p.reading.CompareAndSwap(false, true) {
		return StreamItem{}, errors.New("concurrent stream Next")
	}
	defer p.reading.Store(false)
	// A new Next is the sole consumer's acknowledgement that the last returned
	// event was routed. Merely removing it from this queue is not that proof.
	p.mu.Lock()
	p.routed = p.delivered
	p.signal()
	p.mu.Unlock()
	for {
		p.mu.Lock()
		if p.delivered < p.admitted {
			index := p.delivered % uint64(len(p.queue))
			item := p.queue[index]
			p.queue[index] = StreamItem{}
			p.delivered++
			p.signal()
			p.mu.Unlock()
			return item, nil
		}
		if p.ended {
			err := streamend.Cause(&p.endState)
			p.mu.Unlock()
			return StreamItem{}, err
		}
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return StreamItem{}, ctx.Err()
		}
	}
}

// Flush is a routing watermark, not persistence or native-release evidence. It
// waits for all entries admitted before this call.
func (p *EventPipe) Flush(ctx context.Context) error {
	p.mu.Lock()
	target := p.admitted
	for {
		if p.routed >= target {
			p.mu.Unlock()
			return nil
		}
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
		p.mu.Lock()
	}
}
