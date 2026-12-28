package backend

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/farther-shore/backend-go/internal/wire"
)

// checkProductCosts verifies the signed cost and usage adapter round trip.
func checkProductCosts(t testing.TB, h http.Header, secret string) {
	t.Helper()
	raw := h.Get(wire.HeaderMetering)
	if h.Get(wire.HeaderMeteringSignature) != wire.HMAC([]byte(raw), secret) {
		t.Fatal("product costs: signature mismatch")
	}
	for _, b := range []byte(raw) {
		if b > 126 {
			t.Fatal("product costs: non-ASCII metering header")
		}
	}
	var p struct {
		CostsVersion int               `json:"costsVersion"`
		Costs        []productCost     `json:"costs"`
		RawDimsUnits map[string]int64  `json:"rawDimsUnits"`
		Measurements []json.RawMessage `json:"measurements"`
	}
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatal(err)
	}
	if p.CostsVersion != productCostsVersion || len(p.Costs) != 2 || p.Costs[0].Model == nil || *p.Costs[0].Model != "東京 modèle 😀" || p.Costs[1].Amount == nil || *p.Costs[1].Amount != "1.25" || p.RawDimsUnits["calls"] != 1 || p.Costs[0].Customer != "" || len(p.Measurements) != 1 {
		t.Fatalf("unexpected costs payload: %s", raw)
	}
}

// recordProductCosts records a cost before the request's usage.
func recordProductCosts(t testing.TB, c *Context) {
	t.Helper()
	model := "東京 modèle 😀"
	q := map[string]float64{"tokens": 3}
	if err := c.cost("inference.tokens", costOptions{Model: &model, Quantities: &q}); err != nil {
		t.Fatal(err)
	}
}

// recordProductAmount appends a monetary cost after the usage is stamped.
func recordProductAmount(t testing.TB, c *Context) {
	t.Helper()
	amount, currency := "1.25", "EUR"
	if err := c.cost("inference.tokens", costOptions{Amount: &amount, Currency: &currency}); err != nil {
		t.Fatal(err)
	}
}
