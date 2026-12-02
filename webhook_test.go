package backend_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	backend "github.com/farther-shore/backend-go"
	"github.com/farther-shore/backend-go/backendtest"
)

// deliver serves one webhook delivery through the middleware and returns the
// status and the decoded JSON body.
func deliver(t *testing.T, fs *backend.Client, req *http.Request) (int, map[string]any) {
	t.Helper()
	recorder := httptest.NewRecorder()
	fs.Middleware(http.NotFoundHandler()).ServeHTTP(recorder, req)
	var body map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("response is not JSON: %d %q", recorder.Code, recorder.Body)
	}
	return recorder.Code, body
}

func TestWebhookIsVerifiedAndHandled(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	var got *backend.WebhookEvent
	fs := platform.Client(backend.WithWebhookHandler(backend.WebhookEventTypeSubscriptionCanceled,
		func(_ context.Context, event *backend.WebhookEvent) error {
			got = event
			return nil
		}))

	req := platform.Webhook(backend.WebhookEventTypeSubscriptionCanceled,
		map[string]any{"subscriptionId": "sub_1", "reason": "customer_request"},
		backendtest.WebhookID("evt_1"))
	status, body := deliver(t, fs, req)

	if status != 200 || body["ok"] != true || body["kind"] != string(backend.WebhookOutcomeHandled) || body["id"] != "evt_1" {
		t.Fatalf("response = %d %v", status, body)
	}
	if got == nil {
		t.Fatal("the handler did not run")
	}
	var data backend.SubscriptionData
	if err := got.Decode(&data); err != nil {
		t.Fatal(err)
	}
	if got.ID != "evt_1" || got.Type != backend.WebhookEventTypeSubscriptionCanceled || got.BusinessID != backendtest.BusinessID ||
		!got.Environment.IsProduction || data.SubscriptionID != "sub_1" || data.Reason != "customer_request" ||
		time.Since(got.SignedAt) > time.Minute {
		t.Errorf("event = %+v, data = %+v", got, data)
	}
}

func TestWebhookRefusals(t *testing.T) {
	data := map[string]any{"subscriptionId": "sub_1"}
	cases := []struct {
		name   string
		build  func(p *backendtest.Platform) *http.Request
		status int
		code   string
	}{
		{"wrong method", func(p *backendtest.Platform) *http.Request {
			return httptest.NewRequest("GET", backend.WebhookPath, nil)
		}, 405, string(backend.ErrorCodeMethodNotAllowed)},
		{"unsigned", func(p *backendtest.Platform) *http.Request {
			return httptest.NewRequest("POST", backend.WebhookPath, strings.NewReader(`{}`))
		}, 400, string(backend.WebhookVerificationReasonMissingHeaders)},
		{"signed with another secret", func(p *backendtest.Platform) *http.Request {
			return p.Webhook(backend.WebhookEventTypeSubscriptionCanceled, data, backendtest.WebhookSecret("fswh_b3RoZXItc2VjcmV0"))
		}, 401, string(backend.WebhookVerificationReasonNoMatchingSignature)},
		{"body changed after signing", func(p *backendtest.Platform) *http.Request {
			req := p.Webhook(backend.WebhookEventTypeSubscriptionCanceled, data)
			body, _ := io.ReadAll(req.Body)
			req.Body = io.NopCloser(bytes.NewReader(bytes.Replace(body, []byte("sub_1"), []byte("sub_2"), 1)))
			return req
		}, 401, string(backend.WebhookVerificationReasonNoMatchingSignature)},
		{"signed ten minutes ago", func(p *backendtest.Platform) *http.Request {
			return p.Webhook(backend.WebhookEventTypeSubscriptionCanceled, data, backendtest.WebhookAt(time.Now().Add(-10*time.Minute)))
		}, 401, string(backend.WebhookVerificationReasonTimestampOutOfTolerance)},
		{"for another business", func(p *backendtest.Platform) *http.Request {
			return p.Webhook(backend.WebhookEventTypeSubscriptionCanceled, data, backendtest.WebhookBusiness("biz_other"))
		}, 401, string(backend.ErrorCodeBusinessMismatch)},
		{"a field of the wrong type", func(p *backendtest.Platform) *http.Request {
			return p.Webhook(backend.WebhookEventTypeSubscriptionCanceled, map[string]any{"subscriptionId": 7})
		}, 400, string(backend.ErrorCodeInvalidEnvelope)},
		{"data is not an object", func(p *backendtest.Platform) *http.Request {
			return p.Webhook(backend.WebhookEventTypeSubscriptionCanceled, "nope")
		}, 400, string(backend.ErrorCodeInvalidEnvelope)},
		{"signed id differs from the event id", func(p *backendtest.Platform) *http.Request {
			req := p.Webhook(backend.WebhookEventTypeSubscriptionCanceled, data, backendtest.WebhookID("evt_body"))
			body, _ := io.ReadAll(req.Body)
			req.Body = io.NopCloser(bytes.NewReader(body))
			backendtest.SignWebhook(req, p.WebhookSecret(), "evt_header", time.Now(), body)
			return req
		}, 400, string(backend.ErrorCodeInvalidEnvelope)},
		{"too large", func(p *backendtest.Platform) *http.Request {
			return httptest.NewRequest("POST", backend.WebhookPath, strings.NewReader(strings.Repeat("x", backend.MaxWebhookBodyBytes+1)))
		}, 413, string(backend.ErrorCodePayloadTooLarge)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			platform := backendtest.NewPlatform(t)
			ran := false
			fs := platform.Client(backend.WithWebhookHandler(backend.WebhookEventTypeSubscriptionCanceled,
				func(context.Context, *backend.WebhookEvent) error {
					ran = true
					return nil
				}))
			status, body := deliver(t, fs, tc.build(platform))
			if status != tc.status || body["error"] != tc.code {
				t.Errorf("got %d %v, want %d %s", status, body, tc.status, tc.code)
			}
			if ran {
				t.Error("the handler ran for a refused delivery")
			}
		})
	}
}

