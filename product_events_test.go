package backend

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/farther-shore/backend-go/internal/wire"
)

func readEventVectors(t *testing.T) struct {
	Cases []struct {
		Name, Schema  string
		Input         json.RawMessage
		Valid         bool
		ExpectedBytes int
	}
	IDDerivation  []struct{ Name, DedupeKey, ExpectedID string }
	SignedBatches []struct {
		Secret, BodyUTF8, ExpectedSignatureB64URL string
		ExpectedHeaders                           map[string]string
	}
	HeaderEncoding struct {
		Secret   string
		Payloads []json.RawMessage
	}
} {
	t.Helper()
	var result struct {
		Cases []struct {
			Name, Schema  string
			Input         json.RawMessage
			Valid         bool
			ExpectedBytes int
		}
		IDDerivation  []struct{ Name, DedupeKey, ExpectedID string }
		SignedBatches []struct {
			Secret, BodyUTF8, ExpectedSignatureB64URL string
			ExpectedHeaders                           map[string]string
		}
		HeaderEncoding struct {
			Secret   string
			Payloads []json.RawMessage
		}
	}
	b, err := os.ReadFile("testdata/product-events.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(b, &result); err != nil {
		t.Fatal(err)
	}
	return result
}
func TestProductEventConformance(t *testing.T) {
	vectors := readEventVectors(t)
	for _, v := range vectors.Cases {
		t.Run(v.Name, func(t *testing.T) {
			var err error
			if v.ExpectedBytes > 0 {
				var compact strings.Builder
				var value any
				if err := json.Unmarshal(v.Input, &value); err != nil {
					t.Fatal(err)
				}
				target := value
				if v.Schema == "report" {
					target = value.(map[string]any)["events"]
				}
				b, err := eventJSON(target)
				if err != nil {
					t.Fatal(err)
				}
				compact.Write(b)
				if compact.Len() != v.ExpectedBytes {
					t.Fatalf("bytes %d, want %d", compact.Len(), v.ExpectedBytes)
				}
			}
			switch v.Schema {
			case "report":
				err = validateReportedEvents(v.Input)
			case "batch":
				err = validateEventsBatch(v.Input)
			case "response":
				err = validateEventsResponse(v.Input)
			default:
				t.Fatalf("unknown schema %q", v.Schema)
			}
			if (err == nil) != v.Valid {
				t.Fatalf("valid=%v: %v", v.Valid, err)
			}
		})
	}
	for _, v := range vectors.IDDerivation {
		id, err := deriveProductEventID(v.Name, v.DedupeKey)
		if err != nil || id != v.ExpectedID {
			t.Fatalf("ID %q: %s %v", v.DedupeKey, id, err)
		}
	}
	for _, v := range vectors.SignedBatches {
		batch, err := signProductEventsBody(v.BodyUTF8, v.Secret)
		if err != nil || batch.Body != v.BodyUTF8 || !reflect.DeepEqual(batch.Headers, v.ExpectedHeaders) {
			t.Fatalf("signed vector: %+v %v", batch, err)
		}
	}
	for _, raw := range vectors.HeaderEncoding.Payloads {
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			t.Fatal(err)
		}
		body, err := asciiHeaderJSON(value)
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range body {
			if b > 126 {
				t.Fatal("non-ASCII header")
			}
		}
		var back any
		if err := json.Unmarshal(body, &back); err != nil || !reflect.DeepEqual(back, value) {
			t.Fatal("header round trip", err)
		}
		mac := hmac.New(sha256.New, []byte(vectors.HeaderEncoding.Secret))
		mac.Write(body)
		if wire.HMAC(body, vectors.HeaderEncoding.Secret) != base64.RawURLEncoding.EncodeToString(mac.Sum(nil)) {
			t.Fatal("header signature")
		}
	}
}
func TestProductEventKeyDerivation(t *testing.T) {
	b, err := os.ReadFile("testdata/key-derivation.json")
	if err != nil {
		t.Fatal(err)
	}
	var data struct {
		Vectors []struct{ Secret, KeyID, UsageSigningSeed, UsageSigningPublicKey string }
	}
	if err = json.Unmarshal(b, &data); err != nil {
		t.Fatal(err)
	}
	for _, v := range data.Vectors {
		id, key := usageSigningKey(v.Secret)
		if id != v.KeyID || hex.EncodeToString(key.Seed()) != v.UsageSigningSeed || base64.RawURLEncoding.EncodeToString(key.Public().(ed25519.PublicKey)) != v.UsageSigningPublicKey {
			t.Fatal("key derivation mismatch")
		}
	}
}

