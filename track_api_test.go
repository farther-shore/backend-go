package backend_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	backend "github.com/farther-shore/backend-go"
	"github.com/farther-shore/backend-go/backendtest"
	"github.com/farther-shore/backend-go/internal/wire"
)

// eventCalls are the calls that posted events to the platform. The platform
// lists an event once however often it is sent, so only the calls show that
// none was sent twice.
type eventCalls struct {
	mu     sync.Mutex
	bodies []string
}

func (c *eventCalls) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.bodies)
}

// trackingPlatform is a platform and a client of it that counts the calls
// carrying events and the warnings logged.
func trackingPlatform(t *testing.T) (*backendtest.Platform, *backend.Client, *eventCalls, *atomic.Int64) {
	t.Helper()
	platform := backendtest.NewPlatform(t, backendtest.InMemory())
	calls, warnings := &eventCalls{}, &atomic.Int64{}
	transport := roundTripper(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != wire.BootstrapPath {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			if strings.Contains(string(body), `"events"`) {
				calls.mu.Lock()
				calls.bodies = append(calls.bodies, string(body))
				calls.mu.Unlock()
			}
		}
		return platform.HTTPClient().Transport.RoundTrip(r)
	})
	fs := platform.Client(backend.WithHTTPClient(&http.Client{Transport: transport}),
		backend.WithLogger(slog.New(countingHandler{warnings})))
	return platform, fs, calls, warnings
}

// names are the names of the events the platform recorded, sorted: the calls
// of one request are sent side by side, in no order.
func names(events []backendtest.TrackedEvent) []string {
	var names []string
	for _, event := range events {
		names = append(names, event.Name)
	}
	slices.Sort(names)
	return names
}

// An event goes on a call of its own, at once, whatever becomes of the
// response: nothing is kept for the response to carry, so nothing a response
// can do loses an event or sends it twice.
func TestATrackedEventGoesOnItsOwnCallWhateverBecomesOfTheResponse(t *testing.T) {
	live, hangUp := context.WithCancel(context.Background())
	defer hangUp()
	for name, c := range map[string]struct {
		handler func(fs *backend.Client) http.Handler
		ctx     context.Context
		usage   bool
	}{
		"the request also reports usage": {usage: true, handler: func(fs *backend.Client) http.Handler {
			return fs.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fsc := backend.FromContext(r.Context())
				fsc.Track("import.started", nil)
				if _, err := fsc.Report(r.Context(), jobUsage); err != nil {
					t.Error(err)
				}
				fsc.Track("import.finished", nil)
				w.WriteHeader(http.StatusOK)
			}))
		}},
		"the response reports no usage": {handler: func(fs *backend.Client) http.Handler {
			return fs.Handler(func(fsc *backend.Context, w http.ResponseWriter, _ *http.Request) error {
				fsc.Track("import.started", nil)
				fsc.Track("import.finished", nil)
				w.WriteHeader(http.StatusNoContent)
				return nil
			})
		}},
		"the response has already started": {usage: true, handler: func(fs *backend.Client) http.Handler {
			return fs.Handler(func(fsc *backend.Context, w http.ResponseWriter, r *http.Request) error {
				if _, err := fsc.Report(r.Context(), jobUsage); err != nil {
					t.Error(err)
				}
				w.WriteHeader(http.StatusOK)
				fsc.Track("import.started", nil)
				_, _ = w.Write([]byte("streamed"))
				fsc.Track("import.finished", nil)
				return nil
			})
		}},
		"the handler panics": {handler: func(fs *backend.Client) http.Handler {
			return fs.Middleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				fsc := backend.FromContext(r.Context())
				fsc.Track("import.started", nil)
				if _, err := fsc.Report(r.Context(), jobUsage); err != nil {
					t.Error(err)
				}
				fsc.Track("import.finished", nil)
				panic("bug in the handler")
			}))
		}},
		"the handler's error is answered as a 500": {handler: func(fs *backend.Client) http.Handler {
			return fs.Handler(func(fsc *backend.Context, _ http.ResponseWriter, r *http.Request) error {
				fsc.Track("import.started", nil)
				if _, err := fsc.Report(r.Context(), jobUsage); err != nil {
					t.Error(err)
				}
				fsc.Track("import.finished", nil)
				return errors.New("the database is down")
			})
		}},
		// The caller hangs up before the handler answers: the request's
		// context is over, and the response goes nowhere.
		"the caller has gone away": {ctx: live, usage: true, handler: func(fs *backend.Client) http.Handler {
			return fs.Handler(func(fsc *backend.Context, w http.ResponseWriter, r *http.Request) error {
				hangUp()
				if r.Context().Err() == nil {
					t.Error("the request's context is still live")
				}
				fsc.Track("import.started", nil)
				if _, err := fsc.Report(r.Context(), jobUsage); err != nil {
					t.Error(err)
				}
				fsc.Track("import.finished", nil)
				w.WriteHeader(http.StatusOK)
				return nil
			})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			platform, fs, calls, warnings := trackingPlatform(t)
			req := newRequest("POST", "/v1/imports", "")
			platform.Sign(req, caller, backendtest.RequestID("req_import"))
			if c.ctx != nil {
				req = req.WithContext(c.ctx)
			}
			recorder := httptest.NewRecorder()
			func() {
				defer func() { _ = recover() }()
				c.handler(fs).ServeHTTP(recorder, req)
			}()
			if err := fs.Flush(context.Background()); err != nil {
				t.Fatal(err)
			}

			sent := platform.Tracked()
			if got := names(sent); !slices.Equal(got, []string{"import.finished", "import.started"}) {
				t.Fatalf("recorded %q, want the two events", got)
			}
			for _, event := range sent {
				if event.SubscriberID != "org_1" || event.RequestID != "req_import" {
					t.Errorf("event does not name its customer and request: %+v", event)
				}
			}
			// One Track is one call, never two.
			if calls.count() != 2 || warnings.Load() != 0 {
				t.Errorf("%d calls carried events and %d warnings were logged, want 2 and 0", calls.count(), warnings.Load())
			}
			// Usage is billed as before, and its header never carries an event.
			header := recorder.Header().Get(wire.HeaderMetering)
			if _, billed := backendtest.HeaderUsage(recorder.Header()); billed != c.usage || strings.Contains(header, "events") {
				t.Errorf("usage on the response = %v, want %v, in the header %q", billed, c.usage, header)
			}
		})
	}
}

