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
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/farther-shore/backend-go/internal/wire"
)

func ptr[T any](v T) *T      { return &v }
func smallCost() costOptions { return costOptions{Quantities: ptr(map[string]float64{"tokens": 1})} }
func requireCostCode(t *testing.T, err error, code productCostErrorCode) {
	t.Helper()
	var e *productCostError
	if !errors.As(err, &e) || e.Code != code || e.Message == "" {
		t.Fatalf("want %s, got %v", code, err)
	}
}

func TestProductCostConformance(t *testing.T) {
	var v struct {
		Cases []struct {
			Name, Schema  string
			Input         json.RawMessage
			Valid         bool
			ExpectedBytes int
		}
		IDDerivation []struct{ Category, DedupeKey, ExpectedID, Canonical, SHA256Hex string }
		AmountMicros []struct {
			Amount         string
			ExpectedMicros int64
		}
		PricingBasis []struct {
			Cost  productCost
			Basis string
			Slots [4]*float64
		}
		SignedBatches []struct {
			Secret, BodyUTF8, SigningInput, UsageSigningPublicKey, ExpectedSignatureHex, ExpectedSignatureB64URL string
			ExpectedHeaders                                                                                      map[string]string
		}
		HeaderEncoding struct {
			Secret   string
			Payloads []json.RawMessage
		}
	}
	b, err := os.ReadFile("testdata/product-costs.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	for _, c := range v.Cases {
		t.Run(c.Name, func(t *testing.T) {
			var err error
			switch c.Schema {
			case "inBand":
				err = validateCostsEnvelope(c.Input)
			case "batch":
				err = validateEventsEnvelope(c.Input, true)
			case "response":
				err = validateEventsResponse(c.Input)
			default:
				t.Fatal("unhandled schema", c.Schema)
			}
			if (err == nil) != c.Valid {
				t.Fatalf("valid=%v: %v", c.Valid, err)
			}
			if c.ExpectedBytes > 0 {
				var target any
				if err := json.Unmarshal(c.Input, &target); err != nil {
					t.Fatal(err)
				}
				if c.Schema == "inBand" {
					target = target.(map[string]any)["costs"]
				}
				b, err := eventJSON(target)
				if err != nil || len(b) != c.ExpectedBytes {
					t.Fatalf("bytes=%d want=%d: %v", len(b), c.ExpectedBytes, err)
				}
			}
		})
	}
	for _, c := range v.IDDerivation {
		id, err := deriveProductCostID(c.Category, c.DedupeKey)
		canonical, _ := eventJSON([]string{c.Category, c.DedupeKey})
		input := productCostIDDomain + string(canonical)
		digest := sha256.Sum256([]byte(input))
		if err != nil || id != c.ExpectedID || input != c.Canonical || hex.EncodeToString(digest[:]) != c.SHA256Hex {
			t.Fatalf("ID vector: %s %v", id, err)
		}
	}
	for _, c := range v.AmountMicros {
		n, err := costAmountMicros(c.Amount)
		if err != nil || n != c.ExpectedMicros {
			t.Fatal(c, n, err)
		}
	}
	for _, c := range v.PricingBasis {
		if costPricingBasis(c.Cost) != c.Basis || !reflect.DeepEqual(costQuantitySlots(c.Cost), c.Slots) {
			t.Fatal(c)
		}
	}
	for _, c := range v.SignedBatches {
		batch, err := signProductEventsBody(c.BodyUTF8, c.Secret)
		if err != nil || batch.Body != c.BodyUTF8 || !reflect.DeepEqual(batch.Headers, c.ExpectedHeaders) {
			t.Fatal(batch, err)
		}
		sig, _ := base64.RawURLEncoding.DecodeString(batch.Headers[wire.HeaderEventsSignature])
		pub, _ := base64.RawURLEncoding.DecodeString(c.UsageSigningPublicKey)
		if productEventsSigningDomain+batch.Body != c.SigningInput || hex.EncodeToString(sig) != c.ExpectedSignatureHex || base64.RawURLEncoding.EncodeToString(sig) != c.ExpectedSignatureB64URL || !ed25519.Verify(pub, []byte(c.SigningInput), sig) {
			t.Fatal("signed cost vector mismatch")
		}
	}
	for _, raw := range v.HeaderEncoding.Payloads {
		var payload any
		if err := json.Unmarshal(raw, &payload); err != nil {
			t.Fatal(err)
		}
		b, err := asciiHeaderJSON(payload)
		if err != nil {
			t.Fatal(err)
		}
		for _, unit := range b {
			if unit > 126 {
				t.Fatal("non ASCII")
			}
		}
		var back any
		if err := json.Unmarshal(b, &back); err != nil || !reflect.DeepEqual(back, payload) {
			t.Fatal("header round trip", err)
		}
		mac := hmac.New(sha256.New, []byte(v.HeaderEncoding.Secret))
		mac.Write(b)
		if wire.HMAC(b, v.HeaderEncoding.Secret) != base64.RawURLEncoding.EncodeToString(mac.Sum(nil)) {
			t.Fatal("header signature")
		}
	}
}

