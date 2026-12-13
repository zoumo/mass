package componentintegration_test

import (
	"context"
	"sync"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

// Observe the public Driver stream before Broadcast removes execution-only
// Source. UUID correlation leaves both the events and the sole consumer intact.
type codexTurnObservation struct {
	work          sync.Map
	release       chan struct{}
	releaseEvents sync.Once
}

func newCodexTurnObservation() *codexTurnObservation {
	return &codexTurnObservation{release: make(chan struct{})}
}

func (o *codexTurnObservation) releaseFacts() { o.releaseEvents.Do(func() { close(o.release) }) }

type observedCodexFactory struct {
	runtime.CoreFactory
	observation *codexTurnObservation
}

func (f observedCodexFactory) New(name string, config runtime.Config) (runtime.Core, error) {
	driver, err := f.CoreFactory.New(name, config)
	if err != nil {
		return nil, err
	}
	return observedCodexCore{Core: driver, observation: f.observation}, nil
}

type observedCodexCore struct {
	runtime.Core
	observation *codexTurnObservation
}

func (d observedCodexCore) NewSession(address runtime.Address) runtime.Session {
	return &observedCodexSession{d.Core.NewSession(address), d}
}

type observedCodexSession struct {
	runtime.Session
	owner observedCodexCore
}

func (session *observedCodexSession) Events() events.Stream {
	d := session.owner
	stream := session.Session.Events()
	return observedCodexStream{Stream: stream, observation: d.observation}
}

type observedCodexStream struct {
	events.Stream
	observation *codexTurnObservation
}

func (s observedCodexStream) Next(ctx context.Context) (events.StreamItem, error) {
	e, err := s.Stream.Next(ctx)
	if err != nil {
		return e, err
	}
	if _, ok := e.Event.Payload().(events.StateUpdate); ok {
		s.observation.work.Store(e.Event.EventID, e.Event.Source().Work())
	}
	select {
	case <-s.observation.release:
		return e, nil
	case <-ctx.Done():
		return events.StreamItem{}, ctx.Err()
	}
}
