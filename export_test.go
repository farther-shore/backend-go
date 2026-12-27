package backend

import (
	"context"
	"time"
)

// SetClock replaces a client's clock, for tests of what happens when time
// passes.
func SetClock(c *Client, now func() time.Time) { c.now, c.bootstrap.now = now, now }

// SetRefreshDeadline replaces how long a due refresh may take while the cached
// configuration is still usable.
func SetRefreshDeadline(c *Client, deadline time.Duration) { c.bootstrap.dueDeadline = deadline }

// ForceRefresh loads the configuration as an unknown route or environment does.
func ForceRefresh(c *Client) error {
	_, err := c.bootstrap.refresh(context.Background())
	return err
}

// WaitForLoad returns when no configuration load is running. A request may stop
// waiting for one a moment before it ends.
func WaitForLoad(c *Client) {
	c.bootstrap.inflight.mu.Lock()
	call := c.bootstrap.inflight.current
	c.bootstrap.inflight.mu.Unlock()
	if call != nil {
		<-call.done
	}
}

// SurfaceHash is the hash the platform gives a business that declares exactly
// these routes.
func SurfaceHash(routes ...Route) string { return surfaceHash(canonicalRoutes(routes)) }