// The same holds when usage is reported after the response has started: the
// usage goes on its call, and each event on its own.
func TestATrackedEventIsNotPartOfLateUsage(t *testing.T) {
	platform, fs, calls, warnings := trackingPlatform(t)
	req := newRequest("POST", "/v1/imports", "")
	platform.Sign(req, caller)
	fs.Handler(func(fsc *backend.Context, w http.ResponseWriter, r *http.Request) error {
		fsc.Track("import.started", nil)
		w.WriteHeader(http.StatusOK)
		if _, err := fsc.Report(r.Context(), jobUsage); err != nil {
			t.Error(err)
		}
		fsc.Track("import.finished", nil)
		return nil
	}).ServeHTTP(httptest.NewRecorder(), req)
	if err := fs.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := names(platform.Tracked()); !slices.Equal(got, []string{"import.finished", "import.started"}) ||
		calls.count() != 2 || len(platform.Reports()) != 1 || warnings.Load() != 0 {
		t.Errorf("recorded %q on %d calls, with %d usage reports and %d warnings", got, calls.count(), len(platform.Reports()), warnings.Load())
	}
}

// Tracking is analytics: the handler never waits for the platform. Track
// returns once the send has started, and Flush and Shutdown, called outside
// the handler, are what wait for it.
func TestTrackNeverDelaysTheResponse(t *testing.T) {
	platform := backendtest.NewPlatform(t, backendtest.InMemory())
	release := make(chan struct{})
	stalled := roundTripper(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != wire.BootstrapPath {
			<-release
		}
		return platform.HTTPClient().Transport.RoundTrip(r)
	})
	fs := platform.Client(backend.WithHTTPClient(&http.Client{Transport: stalled}))
	req := newRequest("POST", "/v1/reports", "")
	platform.Sign(req, caller)
	// The platform does not answer until released, so a handler that waited
	// for the send would never return.
	fs.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fsc := backend.FromContext(r.Context())
		fsc.Track("report.exported", nil)
		w.WriteHeader(http.StatusOK)
		fsc.Track("report.viewed", nil)
	})).ServeHTTP(httptest.NewRecorder(), req)

	short, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := fs.Flush(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Flush returned %v while the events were still being sent", err)
	}
	if sent := platform.Tracked(); len(sent) != 0 {
		t.Fatalf("recorded before the platform answered: %+v", sent)
	}
	close(release)
	if err := fs.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sent := platform.Tracked(); len(sent) != 2 {
		t.Errorf("Shutdown returned with %d of 2 events recorded", len(sent))
	}
}

