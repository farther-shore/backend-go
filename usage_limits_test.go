package backend

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"
)

func limitBatch(count int) []Usage {
	out := make([]Usage, count)
	for i := range out {
		out[i] = Usage{Meter: "calls", Values: map[string]int64{"count": 1}}
	}
	return out
}

func requireCountError(t *testing.T, err error) {
	t.Helper()
	var typed *UsageError
	if !errors.As(err, &typed) || typed.Code != ErrorCodeInvalidMeterValue {
		t.Fatalf("want typed invalid meter value, got %v", err)
	}
}

func TestPendingMeasurementOverflowPreservesOriginalBatch(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	deliveries := 0
	r := &reporter{beforeFlush: func() { close(entered); <-release }}
	r.deliver = func(_ context.Context, measurements []measurement, units map[string]string) error {
		deliveries++
		if len(measurements) != 30 || !reflect.DeepEqual(units, map[string]string{"credits": "1"}) {
			t.Errorf("changed original batch: %d, %v", len(measurements), units)
		}
		for _, m := range measurements {
			if m.Meter != "calls" || m.Values["count"] != 1 {
				t.Errorf("changed measurement: %v", m)
			}
		}
		return nil
	}
	first := append(limitBatch(30), Usage{UnitsConsumed: map[string]string{"credits": "1"}})
	go func() { _, err := r.report(context.Background(), first); done <- err }()
	<-entered
	// Release even if a broken join blocks waiting for flush (mutation check).
	joined := make(chan error, 1)
	go func() {
		_, err := r.report(context.Background(), append(limitBatch(30), Usage{UnitsConsumed: map[string]string{"credits": "2"}}))
		joined <- err
	}()
	select {
	case err := <-joined:
		close(release)
		requireCountError(t, err)
	case <-time.After(time.Second):
		close(release)
		requireCountError(t, <-joined)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if deliveries != 1 {
		t.Fatalf("deliveries = %d", deliveries)
	}
}

func TestSingleMeasurementOverflowBothLanes(t *testing.T) {
	for _, open := range []bool{true, false} {
		t.Run(fmt.Sprint(open), func(t *testing.T) {
			d := newPhaseDriver()
			d.h.open = open
			_, err := d.c.Report(context.Background(), limitBatch(51)...)
			requireCountError(t, err)
			if d.deliveries != 0 || len(d.c.reporter.stamped) != 0 {
				t.Fatal("overflow changed state")
			}
			if _, err := d.c.Report(context.Background(), append(limitBatch(50), Usage{UnitsConsumed: map[string]string{"credits": "1"}})...); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestStampedMeasurementOverflowPreservesAggregate(t *testing.T) {
	d := newPhaseDriver()
	if _, err := d.c.Report(context.Background(), limitBatch(30)...); err != nil {
		t.Fatal(err)
	}
	_, err := d.c.Report(context.Background(), limitBatch(30)...)
	requireCountError(t, err)
	if len(d.c.reporter.stamped) != 30 {
		t.Fatal("overflow mutated stamp")
	}
	if _, err := d.c.Report(context.Background(), limitBatch(20)...); err != nil {
		t.Fatal(err)
	}
	if len(d.c.reporter.stamped) != 50 || d.deliveries != 0 {
		t.Fatal("wrong aggregate")
	}
}
