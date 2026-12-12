package backend

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/farther-shore/backend-go/internal/wire"
)

// checkProductEvents verifies signed analytics and measurements survived an adapter response.
// It is a test assertion for applications using track alongside Report.
func checkProductEvents(t testing.TB, header http.Header, secret string) {
	t.Helper()
	raw := header.Get(wire.HeaderMetering)
	if header.Get(wire.HeaderMeteringSignature) != wire.HMAC([]byte(raw), secret) {
		t.Fatal("product events: signature mismatch")
	}
	for _, b := range []byte(raw) {
		if b > 126 {
			t.Fatal("product events: non-ASCII metering header")
		}
	}
	var payload struct {
		EventsVersion int               `json:"eventsVersion"`
		Events        []productEvent    `json:"events"`
		Measurements  []json.RawMessage `json:"measurements"`
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.EventsVersion != productEventsVersion || len(payload.Events) != 1 || payload.Events[0].Name != "report.exported" || payload.Events[0].Properties["label"] != "東京😀" || len(payload.Measurements) != 1 {
		t.Fatalf("product events: unexpected payload %s", raw)
	}
}

// checkProductCosts verifies the signed cost, event and usage adapter round trip.
func checkProductCosts(t testing.TB, h http.Header, secret string) {
	t.Helper()
	checkProductEvents(t, h, secret)
	raw := h.Get(wire.HeaderMetering)
	var p struct {
		CostsVersion int              `json:"costsVersion"`
		Costs        []productCost    `json:"costs"`
		RawDimsUnits map[string]int64 `json:"rawDimsUnits"`
	}
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatal(err)
	}
	if p.CostsVersion != productCostsVersion || len(p.Costs) != 2 || p.Costs[0].Model == nil || *p.Costs[0].Model != "東京 modèle 😀" || p.Costs[1].Amount == nil || *p.Costs[1].Amount != "1.25" || p.RawDimsUnits["calls"] != 1 || p.Costs[0].Customer != "" {
		t.Fatalf("unexpected costs payload: %s", raw)
	}
}

// recordProductCosts exercises pending costs, usage, events and a later cost on one request.
func recordProductCosts(t testing.TB, c *Context) {
	t.Helper()
	model := "東京 modèle 😀"
	q := map[string]float64{"tokens": 3}
	if err := c.cost("inference.tokens", costOptions{Model: &model, Quantities: &q}); err != nil {
		t.Fatal(err)
	}
}

// recordProductAmount appends a monetary cost after a usage and event stamp.
func recordProductAmount(t testing.TB, c *Context) {
	t.Helper()
	amount, currency := "1.25", "EUR"
	if err := c.cost("inference.tokens", costOptions{Amount: &amount, Currency: &currency}); err != nil {
		t.Fatal(err)
	}
}
