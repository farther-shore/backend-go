package backend

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/farther-shore/backend-go/internal/wire"
)

type phaseSnapshot struct {
	Phase                         string
	Outcome                       string
	Header                        bool
	Usage, Events, Costs          int
	Token                         bool
	Deliveries, DeliveryAnalytics int
	Warnings                      []string
}
type phaseSink struct {
	eventHeaders
	fail bool
}

func (h *phaseSink) Set(headers map[string]string) bool {
	if h.fail {
		h.fail = false
		return false
	}
	return h.eventHeaders.Set(headers)
}

type phaseDriver struct {
	c          *Context
	h          *phaseSink
	warnings   []string
	deliveries int
	delivered  []headerPayload
	release    chan struct{}
	done       chan error
}

func newPhaseDriver() *phaseDriver {
	d := &phaseDriver{h: &phaseSink{eventHeaders: eventHeaders{open: true}}, warnings: []string{}}
	r := &reporter{secretKey: "secret", method: "POST", path: "/", response: d.h}
	r.onWarn = func(s string) {
		if strings.Contains(s, "events") {
			d.warnings = append(d.warnings, "events")
		} else {
			d.warnings = append(d.warnings, "costs")
		}
	}
	client := &Client{http: &http.Client{Transport: d}, bootstrap: &bootstrapClient{now: time.Now}}
	client.bootstrap.current.Store(&bootstrapSnapshot{config: &bootstrapResponse{Metering: meteringConfig{Enabled: true, Endpoint: "https://unused.invalid/usage", Credential: "secret"}}, fetchedAt: time.Now(), refreshAfter: time.Hour})
	r.deliver = func(ctx context.Context, measurements []measurement, units map[string]string) error {
		return client.deliverPostStream(ctx, &Context{SignedContext: &SignedContext{SubscriptionID: "sub_test"}}, measurements, units)
	}
	d.c = &Context{reporter: r}
	return d
}
func (d *phaseDriver) RoundTrip(request *http.Request) (*http.Response, error) {
	var payload headerPayload
	if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
		return nil, err
	}
	d.delivered = append(d.delivered, payload)
	d.deliveries++
	return &http.Response{StatusCode: http.StatusAccepted, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
}
func (d *phaseDriver) step(op string) phaseSnapshot {
	r := d.c.reporter
	var err error
	usage := Usage{Meter: "calls", Values: map[string]int64{"count": 1}}
	switch op {
	case "track":
		err = d.c.track("a", nil)
	case "cost":
		err = d.c.cost("a", smallCost())
	case "headers_close":
		d.h.open = false
	case "finish":
		d.h.open = false
		r.closeResponse()
	case "stamp_failure_next":
		d.h.fail = true
	case "report_in_band":
		_, err = d.c.Report(context.Background(), usage)
	case "report_after_close":
		d.h.open = false
		switch r.phase {
		case phaseOpen:
			entered := make(chan struct{})
			d.release = make(chan struct{})
			d.done = make(chan error, 1)
			r.beforeFlush = func() { close(entered); <-d.release }
			go func() { _, e := d.c.Report(context.Background(), usage); d.done <- e }()
			<-entered
		case phasePostStreamPending:
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			_, _ = d.c.Report(ctx, usage)
		default:
			_, err = d.c.Report(context.Background(), usage)
		}
	case "post_stream_flush":
		if d.done != nil {
			close(d.release)
			err = <-d.done
			d.done = nil
		}
	}
	out := "ok"
	if err != nil {
		out = "report_failed"
		var eventErr *productEventError
		var costErr *productCostError
		if errors.As(err, &eventErr) || errors.As(err, &costErr) {
			out = string(productEventErrorCodeInvalidBatch)
		}
	}
	phase := r.phase.String()
	if phase == "" {
		phase = "open"
	}
	var p headerPayload
	_ = json.Unmarshal([]byte(d.h.headers[wire.HeaderMetering]), &p)
	deliveryAnalytics := 0
	for _, payload := range d.delivered {
		deliveryAnalytics += len(payload.Events) + len(payload.Costs)
	}
	return phaseSnapshot{phase, out, d.h.headers[wire.HeaderMetering] != "", len(p.Measurements), len(p.Events), len(p.Costs), d.h.headers[wire.HeaderMeteringToken] != "", d.deliveries, deliveryAnalytics, append([]string{}, d.warnings...)}
}
func (d *phaseDriver) cleanup() {
	if d.done != nil {
		close(d.release)
		<-d.done
		d.done = nil
	}
}
func TestReporterPhaseVectors(t *testing.T) {
	b, err := os.ReadFile("testdata/reporter-phases.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Cases []struct {
			Name  string
			Steps []struct {
				Op       string
				Expected phaseSnapshot
			}
		}
	}
	if err = json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	for _, c := range v.Cases {
		t.Run(c.Name, func(t *testing.T) {
			d := newPhaseDriver()
			defer d.cleanup()
			for i, s := range c.Steps {
				if got := d.step(s.Op); !reflect.DeepEqual(got, s.Expected) {
					t.Fatalf("step %d %s: got %+v want %+v", i, s.Op, got, s.Expected)
				}
			}
		})
	}
}

