package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/farther-shore/backend-go/internal/wire"
)

// eventPropertyCases is a copy of packages/backend/conformance/event-properties.json:
// what every backend SDK keeps of an event's properties.
func loadEventPropertyCases(t *testing.T) []struct {
	Name       string          `json:"name"`
	Properties json.RawMessage `json:"properties"`
	Stored     map[string]any  `json:"stored"`
	Dropped    []string        `json:"dropped"`
} {
	t.Helper()
	raw, err := os.ReadFile("testdata/event-properties.json")
	if err != nil {
		t.Fatal(err)
	}
	var shared struct {
		Cases []struct {
			Name       string          `json:"name"`
			Properties json.RawMessage `json:"properties"`
			Stored     map[string]any  `json:"stored"`
			Dropped    []string        `json:"dropped"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &shared); err != nil {
		t.Fatal(err)
	}
	if len(shared.Cases) < 10 {
		t.Fatalf("only %d shared cases", len(shared.Cases))
	}
	return shared.Cases
}

func TestThePropertiesAnEventKeeps(t *testing.T) {
	for _, c := range loadEventPropertyCases(t) {
		t.Run(c.Name, func(t *testing.T) {
			var given map[string]any
			if len(c.Properties) > 0 && json.Unmarshal(c.Properties, &given) != nil {
				// Properties that are not an object. Track takes a map, so the
				// compiler refuses what the other SDKs drop whole at run time.
				if c.Stored != nil || !slices.Equal(c.Dropped, []string{"properties"}) {
					t.Fatalf("a case Go cannot express expects stored %v, dropped %v", c.Stored, c.Dropped)
				}
				return
			}
			stored, dropped := keepStorable(given, maxEventProperties, storedEventValue)
			if !reflect.DeepEqual(stored, c.Stored) {
				t.Errorf("stored %v, want %v", stored, c.Stored)
			}
			if !slices.Equal(dropped, c.Dropped) {
				t.Errorf("dropped %q, want %q", dropped, c.Dropped)
			}
		})
	}
}

func TestAnEventKeepsEveryFiniteGoNumber(t *testing.T) {
	stored, dropped := keepStorable(map[string]any{
		"nan": math.NaN(), "up": math.Inf(1), "down": math.Inf(-1), "small_nan": float32(math.NaN()),
		"zero": 0, "wide": int64(1) << 40, "unsigned": uint8(7), "half": float32(0.5), "ratio": 0.25,
		"bytes": []byte("x"), "broken": "\xff", "pointer": new(int), "nothing": nil,
	}, maxEventProperties, storedEventValue)
	want := map[string]any{"zero": 0, "wide": int64(1) << 40, "unsigned": uint8(7), "half": float32(0.5), "ratio": 0.25}
	if !reflect.DeepEqual(stored, want) {
		t.Errorf("stored %v, want %v", stored, want)
	}
	if want := []string{"broken", "bytes", "down", "nan", "nothing", "pointer", "small_nan", "up"}; !slices.Equal(dropped, want) {
		t.Errorf("dropped %q, want %q", dropped, want)
	}
	if maxEventProperties != 8 {
		t.Errorf("an event stores %d properties; the platform's row holds 8", maxEventProperties)
	}
}

// Typed constants are how Go avoids magic strings. A value of a type defined
// over a string, a bool or a number is stored as the plain value under it.
func TestAPropertyOfADefinedTypeIsStoredAsItsPlainValue(t *testing.T) {
	type (
		format  string
		pages   int
		ratio   float64
		small   float32
		shared  bool
		counter uint16
	)
	stored, dropped := keepStorable(map[string]any{
		"format": format("pdf"), "pages": pages(12), "ratio": ratio(0.25), "small": small(0.5),
		"shared": shared(true), "counter": counter(7), "decoded": json.Number("10"),
		// The checks of a value are those of the plain value under it.
		"empty": format(""), "long": format(strings.Repeat("x", maxPropertyBytes+1)), "control": format("a\nb"),
		"infinite": ratio(math.Inf(1)), "not_a_number": json.Number("ten"),
	}, 16, storedEventValue)
	want := map[string]any{
		"format": "pdf", "pages": 12, "ratio": 0.25, "small": float32(0.5),
		"shared": true, "counter": uint16(7), "decoded": float64(10),
	}
	if !reflect.DeepEqual(stored, want) {
		t.Errorf("stored %#v, want %#v", stored, want)
	}
	if want := []string{"control", "empty", "infinite", "long", "not_a_number"}; !slices.Equal(dropped, want) {
		t.Errorf("dropped %q, want %q", dropped, want)
	}

	// A measurement stores text and bools only, also of a defined type.
	stored, dropped = keepStorable(map[string]any{
		"format": format("pdf"), "shared": shared(true), "pages": pages(12), "decoded": json.Number("10"),
	}, maxProperties, storedText)
	if want := map[string]any{"format": "pdf", "shared": true}; !reflect.DeepEqual(stored, want) {
		t.Errorf("a measurement stored %#v, want %#v", stored, want)
	}
	if want := []string{"decoded", "pages"}; !slices.Equal(dropped, want) {
		t.Errorf("a measurement dropped %q, want %q", dropped, want)
	}
}

// Name order is by UTF-16 code unit in every SDK: U+FF5E sorts after U+1F600,
// whose first code unit is the surrogate U+D83D. Byte order says the opposite.
func TestPropertyNamesAreOrderedByUTF16CodeUnit(t *testing.T) {
	names := []string{"\uff5e", "\U0001f600", "b", "a", "é"}
	slices.SortFunc(names, compareUTF16)
	if want := []string{"a", "b", "é", "\U0001f600", "\uff5e"}; !slices.Equal(names, want) {
		t.Errorf("order %q, want %q", names, want)
	}
}

// warningLog is a logger that keeps what it is told.
type warningLog struct {
	mu       sync.Mutex
	messages []string
}

func (l *warningLog) Enabled(context.Context, slog.Level) bool { return true }
func (l *warningLog) Handle(_ context.Context, record slog.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.messages = append(l.messages, record.Message)
	return nil
}
func (l *warningLog) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *warningLog) WithGroup(string) slog.Handler      { return l }
func (l *warningLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.messages)
}

// eventsReportCases is a copy of packages/backend/conformance/events-report.json,
// the wire contract of events sent on their own call.
type eventsReportCases struct {
	Secret       string `json:"secret"`
	ReportURL    string `json:"reportUrl"`
	SubscriberID string `json:"subscriberId"`
	Tracked      []struct {
		Name      string          `json:"name"`
		Input     map[string]any  `json:"input"`
		Body      json.RawMessage `json:"body"`
		Signature string          `json:"signature"`
		LeftOut   []string        `json:"leftOut"`
	} `json:"tracked"`
	Dropped []struct {
		Name   string         `json:"name"`
		Change map[string]any `json:"change"`
	} `json:"dropped"`
	Answers []struct {
		Name      string             `json:"name"`
		Responses []backgroundAnswer `json:"responses"`
		Recorded  bool               `json:"recorded"`
		// Reason is what follows "was not recorded: " in the warning.
		Reason string `json:"reason"`
	} `json:"answers"`
	FromRequest struct {
		RequestID string          `json:"requestId"`
		Body      json.RawMessage `json:"body"`
	} `json:"fromRequest"`
}

func loadEventsReportCases(t *testing.T) eventsReportCases {
	t.Helper()
	raw, err := os.ReadFile("testdata/events-report.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases eventsReportCases
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases.Tracked) == 0 || len(cases.Dropped) == 0 || len(cases.Answers) == 0 || len(cases.FromRequest.Body) == 0 {
		t.Fatal("the shared cases are empty")
	}
	return cases
}

// compact is the bytes the contract names: the fixture's JSON, keys in the
// order shown, with no space.
func compact(t *testing.T, shown json.RawMessage) string {
	t.Helper()
	var out bytes.Buffer
	if err := json.Compact(&out, shown); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// event builds the Go input from the shared wire names. A null takes the
// field away.
func (cases eventsReportCases) event(t *testing.T, changes ...map[string]any) AnalyticsEvent {
	t.Helper()
	merged := map[string]any{
		"subscriberId": cases.SubscriberID, "reportUrl": cases.ReportURL, "name": "export.finished", "dedupeKey": "job-1",
	}
	for _, change := range changes {
		for name, value := range change {
			merged[name] = value
		}
	}
	raw, err := json.Marshal(merged)
	if err != nil {
		t.Fatal(err)
	}
	var in struct {
		SubscriberID, ReportURL, Name, DedupeKey string
		Properties                               map[string]any
		At                                       *int64
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		t.Fatal(err)
	}
	event := AnalyticsEvent{
		SubscriberID: in.SubscriberID, ReportURL: in.ReportURL, Name: in.Name,
		Properties: in.Properties, DedupeKey: in.DedupeKey,
	}
	if in.At != nil {
		event.At = time.UnixMilli(*in.At)
	}
	return event
}

// trackingClient answers each call with the next response, and fails on a
// call nobody expects, such as one to the platform's own API.
func trackingClient(t *testing.T, secret string, answers []backgroundAnswer) (*Client, *reportsSent, *warningLog) {
	t.Helper()
	sent, warned := &reportsSent{}, &warningLog{}
	client, err := New(WithSecretKey(secret), WithLogger(slog.New(warned)), WithHTTPClient(&http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		sent.mu.Lock()
		defer sent.mu.Unlock()
		if len(sent.reports) >= len(answers) {
			return nil, errors.New("unexpected call to " + r.URL.String())
		}
		answer := answers[len(sent.reports)]
		sent.reports = append(sent.reports, sentReport{
			r.URL.String(), r.Header.Get(wire.HeaderAuthorization), r.Header.Get(wire.HeaderMeteringSignature), string(body),
		})
		recorder := httptest.NewRecorder()
		recorder.Header().Set(wire.HeaderRetryAfter, "0")
		recorder.WriteHeader(answer.Status)
		_, _ = recorder.Write(answer.Body)
		return recorder.Result(), nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	return client, sent, warned
}

type reportsSent struct {
	mu      sync.Mutex
	reports []sentReport
}

func (s *reportsSent) all() []sentReport {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.reports)
}

var eventsAccepted = []backgroundAnswer{{Status: http.StatusAccepted, Body: []byte(`{"accepted":true}`)}}

func TestClientTrackSendsTheSharedBodies(t *testing.T) {
	cases := loadEventsReportCases(t)
	for _, c := range cases.Tracked {
		t.Run(c.Name, func(t *testing.T) {
			client, sent, warned := trackingClient(t, cases.Secret, eventsAccepted)
			client.Track(t.Context(), cases.event(t, c.Input))
			reports := sent.all()
			if len(reports) != 1 || reports[0].url != cases.ReportURL {
				t.Fatalf("sent %+v, want one call to the gateway", reports)
			}
			if want := compact(t, c.Body); reports[0].body != want {
				t.Errorf("body %s\nwant %s", reports[0].body, want)
			}
			if reports[0].authorization != wire.BearerPrefix+cases.Secret || reports[0].signature != c.Signature {
				t.Errorf("not signed as the contract says: %+v", reports[0])
			}
			// One warning names everything that was left out.
			warnings := warned.all()
			if len(warnings) != min(len(c.LeftOut), 1) {
				t.Fatalf("warnings %q", warnings)
			}
			for _, name := range c.LeftOut {
				if !strings.Contains(warnings[0], name) {
					t.Errorf("warning %q does not name %s", warnings[0], name)
				}
			}
		})
	}
}

var notRecordedPattern = regexp.MustCompile(`^track\(.*\) was not recorded: .`)

func TestClientTrackDropsWhatCannotBeRecordedAndSaysWhy(t *testing.T) {
	cases := loadEventsReportCases(t)
	dropped := func(t *testing.T, event AnalyticsEvent) {
		t.Helper()
		client, sent, warned := trackingClient(t, cases.Secret, nil)
		client.Track(t.Context(), event)
		if reports := sent.all(); len(reports) != 0 {
			t.Errorf("sent %+v", reports)
		}
		if warnings := warned.all(); len(warnings) != 1 || !notRecordedPattern.MatchString(warnings[0]) {
			t.Errorf("warnings %q, want one that says why", warnings)
		}
	}
	for _, c := range cases.Dropped {
		t.Run(c.Name, func(t *testing.T) { dropped(t, cases.event(t, c.Change)) })
	}
	// Encoding replaces invalid bytes, so the event would name another customer.
	t.Run("a customer that is not UTF-8", func(t *testing.T) {
		dropped(t, cases.event(t).with(func(e *AnalyticsEvent) { e.SubscriberID = "sub_\xff" }))
	})
	t.Run("the zero event", func(t *testing.T) { dropped(t, AnalyticsEvent{}) })
}

func (e AnalyticsEvent) with(change func(*AnalyticsEvent)) AnalyticsEvent {
	change(&e)
	return e
}

func TestClientTrackReturnsWhateverThePlatformAnswers(t *testing.T) {
	cases := loadEventsReportCases(t)
	for _, c := range cases.Answers {
		t.Run(c.Name, func(t *testing.T) {
			client, sent, warned := trackingClient(t, cases.Secret, c.Responses)
			client.Track(t.Context(), cases.event(t))
			reports := sent.all()
			if len(reports) != len(c.Responses) {
				t.Errorf("%d calls, want %d", len(reports), len(c.Responses))
			}
			for _, report := range reports {
				if report != reports[0] {
					t.Error("a retry sent something else")
				}
			}
			warnings := warned.all()
			if (len(warnings) == 0) != c.Recorded {
				t.Errorf("recorded %v, warnings %q", c.Recorded, warnings)
			}
			if !c.Recorded && (len(warnings) != 1 || !notRecordedPattern.MatchString(warnings[0])) {
				t.Errorf("warnings %q, want one that says why", warnings)
			}
			if want := `track("` + cases.event(t).Name + `") was not recorded: ` + c.Reason; c.Reason != "" && !slices.Contains(warnings, want) {
				t.Errorf("warnings %q, want %q", warnings, want)
			}
		})
	}
}

func TestClientTrackSendsAgainWhenThePlatformDoesNotAnswer(t *testing.T) {
	cases := loadEventsReportCases(t)
	calls := 0
	warned := &warningLog{}
	client, err := New(WithSecretKey(cases.Secret), WithLogger(slog.New(warned)), WithHTTPClient(&http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("connection reset")
		}
		return &http.Response{StatusCode: http.StatusAccepted, Header: http.Header{}, Body: http.NoBody}, nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	client.retryDelays = []time.Duration{0}
	client.Track(t.Context(), cases.event(t))
	if calls != 2 || len(warned.all()) != 0 {
		t.Errorf("%d calls, warnings %q; want the event sent again and recorded", calls, warned.all())
	}
}

func TestClientTrackStopsTryingWhenTheCallerCancels(t *testing.T) {
	cases := loadEventsReportCases(t)
	ctx, cancel := context.WithCancel(t.Context())
	calls := 0
	warned := &warningLog{}
	client, err := New(WithSecretKey(cases.Secret), WithLogger(slog.New(warned)), WithHTTPClient(&http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		calls++
		cancel()
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{}, Body: http.NoBody}, nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	client.retryDelays = []time.Duration{5 * time.Second}
	client.Track(ctx, cases.event(t))
	if warnings := warned.all(); calls != 1 || len(warnings) != 1 || !strings.Contains(warnings[0], context.Canceled.Error()) {
		t.Errorf("%d calls, warnings %q; want one try and the caller's cancellation", calls, warnings)
	}
}

func TestClientTrackTakesATimeAndGivesEachEventAnID(t *testing.T) {
	cases := loadEventsReportCases(t)
	client, sent, _ := trackingClient(t, cases.Secret, slices.Repeat(eventsAccepted, 3))
	at := time.UnixMilli(1767225600000).In(time.FixedZone("east", 3*60*60))
	for _, event := range []AnalyticsEvent{
		cases.event(t).with(func(e *AnalyticsEvent) { e.At, e.DedupeKey = at, "" }),
		cases.event(t).with(func(e *AnalyticsEvent) { e.DedupeKey = "" }),
		cases.event(t),
	} {
		client.Track(t.Context(), event)
	}
	var ids []string
	for index, report := range sent.all() {
		var body eventsReport
		if err := json.Unmarshal([]byte(report.body), &body); err != nil || len(body.Events) != 1 {
			t.Fatalf("body %s: %v", report.body, err)
		}
		if timed := body.Events[0].At != nil; timed != (index == 0) || (timed && *body.Events[0].At != 1767225600000) {
			t.Errorf("event %d: at %v", index, body.Events[0].At)
		}
		ids = append(ids, body.Events[0].ID)
	}
	if len(ids) != 3 || ids[0] == ids[1] || !eventIDPattern.MatchString(ids[0]) || !eventIDPattern.MatchString(ids[1]) {
		t.Errorf("ids %q, want a new one for each event without a dedupe key", ids)
	}
	if want, _ := deriveProductEventID("export.finished", cases.SubscriberID+"\n"+"job-1"); ids[2] != want {
		t.Errorf("id %s, want the one the customer and the dedupe key give, %s", ids[2], want)
	}
}

func TestTrackDoesNotLetAFailingLoggerBreakTheCaller(t *testing.T) {
	cases := loadEventsReportCases(t)
	client, err := New(WithSecretKey(cases.Secret), WithLogger(slog.New(panickingLog{})),
		WithHTTPClient(&http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("offline")
		})}))
	if err != nil {
		t.Fatal(err)
	}
	client.retryDelays = nil
	client.Track(t.Context(), cases.event(t, map[string]any{"properties": map[string]any{"Bad": "x"}}))
	client.Track(t.Context(), AnalyticsEvent{})

	verified, _ := requestTracking(client, &eventHeaders{open: true}, cases.SubscriberID)
	verified.Track("BAD", map[string]any{"Bad": "x"})
	verified.ResponseStarted()
	verified.Track("report.exported", nil)
	if err := client.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
}

type panickingLog struct{}

func (panickingLog) Enabled(context.Context, slog.Level) bool  { return true }
func (panickingLog) Handle(context.Context, slog.Record) error { panic("logger failed") }
func (l panickingLog) WithAttrs([]slog.Attr) slog.Handler      { return l }
func (l panickingLog) WithGroup(string) slog.Handler           { return l }

func TestClientTrackIsWaitedForByFlush(t *testing.T) {
	cases := loadEventsReportCases(t)
	started, answer := make(chan struct{}), make(chan struct{})
	client, err := New(WithSecretKey(cases.Secret), WithHTTPClient(&http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		close(started)
		<-answer
		return &http.Response{StatusCode: http.StatusAccepted, Header: http.Header{}, Body: http.NoBody}, nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	tracked := make(chan struct{})
	go func() {
		client.Track(context.Background(), cases.event(t))
		close(tracked)
	}()
	<-started
	short, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := client.Flush(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Flush returned %v while the event was still being sent", err)
	}
	close(answer)
	<-tracked
	if err := client.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestTrackWithoutAClientOrAVerifiedRequestIsDroppedWithAWarning(t *testing.T) {
	warned := &warningLog{}
	previous := slog.Default()
	slog.SetDefault(slog.New(warned))
	defer slog.SetDefault(previous)

	var noContext *Context
	noContext.Track("report.exported", map[string]any{"format": "pdf"})
	(&Context{}).Track("report.exported", nil, WithDedupeKey("k"))
	var noClient *Client
	noClient.Track(t.Context(), AnalyticsEvent{Name: "export.finished"})

	warnings := warned.all()
	if len(warnings) != 3 {
		t.Fatalf("warnings %q", warnings)
	}
	for _, warning := range warnings {
		if !notRecordedPattern.MatchString(warning) {
			t.Errorf("warning %q does not say why", warning)
		}
	}
}

// requestTracking is a verified request of client for the customer
// subscriberID, with the reporter VerifyRequest gives one, whose response is
// response. The client has loaded no configuration: tracking needs none. It
// returns the request's warnings: a send in the background warns after Flush
// has stopped waiting for it.
func requestTracking(client *Client, response ResponseHeaders, subscriberID string) (*Context, <-chan string) {
	warnings := make(chan string, 64)
	verified := &Context{client: client, SignedContext: &SignedContext{SubscriberID: subscriberID}}
	verified.reporter = client.reporterFor(verified, http.MethodPost, "/", response)
	logged := verified.reporter.onWarn
	verified.reporter.onWarn = func(message string) {
		warnings <- message
		logged(message)
	}
	return verified, warnings
}

// meteringOn gives client the configuration usage reported after a response
// needs.
func meteringOn(client *Client) {
	client.bootstrap.current.Store(&bootstrapSnapshot{
		config:    &bootstrapResponse{Metering: meteringConfig{Enabled: true}},
		fetchedAt: time.Now(), refreshAfter: time.Hour,
	})
}

func TestARequestsEventNamesTheRequestAndNoRoute(t *testing.T) {
	cases := loadEventsReportCases(t)
	client, sent, warned := trackingClient(t, cases.Secret, eventsAccepted)
	verified, _ := requestTracking(client, &eventHeaders{open: true}, cases.SubscriberID)
	verified.RequestID, verified.RouteID, verified.ReportURL = cases.FromRequest.RequestID, "route_1", cases.ReportURL

	verified.Track("export.finished", nil, WithDedupeKey("job-1"))
	if err := client.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	reports := sent.all()
	if len(reports) != 1 || reports[0].url != cases.ReportURL {
		t.Fatalf("sent %+v, want one call to the gateway", reports)
	}
	if want := compact(t, cases.FromRequest.Body); reports[0].body != want {
		t.Errorf("body %s\nwant %s", reports[0].body, want)
	}
	if reports[0].authorization != wire.BearerPrefix+cases.Secret || reports[0].signature != wire.HMAC([]byte(reports[0].body), cases.Secret) {
		t.Errorf("not signed like a background usage report: %+v", reports[0])
	}
	if warnings := warned.all(); len(warnings) != 0 {
		t.Errorf("warnings %q", warnings)
	}
}

// Events are not metering. A request's event is posted without the client's
// configuration, loaded or not, and whatever it says of metering: the
// platform decides, and its refusal is the one warning.
func TestARequestsEventIsPostedWhateverTheConfigurationSays(t *testing.T) {
	cases := loadEventsReportCases(t)
	outOfScope := []backgroundAnswer{{Status: http.StatusForbidden, Body: []byte(`{"error":{"code":"secret_key_out_of_scope"}}`)}}
	for name, c := range map[string]struct {
		configure func(*Client)
		answers   []backgroundAnswer
		warning   string
	}{
		"no configuration is loaded": {func(*Client) {}, eventsAccepted, ""},
		"metering is off": {func(client *Client) {
			meteringOn(client)
			client.bootstrap.current.Load().config.Metering.Enabled = false
		}, eventsAccepted, ""},
		"metering is off and the platform refuses the key": {func(client *Client) {
			meteringOn(client)
			client.bootstrap.current.Load().config.Metering.Enabled = false
		}, outOfScope, `track("report.exported") was not recorded: the platform returned HTTP 403 secret_key_out_of_scope`},
	} {
		t.Run(name, func(t *testing.T) {
			client, sent, _ := trackingClient(t, cases.Secret, c.answers)
			c.configure(client)
			verified, warnings := requestTracking(client, &eventHeaders{open: true}, cases.SubscriberID)
			verified.ReportURL = cases.ReportURL

			verified.Track("report.exported", nil)
			if err := client.Flush(t.Context()); err != nil {
				t.Fatal(err)
			}
			// The one call is the event's: the configuration was not fetched.
			reports := sent.all()
			if len(reports) != 1 || reports[0].url != cases.ReportURL || !strings.Contains(reports[0].body, `"name":"report.exported"`) {
				t.Fatalf("sent %+v, want the event posted to the report address", reports)
			}
			if c.warning == "" {
				if len(warnings) != 0 {
					t.Errorf("warning %q", <-warnings)
				}
				return
			}
			select {
			case warning := <-warnings:
				if warning != c.warning {
					t.Errorf("warning %q, want %q", warning, c.warning)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("no warning")
			}
			if len(warnings) != 0 {
				t.Errorf("a second warning: %q", <-warnings)
			}
		})
	}
}

func TestARequestsEventThatCannotBeSentIsDroppedWithOneWarning(t *testing.T) {
	cases := loadEventsReportCases(t)
	refused := []backgroundAnswer{{Status: http.StatusUnprocessableEntity, Body: []byte(`{"error":{"code":"report_invalid"}}`)}}
	for _, c := range []struct {
		name    string
		answers []backgroundAnswer
		change  func(*Context)
		warning string
		calls   int
	}{
		{"the platform refuses it", refused, func(*Context) {},
			`track("report.exported") was not recorded: the platform returned HTTP 422 report_invalid`, 1},
		{"the platform cannot be reached", nil, func(*Context) {},
			`track("report.exported") was not recorded: Post "` + cases.ReportURL + `": `, 0},
		{"the request has no report address", nil, func(verified *Context) { verified.ReportURL = "" },
			`track("report.exported") was not recorded: the event needs ReportURL`, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			client, sent, warned := trackingClient(t, cases.Secret, c.answers)
			client.retryDelays = nil
			verified, _ := requestTracking(client, &eventHeaders{open: true}, cases.SubscriberID)
			verified.ReportURL = cases.ReportURL
			c.change(verified)

			verified.Track("report.exported", nil)
			if err := client.Flush(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := warned.all(); len(got) != 1 || !strings.HasPrefix(got[0], c.warning) {
				t.Errorf("warnings %q, want one that starts %q", got, c.warning)
			}
			if reports := sent.all(); len(reports) != c.calls {
				t.Errorf("sent %+v, want %d calls", reports, c.calls)
			}
		})
	}
}

// A host may freeze the process as soon as Flush returns, so a warning logged
// after that would be lost.
func TestFlushReturnsAfterTheWarningOfAFailedEvent(t *testing.T) {
	cases := loadEventsReportCases(t)
	client, _, warned := trackingClient(t, cases.Secret, []backgroundAnswer{{Status: http.StatusUnprocessableEntity, Body: []byte(`{"error":{"code":"report_invalid"}}`)}})
	client.logger = slog.New(slowLog{warned})
	verified, _ := requestTracking(client, &eventHeaders{open: true}, cases.SubscriberID)
	verified.ReportURL = cases.ReportURL

	verified.Track("report.exported", nil)
	if err := client.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := []string{`track("report.exported") was not recorded: the platform returned HTTP 422 report_invalid`}
	if got := warned.all(); !slices.Equal(got, want) {
		t.Errorf("warnings when Flush returned = %q, want %q", got, want)
	}
}

// slowLog takes a while to record each message.
type slowLog struct{ *warningLog }

func (l slowLog) Handle(ctx context.Context, record slog.Record) error {
	time.Sleep(50 * time.Millisecond)
	return l.warningLog.Handle(ctx, record)
}

// The platform answers an events report once the events are written, and 503
// when they could not be. Every try sends the same event ids, so a retry is
// recorded once, and a last failure is the one warning.
func TestAnEventThePlatformCouldNotWriteIsSentAgainThenWarnedOf(t *testing.T) {
	cases := loadEventsReportCases(t)
	busy := []backgroundAnswer{{Status: http.StatusServiceUnavailable, Body: []byte(`{"error":{"code":"analytics_unavailable","message":"try again"}}`)}}
	tried := func(t *testing.T, track func(*Client, *warningLog) (warning string)) {
		t.Helper()
		client, sent, warned := trackingClient(t, cases.Secret, slices.Repeat(busy, 3))
		client.retryDelays = []time.Duration{0, 0}
		warning := track(client, warned)
		if want := ` was not recorded: the platform returned HTTP 503 analytics_unavailable`; !strings.HasSuffix(warning, want) {
			t.Errorf("warning %q, want one that ends %q", warning, want)
		}
		reports := sent.all()
		if len(reports) != 3 {
			t.Fatalf("%d calls, want the first try and two more", len(reports))
		}
		for _, report := range reports {
			if report != reports[0] || !strings.Contains(report.body, `"id":"`) {
				t.Errorf("a retry sent something else: %+v", report)
			}
		}
	}
	t.Run("tracked in a request", func(t *testing.T) {
		tried(t, func(client *Client, _ *warningLog) string {
			verified, warnings := requestTracking(client, &eventHeaders{open: true}, cases.SubscriberID)
			verified.ReportURL = cases.ReportURL
			verified.Track("report.exported", nil)
			if err := client.Flush(t.Context()); err != nil {
				t.Fatal(err)
			}
			select {
			case warning := <-warnings:
				return warning
			case <-time.After(5 * time.Second):
				t.Fatal("no warning")
				return ""
			}
		})
	})
	t.Run("tracked outside a request", func(t *testing.T) {
		tried(t, func(client *Client, warned *warningLog) string {
			client.Track(t.Context(), cases.event(t))
			return strings.Join(warned.all(), "\n")
		})
	})
}