func TestPendingCostsRideLaterUsageWithEvents(t *testing.T) {
	c, h := custodyContext()
	warnings := 0
	c.reporter.onWarn = func(string) { warnings++ }
	if err := c.cost("a", smallCost()); err != nil {
		t.Fatal(err)
	}
	if err := c.track("a", nil); err != nil {
		t.Fatal(err)
	}
	if len(h.headers) != 0 {
		t.Fatal("pending analytics stamped")
	}
	if _, err := c.Report(context.Background(), Usage{Meter: "jobs", Values: map[string]int64{"count": 1}}); err != nil {
		t.Fatal(err)
	}
	if err := c.cost("a", costOptions{Amount: ptr("0"), Currency: ptr("USD")}); err != nil {
		t.Fatal(err)
	}
	if err := c.track("b", nil); err != nil {
		t.Fatal(err)
	}
	var p headerPayload
	raw := h.headers[wire.HeaderMetering]
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatal(err)
	}
	if len(p.Costs) != 2 || len(p.Events) != 2 || len(p.Measurements) != 1 || p.CostsVersion != 1 || p.EventsVersion != 1 {
		t.Fatalf("%+v", p)
	}
	if wire.HMAC([]byte(raw), "test-secret") != h.headers[wire.HeaderMeteringSignature] {
		t.Fatal("signature")
	}
	c.Finish()
	if warnings != 0 {
		t.Fatal(warnings)
	}
}

func TestCostLimitsSnapshotAndFailures(t *testing.T) {
	c, h := eventContext()
	q := map[string]float64{"tokens": 1}
	model := "東京😀"
	if err := c.cost("a", costOptions{Quantities: &q, Model: &model}); err != nil {
		t.Fatal(err)
	}
	q["tokens"] = 99
	model = "changed"
	for range 19 {
		if err := c.cost("a", smallCost()); err != nil {
			t.Fatal(err)
		}
	}
	before := h.headers[wire.HeaderMetering]
	requireCostCode(t, c.cost("a", smallCost()), productCostErrorCodeTooManyCosts)
	if before != h.headers[wire.HeaderMetering] || (*c.reporter.costs[0].Quantities)["tokens"] != 1 || *c.reporter.costs[0].Model != "東京😀" {
		t.Fatal("mutated snapshot or failed stamp")
	}
	requireCostCode(t, c.cost("BAD", smallCost()), productCostErrorCodeInvalidCostCategory)
	for _, v := range []float64{math.NaN(), math.Inf(1), -1} {
		opts := smallCost()
		(*opts.Quantities)["tokens"] = v
		requireCostCode(t, c.cost("a", opts), productCostErrorCodeInvalidCostQuantity)
	}
	requireCostCode(t, c.cost("a", costOptions{Amount: ptr("1.0000001"), Currency: ptr("USD")}), productCostErrorCodeInvalidCostAmount)
	requireCostCode(t, (&Context{}).cost("a", smallCost()), productCostErrorCodeInvalidBatch)
	c, h = eventContext()
	c.reporter.secretKey = ""
	requireCostCode(t, c.cost("a", smallCost()), productCostErrorCodeInvalidBatch)
	c.reporter.secretKey = "s"
	if err := c.cost("a", smallCost()); err != nil {
		t.Fatal(err)
	}
	h.open = false
	requireCostCode(t, c.cost("a", smallCost()), productCostErrorCodeInvalidBatch)
	if len(c.reporter.costs) != 1 {
		t.Fatal("failed cost changed aggregate")
	}
}

func TestCostWarningsOnceAndLoggerCannotBreakResponse(t *testing.T) {
	for _, panicLogger := range []bool{false, true} {
		c, _ := custodyContext()
		warnings := 0
		c.reporter.onWarn = func(string) {
			warnings++
			if panicLogger {
				panic("logger failed")
			}
		}
		for range 20 {
			if err := c.cost("a", smallCost()); err != nil {
				t.Fatal(err)
			}
		}
		requireCostCode(t, c.cost("a", smallCost()), productCostErrorCodeTooManyCosts)
		c.ResponseStarted()
		c.ResponseStarted()
		c.Finish()
		if warnings != 1 {
			t.Fatal(warnings)
		}
	}
}

