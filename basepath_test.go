package backend_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	backend "github.com/farther-shore/backend-go"
	"github.com/farther-shore/backend-go/backendtest"
	"github.com/farther-shore/backend-go/internal/wire"
)

func TestPublicPath(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	for _, tc := range []struct{ base, path, want string }{
		{"/api", "/api/v1/widgets", "/v1/widgets"},
		{"/api", "/api/", "/"},
		{"/api", "/api", "/"},
		{"/api", "/v1/widgets", "/v1/widgets"},
		{"/api", "/apiary/v1", "/apiary/v1"},
		{"/api", "/api/api/v1", "/api/v1"},
		{"/api", "/v1/api/x", "/v1/api/x"},
		{"/caf%C3%A9", "/caf%C3%A9/v1/x", "/v1/x"},
		{"/compute/v1/api", "/compute/v1/api/v1/x", "/v1/x"},
	} {
		if got := platform.Client(backend.WithBasePath(tc.base)).PublicPath(tc.path); got != tc.want {
			t.Errorf("%s under %s = %s, want %s", tc.path, tc.base, got, tc.want)
		}
	}
	if got := platform.Client().PublicPath("/api/v1"); got != "/api/v1" {
		t.Errorf("without a base path /api/v1 became %s", got)
	}
}

func TestWithBasePathRefusesWhatIsNotAPath(t *testing.T) {
	for _, base := range []string{"", "/", "api", "/api/", "//api", "/a//b", "/api?x", "/api#x", "/api ", "/../api", "/api/.", "https://example.com/api",
		"/café", "/a\u00a0b", "/a\x7fb", "/a\x00b", "/\xff"} {
		_, err := backend.New(backend.WithSecretKey(backendtest.SecretKey), backend.WithBasePath(base))
		var refused *backend.Error
		if !errors.As(err, &refused) || refused.Code != backend.ErrorCodeInvalidConfiguration {
			t.Errorf("WithBasePath(%q) = %v, want invalid_configuration", base, err)
		}
	}
	if _, err := backend.New(backend.WithSecretKey(backendtest.SecretKey), backend.WithBasePath("/.internal/api")); err != nil {
		t.Errorf("a segment that only starts with a dot was refused: %v", err)
	}
}

func TestWithBasePathSaysToEncodeThePath(t *testing.T) {
	_, err := backend.New(backend.WithSecretKey(backendtest.SecretKey), backend.WithBasePath("/café"))
	if err == nil || !strings.Contains(err.Error(), "percent-encoded") {
		t.Errorf("err = %v, want it to say how to write the path", err)
	}
}

// underBase is a request signed for the public path that arrives under /api.
func underBase(platform *backendtest.Platform) *http.Request {
	r := httptest.NewRequest("POST", "/v1/widgets", nil)
	platform.Sign(r, caller)
	arrived := httptest.NewRequest("POST", "/api/v1/widgets", nil)
	arrived.Header = r.Header
	return arrived
}

func TestBasePathIsNotPartOfTheSignature(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	if code, _ := verify(t, platform.Client(), underBase(platform)); code != string(backend.ErrorCodeBadSignature) {
		t.Errorf("without WithBasePath the request got %q, want bad_signature", code)
	}

	seen := ""
	recorder := httptest.NewRecorder()
	platform.Client(backend.WithBasePath("/api")).Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.URL.Path
		if _, err := backend.FromContext(r.Context()).Report(r.Context(), backend.Usage{Meter: "widgets", Values: map[string]int64{"widgets": 1}}); err != nil {
			t.Error(err)
		}
	})).ServeHTTP(recorder, underBase(platform))
	if recorder.Code != http.StatusOK || seen != "/api/v1/widgets" {
		t.Fatalf("got %d %s; the handler saw %q", recorder.Code, recorder.Body, seen)
	}
	var report struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal([]byte(recorder.Header().Get(wire.HeaderMetering)), &report); err != nil {
		t.Fatal(err)
	}
	if report.Path != "/v1/widgets" {
		t.Errorf("usage was reported for %q, want the path the customer called", report.Path)
	}

	stripped := httptest.NewRequest("POST", "/v1/widgets", nil)
	platform.Sign(stripped, caller)
	if code, _ := verify(t, platform.Client(backend.WithBasePath("/api")), stripped); code != "" {
		t.Errorf("a request whose prefix the host removed was refused: %s", code)
	}
}

func TestWebhooksArriveUnderTheBasePath(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	handled := ""
	fs := platform.Client(backend.WithBasePath("/api"), backend.WithWebhookHandler(backend.WebhookEventTypePaymentFailed,
		func(_ context.Context, event *backend.WebhookEvent) error {
			handled = event.ID
			return nil
		}))
	delivery := platform.Webhook(backend.WebhookEventTypePaymentFailed, map[string]any{"invoiceId": "in_1"}, backendtest.WebhookID("evt_base"))
	delivery.URL.Path = "/api" + backend.WebhookPath
	delivery.RequestURI = delivery.URL.Path
	recorder := httptest.NewRecorder()
	fs.Middleware(http.NotFoundHandler()).ServeHTTP(recorder, delivery)
	if recorder.Code != http.StatusOK || handled != "evt_base" {
		t.Errorf("got %d %s, handled %q", recorder.Code, recorder.Body, handled)
	}
}

func TestRoutesAreComparedWithoutTheBasePath(t *testing.T) {
	spy := &routeSpy{told: map[string][]map[string]any{}}
	spy.platform = backendtest.NewPlatform(t)
	spy.change = func(configuration map[string]any) {
		configuration["lock"] = map[string]any{
			"surfaceHash": backend.SurfaceHash(backend.Route{Method: http.MethodPost, Path: "/v1/widgets"}), "lockVersion": 4,
		}
	}
	fs := spy.platform.Client(backend.WithBasePath("/api"), backend.WithHTTPClient(&http.Client{Transport: spy}))
	report, err := fs.ReadyWithRoutes(context.Background(), backend.Route{Method: http.MethodPost, Path: "/api/v1/widgets"})
	if err != nil || !report.InSync {
		t.Errorf("report = %+v, %v; want in sync", report, err)
	}
}
