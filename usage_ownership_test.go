package backend

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"
)

// joinBatch waits for the mutation under the reporter lock, rather than relying
// on scheduler timing to assume the second report joined.
func joinBatch(t *testing.T, r *reporter) {
	t.Helper()
	guard := time.After(5 * time.Second)
	for {
		r.mu.Lock()
		n := len(r.pending)
		r.mu.Unlock()
		if n == 2 {
			return
		}
		select {
		case <-guard:
			t.Fatal("second report did not join")
		default:
			runtime.Gosched()
		}
	}
}

func TestBatchDeadlineDoesNotOwnDelivery(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	r := &reporter{beforeFlush: func() { close(entered); <-release }}
	deliveries := 0
	r.deliver = func(ctx context.Context, ms []measurement, _ map[string]string) error {
		deliveries++
		if len(ms) != 2 {
			t.Errorf("measurements = %d", len(ms))
		}
		return ctx.Err()
	}
	a, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { _, err := r.report(a, limitBatch(1)); first <- err }()
	<-entered
	go func() { _, err := r.report(context.Background(), limitBatch(1)); second <- err }()
	joinBatch(t, r)
	<-a.Done()
	if err := <-first; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first waiter = %v", err)
	}
	close(release)
	if err := <-second; err != nil {
		t.Fatalf("joined waiter = %v", err)
	}
	if deliveries != 1 {
		t.Fatalf("deliveries = %d", deliveries)
	}
}

func TestBatchCancelledBeforeFlushStillDelivers(t *testing.T) {
	entered, release, delivered := make(chan struct{}), make(chan struct{}), make(chan struct{})
	r := &reporter{beforeFlush: func() { close(entered); <-release }}
	r.deliver = func(ctx context.Context, ms []measurement, _ map[string]string) error {
		if ctx.Err() != nil || len(ms) != 1 {
			t.Errorf("delivery: %v, %d", ctx.Err(), len(ms))
		}
		close(delivered) // a duplicate delivery panics
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := r.report(ctx, limitBatch(1)); done <- err }()
	<-entered
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("waiter = %v", err)
	}
	close(release)
	<-delivered
	<-r.pendingDone
}

func TestBatchWaitersShareDeliveryFailure(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	want := &ReportError{Transport: TransportPostStream, Reason: "rejected"}
	r := &reporter{beforeFlush: func() { close(entered); <-release }}
	r.deliver = func(context.Context, []measurement, map[string]string) error { return want }
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { _, err := r.report(context.Background(), limitBatch(1)); first <- err }()
	<-entered
	go func() { _, err := r.report(context.Background(), limitBatch(1)); second <- err }()
	joinBatch(t, r)
	close(release)
	if a, b := <-first, <-second; !errors.Is(a, want) || !errors.Is(b, want) {
		t.Fatalf("outcomes = %v, %v; want same error", a, b)
	}
}

type batchHealthTransport struct{}

func (batchHealthTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(""))}, nil
}