type eventHeaders struct {
	headers map[string]string
	open    bool
}

func (h *eventHeaders) Open() bool { return h.open }
func (h *eventHeaders) Set(headers map[string]string) bool {
	if !h.open {
		return false
	}
	h.headers = headers
	return true
}
func eventContext() (*Context, *eventHeaders) {
	c, h, _ := recordingContext("/東京")
	_, _ = c.Report(context.Background(), Usage{Meter: "calls", Values: map[string]int64{"count": 1}})
	return c, h
}
func custodyContext() (*Context, *eventHeaders) {
	c, h, _ := recordingContext("/")
	return c, h
}

// eventRecorder is the event sender of a reporter built by hand: it keeps the
// events of each call.
type eventRecorder struct {
	mu      sync.Mutex
	calls   [][]productEvent
	sending sync.WaitGroup
}

func (e *eventRecorder) spawn(run func() func()) {
	e.sending.Add(1)
	go func() {
		defer e.sending.Done()
		if warn := run(); warn != nil {
			warn()
		}
	}()
}

func (e *eventRecorder) post(_ context.Context, events []productEvent) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, events)
	return nil
}

// sent waits for the calls in flight and returns the events of each.
func (e *eventRecorder) sent() [][]productEvent {
	e.sending.Wait()
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.calls)
}

// recordingContext is a request built by hand, with open response headers
// and a sender that records the events it is given.
func recordingContext(path string) (*Context, *eventHeaders, *eventRecorder) {
	h, posted := &eventHeaders{open: true}, &eventRecorder{}
	c := &Context{client: &Client{}, reporter: &reporter{
		secretKey: "test-secret", method: "POST", path: path, response: h,
		postEvents: posted.post, spawn: posted.spawn,
	}}
	return c, h, posted
}
func requireEventCode(t *testing.T, err error, code productEventErrorCode) {
	t.Helper()
	var e *productEventError
	if !errors.As(err, &e) || e.Code != code || e.Message == "" {
		t.Fatalf("want %s, got %v", code, err)
	}
}

// Every tracked event goes on a call of its own, as it was when it was
// tracked, whatever the response has done: nothing is kept for the response,
// and its usage header never carries an event.
func TestEachTrackedEventIsPostedOnItsOwnCall(t *testing.T) {
	c, h, posted := recordingContext("/")
	props := eventProps{"label": "é😀"}
	at := int64(0)
	track := func(props eventProps, opts trackOptions) {
		t.Helper()
		if err := c.reporter.track("report.exported", props, opts); err != nil {
			t.Fatal(err)
		}
	}
	track(props, trackOptions{At: &at})
	props["label"] = "changed"
	if _, err := c.Report(context.Background(), Usage{Meter: "calls", Values: map[string]int64{"count": 1}}); err != nil {
		t.Fatal(err)
	}
	track(nil, trackOptions{})
	h.open = false
	track(nil, trackOptions{})
	c.Finish()
	track(nil, trackOptions{})
	c.Abandon()
	// No count of events is too many for one request.
	for range productEventReportCount + 1 {
		track(nil, trackOptions{})
	}

	calls := posted.sent()
	ids := map[string]bool{}
	for _, events := range calls {
		if len(events) != 1 {
			t.Fatalf("a call carried %d events, want one", len(events))
		}
		ids[events[0].ID] = true
	}
	if want := 4 + productEventReportCount + 1; len(calls) != want || len(ids) != want {
		t.Fatalf("%d calls with %d ids, want %d of each", len(calls), len(ids), want)
	}
	first := slices.IndexFunc(calls, func(events []productEvent) bool { return events[0].At != nil })
	if first < 0 || *calls[first][0].At != 0 || calls[first][0].Properties["label"] != "é😀" {
		t.Errorf("the first event was not posted as tracked: %+v", calls)
	}
	raw := h.headers[wire.HeaderMetering]
	var payload headerPayload
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Measurements) != 1 || strings.Contains(raw, "events") {
		t.Errorf("the usage header is %s, want one measurement and no events", raw)
	}
}