// An event is about a customer. A request that names none records no event:
// Track sends nothing and says so, once, before it returns.
func TestARequestThatNamesNoCustomerRecordsNoEvent(t *testing.T) {
	cases := loadEventsReportCases(t)
	for name, signed := range map[string]*SignedContext{
		"the claims name no customer":   {},
		"the request carries no claims": nil,
	} {
		t.Run(name, func(t *testing.T) {
			client, sent, warned := trackingClient(t, cases.Secret, eventsAccepted)
			verified := &Context{client: client, SignedContext: signed, ReportURL: cases.ReportURL}
			verified.reporter = client.reporterFor(verified, http.MethodPost, "/", &eventHeaders{open: true})

			verified.Track("report.exported", nil, WithDedupeKey("k"))
			want := []string{`track("report.exported") was not recorded: this request names no customer to record the event for`}
			if warnings := warned.all(); !slices.Equal(warnings, want) {
				t.Errorf("warnings %q, want %q", warnings, want)
			}
			if err := client.Flush(t.Context()); err != nil {
				t.Fatal(err)
			}
			if reports := sent.all(); len(reports) != 0 || len(warned.all()) != 1 {
				t.Errorf("sent %+v with the warnings %q", reports, warned.all())
			}
		})
	}
}

// Track turns whatever stops an event from being recorded into one warning:
// a refusal, and a bug in the SDK too.
func TestTrackWarnsOfWhateverCannotBeRecorded(t *testing.T) {
	var warnings []string
	onWarn := func(message string) { warnings = append(warnings, message) }
	recordEvent("report.exported", nil, trackOptions{}, onWarn, func(string, eventProps, trackOptions) error { return errors.New("boom") })
	if want := []string{`track("report.exported") was not recorded: boom`}; !slices.Equal(warnings, want) {
		t.Errorf("warnings %q, want %q", warnings, want)
	}

	warnings = nil
	recordEvent("report.exported", nil, trackOptions{}, onWarn, func(string, eventProps, trackOptions) error {
		panic("a bug in the SDK must not reach the handler either")
	})
	if len(warnings) != 1 || !notRecordedPattern.MatchString(warnings[0]) {
		t.Errorf("warnings %q, want the panic as one warning", warnings)
	}
	// With no logger there is nothing to tell, and still nothing to fail.
	recordEvent("report.exported", map[string]any{"Bad": 1}, trackOptions{}, nil, func(string, eventProps, trackOptions) error {
		return errors.New("boom")
	})
}