func TestBatchShutdownWaitsThroughFlush(t *testing.T) {
	c := &Client{apiURL: "http://unused.invalid", http: &http.Client{Transport: batchHealthTransport{}}}
	entered, release := make(chan struct{}), make(chan struct{})
	r := &reporter{spawn: c.spawnDelivery, beforeFlush: func() { close(entered); <-release }}
	delivering, finish := make(chan struct{}), make(chan struct{})
	r.deliver = func(context.Context, []measurement, map[string]string) error {
		close(delivering)
		<-finish
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := r.report(ctx, limitBatch(1)); done <- err }()
	<-entered
	cancel()
	<-done
	// An expired shutdown context must see the registered delivery even before flush.
	expired, stop := context.WithCancel(context.Background())
	stop()
	if err := c.Shutdown(expired); !errors.Is(err, context.Canceled) {
		t.Fatalf("shutdown = %v", err)
	}
	close(release)
	<-delivering
	if err := c.Shutdown(expired); !errors.Is(err, context.Canceled) {
		t.Fatalf("shutdown during transport = %v", err)
	}
	close(finish)
	if err := c.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// No report caller remains to observe the terminal outcome.
func TestAbandonedBatchWarnsOnce(t *testing.T) {
	for _, code := range []string{"usage_rejected", "retries_exhausted", ""} {
		t.Run(code, func(t *testing.T) {
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			entered, release := make(chan struct{}), make(chan struct{})
			flushed := make(chan struct{})
			r := &reporter{onWarn: func(message string) { logger.Warn(message) }, beforeFlush: func() { close(entered); <-release }}
			// Wait for logging explicitly; Shutdown waits only for delivery.
			r.spawn = func(run func() func()) {
				go func() {
					if warn := run(); warn != nil {
						warn()
					}
					close(flushed)
				}()
			}
			status, wantAttempts := 400, 1
			if code == "retries_exhausted" {
				status, wantAttempts = 503, 4
			}
			if code == "" {
				status = 200
			}
			transport := &warningTransport{status: status, code: code}
			c := &Client{http: &http.Client{Transport: transport}, retryDelays: []time.Duration{0, 0, 0}}
			c.bootstrap = &bootstrapClient{now: time.Now}
			c.bootstrap.current.Store(&bootstrapSnapshot{config: &bootstrapResponse{Metering: meteringConfig{Enabled: true, Endpoint: "https://unused.invalid/usage", Credential: "private secret"}}, fetchedAt: time.Now(), refreshAfter: time.Hour})
			r.deliver = func(ctx context.Context, ms []measurement, units map[string]string) error {
				return c.deliverPostStream(ctx, &Context{SignedContext: &SignedContext{SubscriptionID: "sub_test"}}, ms, units)
			}
			ctx, cancel := context.WithCancel(context.Background())
			first, second := make(chan error, 1), make(chan error, 1)
			go func() { _, err := r.report(ctx, limitBatch(1)); first <- err }()
			<-entered
			go func() { _, err := r.report(ctx, limitBatch(1)); second <- err }()
			joinBatch(t, r)
			cancel()
			if !errors.Is(<-first, context.Canceled) || !errors.Is(<-second, context.Canceled) {
				t.Fatal("waiters were not cancelled")
			}
			close(release)
			<-flushed
			if transport.attempts != wantAttempts {
				t.Fatalf("attempts = %d", transport.attempts)
			}
			want := 1
			if code == "" {
				want = 0
			}
			if strings.Count(logs.String(), "level=WARN") != want {
				t.Fatalf("warnings: %s", logs.String())
			}
			if code != "" && !strings.Contains(logs.String(), "post_stream usage delivery failed: "+code) {
				t.Fatalf("missing reason: %s", logs.String())
			}
			if strings.Contains(logs.String(), "private") {
				t.Fatal("sensitive reason logged")
			}
		})
	}
}

type warningTransport struct {
	status   int
	code     string
	attempts int
}

func (tr *warningTransport) RoundTrip(*http.Request) (*http.Response, error) {
	tr.attempts++
	return &http.Response{StatusCode: tr.status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"code":"` + tr.code + `","message":"private body and secret"}}`))}, nil
}

func TestAutomaticFinishWarnings(t *testing.T) {
	for _, code := range []string{"usage_rejected", "retries_exhausted", "invalid_meter_value", "not_recorded", ""} {
		t.Run(code, func(t *testing.T) {
			var logs bytes.Buffer
			logged := make(chan struct{})
			logger := slog.New(slog.NewTextHandler(&warningWriter{buffer: &logs, done: logged}, nil))
			status, attempts := 400, 1
			if code == "retries_exhausted" {
				status, attempts = 503, 4
			}
			if code == "" {
				status = 200
			}
			tr := &warningTransport{status: status, code: code}
			c := &Client{logger: logger, http: &http.Client{Transport: tr}, retryDelays: []time.Duration{0, 0, 0}}
			c.bootstrap = &bootstrapClient{now: time.Now}
			c.bootstrap.current.Store(&bootstrapSnapshot{config: &bootstrapResponse{Metering: meteringConfig{Enabled: true, Endpoint: "https://unused.invalid/usage", Credential: "private secret"}}, fetchedAt: time.Now(), refreshAfter: time.Hour})
			r := &reporter{onWarn: func(message string) { logger.Warn(message) }, spawn: c.spawnDelivery}
			verified := &Context{reporter: r, client: c, SignedContext: &SignedContext{SubscriptionID: "sub_test"}}
			r.deliver = func(ctx context.Context, ms []measurement, units map[string]string) error {
				return c.deliverPostStream(ctx, verified, ms, units)
			}
			if code == "not_recorded" {
				r.phase = phaseStamped
				r.stamped = []measurement{{Meter: "calls", Values: map[string]int64{"count": 1}}}
				attempts = 0
			}
			meter := verified.MeterStream()
			count := 1
			if code == "invalid_meter_value" {
				count, attempts = 51, 0
			}
			for i := 0; i < count; i++ {
				if err := meter.Add(Usage{Meter: fmt.Sprintf("meter_%d", i), Values: map[string]int64{"count": 1}}); err != nil {
					t.Fatal(err)
				}
			}
			c.finish(verified, false)
			if err := c.pending.wait(context.Background()); err != nil {
				t.Fatal(err)
			}
			if code != "" {
				<-logged
			}
			if tr.attempts != attempts {
				t.Fatalf("attempts=%d want=%d", tr.attempts, attempts)
			}
			want := ""
			if code == "invalid_meter_value" || code == "not_recorded" {
				want = "stream usage was not recorded: " + code
			} else if code != "" {
				want = "post_stream usage delivery failed: " + code
			}
			if want == "" {
				if logs.Len() != 0 {
					t.Fatal(logs.String())
				}
				return
			}
			if strings.Count(logs.String(), "level=WARN") != 1 || strings.Count(logs.String(), "msg=") != 1 || !strings.Contains(logs.String(), `msg="`+want+`"`) || strings.Contains(logs.String(), "private") {
				t.Fatal(logs.String())
			}
		})
	}
}

// The delivery outcome is published before the warning is logged, so a stuck
// logger cannot hold joined reports (or Shutdown) waiting.
func TestStuckLoggerCannotHoldJoinedReports(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	logging, unblock := make(chan struct{}), make(chan struct{})
	defer close(unblock)
	c := &Client{http: &http.Client{Transport: &warningTransport{status: 200}}}
	r := &reporter{
		spawn:       c.spawnDelivery,
		onWarn:      func(string) { close(logging); <-unblock },
		beforeFlush: func() { close(entered); <-release },
	}
	failure := errors.New("delivery failed")
	r.deliver = func(context.Context, []measurement, map[string]string) error { return failure }
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { _, err := r.report(context.Background(), limitBatch(1)); first <- err }()
	<-entered
	go func() { _, err := r.report(context.Background(), limitBatch(1)); second <- err }()
	joinBatch(t, r)
	close(release)
	<-logging
	for _, waiter := range []chan error{first, second} {
		select {
		case err := <-waiter:
			if !errors.Is(err, failure) {
				t.Fatalf("waiter error = %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a joined report waited on the logger")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := c.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown waited on logger: %v", err)
	}

}

func TestPanickingWarningCannotBreakJoinedDelivery(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	logged := make(chan struct{})
	c := &Client{http: &http.Client{Transport: &warningTransport{status: 200}}}
	failure := errors.New("delivery failed")
	r := &reporter{spawn: c.spawnDelivery, beforeFlush: func() { close(entered); <-release }, onWarn: func(string) { defer close(logged); panic("builder logger") }}
	r.deliver = func(context.Context, []measurement, map[string]string) error { return failure }
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { _, err := r.report(context.Background(), limitBatch(1)); first <- err }()
	<-entered
	go func() { _, err := r.report(context.Background(), limitBatch(1)); second <- err }()
	joinBatch(t, r)
	close(release)
	for _, waiter := range []chan error{first, second} {
		select {
		case err := <-waiter:
			if !errors.Is(err, failure) {
				t.Fatalf("error=%v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("waiter blocked")
		}
	}
	<-logged
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := c.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}

type warningWriter struct {
	buffer *bytes.Buffer
	done   chan struct{}
}

func (w *warningWriter) Write(value []byte) (int, error) {
	n, err := w.buffer.Write(value)
	close(w.done)
	return n, err
}
