package events

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/zoumo/mass/massd/internal/streamend"
)

type StreamItem struct {
	Event SessionEvent
}

// StreamRoute identifies the original Session and execution that own an item.
type StreamRoute struct {
	Namespace, SessionName, SessionID string
	Source                            Source
}

func (i StreamItem) Route() StreamRoute {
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
