package backend_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	backend "github.com/farther-shore/backend-go"
	"github.com/farther-shore/backend-go/backendtest"
)

func TestClientCanBeLimitedToSomeEnvironments(t *testing.T) {
	previews := []backendtest.PlatformOption{
		backendtest.WithPreviewBranch("env_1", "pr-41", "feature/checkout"),
		backendtest.WithPreviewBranch("env_2", "pr-42", "feature/search"),
	}
	const production, first, second = "", "env_1", "env_2"
	cases := []struct {
		name     string
		platform []backendtest.PlatformOption
		limit    []backend.EnvironmentSelector
		accepted map[string]bool
	}{
		{name: "no limit serves everything the key serves",
			accepted: map[string]bool{production: true, first: true, second: true}},
		{name: "production only", limit: []backend.EnvironmentSelector{backend.Production()},
			accepted: map[string]bool{production: true}},
		{name: "one preview by slug", limit: []backend.EnvironmentSelector{backend.Preview("pr-41")},
			accepted: map[string]bool{first: true}},
		{name: "one preview by id", limit: []backend.EnvironmentSelector{backend.Preview("env_2")},
			accepted: map[string]bool{second: true}},
		{name: "a preview named production is not production",
			limit: []backend.EnvironmentSelector{backend.Preview("production")}, accepted: map[string]bool{}},
		{name: "every preview", limit: []backend.EnvironmentSelector{backend.AllPreviews()},
			accepted: map[string]bool{first: true, second: true}},
		{name: "production and one preview",
			limit:    []backend.EnvironmentSelector{backend.Production(), backend.Preview("pr-42")},
			accepted: map[string]bool{production: true, second: true}},
		{name: "a preview that does not exist matches nothing",
			limit: []backend.EnvironmentSelector{backend.Preview("pr-99")}, accepted: map[string]bool{}},
		{name: "the limit cannot widen a production-only key",
			platform: []backendtest.PlatformOption{backendtest.ProductionOnly()},
			limit:    []backend.EnvironmentSelector{backend.Production(), backend.AllPreviews()},
			accepted: map[string]bool{production: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			platform := backendtest.NewPlatform(t, append(append([]backendtest.PlatformOption{}, previews...), tc.platform...)...)
			var options []backend.Option
			if tc.limit != nil {
				options = append(options, backend.WithEnvironments(tc.limit...))
			}
			var handled, delivered int
			options = append(options, backend.WithLogger(discard),
				backend.WithWebhookHandler(backend.WebhookEventTypeCustomerCreated,
					func(context.Context, *backend.WebhookEvent) error { delivered++; return nil }))
			fs := platform.Client(options...)
			handler := fs.Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { handled++ }))

			for _, id := range []string{production, first, second} {
				want := tc.accepted[id]

				req := httptest.NewRequest("GET", "/v1/widgets", nil)
				var sign []backendtest.SignOption
				if id != production {
					sign = append(sign, backendtest.Environment(id))
				}
				platform.Sign(req, sign...)
				handled = 0
				recorder := httptest.NewRecorder()
				handler.ServeHTTP(recorder, req)
				refused := recorder.Code == http.StatusUnauthorized && strings.Contains(recorder.Body.String(), `"environment_mismatch"`)
				if want != (handled == 1) || want == refused {
					t.Errorf("request in %q: handled=%d, answer %d %s; want accepted=%v", id, handled, recorder.Code, recorder.Body, want)
				}

				var send []backendtest.WebhookOption
				if id != production {
					send = append(send, backendtest.WebhookEnvironment(id))
				}
				delivered = 0
				recorder = httptest.NewRecorder()
				handler.ServeHTTP(recorder, platform.Webhook(backend.WebhookEventTypeCustomerCreated,
					map[string]any{"customerId": "cus_1", "createdAt": "2026-11-30T00:00:00Z"}, send...))
				refused = recorder.Code == http.StatusUnauthorized && strings.Contains(recorder.Body.String(), string(backend.ErrorCodeEnvironmentMismatch))
				if want != (delivered == 1) || want == refused {
					t.Errorf("webhook in %q: delivered=%d, answer %d %s; want accepted=%v", id, delivered, recorder.Code, recorder.Body, want)
				}
			}
		})
	}
}

// A live preview is matched by what the platform calls it now, for webhooks
// as for requests, even when an event signed earlier carries its old slug. An
// environment that no longer exists is matched by the event's own label.
func TestWebhooksMatchAnEnvironmentByItsCurrentName(t *testing.T) {
	deliver := func(t *testing.T, limit backend.EnvironmentSelector, mutate func(map[string]any)) int {
		t.Helper()
		platform := backendtest.NewPlatform(t, backendtest.WithPreviewBranch("env_1", "renamed", "feature/checkout"))
		fs := platform.Client(backend.WithEnvironments(limit), backend.WithLogger(discard),
			backend.WithWebhookHandler(backend.WebhookEventTypeCustomerCreated,
				func(context.Context, *backend.WebhookEvent) error { return nil }))
		req := platform.Webhook(backend.WebhookEventTypeCustomerCreated,
			map[string]any{"customerId": "cus_1", "createdAt": "2026-11-30T00:00:00Z"},
			backendtest.WebhookEnvironment("env_1"), backendtest.WebhookEnvelope(mutate))
		recorder := httptest.NewRecorder()
		fs.Middleware(http.NotFoundHandler()).ServeHTTP(recorder, req)
		return recorder.Code
	}
	oldSlug := func(envelope map[string]any) {
		label := envelope["environment"].(map[string]any)
		label["slug"], label["name"] = "pr-41", "pr-41"
	}
	gone := func(envelope map[string]any) {
		envelope["environmentId"] = "env_gone"
		label := envelope["environment"].(map[string]any)
		label["id"], label["slug"], label["name"], label["branch"] = "env_gone", "pr-7", "pr-7", "feature/old"
	}
	for name, tc := range map[string]struct {
		limit  backend.EnvironmentSelector
		mutate func(map[string]any)
		want   int
	}{
		"renamed, limit names the current slug": {backend.Preview("renamed"), oldSlug, 200},
		"renamed, limit names the old slug":     {backend.Preview("pr-41"), oldSlug, 401},
		"renamed, limit names the id":           {backend.Preview("env_1"), oldSlug, 200},
		"gone, limit names the event's slug":    {backend.Preview("pr-7"), gone, 200},
		"gone, every preview":                   {backend.AllPreviews(), gone, 200},
		"gone, production only":                 {backend.Production(), gone, 401},
	} {
		if got := deliver(t, tc.limit, tc.mutate); got != tc.want {
			t.Errorf("%s: status %d, want %d", name, got, tc.want)
		}
	}
}

func TestAnEnvironmentLimitThatSelectsNothingIsRefusedAtStartup(t *testing.T) {
	for name, option := range map[string]backend.Option{
		"no selectors":             backend.WithEnvironments(),
		"a preview with no name":   backend.WithEnvironments(backend.Production(), backend.Preview("")),
		"a selector never created": backend.WithEnvironments(backend.EnvironmentSelector{}),
	} {
		_, err := backend.New(backend.WithSecretKey(backendtest.SecretKey), option)
		var refused *backend.Error
		if !errors.As(err, &refused) || refused.Code != backend.ErrorCodeInvalidConfiguration {
			t.Errorf("%s: New returned %v; want %s", name, err, backend.ErrorCodeInvalidConfiguration)
		}
	}
}
