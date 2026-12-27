package backend_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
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
	with := func(header, value string) func(*backendtest.Platform) *http.Request {
		return func(p *backendtest.Platform) *http.Request {
			req := p.Webhook(backend.WebhookEventTypeSubscriptionCanceled, data)
			req.Header.Set(header, value)
			return req
		}
	}
	without := func(header string) func(*backendtest.Platform) *http.Request { return with(header, "") }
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
		{"signed for another secret key", func(p *backendtest.Platform) *http.Request {
			return p.Webhook(backend.WebhookEventTypeSubscriptionCanceled, data, backendtest.WebhookForSecretKey("fsrt_test_other"))
		}, 401, string(backend.WebhookVerificationReasonNoMatchingSignature)},
		{"signed by another platform", func(*backendtest.Platform) *http.Request {
			return backendtest.NewPlatform(t).Webhook(backend.WebhookEventTypeSubscriptionCanceled, data)
		}, 401, string(backend.WebhookVerificationReasonNoMatchingSignature)},
		{"signed with a certificate for requests", func(p *backendtest.Platform) *http.Request {
			req, signed := p.Webhook(backend.WebhookEventTypeSubscriptionCanceled, data), newRequest("POST", "/", "")
			p.Sign(signed)
			req.Header.Set(wire.HeaderCertificate, signed.Header.Get(wire.HeaderCertificate))
			return req
		}, 401, string(backend.WebhookVerificationReasonNoMatchingSignature)},
		{"certificate missing", without(wire.HeaderCertificate), 400, string(backend.WebhookVerificationReasonMissingHeaders)},
		{"key ids missing", without(wire.HeaderKeyIDs), 400, string(backend.WebhookVerificationReasonMissingHeaders)},
		{"key ids malformed", with(wire.HeaderKeyIDs, "one"), 400, string(backend.WebhookVerificationReasonMissingHeaders)},
		{"timestamp not a number", with(wire.HeaderWebhookTimestamp, "soon"), 401, string(backend.WebhookVerificationReasonInvalidTimestamp)},
		{"timestamp too long", with(wire.HeaderWebhookTimestamp, "1750000000000"), 401, string(backend.WebhookVerificationReasonInvalidTimestamp)},
		{"timestamp changed after signing", with(wire.HeaderWebhookTimestamp, "1750000000"), 401, string(backend.WebhookVerificationReasonNoMatchingSignature)},
		{"id changed after signing", with(wire.HeaderWebhookID, "evt_other"), 401, string(backend.WebhookVerificationReasonNoMatchingSignature)},
		{"body is not JSON", func(p *backendtest.Platform) *http.Request {
			req := httptest.NewRequest("POST", backend.WebhookPath, strings.NewReader("nope"))
			p.SignWebhook(req, []byte("nope"))
			return req
		}, 401, string(backend.WebhookVerificationReasonNoMatchingSignature)},
		{"body changed after signing", func(p *backendtest.Platform) *http.Request {
			req := p.Webhook(backend.WebhookEventTypeSubscriptionCanceled, data)
			body, _ := io.ReadAll(req.Body)
			req.Body = io.NopCloser(bytes.NewReader(bytes.Replace(body, []byte("sub_1"), []byte("sub_2"), 1)))
			return req
		}, 401, string(backend.WebhookVerificationReasonNoMatchingSignature)},
		{"signed ninety seconds ago", func(p *backendtest.Platform) *http.Request {
			return p.Webhook(backend.WebhookEventTypeSubscriptionCanceled, data, backendtest.WebhookAt(time.Now().Add(-90*time.Second)))
		}, 401, string(backend.WebhookVerificationReasonTimestampOutOfTolerance)},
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
			p.SignWebhook(req, body, backendtest.WebhookID("evt_header"))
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
			var rejected []backend.WebhookRejection
			fs := platform.Client(backend.WithWebhookHandler(backend.WebhookEventTypeSubscriptionCanceled,
				func(context.Context, *backend.WebhookEvent) error {
					ran = true
					return nil
				}),
				// A panic in the observer must not change the answer.
				backend.WithRejectedWebhookHandler(func(_ context.Context, rejection backend.WebhookRejection) {
					rejected = append(rejected, rejection)
					panic("bug in the observer")
				}))
			status, body := deliver(t, fs, tc.build(platform))
			if status != tc.status || body["error"] != tc.code {
				t.Errorf("got %d %v, want %d %s", status, body, tc.status, tc.code)
			}
			switch {
			case tc.status == http.StatusMethodNotAllowed:
				if len(rejected) != 0 {
					t.Errorf("a request that is no delivery was observed: %+v", rejected)
				}
			case len(rejected) != 1 || string(rejected[0].Verification)+string(rejected[0].Code) != tc.code || rejected[0].Detail == "":
				t.Errorf("the observer saw %+v, want one rejection for %s with a detail", rejected, tc.code)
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
	var duplicates []string
	fs := platform.Client(backend.WithWebhookStore(store),
		// A panic in the observer must not change the answer.
		backend.WithDuplicateWebhookHandler(func(_ context.Context, id string, _ backend.WebhookEventType) {
			duplicates = append(duplicates, id)
			panic("bug in the observer")
		}),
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
	if len(duplicates) != 0 {
		t.Errorf("a delivery that ran was observed as a duplicate: %v", duplicates)
	}
	if status, body := send(); status != 200 || body["kind"] != string(backend.WebhookOutcomeDuplicate) {
		t.Fatalf("redelivery after success: %d %v", status, body)
	}
	if len(duplicates) != 1 || duplicates[0] != "evt_dup" {
		t.Errorf("duplicates observed = %v, want evt_dup once", duplicates)
	}
	if runs != 2 {
		t.Errorf("the handler ran %d times, want 2", runs)
	}

	store.fail = true
	if status, body := send(); status != 503 || body["error"] != string(backend.ErrorCodeStoreUnavailable) {
		t.Errorf("with the store offline: %d %v", status, body)
	}
}

// panickingWebhookStore is a store with a bug, such as a nil database client.
type panickingWebhookStore struct{ claims bool }

func (s panickingWebhookStore) Claim(context.Context, string) (backend.WebhookClaim, error) {
	if s.claims {
		return backend.WebhookClaim{State: backend.WebhookClaimStateFresh, Token: "lease"}, nil
	}
	panic("store bug")
}

func (panickingWebhookStore) Settle(context.Context, string, string, bool) error { panic("store bug") }

func TestAPanickingWebhookStoreDoesNotEscape(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	runs := 0
	send := func(store backend.WebhookStore) (int, map[string]any) {
		fs := platform.Client(backend.WithWebhookStore(store),
			backend.WithWebhookHandler(backend.WebhookEventTypeCustomerCreated, func(context.Context, *backend.WebhookEvent) error {
				runs++
				return nil
			}))
		return deliver(t, fs, platform.Webhook(backend.WebhookEventTypeCustomerCreated,
			map[string]any{"customerId": "cus_1", "createdAt": "2026-11-30T00:00:00Z"}))
	}
	if status, body := send(panickingWebhookStore{}); status != 503 || body["error"] != string(backend.ErrorCodeStoreUnavailable) || runs != 0 {
		t.Errorf("a claim that panics: %d %v after %d runs", status, body, runs)
	}
	if status, body := send(panickingWebhookStore{claims: true}); status != 200 || runs != 1 {
		t.Errorf("a settle that panics: %d %v after %d runs", status, body, runs)
	}
}

// failingWebhookStore cannot claim an event, or cannot settle one it claimed.
type failingWebhookStore struct{ claims bool }

func (s failingWebhookStore) Claim(context.Context, string) (backend.WebhookClaim, error) {
	if s.claims {
		return backend.WebhookClaim{State: backend.WebhookClaimStateFresh, Token: "lease"}, nil
	}
	return backend.WebhookClaim{}, errors.New("store offline")
}

func (failingWebhookStore) Settle(context.Context, string, string, bool) error {
	return errors.New("store offline")
}

func TestAWebhookStoreThatFailsIsLogged(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	for name, tc := range map[string]struct {
		store   backend.WebhookStore
		message string
		cause   string
	}{
		"claim fails":   {failingWebhookStore{}, "could not claim", "store offline"},
		"claim panics":  {panickingWebhookStore{}, "could not claim", "store bug"},
		"settle fails":  {failingWebhookStore{claims: true}, "could not settle", "store offline"},
		"settle panics": {panickingWebhookStore{claims: true}, "could not settle", "store bug"},
	} {
		var logs bytes.Buffer
		fs := platform.Client(backend.WithWebhookStore(tc.store), backend.WithLogger(slog.New(slog.NewJSONHandler(&logs, nil))))
		delivery := platform.Webhook(backend.WebhookEventTypePaymentFailed,
			map[string]any{"invoiceId": "in_secret"}, backendtest.WebhookID("evt_store"))
		deliver(t, fs, delivery)
		var record map[string]any
		if err := json.Unmarshal(logs.Bytes(), &record); err != nil {
			t.Errorf("%s: want one record, got %q", name, logs.String())
			continue
		}
		message, _ := record["msg"].(string)
		cause, _ := record["error"].(string)
		if record["level"] != "ERROR" || record["webhook_id"] != "evt_store" ||
			record["event_type"] != string(backend.WebhookEventTypePaymentFailed) ||
			!strings.Contains(message, tc.message) || !strings.Contains(cause, tc.cause) {
			t.Errorf("%s: logged %s", name, logs.String())
		}
		if strings.Contains(logs.String(), "in_secret") || strings.Contains(logs.String(), backendtest.SecretKey) {
			t.Errorf("%s: the log holds the body or the key: %s", name, logs.String())
		}
	}
}

func TestVerifyWebhook(t *testing.T) {
	platform := backendtest.NewPlatform(t, backendtest.WithPreview("env_preview"))
	read := func(req *http.Request) backend.WebhookRequest {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Fatal(err)
		}
		return backend.WebhookRequest{Method: req.Method, Body: body, Header: func(name string) (string, bool) {
			values := req.Header.Values(name)
			return strings.Join(values, ""), len(values) > 0
		}}
	}
	at := time.Now().Truncate(time.Second)
	delivery := read(platform.Webhook(backend.WebhookEventTypeCustomerCreated, map[string]any{},
		backendtest.WebhookID("evt_1"), backendtest.WebhookEnvironment("env_preview"), backendtest.WebhookAt(at)))

	got, err := backend.VerifyWebhook(backendtest.SecretKey, delivery, platform.Root())
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "evt_1" || !got.SignedAt.Equal(at) || got.BusinessID != backendtest.BusinessID ||
		got.EnvironmentID == nil || *got.EnvironmentID != "env_preview" || got.Type != backend.WebhookEventTypeCustomerCreated {
		t.Errorf("verified = %+v", got)
	}
	production := read(platform.Webhook(backend.WebhookEventTypeCustomerCreated, map[string]any{}))
	if got, err := backend.VerifyWebhook(backendtest.SecretKey, production, platform.Root()); err != nil || got.EnvironmentID != nil {
		t.Errorf("a production event: %+v, %v", got, err)
	}

	for name, verify := range map[string]func() (*backend.VerifiedWebhook, error){
		"another secret key": func() (*backend.VerifiedWebhook, error) {
			return backend.VerifyWebhook("fsrt_test_other", delivery, platform.Root())
		},
		"the pinned roots do not vouch for a test platform": func() (*backend.VerifiedWebhook, error) {
			return backend.VerifyWebhook(backendtest.SecretKey, delivery)
		},
	} {
		_, err := verify()
		var refused *backend.WebhookVerificationError
		if !errors.As(err, &refused) || refused.Reason != backend.WebhookVerificationReasonNoMatchingSignature || refused.Detail == "" {
			t.Errorf("%s: %v", name, err)
		}
	}
	_, err = backend.VerifyWebhook(backendtest.SecretKey, backend.WebhookRequest{})
	var refused *backend.WebhookVerificationError
	if !errors.As(err, &refused) || refused.Reason != backend.WebhookVerificationReasonMissingHeaders {
		t.Errorf("an empty request: %v", err)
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
		{name: "production on a production-only key",
			platform: []backendtest.PlatformOption{backendtest.ProductionOnly()}, status: 200},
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
		platform.SignWebhook(req, body, backendtest.WebhookID("evt_env"))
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