// An event that cannot be recorded is refused with a typed error and no call.
func TestTrackRefusesWhatCannotBeRecorded(t *testing.T) {
	c, _, posted := recordingContext("/")
	requireEventCode(t, c.reporter.track("A", nil, trackOptions{}), productEventErrorCodeInvalidEventName)
	for _, p := range []eventProps{{"x": nil}, {"x": []string{}}, {"x": strings.Repeat("😀", 129)}, {strings.Repeat("😀", 65): true}} {
		requireEventCode(t, validProps(p), productEventErrorCodeInvalidEventProperty)
		requireEventCode(t, c.reporter.track("a", p, trackOptions{}), productEventErrorCodeInvalidEventProperty)
	}
	negative := int64(-1)
	requireEventCode(t, c.reporter.track("a", nil, trackOptions{At: &negative}), productEventErrorCodeInvalidEventTime)
	if calls := posted.sent(); len(calls) != 0 {
		t.Errorf("a refused event was posted: %+v", calls)
	}
}
func TestProductEventULIDs(t *testing.T) {
	var f eventFactory
	f.last = time.Now().UnixMilli() + 10000
	f.random[9] = 4
	a, err := f.create("a", nil, trackOptions{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.create("a", nil, trackOptions{})
	if err != nil || a.ID >= b.ID || !eventIDPattern.MatchString(a.ID) {
		t.Fatal("nonmonotonic IDs", a, b, err)
	}
	for i := range f.random {
		f.random[i] = 255
	}
	_, err = f.create("a", nil, trackOptions{})
	requireEventCode(t, err, productEventErrorCodeInvalidEventID)
}

type eventTransport func(*http.Request) (*http.Response, error)

func (f eventTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestSignAndSendProductEvents(t *testing.T) {
	now := int64(123)
	key := "retry"
	input := []productEventInput{{Name: "a.b", Customer: "sub_1", Properties: eventProps{"n": 1}, trackOptions: trackOptions{DedupeKey: &key}}}
	batch, err := signProductEvents(input, signProductEventsOptions{SecretKey: "test-secret", Now: &now})
	if err != nil {
		t.Fatal(err)
	}
	again, err := signProductEvents(input, signProductEventsOptions{SecretKey: "test-secret", Now: &now})
	if err != nil || !reflect.DeepEqual(batch, again) {
		t.Fatal("not deterministic")
	}
	client := &http.Client{Transport: eventTransport(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.String() != "https://example.test/v1/events" || r.Method != "POST" || string(body) != batch.Body {
			t.Fatal("wrong delivery")
		}
		_, key := usageSigningKey("test-secret")
		sig, _ := base64.RawURLEncoding.DecodeString(r.Header.Get(wire.HeaderEventsSignature))
		if !ed25519.Verify(key.Public().(ed25519.PublicKey), []byte(productEventsSigningDomain+string(body)), sig) {
			t.Fatal("invalid signature")
		}
		return &http.Response{StatusCode: 202, Body: io.NopCloser(strings.NewReader(`{"accepted":1,"rejected":[],"quarantined":0}`))}, nil
	})}
	result, err := sendProductEvents(context.Background(), batch, "https://example.test/", client)
	if err != nil || result.Accepted != 1 {
		t.Fatal(result, err)
	}
	_, err = signProductEvents([]productEventInput{{Name: "a"}}, signProductEventsOptions{SecretKey: "s"})
	requireEventCode(t, err, productEventErrorCodeMissingCustomer)
	_, err = signProductEvents(make([]productEventInput, 501), signProductEventsOptions{SecretKey: "s"})
	requireEventCode(t, err, productEventErrorCodeTooManyEvents)
	_, err = signProductEvents(input, signProductEventsOptions{})
	requireEventCode(t, err, productEventErrorCodeInvalidBatch)
	batch.Path = "/other"
	_, err = sendProductEvents(context.Background(), batch, "https://example.test", client)
	requireEventCode(t, err, productEventErrorCodeInvalidBatch)
}

func TestProductEventSendFailuresAndBatchBoundary(t *testing.T) {
	inputs := make([]productEventInput, productEventBatchCount)
	for i := range inputs {
		inputs[i] = productEventInput{Name: "a", Customer: "sub_1"}
	}
	batch, err := signProductEvents(inputs, signProductEventsOptions{SecretKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	var decoded productEventsBatch
	if err := json.Unmarshal([]byte(batch.Body), &decoded); err != nil || len(decoded.Events) != productEventBatchCount {
		t.Fatal("500 boundary", err)
	}
	for _, test := range []struct {
		status int
		body   string
	}{{400, `{}`}, {202, `{}`}, {202, `{"accepted":-1,"rejected":[],"quarantined":0}`}, {202, `{"accepted":1,"rejected":[{"index":0,"code":"unknown","message":"bad"}],"quarantined":0}`}, {202, `{"accepted":1,"rejected":[],"quarantined":0} {}`}} {
		client := &http.Client{Transport: eventTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: test.status, Body: io.NopCloser(strings.NewReader(test.body))}, nil
		})}
		_, err := sendProductEvents(context.Background(), batch, "https://example.test", client)
		requireEventCode(t, err, productEventErrorCodeInvalidBatch)
	}
	failure := errors.New("delivery failed")
	client := &http.Client{Transport: eventTransport(func(*http.Request) (*http.Response, error) { return nil, failure })}
	_, err = sendProductEvents(context.Background(), batch, "https://example.test", client)
	if !errors.Is(err, failure) {
		t.Fatal(err)
	}
}

func TestProductNumberSerialization(t *testing.T) {
	var vectors struct {
		NumberSerialization []struct{ Input, Expected string }
	}
	raw, err := os.ReadFile("testdata/product-events.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors.NumberSerialization) == 0 {
		t.Fatal("missing number vectors")
	}
	for _, v := range vectors.NumberSerialization {
		t.Run(v.Input, func(t *testing.T) {
			var value any
			if err := json.Unmarshal([]byte(v.Input), &value); err != nil {
				t.Fatal(err)
			}
			b, err := eventJSON(value)
			if err != nil || string(b) != v.Expected {
				t.Fatalf("got %s want %s: %v", b, v.Expected, err)
			}
		})
	}
	// Native integer properties have the same binary64 meaning as parsed JS numbers.
	for _, v := range []struct {
		value    any
		expected string
	}{
		{int64(9007199254740993), "9007199254740992"},
		{uint64(18446744073709551615), "18446744073709552000"},
	} {
		b, err := eventJSON(v.value)
		if err != nil || string(b) != v.expected {
			t.Fatalf("native integer %s want %s: %v", b, v.expected, err)
		}
	}
	c, _, posted := recordingContext("/")
	if err := c.reporter.track("a", eventProps{"n": math.Copysign(0, -1), "f": float32(0.1)}, trackOptions{}); err != nil {
		t.Fatal(err)
	}
	sent, err := eventJSON(posted.sent())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(sent), `"f":0.10000000149011612`) {
		t.Fatal("float32 not promoted to binary64")
	}
	if !strings.Contains(string(sent), `"n":0`) {
		t.Fatal("event numbers not normalized")
	}
	batch, err := signProductEvents([]productEventInput{{Name: "a", Customer: "sub", Properties: eventProps{"n": uint64(18446744073709551615)}}}, signProductEventsOptions{SecretKey: "s"})
	if err != nil || !strings.Contains(batch.Body, `"n":18446744073709552000`) {
		t.Fatalf("batch numbers not normalized: %s %v", batch.Body, err)
	}
}