// Flush does not wait for the response, so a handler can call it: on a host
// that freezes the process once it has answered, that is what keeps an event.
// When Flush returns, the platform has what the handler tracked so far.
func TestFlushInsideAHandlerWaitsForTheEventsTrackedSoFar(t *testing.T) {
	platform, fs, calls, warnings := trackingPlatform(t)
	flushed := func(r *http.Request, want ...string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
		defer cancel()
		if err := fs.Flush(ctx); err != nil {
			t.Fatalf("Flush inside the handler: %v", err)
		}
		if got := names(platform.Tracked()); !slices.Equal(got, want) {
			t.Fatalf("recorded when Flush returned = %q, want %q", got, want)
		}
	}
	req := newRequest("POST", "/v1/reports", "")
	platform.Sign(req, caller)
	recorder := httptest.NewRecorder()
	fs.Handler(func(fsc *backend.Context, w http.ResponseWriter, r *http.Request) error {
		fsc.Track("report.exported", nil)
		flushed(r, "report.exported")
		if _, err := fsc.Report(r.Context(), jobUsage); err != nil {
			t.Error(err)
		}
		fsc.Track("report.viewed", nil)
		flushed(r, "report.exported", "report.viewed")
		w.WriteHeader(http.StatusOK)
		return nil
	}).ServeHTTP(recorder, req)
	if err := fs.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The response sent nothing again, and still reported its usage.
	if _, billed := backendtest.HeaderUsage(recorder.Header()); !billed || calls.count() != 2 || len(platform.Tracked()) != 2 || warnings.Load() != 0 {
		t.Errorf("usage on the response = %v, %d calls carried events, %d recorded, %d warnings",
			billed, calls.count(), len(platform.Tracked()), warnings.Load())
	}
}

// A deferred flush runs however the handler ends, so a host that freezes the
// process once it has answered still gets the event of a handler that fails.
func TestADeferredFlushDeliversTheEventOfAHandlerThatFails(t *testing.T) {
	platform, fs, _, _ := trackingPlatform(t)
	req := newRequest("POST", "/v1/reports", "")
	platform.Sign(req, caller)
	fs.Handler(func(fsc *backend.Context, _ http.ResponseWriter, r *http.Request) error {
		defer func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
			defer cancel()
			if err := fs.Flush(ctx); err != nil {
				t.Errorf("the deferred Flush: %v", err)
			}
		}()
		fsc.Track("report.failed", nil)
		return errors.New("the export failed")
	}).ServeHTTP(httptest.NewRecorder(), req)
	// Nothing flushes here: the deferred call already waited.
	if got := names(platform.Tracked()); !slices.Equal(got, []string{"report.failed"}) {
		t.Errorf("recorded when the handler returned = %q, want the event it tracked", got)
	}
}