func TestWebhookWithoutAHandlerIsAcknowledged(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	var unknown []backend.WebhookEventType
	fs := platform.Client(backend.WithUnknownWebhookHandler(func(_ context.Context, event *backend.WebhookEvent) error {
		unknown = append(unknown, event.Type)
		return nil
	}))

	status, body := deliver(t, fs, platform.Webhook(backend.WebhookEventTypePaymentFailed, map[string]any{"invoiceId": "in_1"}))
	if status != 200 || body["kind"] != string(backend.WebhookOutcomeIgnored) {
		t.Errorf("a known event with no handler: %d %v", status, body)
	}
	status, body = deliver(t, fs, platform.Webhook("something.new", map[string]any{"anything": []int{1}}))
	if status != 200 || body["kind"] != string(backend.WebhookOutcomeUnknownType) || len(unknown) != 1 || unknown[0] != "something.new" {
		t.Errorf("an unknown event: %d %v, handler saw %v", status, body, unknown)
	}
}

func TestFailedWebhookHandlerAsksForRedelivery(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	fs := platform.Client(
		backend.WithWebhookHandler(backend.WebhookEventTypePaymentFailed, func(context.Context, *backend.WebhookEvent) error {
			return errors.New("database is down")
		}),
		backend.WithWebhookHandler(backend.WebhookEventTypePaymentSucceeded, func(context.Context, *backend.WebhookEvent) error {
			panic("bug in the handler")
		}),
	)
	for _, eventType := range []backend.WebhookEventType{backend.WebhookEventTypePaymentFailed, backend.WebhookEventTypePaymentSucceeded} {
		status, body := deliver(t, fs, platform.Webhook(eventType, map[string]any{}))
		if status != 500 || body["error"] != string(backend.ErrorCodeHandlerError) || strings.Contains(strings.Join(mapValues(body), " "), "database") {
			t.Errorf("%s: %d %v", eventType, status, body)
		}
	}
}

func mapValues(m map[string]any) []string {
	var values []string
	for _, v := range m {
		if s, ok := v.(string); ok {
			values = append(values, s)
		}
	}
	return values
}

// memoryWebhookStore is the smallest correct WebhookStore.
type memoryWebhookStore struct {
	mu     sync.Mutex
	states map[string]backend.WebhookClaimState
	fail   bool
}

func (s *memoryWebhookStore) Claim(_ context.Context, id string) (backend.WebhookClaim, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail {
		return backend.WebhookClaim{}, errors.New("store offline")
	}
	if state, seen := s.states[id]; seen {
		return backend.WebhookClaim{State: state}, nil
	}
	s.states[id] = backend.WebhookClaimStateInFlight
	return backend.WebhookClaim{State: backend.WebhookClaimStateFresh, Token: "token-" + id}, nil
}