// Literal escape-looking text must survive alongside actual line separators.
func TestEventJSONSeparatorEscapes(t *testing.T) {
	for _, value := range []string{`\u2028`, "\\\u2028", `\\u2029`, "\u2028\u2029", `\u2029`, "\\\u2029"} {
		t.Run(value, func(t *testing.T) {
			encoded, err := eventJSON([]string{value})
			if err != nil {
				t.Fatal(err)
			}
			var decoded []string
			if err := json.Unmarshal(encoded, &decoded); err != nil {
				t.Fatalf("invalid JSON %q: %v", encoded, err)
			}
			if !reflect.DeepEqual(decoded, []string{value}) {
				t.Fatalf("round trip: %q, want %q", decoded, value)
			}

		})
	}
}

// Exact-body signing preserves numeric spellings while validating their binary64 meaning.
func TestProductEventsBodyPreservesNumericBytes(t *testing.T) {
	now := int64(1)
	seed, err := signProductEvents([]productEventInput{{Name: "a", Customer: "customer", Properties: eventProps{"value": 1}}}, signProductEventsOptions{SecretKey: "secret", Now: &now})
	if err != nil {
		t.Fatal(err)
	}
	for _, number := range []string{"1.0", "9007199254740993", "1000000000000000100"} {
		t.Run(number, func(t *testing.T) {
			body := strings.Replace(seed.Body, `"value":1`, `"value":`+number, 1)
			signed, err := signProductEventsBody(body, "secret")
			if err != nil {
				t.Fatal(err)
			}
			if signed.Body != body {
				t.Fatal("signed bytes changed")
			}
			signature, err := base64.RawURLEncoding.DecodeString(signed.Headers[wire.HeaderEventsSignature])
			if err != nil {
				t.Fatal(err)
			}
			_, key := usageSigningKey("secret")
			if !ed25519.Verify(key.Public().(ed25519.PublicKey), []byte(productEventsSigningDomain+body), signature) {
				t.Fatal("signature does not cover exact input bytes")
			}
		})
	}
}

