package backend

import (
	"context"
	"maps"
	"slices"
	"sync"
)

// deliveries holds the deliveries of usage and events in flight, each as the
// channel that closes when it ends, so Flush and Shutdown can wait for them.
// A sync.WaitGroup cannot be used: deliveries start at any time, including
// while Shutdown is waiting.
type deliveries struct {
	mu       sync.Mutex
	inFlight map[chan struct{}]struct{}
}

// begin records a delivery and returns the call that ends it.
func (d *deliveries) begin() (end func()) {
	done := make(chan struct{})
	d.mu.Lock()
	if d.inFlight == nil {
		d.inFlight = map[chan struct{}]struct{}{}
	}
	d.inFlight[done] = struct{}{}
	d.mu.Unlock()
	return func() {
		d.mu.Lock()
		delete(d.inFlight, done)
		d.mu.Unlock()
		close(done)
	}
}

// wait waits for the deliveries in flight when it is called, and for none
// that start later. It returns how many there were.
func (d *deliveries) wait(ctx context.Context) (int, error) {
	d.mu.Lock()
	inFlight := slices.Collect(maps.Keys(d.inFlight))
	d.mu.Unlock()
	for _, done := range inFlight {
		select {
		case <-done:
		case <-ctx.Done():
			return len(inFlight), ctx.Err()
		}
	}
	return len(inFlight), nil
}