func TestTrackWarnsOnceOfThePropertiesItLeavesOut(t *testing.T) {
	c, _, posted := recordingContext("/")
	var warnings []string
	c.reporter.onWarn = func(message string) { warnings = append(warnings, message) }
	c.Track("report.exported", map[string]any{"format": "pdf", "pages": 12, "Title": "Q3", "note": strings.Repeat("x", 65)})
	c.Track("Report Exported", nil)
	c.Track("report.exported", nil, WithEventTime(time.UnixMilli(-1)))
	calls := posted.sent()
	if len(calls) != 1 || len(calls[0]) != 1 {
		t.Fatalf("posted %+v", calls)
	}
	if kept, err := json.Marshal(calls[0][0].Properties); err != nil || string(kept) != `{"format":"pdf","pages":12}` {
		t.Fatalf("kept %s (%v)", kept, err)
	}
	want := []string{
		`track("report.exported") left out what analytics cannot store: properties "Title", "note". An event carries up to 8; ` +
			`a name is lowercase letters, digits and "_", a value is a number, a boolean or up to 64 bytes of text on one line. The event keeps the rest.`,
		`track("Report Exported") was not recorded: Use lowercase dot-separated names, at most 64 characters, such as report.exported.`,
		`track("report.exported") was not recorded: the event's time must be 1970 or later`,
	}
	if !slices.Equal(warnings, want) {
		t.Errorf("warnings:\n%s\nwant:\n%s", strings.Join(warnings, "\n"), strings.Join(want, "\n"))
	}
}