// phaseModel independently tracks custody and the last committed aggregate.
type phaseModel struct {
	phaseSnapshot
	closed, fail          bool
	heldEvents, heldCosts int
}

func (m *phaseModel) step(op string) phaseSnapshot {
	m.Outcome = "ok"
	switch op {
	case "headers_close":
		m.closed = true
	case "finish":
		m.closed = true
		if !m.Header {
			if m.heldEvents > 0 {
				m.Warnings = append(m.Warnings, "events")
			}
			if m.heldCosts > 0 {
				m.Warnings = append(m.Warnings, "costs")
			}
			m.heldEvents = 0
			m.heldCosts = 0
		}
	case "stamp_failure_next":
		m.fail = true
	case "track", "cost":
		if m.closed || m.Phase == "post_stream_pending" || m.Phase == "finalized" {
			m.Outcome = string(productEventErrorCodeInvalidBatch)
			break
		}
		if m.Phase == "stamped" && m.fail {
			m.fail = false
			m.Outcome = string(productEventErrorCodeInvalidBatch)
			break
		}
		if op == "track" {
			m.heldEvents++
		} else {
			m.heldCosts++
		}
		if m.Phase == "stamped" {
			m.Events = m.heldEvents
			m.Costs = m.heldCosts
		}
	case "report_in_band", "report_after_close":
		if op == "report_after_close" {
			m.closed = true
		}
		if m.Phase == "finalized" {
			m.Outcome = "report_failed"
			break
		}
		if m.Phase == "post_stream_pending" {
			break
		}
		if !m.closed && !m.fail {
			m.Phase = "stamped"
			m.Header = true
			m.Token = true
			m.Usage++
			m.Events = m.heldEvents
			m.Costs = m.heldCosts
			break
		}
		if !m.closed && m.fail {
			m.fail = false
		}
		if m.Phase == "stamped" {
			m.Outcome = "report_failed"
		} else {
			m.Phase = "post_stream_pending"
		}
	case "post_stream_flush":
		if m.Phase == "post_stream_pending" {
			m.Phase = "finalized"
			m.Deliveries++
		}
	}
	return m.phaseSnapshot
}
func TestReporterSeededModel(t *testing.T) {
	rng := rand.New(rand.NewPCG(42, 17))
	// Late reports explicitly split enqueue/flush so every intermediate state is observable.
	ops := []string{"track", "cost", "headers_close", "finish", "report_after_close", "post_stream_flush", "stamp_failure_next"}
	for sequence := 0; sequence < 80; sequence++ {
		d := newPhaseDriver()
		m := phaseModel{phaseSnapshot: phaseSnapshot{Phase: "open", Warnings: []string{}}}
		for i := 0; i < 25; i++ {
			op := ops[rng.IntN(len(ops))]
			if i == 0 && sequence%2 == 0 {
				op = "report_in_band"
			}
			got, want := d.step(op), m.step(op)
			if !reflect.DeepEqual(got, want) {
				d.cleanup()
				t.Fatalf("sequence %d step %d %s: got %+v want %+v", sequence, i, op, got, want)
			}
		}
		d.cleanup()
	}
}

func TestPhaseSnapshotCountsDeliveredAnalytics(t *testing.T) {
	d := newPhaseDriver()
	d.delivered = append(d.delivered, headerPayload{Events: []productEvent{{}}, Costs: []productCost{{}}})
	if got := d.step("post_stream_flush").DeliveryAnalytics; got != 2 {
		t.Fatalf("delivery analytics = %d, want 2", got)
	}
}
