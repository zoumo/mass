package file

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
)

// The rebuild slots are shared. A Session can wait behind several batches
// while other healthy Sessions are still advancing their committed prefixes.
func waitForHealthyProjections(history map[string][]events.SessionEvent, failingID string, read func(string) (*string, error)) error {
	type progress struct {
		id          string
		prefix      int
		advanced    time.Duration
		lastReadErr error
	}
	var pending []progress
	for _, id := range slices.Sorted(maps.Keys(history)) {
		if id != failingID {
			pending = append(pending, progress{id: id})
		}
	}

	const idle = 5 * time.Second
	limit := time.Duration(len(pending)) * idle
	deadline := idle
	start := time.Now()
	type sample struct {
		eventID *string
		err     error
	}
	// Keep the old polling rate across the whole group. A single buffered
	// result lets the observer time out even if the read itself stalls.
	results := make(chan sample, 1)
poll:
	for len(pending) > 0 {
		next := pending[0]
		go func(id string) {
			time.Sleep(5 * time.Millisecond)
			eventID, err := read(id)
			results <- sample{eventID, err}
		}(next.id)
		var got sample
		select {
		case got = <-results:
		case <-time.After(deadline - time.Since(start)):
			break poll
		}
		elapsed := time.Since(start)
		if elapsed >= deadline {
			break
		}
		pending = pending[1:]
		facts := history[next.id]
		if got.err != nil {
			next.lastReadErr = got.err
		} else if got.eventID != nil {
			// Event IDs are opaque. Only a new high-water mark in fixture order counts.
			position := slices.IndexFunc(facts, func(fact events.SessionEvent) bool {
				return fact.EventID == *got.eventID
			}) + 1
			if position > next.prefix {
				next.prefix = position
				next.advanced = elapsed
				deadline = min(elapsed+idle, limit)
			}
		}
		if next.prefix < len(facts) {
			pending = append(pending, next)
		}
	}
	if len(pending) == 0 {
		return nil
	}

	var report strings.Builder
	fmt.Fprintf(&report, "healthy SQLite projections timed out at %v (idle budget %v, total limit %v)", deadline, idle, limit)
	for _, p := range pending {
		facts := history[p.id]
		last, advanced := "<none>", "never"
		if p.prefix > 0 {
			last = facts[p.prefix-1].EventID
			advanced = "+" + p.advanced.String()
		}
		fmt.Fprintf(&report, "\n%s prefix=%d/%d last=%s target=%s last advance=%s last read error=%v",
			p.id, p.prefix, len(facts), last, facts[len(facts)-1].EventID, advanced, p.lastReadErr)
	}
	return errors.New(report.String())
}

func TestHealthyRebuildProgress(t *testing.T) {
	// The later event deliberately sorts before the earlier one.
	first, middle, last := "z", "b", "a"
	facts := []events.SessionEvent{{EventID: first}, {EventID: middle}, {EventID: last}}
	history := map[string][]events.SessionEvent{"one": facts, "two": facts, "fault": facts}
	for _, slow := range []string{"one", "two"} {
		t.Run("slow-"+slow, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				err := waitForHealthyProjections(history, "fault", func(id string) (*string, error) {
					elapsed := time.Since(start)
					switch {
					case id == "fault":
						return nil, errors.New("injected")
					case id != slow && elapsed >= 4*time.Second:
						return &last, nil
					case elapsed >= 9*time.Second:
						return &last, nil
					case elapsed >= 8*time.Second:
						return &first, nil
					default:
						return nil, nil
					}
				})
				require.NoError(t, err)
				require.Equal(t, 9*time.Second, time.Since(start))
			})
		})
	}
	t.Run("no progress", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			err := waitForHealthyProjections(history, "fault", func(id string) (*string, error) {
				return &last, errors.New("busy")
			})
			require.Equal(t, 5*time.Second, time.Since(start))
			for _, id := range []string{"one", "two"} {
				require.ErrorContains(t, err, id+" prefix=0/3 last=<none> target=a last advance=never last read error=busy")
			}
			require.NotContains(t, err.Error(), "fault")
		})
	})
	t.Run("blocked read", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			unblock := make(chan struct{})
			defer close(unblock)
			start := time.Now()
			err := waitForHealthyProjections(history, "fault", func(id string) (*string, error) {
				<-unblock
				return &last, nil
			})
			require.Equal(t, 5*time.Second, time.Since(start))
			require.ErrorContains(t, err, "timed out")
		})
	})
	t.Run("last Session stuck", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			err := waitForHealthyProjections(history, "fault", func(id string) (*string, error) {
				elapsed := time.Since(start)
				switch {
				case id == "one":
					return &last, nil
				case elapsed < time.Second:
					return nil, nil
				case elapsed < 2*time.Second:
					return &middle, nil
				case elapsed < 3*time.Second:
					return nil, errors.New("locked")
				case elapsed < 4*time.Second:
					return &first, nil
				case elapsed < 5*time.Second:
					unknown := "not in the fixture"
					return &unknown, nil
				default:
					return &middle, nil
				}
			})
			require.Equal(t, 6*time.Second, time.Since(start))
			require.ErrorContains(t, err, "two prefix=2/3 last=b target=a last advance=+1s last read error=locked")
		})
	})
	t.Run("total limit", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			err := waitForHealthyProjections(history, "fault", func(id string) (*string, error) {
				if time.Since(start) >= 8*time.Second && id == "one" {
					return &last, nil
				}
				if time.Since(start) >= 4*time.Second {
					return &first, nil
				}
				return nil, nil
			})
			require.Equal(t, 10*time.Second, time.Since(start))
			require.ErrorContains(t, err, "total limit 10s")
		})
	})
}
