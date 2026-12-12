package backend

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestProductEventsHTTPRoundTrip(t *testing.T) {
	client, req, _ := legacyFixture(t)
	handler := client.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := FromContext(r.Context())
		if err := c.track("report.exported", eventProps{"label": "東京😀"}); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Report(r.Context(), Usage{Meter: "calls", Values: map[string]int64{"calls": 1}}); err != nil {
			t.Fatal(err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	checkProductEvents(t, rec.Header(), "fsrt_test_legacy")
}
