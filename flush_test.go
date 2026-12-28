package backend

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"
)

// stuckSends gives a client whose events reports each wait to be answered.
// Every send announces itself on started with the channel that answers it.
func stuckSends(t *testing.T, cases eventsReportCases) (client *Client, started chan chan struct{}) {
	t.Helper()
	started = make(chan chan struct{})
	client, err := New(WithSecretKey(cases.Secret), WithHTTPClient(&http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() == cases.ReportURL {
			answer := make(chan struct{})
			started <- answer
			<-answer
		}
		return &http.Response{StatusCode: http.StatusAccepted, Header: http.Header{}, Body: http.NoBody}, nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	return client, started
}

// trackInARequest tracks an event the way a handler does and returns the
// channel that answers its send.
func trackInARequest(client *Client, cases eventsReportCases, started chan chan struct{}) chan struct{} {
	verified, _ := requestTracking(client, &eventHeaders{open: true}, cases.SubscriberID)
	verified.ReportURL = cases.ReportURL
	verified.Track("export.finished", nil)
	return <-started
}

// waiting is a context that says when its holder starts to wait on it.
type waiting struct {
	context.Context
	once  *sync.Once
	asked chan struct{}
}

func waitingOn(ctx context.Context) waiting {
	return waiting{ctx, &sync.Once{}, make(chan struct{})}
}

func (w waiting) Done() <-chan struct{} {
	w.once.Do(func() { close(w.asked) })
	return w.Context.Done()
}

// returned reports whether a call has returned within the time, and with what.
func returned(result <-chan error, within time.Duration) (bool, error) {
	select {
	case err := <-result:
		return true, err
	case <-time.After(within):
		return false, nil
	}
}

func TestFlushWaitsOnlyForTheSendsInFlightWhenItWasCalled(t *testing.T) {
	cases := loadEventsReportCases(t)
	client, started := stuckSends(t, cases)
	first := trackInARequest(client, cases, started)

	ctx := waitingOn(t.Context())
	flushed := make(chan error, 1)
	go func() { flushed <- client.Flush(ctx) }()
	select {
	case <-ctx.asked:
	case err := <-flushed:
		t.Fatalf("Flush returned %v while the send it was called for was in flight", err)
	}
	// Another request tracks while Flush waits, and its send never ends.
	second := trackInARequest(client, cases, started)
	defer close(second)
	if done, err := returned(flushed, 20*time.Millisecond); done {
		t.Fatalf("Flush returned %v while the send it was called for was in flight", err)
	}

	close(first)
	if done, err := returned(flushed, 5*time.Second); !done || err != nil {
		t.Fatalf("Flush returned=%v err=%v; want nil once its own send finished, whatever started later", done, err)
	}
}

func TestShutdownWaitsForASendThatStartsWhileItWaits(t *testing.T) {
	cases := loadEventsReportCases(t)
	client, started := stuckSends(t, cases)
	first := trackInARequest(client, cases, started)

	ctx := waitingOn(t.Context())
	stopped := make(chan error, 1)
	go func() { stopped <- client.Shutdown(ctx) }()
	select {
	case <-ctx.asked:
	case err := <-stopped:
		t.Fatalf("Shutdown returned %v while a send was in flight", err)
	}
	second := trackInARequest(client, cases, started)
	close(first)
	if done, err := returned(stopped, 50*time.Millisecond); done {
		t.Fatalf("Shutdown returned %v while a send was in flight", err)
	}

	close(second)
	if done, err := returned(stopped, 5*time.Second); !done || err != nil {
		t.Fatalf("Shutdown returned=%v err=%v; want nil once nothing is in flight", done, err)
	}
}