func (s *memoryWebhookStore) Settle(_ context.Context, id, token string, processed bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if token != "token-"+id {
		return errors.New("wrong token")
	}
	if processed {
		s.states[id] = backend.WebhookClaimStateProcessed
	} else {
		delete(s.states, id)
	}
	return nil
}

func TestWebhookStoreStopsARedeliveryFromRunningTwice(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	store := &memoryWebhookStore{states: map[string]backend.WebhookClaimState{}}
	runs, failNext := 0, true
	fs := platform.Client(backend.WithWebhookStore(store),
		backend.WithWebhookHandler(backend.WebhookEventTypeCustomerCreated, func(context.Context, *backend.WebhookEvent) error {
			runs++
			if failNext {
				failNext = false
				return errors.New("try again")
			}
			return nil
		}))
	send := func() (int, map[string]any) {
		return deliver(t, fs, platform.Webhook(backend.WebhookEventTypeCustomerCreated,
			map[string]any{"customerId": "cus_1", "createdAt": "2026-11-30T00:00:00Z"}, backendtest.WebhookID("evt_dup")))
	}

	if status, body := send(); status != 500 {
		t.Fatalf("first delivery: %d %v", status, body)
	}
	if status, body := send(); status != 200 || body["kind"] != string(backend.WebhookOutcomeHandled) {
		t.Fatalf("redelivery after a failure: %d %v", status, body)
	}
	if status, body := send(); status != 200 || body["kind"] != string(backend.WebhookOutcomeDuplicate) {
		t.Fatalf("redelivery after success: %d %v", status, body)
	}
	if runs != 2 {
		t.Errorf("the handler ran %d times, want 2", runs)
	}

	store.fail = true
	if status, body := send(); status != 503 || body["error"] != string(backend.ErrorCodeStoreUnavailable) {
		t.Errorf("with the store offline: %d %v", status, body)
	}
}

func TestWebhookWithExplicitSecrets(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	const secret = "fswh_ZXhwbGljaXQtc2VjcmV0LWZvci10ZXN0cw=="
	handled := 0
	fs := platform.Client(backend.WithWebhookSecrets("fswh_b2xk", secret),
		backend.WithWebhookHandler(backend.WebhookEventTypeWebhookTest, func(context.Context, *backend.WebhookEvent) error {
			handled++
			return nil
		}))
	data := map[string]any{"businessId": backendtest.BusinessID, "sentAt": "2026-11-30T00:00:00Z"}

	if status, body := deliver(t, fs, platform.Webhook(backend.WebhookEventTypeWebhookTest, data, backendtest.WebhookSecret(secret))); status != 200 {
		t.Errorf("signed with the explicit secret: %d %v", status, body)
	}
	if status, _ := deliver(t, fs, platform.Webhook(backend.WebhookEventTypeWebhookTest, data)); status != 401 {
		t.Errorf("signed with the platform's secret instead: %d, want 401", status)
	}
	if handled != 1 {
		t.Errorf("handled %d deliveries, want 1", handled)
	}
}

func TestWebhookEnvironments(t *testing.T) {
	data := map[string]any{"customerId": "cus_1", "createdAt": "2026-11-30T00:00:00Z"}
	cases := []struct {
		name     string
		platform []backendtest.PlatformOption
		env      string
		status   int
		code     string
	}{
		{name: "a preview environment", platform: []backendtest.PlatformOption{backendtest.WithPreview("env_preview")},
			env: "env_preview", status: 200},
		{name: "a preview environment on a production-only key",
			platform: []backendtest.PlatformOption{backendtest.WithPreview("env_preview"), backendtest.ProductionOnly()},
			env:      "env_preview", status: 401, code: string(backend.ErrorCodeEnvironmentMismatch)},
		{name: "a preview environment signed with a production-only signing secret",
			platform: []backendtest.PlatformOption{backendtest.WithPreview("env_preview"), backendtest.ProductionOnlyWebhooks()},
			env:      "env_preview", status: 401, code: string(backend.ErrorCodeEnvironmentMismatch)},
		{name: "production signed with a production-only signing secret",
			platform: []backendtest.PlatformOption{backendtest.ProductionOnlyWebhooks()}, status: 200},
		{name: "an environment that no longer exists, on a key for every environment",
			env: "env_deleted", status: 200},
		{name: "an environment that no longer exists, on a production-only key",
			platform: []backendtest.PlatformOption{backendtest.ProductionOnly()},
			env:      "env_deleted", status: 401, code: string(backend.ErrorCodeEnvironmentMismatch)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			platform := backendtest.NewPlatform(t, tc.platform...)
			var seen *backend.WebhookEvent
			fs := platform.Client(backend.WithWebhookHandler(backend.WebhookEventTypeCustomerCreated,
				func(_ context.Context, event *backend.WebhookEvent) error {
					seen = event
					return nil
				}))
			status, body := deliver(t, fs, platform.Webhook(backend.WebhookEventTypeCustomerCreated, data, backendtest.WebhookEnvironment(tc.env)))
			if status != tc.status || (tc.code != "" && body["error"] != tc.code) {
				t.Fatalf("got %d %v, want %d %s", status, body, tc.status, tc.code)
			}
			if tc.status != 200 {
				if seen != nil {
					t.Error("the handler ran for a refused delivery")
				}
				return
			}
			switch {
			case seen == nil:
				t.Error("the handler did not run")
			case tc.env == "":
				if !seen.Environment.IsProduction {
					t.Errorf("environment = %+v", seen.Environment)
				}
			case seen.Environment.IsProduction || seen.Environment.ID == nil || *seen.Environment.ID != tc.env:
				t.Errorf("environment = %+v", seen.Environment)
			}
		})
	}
}

