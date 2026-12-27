package backend_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"testing"

	backend "github.com/farther-shore/backend-go"
	"github.com/farther-shore/backend-go/backendtest"
	"github.com/farther-shore/backend-go/internal/wire"
)

// routeSpy records what a client tells the platform about its routes, and
// serves a configuration with the given routes and surface hash.
type routeSpy struct {
	bootstrapSpy
	told map[string][]map[string]any
	fail string
}

func (s *routeSpy) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path != wire.HealthPath && r.URL.Path != wire.DriftPath {
		return s.bootstrapSpy.RoundTrip(r)
	}
	sent, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	var body map[string]any
	if err := json.Unmarshal(sent, &body); err != nil {
		return nil, err
	}
	s.told[r.URL.Path] = append(s.told[r.URL.Path], body)
	status := http.StatusOK
	if r.URL.Path == s.fail {
		status = http.StatusServiceUnavailable
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
}

func TestReadyWithRoutes(t *testing.T) {
	type declared = map[string]any
	widgets := declared{"id": "rt_1", "method": "post", "path": "/v1/widgets"}
	pending := declared{"id": "rt_2", "method": "GET", "path": "/v1/widgets/{id}", "pending": true}
	missing := declared{"id": "rt_3", "method": "GET", "path": "/v1/reports", "pending": true}
	served := []backend.Route{{Method: http.MethodPost, Path: "/v1/widgets"}, {Method: http.MethodGet, Path: "/v1/widgets/:id"}}

	for name, tc := range map[string]struct {
		routes         []declared
		inSync         bool
		fail           string
		want           backend.RouteReport
		failed         bool
		confirms, told int
	}{
		"in sync":                       {routes: []declared{widgets}, inSync: true, want: backend.RouteReport{InSync: true}},
		"in sync, one waiting":          {routes: []declared{widgets, pending}, inSync: true, confirms: 1, want: backend.RouteReport{InSync: true, ConfirmedRouteIDs: []string{"rt_2"}}},
		"different":                     {routes: []declared{widgets}, told: 1, want: backend.RouteReport{ReportedDrift: true}},
		"different, one waiting":        {routes: []declared{pending, missing}, told: 1, confirms: 1, want: backend.RouteReport{ReportedDrift: true, ConfirmedRouteIDs: []string{"rt_2"}}},
		"the difference cannot be told": {routes: []declared{widgets}, told: 1, fail: wire.DriftPath, failed: true},
		"nothing can be confirmed":      {routes: []declared{pending}, confirms: 1, fail: wire.HealthPath, failed: true},
	} {
		t.Run(name, func(t *testing.T) {
			spy := &routeSpy{told: map[string][]map[string]any{}, fail: tc.fail}
			spy.platform = backendtest.NewPlatform(t)
			hash := "sha256:other"
			if tc.inSync {
				hash = backend.SurfaceHash(served...)
			}
			spy.change = func(configuration map[string]any) {
				configuration["routes"] = tc.routes
				configuration["lock"] = map[string]any{"surfaceHash": hash, "lockVersion": 4}
			}
			fs := spy.platform.Client(backend.WithHTTPClient(&http.Client{Transport: spy}))
			got, err := fs.ReadyWithRoutes(context.Background(), served...)
			if err != nil {
				t.Fatal(err)
			}
			if (got.ReportError != nil) != tc.failed {
				t.Errorf("ReportError = %v, want an error: %v", got.ReportError, tc.failed)
			}
			if got.InSync != tc.want.InSync || got.ReportedDrift != tc.want.ReportedDrift || !slices.Equal(got.ConfirmedRouteIDs, tc.want.ConfirmedRouteIDs) {
				t.Errorf("report = %+v, want %+v", got, tc.want)
			}
			if !fs.IsReady() {
				t.Error("the client is not ready")
			}

			var confirms []map[string]any
			ready := 0
			for _, body := range spy.told[wire.HealthPath] {
				if body["status"] == wire.HealthReady {
					ready++
					continue
				}
				confirms = append(confirms, body)
			}
			if ready != 1 || len(confirms) != tc.confirms || len(spy.told[wire.DriftPath]) != tc.told {
				t.Fatalf("told the platform %v", spy.told)
			}
			if tc.confirms == 1 {
				checkJSON(t, confirms[0], `{"backendId":"be_test","lockVersion":4,"servedRouteIds":["rt_2"]}`)
			}
			if tc.told == 1 {
				checkJSON(t, spy.told[wire.DriftPath][0], `{"backendId":"be_test","lockVersion":4,"reflectedSurfaceHash":"`+backend.SurfaceHash(served...)+
					`","routes":[{"method":"POST","path":"/v1/widgets"},{"method":"GET","path":"/v1/widgets/{id}"}]}`)
			}
		})
	}
}

func checkJSON(t *testing.T, got map[string]any, want string) {
	t.Helper()
	var wanted map[string]any
	if err := json.Unmarshal([]byte(want), &wanted); err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(got)
	b, _ := json.Marshal(wanted)
	if string(a) != string(b) {
		t.Errorf("sent %s, want %s", a, b)
	}
}

func TestReadyWithRoutesFailsWithoutAConfiguration(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	report, err := platform.Client(backend.WithSecretKey("fsrt_test_unknown")).ReadyWithRoutes(context.Background())
	if report != nil || !isCode(err, backend.ErrorCodeInvalidToken) {
		t.Errorf("got %+v, %v", report, err)
	}
}
