package backend

import (
	"context"
	"encoding/json"
	"testing"
)

func TestPendingEventsRideLaterUsageWithoutCapability(t *testing.T) {
	c, h := custodyContext()
	warnings := 0
	c.reporter.onWarn = func(string) { warnings++ }
	if err := c.track("a", nil); err != nil {
		t.Fatal(err)
	}
	if len(h.headers) != 0 {
		t.Fatal("pending event stamped")
	}
	if _, err := c.Report(context.Background(), Usage{Meter: "jobs", Values: map[string]int64{"count": 3}}); err != nil {
		t.Fatal(err)
	}
	if err := c.track("b", nil); err != nil {
		t.Fatal(err)
	}
	var p headerPayload
	if err := json.Unmarshal([]byte(h.headers["x-fs-metering"]), &p); err != nil {
		t.Fatal(err)
	}
	if len(p.Events) != 2 || len(p.Measurements) != 1 {
		t.Fatalf("%+v", p)
	}
	c.Finish()
	if warnings != 0 {
		t.Fatal(warnings)
	}
}

func TestPendingEventsKeepLimitsAndLoggerCannotBreakResponse(t *testing.T) {
	c, _ := custodyContext()
	c.reporter.onWarn = func(string) { panic("logger failed") }
	for range productEventInBandCount {
		if err := c.track("a", nil); err != nil {
			t.Fatal(err)
		}
	}
	requireEventCode(t, c.track("a", nil), productEventErrorCodeTooManyEvents)
	c.Finish()
	c.Finish()
}

func custodyContext() (*Context, *eventHeaders) {
	h := &eventHeaders{open: true}
	c := &Context{reporter: &reporter{secretKey: "test-secret", method: "POST", path: "/", response: h}}
	c.client = &Client{}
	return c, h
}

func TestPendingEventsWarnOnceAtResponseStarted(t *testing.T) {
	c, _ := custodyContext()
	warnings := 0
	c.reporter.onWarn = func(string) { warnings++ }
	if err := c.track("a", nil); err != nil {
		t.Fatal(err)
	}
	c.ResponseStarted()
	c.ResponseStarted()
	c.Finish()
	if warnings != 1 {
		t.Fatal(warnings)
	}
}