func TestWebhookEnvelopeMustDescribeItsEnvironmentConsistently(t *testing.T) {
	platform := backendtest.NewPlatform(t, backendtest.WithPreview("env_preview"))
	fs := platform.Client()
	send := func(mutate func(envelope map[string]any)) (int, map[string]any) {
		req := platform.Webhook(backend.WebhookEventTypeCustomerCreated, map[string]any{"customerId": "cus_1"}, backendtest.WebhookID("evt_env"))
		raw, _ := io.ReadAll(req.Body)
		var envelope map[string]any
		_ = json.Unmarshal(raw, &envelope)
		mutate(envelope)
		body, _ := json.Marshal(envelope)
		req.Body = io.NopCloser(bytes.NewReader(body))
		backendtest.SignWebhook(req, platform.WebhookSecret(), "evt_env", time.Now(), body)
		return deliver(t, fs, req)
	}
	label := func(envelope map[string]any) map[string]any { return envelope["environment"].(map[string]any) }

	for name, tc := range map[string]struct {
		mutate func(map[string]any)
		status int
		code   string
	}{
		"untouched": {func(map[string]any) {}, 200, ""},
		"label names another environment than environmentId": {func(e map[string]any) {
			e["environmentId"] = "env_preview"
		}, 400, string(backend.ErrorCodeInvalidEnvelope)},
		"production label claiming to be a preview": {func(e map[string]any) {
			label(e)["kind"] = "preview"
		}, 400, string(backend.ErrorCodeInvalidEnvelope)},
		"label with an extra field": {func(e map[string]any) {
			label(e)["region"] = "x"
		}, 400, string(backend.ErrorCodeInvalidEnvelope)},
		"no environmentId": {func(e map[string]any) { delete(e, "environmentId") }, 400, string(backend.ErrorCodeInvalidEnvelope)},
		"production label carrying the preview's slug": {func(e map[string]any) {
			label(e)["slug"] = "env_preview"
		}, 401, string(backend.ErrorCodeEnvironmentMismatch)},
	} {
		status, body := send(tc.mutate)
		if status != tc.status || (tc.code != "" && body["error"] != tc.code) {
			t.Errorf("%s: got %d %v, want %d %s", name, status, body, tc.status, tc.code)
		}
	}
}

func TestHandleWebhookRefusesAnOversizedBodyItself(t *testing.T) {
	// Adapters for frameworks that buffer the body hand it over whole, so the
	// ceiling cannot rest on the net/http reader alone.
	fs := backendtest.NewPlatform(t).Client()
	response := fs.HandleWebhook(context.Background(), backend.WebhookRequest{
		Method: http.MethodPost,
		Body:   bytes.Repeat([]byte("x"), backend.MaxWebhookBodyBytes+1),
	})
	if response.Status != http.StatusRequestEntityTooLarge || response.Body["error"] != string(backend.ErrorCodePayloadTooLarge) {
		t.Errorf("response = %+v", response)
	}
	atLimit := fs.HandleWebhook(context.Background(), backend.WebhookRequest{
		Method: http.MethodPost,
		Body:   bytes.Repeat([]byte("x"), backend.MaxWebhookBodyBytes),
	})
	if atLimit.Status == http.StatusRequestEntityTooLarge {
		t.Error("a body exactly at the limit was refused as too large")
	}
}