func TestExactBodyIntegerFields(t *testing.T) {
	base := `{"eventsVersion":1,"issuedAt":1700000000000,"events":[{"id":"01JGFJJZ000000000000000000","name":"report.exported","customer":"sub_1","at":1700000000000}],"costsVersion":1,"costs":[{"id":"01JGFJJZ000000000000000000","category":"inference.tokens","customer":"sub_1","quantities":{"tokens":1},"at":2}]}`
	for _, field := range []struct{ name, old string }{
		{"issuedAt", `"issuedAt":1700000000000`},
		{"event-at", `"at":1700000000000`},
		{"cost-at", `"at":2`},
	} {
		for _, spelling := range []string{"1700000000000.0", "1.7e12", "1.0", "9007199254740991.0"} {
			t.Run(field.name+"/"+spelling, func(t *testing.T) {
				key, _, _ := strings.Cut(field.old, ":")
				body := strings.Replace(base, field.old, key+":"+spelling, 1)
				signed, err := signProductEventsBody(body, "secret")
				if err != nil {
					t.Fatal(err)
				}
				if signed.Body != body {
					t.Fatal("signed bytes changed")
				}
			})
		}
	}
}

// validateReportedEvents checks the events of one events report, its version
// and 1 to productEventReportCount events, under the rules the SDK ships for
// an event. The SDK builds every report itself and never reads one, so only
// the shared "report" cases call it.
func validateReportedEvents(body []byte) error {
	envelope, err := eventsEnvelope(body)
	if err != nil {
		return err
	}
	for k := range envelope {
		if k != "eventsVersion" && k != "events" {
			return eventError(productEventErrorCodeInvalidBatch, "Use only documented envelope fields.")
		}
	}
	events, err := versionedEvents(envelope)
	if err != nil {
		return err
	}
	if len(events) == 0 {
		return eventError(productEventErrorCodeInvalidBatch, "Supply at least one event.")
	}
	return validateEvents(events, productEventReportCount, false)
}
