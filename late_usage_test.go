package backend_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	backend "github.com/farther-shore/backend-go"
	"github.com/farther-shore/backend-go/backendtest"
	"github.com/farther-shore/backend-go/internal/wire"
)

// lateUsageBody runs one request, signed as signed, through a handler that
// reports after its response has started, and returns the body the platform
// received.
func lateUsageBody(t *testing.T, signed ...backendtest.SignOption) string {
	t.Helper()
	platform := backendtest.NewPlatform(t)
	platform.AddRoute("route_jobs")
	var mu sync.Mutex
	var bodies []string
	fs := platform.Client(backend.WithHTTPClient(&http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != wire.BootstrapPath {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			mu.Lock()
			bodies = append(bodies, string(body))
			mu.Unlock()
		}
		return platform.HTTPClient().Transport.RoundTrip(r)
	})}))
	handler := fs.Handler(func(c *backend.Context, w http.ResponseWriter, r *http.Request) error {
		w.WriteHeader(http.StatusOK)
		result, err := c.Report(r.Context(), jobUsage)
		if err != nil || result.Transport != backend.TransportPostStream {
			t.Errorf("reported by %q: %v", result.Transport, err)
		}
		return nil
	})
	req := newRequest("POST", "/v1/jobs", "")
	platform.Sign(req, signed...)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status %d: %s", recorder.Code, recorder.Body)
	}
	if err := fs.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	// The test platform refuses a field the real one does not take.
	if len(bodies) != 1 || len(platform.Reports()) != 1 {
		t.Fatalf("sent %q, the platform recorded %d reports; want one of each", bodies, len(platform.Reports()))
	}
	return bodies[0]
}

// Usage reported after the response has started names the customer and the
// route beside the subscription, so analytics counts it for them as it counts
// usage on the response. They follow the meters, as in every backend SDK.
func TestLateUsageNamesItsCustomerAndRoute(t *testing.T) {
	body := lateUsageBody(t, backendtest.Member("org_1", "mem_1"), backendtest.Route("route_jobs"))
	var sent map[string]any
	if err := json.Unmarshal([]byte(body), &sent); err != nil {
		t.Fatal(err)
	}
	if sent["subscriberId"] != "org_1" || sent["routeId"] != "route_jobs" {
		t.Errorf("customer %v, route %v in %s", sent["subscriberId"], sent["routeId"], body)
	}
	const order = `"meters":{"jobs":1},"subscriberId":"org_1","routeId":"route_jobs","compiledPlanId":"`
	if !strings.Contains(body, order) {
		t.Errorf("body %s; want the fields in the order %s", body, order)
	}
	at, err := time.Parse(time.RFC3339, fmt.Sprint(sent["occurredAt"]))
	if err != nil || time.Since(at).Abs() > time.Minute {
		t.Errorf("reported at %v (%v); want now", sent["occurredAt"], err)
	}
}
