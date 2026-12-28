package backend

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/farther-shore/backend-go/internal/wire"
)

// The SDK wire signer authenticates the extra claims too. No reporter or verified
// context is fabricated; each adapter must pass its normal verification path.
type legacyTransport func(*http.Request) (*http.Response, error)

func (f legacyTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// legacyReports are the bodies the SDK sent to the request's report address.
type legacyReports struct {
	mu     sync.Mutex
	bodies []string
}

func (r *legacyReports) sent() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.bodies...)
}

func legacyFixture(t *testing.T) (*Client, *http.Request, *bytes.Buffer, *legacyReports) {
	t.Helper()
	root := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{1}, ed25519.SeedSize))
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{2}, ed25519.SeedSize))
	public := func(private ed25519.PrivateKey) string {
		return wire.EncodePublicKey(private.Public().(ed25519.PublicKey))
	}
	logs := new(bytes.Buffer)
	reports := new(legacyReports)
	transport := legacyTransport(func(r *http.Request) (*http.Response, error) {
		var body any
		switch r.URL.Path {
		case "/_fs/usage/reports":
			sent, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			if r.Header.Get(wire.HeaderMeteringSignature) != wire.HMAC(sent, "fsrt_test_legacy") {
				t.Errorf("report is not signed with the secret key: %s", sent)
			}
			reports.mu.Lock()
			reports.bodies = append(reports.bodies, string(sent))
			reports.mu.Unlock()
			return &http.Response{StatusCode: http.StatusAccepted, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"accepted":true}`)), Request: r}, nil
		case wire.BootstrapPath:
			body = map[string]any{
				"business": map[string]string{"id": "biz_test", "slug": "test"}, "backend": map[string]string{"id": "be_test", "slug": "backend", "name": "Backend"}, "backendIds": []string{"be_test"},
				"environments": []any{map[string]any{"id": nil, "slug": "production", "name": "production", "kind": "production", "branch": nil}},
				"environment":  map[string]any{"id": nil, "kind": "test", "scope": "all", "accepts": map[string]any{"production": true, "nonProduction": "all"}},
				"metering":     map[string]any{"enabled": true, "endpoint": wire.MeteringEventsPath, "credential": "fsrt_test_legacy", "allowedMeters": []string{}, "allowedRoutes": []string{}, "perEventMax": 0},
				"transport":    map[string]any{"mode": "direct", "runner": nil}, "routes": []any{map[string]string{"id": "route_test", "method": "POST", "path": "/", "backendId": "be_test"}}, "policyVersion": "pv_1", "lock": map[string]any{"surfaceHash": "sha256:test", "lockVersion": 1}, "refreshAfterSeconds": 3600}
		default:
			t.Errorf("unexpected SDK delivery: %s", r.URL.Path)
		}
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(data)), Request: r}, nil
	})
	client, err := New(WithSecretKey("fsrt_test_legacy"), WithTrustedRoots(PlatformRoot{KeyID: "legacy-root", PublicKey: public(root)}), WithAPIURL("https://platform.test"), WithHTTPClient(&http.Client{Transport: transport}), WithLogger(slog.New(slog.NewTextHandler(logs, nil))))
	if err != nil {
		t.Fatal(err)
	}
	claims := map[string]any{"cv": 2, "sub": "mem_test", "org": "org_test", "businessId": "biz_test", "compiledPlanId": "plan_test", "subscriptionId": "sub_test", "subscriberId": "org_test", "environmentId": nil, "subjectKey": "member:mem_test", "subjectKind": "member", "permissions": []string{}, "capabilities": []string{"events-v1", "costs-v1"}, "otherUnknownClaim": true}
	contextHeader, err := wire.EncodeContext(claims)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	certificate, err := wire.Certificate{Purpose: wire.PurposeRequest, KeyID: "legacy-test", PublicKey: public(key), NotBefore: now - 60, NotAfter: now + 60, RootKeyID: "legacy-root"}.Issue(root)
	if err != nil {
		t.Fatal(err)
	}
	signed := wire.SignedRequest{Method: "POST", Path: "/v1/analytics", BodyHash: wire.EmptyBodySHA256, RequestID: "req_legacy", Timestamp: now, BusinessID: "biz_test", BackendID: "be_test", EnvironmentEpoch: 1, RouteID: "route_test", PolicyVersion: "pv_1", ContextHash: wire.HashBody([]byte(contextHeader)), KeyIDs: []string{wire.SecretKeyID("fsrt_test_legacy")}, ReportURL: "https://platform.test/_fs/usage/reports"}
	canonical, err := signed.Canonical("legacy-test")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/v1/analytics", nil)
	for name, value := range map[string]string{wire.HeaderSignature: wire.SignText(key, canonical), wire.HeaderCertificate: certificate, wire.HeaderKeyIDs: signed.KeyIDs[0], wire.HeaderEnvironmentEpoch: "1", wire.HeaderReportURL: signed.ReportURL, wire.HeaderRequestID: "req_legacy", wire.HeaderTimestamp: strconv.FormatInt(now, 10), wire.HeaderBusinessID: "biz_test", wire.HeaderBackendID: "be_test", wire.HeaderRouteID: "route_test", wire.HeaderPolicyVersion: "pv_1", wire.HeaderBodyHash: wire.EmptyBodySHA256, wire.HeaderContext: contextHeader, wire.HeaderEnvironmentID: ""} {
		req.Header.Set(name, value)
	}
	return client, req, logs, reports
}
func recordLegacyAnalytics(t *testing.T, c *Context) {
	t.Helper()
	if c == nil || c.Principal == nil || c.SignedContext == nil {
		t.Fatal("request did not verify with the unknown claims")
	}
	for range 2 {
		c.Track("report.exported", nil)
		q := map[string]float64{"tokens": 1}
		if err := c.cost("ai", costOptions{Quantities: &q}); err != nil {
			t.Fatal(err)
		}
	}
}

// A response that reported no usage carries no analytics: each event went on
// a call of its own, and the costs are dropped with one warning.
func assertLegacyAnalyticsSentAlone(t *testing.T, client *Client, header http.Header, logs *bytes.Buffer, reports *legacyReports, c *Context) {
	t.Helper()
	// The response was already finished by the adapter (or explicitly by core).
	// Finishing again proves that sends, warnings and drops are idempotent.
	c.Finish()
	if err := client.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{wire.HeaderMetering, wire.HeaderMeteringToken} {
		if _, present := header[http.CanonicalHeaderKey(name)]; present {
			t.Errorf("analytics exposed %s: %q", name, header.Get(name))
		}
	}
	sent := reports.sent()
	if len(sent) != 2 {
		t.Fatalf("sent %d reports, want each of the two events on its own call: %q", len(sent), sent)
	}
	for _, body := range sent {
		var report struct {
			EventsVersion           int
			SubscriberID, RequestID string
			Events                  []productEvent
		}
		if err := json.Unmarshal([]byte(body), &report); err != nil {
			t.Fatal(err)
		}
		if report.EventsVersion != productEventsVersion || report.SubscriberID != "org_test" || report.RequestID != "req_legacy" ||
			len(report.Events) != 1 || report.Events[0].Name != "report.exported" {
			t.Errorf("report = %s", body)
		}
	}
	for kind, want := range map[string]int{"was not recorded": 0, "analytics costs were not sent": 1} {
		if got := strings.Count(logs.String(), kind); got != want {
			t.Errorf("%s warnings=%d, want %d; logs=%s", kind, got, want, logs.String())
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
	client, req, logs, reports := legacyFixture(t)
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
	assertLegacyAnalyticsSentAlone(t, client, header, logs, reports, verified)
}
func TestLegacyCapabilitiesAnalyticsOnlyHTTP(t *testing.T) {
	client, req, logs, reports := legacyFixture(t)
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
	assertLegacyAnalyticsSentAlone(t, client, rec.Header(), logs, reports, verified)
}
