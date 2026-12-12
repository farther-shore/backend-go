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
	"strings"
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
				if v.Schema == "inBand" {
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
			if v.Schema == "response" {
				err = validateEventsResponse(v.Input)
			} else {
				err = validateEventsEnvelope(v.Input, v.Schema == "batch")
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
	h := &eventHeaders{open: true}
	c := &Context{reporter: &reporter{secretKey: "test-secret", method: "POST", path: "/東京", response: h}}
	_, _ = c.Report(context.Background(), Usage{Meter: "calls", Values: map[string]int64{"count": 1}})
	return c, h
}
func requireEventCode(t *testing.T, err error, code productEventErrorCode) {
	t.Helper()
	var e *productEventError
	if !errors.As(err, &e) || e.Code != code || e.Message == "" {
		t.Fatalf("want %s, got %v", code, err)
	}
}
func TestTrackAccumulatesWithReport(t *testing.T) {
	c, h := custodyContext()
	props := eventProps{"label": "é😀"}
	at := int64(0)
	key := ""
	if err := c.track("report.exported", props, trackOptions{At: &at, DedupeKey: &key}); err != nil {
		t.Fatal(err)
	}
	props["label"] = "changed"
	if _, err := c.Report(context.Background(), Usage{Meter: "calls", Values: map[string]int64{"count": 1}}); err != nil {
		t.Fatal(err)
	}
	if err := c.track("report.exported", nil); err != nil {
		t.Fatal(err)
	}
	raw := h.headers[wire.HeaderMetering]
	for _, b := range []byte(raw) {
		if b > 126 {
			t.Fatal("non ASCII")
		}
	}
	var payload headerPayload
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Events) != 2 || len(payload.Measurements) != 1 || payload.Events[0].Properties["label"] != "é😀" || payload.Events[0].At == nil || *payload.Events[0].At != 0 {
		t.Fatalf("payload %+v", payload)
	}
	if wire.HMAC([]byte(raw), "test-secret") != h.headers[wire.HeaderMeteringSignature] {
		t.Fatal("signature mismatch")
	}
	h.open = false
	requireEventCode(t, c.track("a", nil), productEventErrorCodeInvalidBatch)
	if len(c.reporter.events) != 2 {
		t.Fatal("failed track changed state")
	}
	requireEventCode(t, (&Context{}).track("a", nil), productEventErrorCodeInvalidBatch)
}
func TestTrackLimitsAndTypedErrors(t *testing.T) {
	c, h := eventContext()
	for i := 0; i < productEventInBandCount; i++ {
		if err := c.track("a", nil); err != nil {
			t.Fatal(err)
		}
	}
	before := h.headers[wire.HeaderMetering]
	requireEventCode(t, c.track("a", nil), productEventErrorCodeTooManyEvents)
	if h.headers[wire.HeaderMetering] != before {
		t.Fatal("refused event changed header")
	}
	requireEventCode(t, c.track("A", nil), productEventErrorCodeInvalidEventName)
	for _, p := range []eventProps{{"x": nil}, {"x": []string{}}, {"x": strings.Repeat("😀", 129)}, {strings.Repeat("😀", 65): true}} {
		requireEventCode(t, validProps(p), productEventErrorCodeInvalidEventProperty)
	}
	negative := int64(-1)
	requireEventCode(t, c.track("a", nil, trackOptions{At: &negative}), productEventErrorCodeInvalidEventTime)
	c, _ = eventContext()
	p := eventProps{}
	for i := 0; i < 7; i++ {
		p[string(rune('a'+i))] = strings.Repeat("x", 256)
	}
	for {
		err := c.track("a", p)
		if err != nil {
			requireEventCode(t, err, productEventErrorCodeEventsTooLarge)
			break
		}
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
	c, h := eventContext()
	if err := c.track("a", eventProps{"n": math.Copysign(0, -1), "f": float32(0.1)}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(h.headers[wire.HeaderMetering], `"f":0.10000000149011612`) {
		t.Fatal("float32 not promoted to binary64")
	}
	if !strings.Contains(h.headers[wire.HeaderMetering], `"n":0`) {
		t.Fatal("header numbers not normalized")
	}
	batch, err := signProductEvents([]productEventInput{{Name: "a", Customer: "sub", Properties: eventProps{"n": uint64(18446744073709551615)}}}, signProductEventsOptions{SecretKey: "s"})
	if err != nil || !strings.Contains(batch.Body, `"n":18446744073709552000`) {
		t.Fatalf("batch numbers not normalized: %s %v", batch.Body, err)
	}
}

func TestTrackStampFailurePreservesAnalyticsAndUsage(t *testing.T) {
	for _, mode := range []string{"closed", "missing-response", "missing-signing-secret"} {
		t.Run(mode, func(t *testing.T) {
			c, h := eventContext()
			if err := c.track("a", eventProps{"n": 1}); err != nil {
				t.Fatal(err)
			}
			if err := c.cost("inference.tokens", smallCost()); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Report(context.Background(), Usage{Meter: "calls", Values: map[string]int64{"count": 1}}); err != nil {
				t.Fatal(err)
			}
			before := h.headers[wire.HeaderMetering]
			events := append([]productEvent{}, c.reporter.events...)
			costs := append([]productCost{}, c.reporter.costs...)
			usage := append([]measurement{}, c.reporter.stamped...)
			switch mode {
			case "closed":
				h.open = false
			case "missing-response":
				c.reporter.response = nil
			case "missing-signing-secret":
				c.reporter.secretKey = ""
			}
			requireEventCode(t, c.track("b", nil), productEventErrorCodeInvalidBatch)
			if !reflect.DeepEqual(events, c.reporter.events) || !reflect.DeepEqual(costs, c.reporter.costs) || !reflect.DeepEqual(usage, c.reporter.stamped) || before != h.headers[wire.HeaderMetering] {
				t.Fatal("failed stamp changed existing analytics or usage")
			}
		})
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
