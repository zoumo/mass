package service

import "sync"

// deliveryQueue holds the ordered lane deliveries. Ready only wakes the worker
// when it is waiting for an item and can coalesce multiple sends.
type deliveryQueue struct {
	items chan delivery
	ready chan struct{}

	mu       sync.Mutex
	business int // charged at admission until processing begins, including history lookahead
}

func newDeliveryQueue(capacity int) *deliveryQueue {
	return &deliveryQueue{
		items: make(chan delivery, capacity),
		ready: make(chan struct{}, 1),
	}
}

func (q *deliveryQueue) push(entry delivery) {
	q.items <- entry
	q.wake()
}

func (q *deliveryQueue) wake() {
	select {
	case q.ready <- struct{}{}:
	default:
	}
}

func (q *deliveryQueue) close() {
	close(q.items)
	q.wake()
}

func (q *deliveryQueue) adjustBusiness(delta int) {
	q.mu.Lock()
	q.business += delta
	q.mu.Unlock()
}

func (q *deliveryQueue) depth() (queued, business int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items), q.business
}

func (q *deliveryQueue) take() (delivery, bool) {
	for {
		q.mu.Lock()
		select {
		case entry, ok := <-q.items:
			if ok && entry.business {
				// Admission sees the removed slot and released charge together.
				q.business--
			}
			q.mu.Unlock()
			return entry, ok
		default:
			q.mu.Unlock()
		}
		<-q.ready
	}
}