func TestSignAndSendProductCosts(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		var events []productEventInput
		if mixed {
			events = []productEventInput{{Name: "job.done", Customer: "sub_1", trackOptions: trackOptions{DedupeKey: ptr("k")}}}
		}
		opts := signProductEventsOptions{SecretKey: "s", Now: ptr(int64(123)), Costs: []productCostInput{{Category: "inference.tokens", Customer: "sub_1", RequestID: ptr("req_1"), costOptions: costOptions{Amount: ptr("1.23"), Currency: ptr("EUR"), DedupeKey: ptr("k")}}}}
		batch, err := signProductEvents(events, opts)
		if err != nil {
			t.Fatal(err)
		}
		again, err := signProductEvents(events, opts)
		if err != nil || !reflect.DeepEqual(batch, again) {
			t.Fatal("unstable batch", err)
		}
		id, _ := deriveProductCostID("inference.tokens", "k")
		expected := fmt.Sprintf(`{"eventsVersion":1,"events":[],"issuedAt":123,"costsVersion":1,"costs":[{"id":%q,"category":"inference.tokens","amount":"1.23","currency":"EUR","customer":"sub_1","requestId":"req_1"}]}`, id)
		if !mixed && batch.Body != expected {
			t.Fatalf("body bytes %s", batch.Body)
		}
		client := &http.Client{Transport: eventTransport(func(r *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(r.Body)
			if string(body) != batch.Body {
				t.Fatal("body changed")
			}
			return &http.Response{StatusCode: 202, Body: io.NopCloser(strings.NewReader(`{"accepted":0,"rejected":[],"quarantined":0,"costs":{"accepted":1,"rejected":[{"index":0,"code":"invalid_cost_amount","message":"bad"}]}}`))}, nil
		})}
		result, err := sendProductEvents(context.Background(), batch, "https://gateway.test", client)
		if err != nil || result.Costs == nil || result.Costs.Accepted != 1 || len(result.Costs.Rejected) != 1 {
			t.Fatal(result, err)
		}
	}
}

func TestCostByteBoundariesThroughContext(t *testing.T) {
	b, err := os.ReadFile("testdata/product-costs.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Cases []struct {
			Name  string
			Input json.RawMessage
		}
	}
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	for _, vector := range v.Cases {
		if vector.Name != "bytes-4096" && vector.Name != "bytes-4097" {
			continue
		}
		t.Run(vector.Name, func(t *testing.T) {
			c, h := eventContext()
			var input struct{ Costs []productCost }
			if err := json.Unmarshal(vector.Input, &input); err != nil {
				t.Fatal(err)
			}
			var lastErr error
			for _, cost := range input.Costs {
				lastErr = c.cost(cost.Category, costOptions{Provider: cost.Provider, Model: cost.Model, Quantities: cost.Quantities, Amount: cost.Amount, Currency: cost.Currency, At: cost.At})
				if lastErr != nil {
					break
				}
			}
			if vector.Name == "bytes-4097" {
				requireCostCode(t, lastErr, productCostErrorCodeCostsTooLarge)
				return
			}
			if lastErr != nil {
				t.Fatal(lastErr)
			}
			var payload headerPayload
			if err := json.Unmarshal([]byte(h.headers[wire.HeaderMetering]), &payload); err != nil {
				t.Fatal(err)
			}
			bytes, err := eventJSON(payload.Costs)
			if err != nil || len(bytes) != 4096 {
				t.Fatalf("bytes=%d %v", len(bytes), err)
			}
		})
	}
}

func TestCostBatchLimitsAndResponseValidation(t *testing.T) {
	costs := make([]productCostInput, productCostBatchCount)
	for i := range costs {
		costs[i] = productCostInput{Category: "a", Customer: "sub_1", costOptions: smallCost()}
	}
	opts := signProductEventsOptions{SecretKey: "s", Costs: costs}
	if _, err := signProductEvents(nil, opts); err != nil {
		t.Fatal(err)
	}
	opts.Costs = append(costs, costs[0])
	_, err := signProductEvents(nil, opts)
	requireCostCode(t, err, productCostErrorCodeTooManyCosts)
	for _, input := range []struct {
		cost productCostInput
		code productCostErrorCode
	}{
		{productCostInput{Category: "a", costOptions: smallCost()}, productCostErrorCodeMissingCustomer},
		{productCostInput{Category: "a", Customer: "sub_1", RequestID: ptr(strings.Repeat("😀", 65)), costOptions: smallCost()}, productCostErrorCodeInvalidBatch},
	} {
		opts.Costs = []productCostInput{input.cost}
		_, err := signProductEvents(nil, opts)
		requireCostCode(t, err, input.code)
	}
	for _, block := range []string{`null`, `{}`, `{"accepted":-1,"rejected":[]}`, `{"accepted":9007199254740992,"rejected":[]}`, `{"accepted":0,"rejected":null}`, `{"accepted":0,"rejected":[{"index":0,"code":"unknown","message":"bad"}]}`, `{"accepted":0,"rejected":[{"index":0,"code":"invalid_cost_amount"}]}`, `{"accepted":0,"rejected":[],"extra":0}`} {
		err := validateEventsResponse([]byte(`{"accepted":0,"rejected":[],"quarantined":0,"costs":` + block + `}`))
		requireEventCode(t, err, productEventErrorCodeInvalidBatch)
	}
	opts.Costs = []productCostInput{}
	batch, err := signProductEvents(nil, opts)
	if err != nil || !strings.Contains(batch.Body, `"costsVersion":1,"costs":[]`) {
		t.Fatal("explicit empty costs", batch, err)
	}
}

func TestCostWireRejectsNullQuantities(t *testing.T) {
	for _, value := range []string{`null`, `"1"`, `true`, `[]`, `{}`} {
		err := checkCostJSON(json.RawMessage(`{"id":"00000000000000000000000000","category":"a","quantities":{"tokens":`+value+`}}`), false)
		requireCostCode(t, err, productCostErrorCodeInvalidCostQuantity)
	}
}