func TestTrackOptionsGiveTheTimeAndTheSameIDOnEveryRetry(t *testing.T) {
	var vectors struct {
		IDDerivation []struct{ Name, DedupeKey, ExpectedID string }
	}
	raw, err := os.ReadFile("testdata/product-events.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &vectors); err != nil || len(vectors.IDDerivation) == 0 {
		t.Fatal("missing id vectors", err)
	}
	cases := loadEventsReportCases(t)
	client, _, _ := trackingClient(t, cases.Secret, nil)
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.FixedZone("east", 3*60*60))
	for _, v := range vectors.IDDerivation {
		// The request's own reporter, with a sender that keeps what it is given.
		c, _ := requestTracking(client, &eventHeaders{open: true}, cases.SubscriberID)
		posted := &eventRecorder{}
		c.reporter.postEvents, c.reporter.spawn = posted.post, posted.spawn
		c.Track(v.Name, nil, WithDedupeKey(v.DedupeKey), WithEventTime(at), nil)
		c.Track(v.Name, nil, WithEventTime(time.Time{}), WithDedupeKey(v.DedupeKey))
		var events []productEvent
		for _, call := range posted.sent() {
			events = append(events, call...)
		}
		if len(events) != 2 {
			t.Fatalf("%q: events %+v", v.DedupeKey, events)
		}
		// The two calls race: the first event is the one with a time.
		if events[0].At == nil {
			events[0], events[1] = events[1], events[0]
		}
		if events[0].At == nil || *events[0].At != at.UnixMilli() || events[1].At != nil {
			t.Errorf("%q: times %v, %v", v.DedupeKey, events[0].At, events[1].At)
		}
		// An empty key is no key: each call is an event of its own.
		if v.DedupeKey == "" {
			if events[0].ID == events[1].ID || events[0].ID == v.ExpectedID {
				t.Errorf("an empty key gave the ids %s, %s", events[0].ID, events[1].ID)
			}
			continue
		}
		// The key is the customer's own, so the id is not the bare key's.
		want, err := deriveProductEventID(v.Name, cases.SubscriberID+"\n"+v.DedupeKey)
		if err != nil || want == v.ExpectedID || events[0].ID != want || events[1].ID != want {
			t.Errorf("%q: ids %s, %s, want %s (%v)", v.DedupeKey, events[0].ID, events[1].ID, want, err)
		}
	}
}