// Typed constants are how Go avoids magic strings: a property of a type
// defined over a string or a number is stored, on an event and on usage.
func TestAPropertyOfADefinedTypeIsTrackedAndReported(t *testing.T) {
	type exportFormat string
	type pageCount int
	const pdf exportFormat = "pdf"

	platform, fs, _, warnings := trackingPlatform(t)
	req := newRequest("POST", "/v1/reports", "")
	platform.Sign(req, caller)
	recorder := httptest.NewRecorder()
	fs.Handler(func(fsc *backend.Context, w http.ResponseWriter, r *http.Request) error {
		fsc.Track("report.exported", map[string]any{"format": pdf, "pages": pageCount(12)})
		usage := jobUsage
		usage.Properties = map[string]any{"format": pdf}
		if _, err := fsc.Report(r.Context(), usage); err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusOK)
		return nil
	}).ServeHTTP(recorder, req)
	if err := fs.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"format": "pdf", "pages": float64(12)}
	if sent := platform.Tracked(); len(sent) != 1 || !reflect.DeepEqual(sent[0].Properties, want) {
		t.Errorf("recorded %+v, want properties %v", sent, want)
	}
	var reported struct {
		Measurements []struct {
			Properties map[string]any `json:"properties"`
		} `json:"measurements"`
	}
	if err := json.Unmarshal([]byte(recorder.Header().Get(wire.HeaderMetering)), &reported); err != nil ||
		len(reported.Measurements) != 1 || !reflect.DeepEqual(reported.Measurements[0].Properties, map[string]any{"format": "pdf"}) {
		t.Errorf("usage on the response = %+v (%v), want the property format", reported, err)
	}
	if warnings.Load() != 0 {
		t.Errorf("%d warnings; nothing was left out", warnings.Load())
	}
}

// dedupeCases is the `dedupe` part of packages/backend/conformance/events-report.json:
// a dedupe key is the customer's own, and an empty one is no key.
type dedupeCases struct {
	Derived []struct{ SubscriberID, Name, DedupeKey, ID string }
	Fresh   []struct{ Case, DedupeKey string }
}

func loadDedupeCases(t *testing.T) dedupeCases {
	t.Helper()
	raw, err := os.ReadFile("testdata/events-report.json")
	if err != nil {
		t.Fatal(err)
	}
	var shared struct{ Dedupe dedupeCases }
	if err := json.Unmarshal(raw, &shared); err != nil {
		t.Fatal(err)
	}
	if len(shared.Dedupe.Derived) < 4 || len(shared.Dedupe.Fresh) == 0 || shared.Dedupe.Fresh[0].Case == "" {
		t.Fatalf("the shared dedupe cases are missing: %+v", shared.Dedupe)
	}
	return shared.Dedupe
}

// trackedThrice tracks one event for the customer subscriberID in a request,
// in that request again as a retried step does, and with no request. It
// returns what the platform recorded and how many calls carried events.
func trackedThrice(t *testing.T, subscriberID, name, key string) ([]backendtest.TrackedEvent, int) {
	t.Helper()
	platform, fs, calls, warnings := trackingPlatform(t)
	at := time.UnixMilli(1767225600000)
	req := newRequest("POST", "/v1/sync", "")
	platform.Sign(req, backendtest.Member(subscriberID, "mem_1"))
	var reportURL string
	fs.Handler(func(fsc *backend.Context, w http.ResponseWriter, _ *http.Request) error {
		reportURL = fsc.ReportURL
		fsc.Track(name, nil, backend.WithEventTime(at), backend.WithDedupeKey(key))
		fsc.Track(name, nil, backend.WithEventTime(at), backend.WithDedupeKey(key))
		w.WriteHeader(http.StatusOK)
		return nil
	}).ServeHTTP(httptest.NewRecorder(), req)
	fs.Track(context.Background(), backend.AnalyticsEvent{SubscriberID: subscriberID, ReportURL: reportURL, Name: name, At: at, DedupeKey: key})
	if err := fs.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if warnings.Load() != 0 {
		t.Errorf("%d warnings", warnings.Load())
	}
	return platform.Tracked(), calls.count()
}

func TestADedupeKeyIsTheCustomersOwn(t *testing.T) {
	cases := loadDedupeCases(t)
	for _, c := range cases.Derived {
		t.Run(c.SubscriberID+" "+c.Name+" "+c.DedupeKey, func(t *testing.T) {
			// Three calls name the one event, which the platform counts once.
			recorded, calls := trackedThrice(t, c.SubscriberID, c.Name, c.DedupeKey)
			if len(recorded) != 1 || recorded[0].ID != c.ID || calls != 3 {
				t.Errorf("recorded %+v on %d calls, want the id %s once, on 3 calls", recorded, calls, c.ID)
			}
		})
	}
	for _, c := range cases.Fresh {
		t.Run(c.Case, func(t *testing.T) {
			recorded, calls := trackedThrice(t, "sub_customer_1", "sync.finished", c.DedupeKey)
			if len(recorded) != 3 || calls != 3 {
				t.Errorf("recorded %+v on %d calls: each event without a key is an event of its own", recorded, calls)
			}
		})
	}
}

