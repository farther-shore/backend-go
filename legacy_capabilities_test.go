package backend

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/farther-shore/backend-go/internal/wire"
)

// The SDK wire signer authenticates the extra claims too. No reporter or verified
// context is fabricated; each adapter must pass its normal verification path.
type legacyTransport func(*http.Request) (*http.Response, error)

func (f legacyTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func legacyFixture(t *testing.T) (*Client, *http.Request, *bytes.Buffer) {
	t.Helper()
	seed := make([]byte, ed25519.SeedSize)
	key := ed25519.NewKeyFromSeed(seed)
	jwk := wire.JWK{Kty: "OKP", Crv: "Ed25519", Kid: "legacy-test", X: base64.RawURLEncoding.EncodeToString(key.Public().(ed25519.PublicKey)), D: base64.RawURLEncoding.EncodeToString(seed)}
	logs := new(bytes.Buffer)
	transport := legacyTransport(func(r *http.Request) (*http.Response, error) {
		var body any
		switch r.URL.Path {
		case wire.BootstrapPath:
			body = map[string]any{
				"business": map[string]string{"id": "biz_test", "slug": "test"}, "backend": map[string]string{"id": "be_test", "slug": "backend", "name": "Backend"}, "backendIds": []string{"be_test"},
				"environments": []any{map[string]any{"id": nil, "slug": "production", "name": "production", "kind": "production", "branch": nil}},
				"environment":  map[string]any{"id": nil, "kind": "test", "scope": "all", "accepts": map[string]any{"production": true, "nonProduction": "all"}},
				"verification": map[string]any{"required": true, "jwksUrl": "https://platform.test" + wire.JWKSPath, "clockSkewSeconds": 5, "replayWindowSeconds": 300},
				"metering":     map[string]any{"enabled": true, "endpoint": wire.MeteringEventsPath, "credential": "fsrt_test_legacy", "allowedMeters": []string{}, "allowedRoutes": []string{}, "perEventMax": 0},
				"transport":    map[string]any{"mode": "direct", "runner": nil}, "routes": []any{map[string]string{"id": "route_test", "method": "POST", "path": "/", "backendId": "be_test"}}, "policyVersion": "pv_1", "lock": map[string]any{"surfaceHash": "sha256:test", "lockVersion": 1}, "refreshAfterSeconds": 3600}
		case wire.JWKSPath:
			public := jwk
			public.D = ""
			body = map[string]any{"keys": []wire.JWK{public}}
		default:
			t.Errorf("unexpected SDK delivery: %s", r.URL.Path)
		}
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(data)), Request: r}, nil
	})
	client, err := New(WithSecretKey("fsrt_test_legacy"), WithAPIURL("https://platform.test"), WithHTTPClient(&http.Client{Transport: transport}), WithLogger(slog.New(slog.NewTextHandler(logs, nil))))
	if err != nil {
		t.Fatal(err)
	}
	claims := map[string]any{"cv": 2, "sub": "mem_test", "org": "org_test", "businessId": "biz_test", "compiledPlanId": "plan_test", "subscriptionId": "sub_test", "subscriberId": "org_test", "environmentId": nil, "subjectKey": "member:mem_test", "subjectKind": "member", "permissions": []string{}, "capabilities": []string{"events-v1", "costs-v1"}, "otherUnknownClaim": true}
	contextHeader, err := wire.EncodeContext(claims)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	sig, err := wire.Sign(wire.CanonicalString(wire.SigningInput{Method: "POST", Path: "/v1/analytics", BodyHash: wire.EmptyBodySHA256, RequestID: "req_legacy", Timestamp: now, BusinessID: "biz_test", BackendID: "be_test", RouteID: "route_test", PolicyVersion: "pv_1", ContextHash: wire.HashBody([]byte(contextHeader))}), jwk)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/v1/analytics", nil)
	for name, value := range map[string]string{wire.HeaderSignature: sig, wire.HeaderKeyID: jwk.Kid, wire.HeaderRequestID: "req_legacy", wire.HeaderTimestamp: strconv.FormatInt(now, 10), wire.HeaderBusinessID: "biz_test", wire.HeaderBackendID: "be_test", wire.HeaderRouteID: "route_test", wire.HeaderPolicyVersion: "pv_1", wire.HeaderBodyHash: wire.EmptyBodySHA256, wire.HeaderContext: contextHeader, wire.HeaderEnvironmentID: ""} {
		req.Header.Set(name, value)
	}
	return client, req, logs
}
func recordLegacyAnalytics(t *testing.T, c *Context) {
	t.Helper()
	if c == nil || c.Principal == nil || c.SignedContext == nil {
		t.Fatal("request did not verify with the unknown claims")
	}
	for range 2 {
		if err := c.track("report.exported", nil); err != nil {
			t.Fatal(err)
		}
		q := map[string]float64{"tokens": 1}
		if err := c.cost("ai", costOptions{Quantities: &q}); err != nil {
			t.Fatal(err)
		}
	}
}
func assertLegacyAnalyticsDropped(t *testing.T, header http.Header, logs *bytes.Buffer, c *Context) {
	t.Helper()
	// The response was already finished by the adapter (or explicitly by core).
	// Finishing again proves that warnings and drops are idempotent.
	c.Finish()
	for _, name := range []string{wire.HeaderMetering, wire.HeaderMeteringToken} {
		if _, present := header[http.CanonicalHeaderKey(name)]; present {
			t.Errorf("analytics exposed %s: %q", name, header.Get(name))
		}
	}
	for _, kind := range []string{"analytics events were not sent", "analytics costs were not sent"} {
		if got := strings.Count(logs.String(), kind); got != 1 {
			t.Errorf("%s warnings=%d; logs=%s", kind, got, logs.String())
		}
	}
}

type legacyResponse struct{ header http.Header }

func (r legacyResponse) Open() bool { return true }
func (r legacyResponse) Set(h map[string]string) bool {
	for k, v := range h {
		r.header.Set(k, v)
	}
	return true
}
func TestLegacyCapabilitiesAnalyticsOnlyCore(t *testing.T) {
	client, req, logs := legacyFixture(t)
	header := make(http.Header)
	verified, err := client.VerifyRequest(req.Context(), Request{Method: req.Method, Path: req.URL.Path, Header: func(n string) (string, bool) {
		v, ok := req.Header[http.CanonicalHeaderKey(n)]
		if !ok {
			return "", false
		}
		return v[0], true
	}, Response: legacyResponse{header}})
	if err != nil {
		t.Fatal(err)
	}
	recordLegacyAnalytics(t, verified)
	verified.Finish()
	assertLegacyAnalyticsDropped(t, header, logs, verified)
}
func TestLegacyCapabilitiesAnalyticsOnlyHTTP(t *testing.T) {
	client, req, logs := legacyFixture(t)
	var verified *Context
	handler := client.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		verified = FromContext(r.Context())
		recordLegacyAnalytics(t, verified)
		w.WriteHeader(http.StatusOK)
	}))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body)
	}
	assertLegacyAnalyticsDropped(t, rec.Header(), logs, verified)
}