// saved is what a job keeps from one of its customer's requests, to track
// events for them later.
func saved(t *testing.T, platform *backendtest.Platform, fs *backend.Client) (subscriberID, reportURL string) {
	t.Helper()
	req := newRequest("POST", "/v1/exports", "")
	platform.Sign(req, caller)
	fs.Middleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		fsc := backend.FromContext(r.Context())
		subscriberID, reportURL = fsc.SignedContext.SubscriberID, fsc.ReportURL
	})).ServeHTTP(httptest.NewRecorder(), req)
	if subscriberID == "" || reportURL == "" {
		t.Fatal("the request did not verify")
	}
	return subscriberID, reportURL
}

func TestClientTrackIsRecordedOnceHoweverOftenItIsSent(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	var warnings atomic.Int64
	fs := platform.Client(backend.WithLogger(slog.New(countingHandler{&warnings})))
	subscriberID, reportURL := saved(t, platform, fs)
	at := time.UnixMilli(1767225600000)
	event := backend.AnalyticsEvent{
		SubscriberID: subscriberID, ReportURL: reportURL,
		Name: "export.finished", Properties: map[string]any{"format": "csv", "rows": 1200},
		At: at, DedupeKey: "job-1",
	}
	// The first try is answered 503 and sent again; the job then runs again.
	platform.FailNextReports(1)
	fs.Track(context.Background(), event)
	fs.Track(context.Background(), event)
	fs.Track(context.Background(), backend.AnalyticsEvent{SubscriberID: subscriberID, ReportURL: reportURL, Name: "export.started"})

	sent := platform.Tracked()
	if len(sent) != 2 || warnings.Load() != 0 {
		t.Fatalf("recorded %+v with %d warnings, want the two events once each", sent, warnings.Load())
	}
	want := backendtest.TrackedEvent{
		ID: sent[0].ID, Name: "export.finished", At: at, SubscriberID: "org_1",
		Properties: map[string]any{"format": "csv", "rows": float64(1200)},
	}
	if !reflect.DeepEqual(sent[0], want) {
		t.Errorf("event = %+v, want %+v", sent[0], want)
	}
	if sent[1].Name != "export.started" || !sent[1].At.IsZero() || sent[1].RequestID != "" {
		t.Errorf("event = %+v", sent[1])
	}
}

// The fake platform holds events to the platform's own rules, so a test
// cannot pass with a body the platform would refuse.
func TestTheFakePlatformRefusesMalformedEvents(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	_, reportURL := saved(t, platform, platform.Client())
	for name, body := range map[string]string{
		"another version": `{"eventsVersion":2,"subscriberId":"org_1","events":[{"id":"01JGFJJZ000000000000000000","name":"a.b"}]}`,
		"no customer":     `{"eventsVersion":1,"subscriberId":" ","events":[{"id":"01JGFJJZ000000000000000000","name":"a.b"}]}`,
		"no events":       `{"eventsVersion":1,"subscriberId":"org_1","events":[]}`,
		"an unnamed one":  `{"eventsVersion":1,"subscriberId":"org_1","events":[{"id":"01JGFJJZ000000000000000000"}]}`,
		"an unknown key":  `{"eventsVersion":1,"subscriberId":"org_1","customer":"org_1","events":[{"id":"01JGFJJZ000000000000000000","name":"a.b"}]}`,
		"a route":         `{"eventsVersion":1,"subscriberId":"org_1","routeId":"route_1","events":[{"id":"01JGFJJZ000000000000000000","name":"a.b"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, reportURL, strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set(wire.HeaderAuthorization, wire.BearerPrefix+backendtest.SecretKey)
			req.Header.Set(wire.HeaderMeteringSignature, wire.HMAC([]byte(body), backendtest.SecretKey))
			res, err := platform.HTTPClient().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if res.StatusCode != http.StatusUnprocessableEntity || len(platform.Tracked()) != 0 {
				t.Errorf("status %d, recorded %+v; want 422 and nothing", res.StatusCode, platform.Tracked())
			}
		})
	}
}
