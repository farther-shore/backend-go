package backend_test

import (
	"bytes"
	"context"
	"encoding/json"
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

// refusal is the JSON body of a refused request.
type refusal struct {
	Error  string `json:"error"`
	Reason string `json:"reason"`
}

// send serves one request through the middleware and returns the status and,
// when the handler did not run, the refusal.
func send(t *testing.T, fs *backend.Client, req *http.Request) (int, refusal) {
	t.Helper()
	recorder := httptest.NewRecorder()
	fs.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})).ServeHTTP(recorder, req)
	var refused refusal
	if recorder.Code != http.StatusNoContent {
		if err := json.Unmarshal(recorder.Body.Bytes(), &refused); err != nil {
			t.Fatalf("the refusal is not JSON: %d %q", recorder.Code, recorder.Body)
		}
	}
	return recorder.Code, refused
}

func setHeader(name, value string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set(name, value) }
}

func deleteHeader(name string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Del(name) }
}

// headerFrom replaces one header with the one another signed request has.
func headerFrom(name string, other func() *http.Request) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set(name, other().Header.Get(name)) }
}

// Every refusal a client can answer a request with, through the public API.
func TestVerificationRefusals(t *testing.T) {
	now := time.Now()
	const (
		badSignature = backend.ErrorCodeBadSignature
		malformed    = backend.ErrorCodeMalformedSignature
		expired      = backend.ErrorCodeExpiredSignature
	)
	otherPlatform := func(options ...backendtest.SignOption) func() *http.Request {
		return func() *http.Request {
			req := newRequest("POST", "/v1/widgets?a=1&b=2", `{"n":1}`)
			backendtest.NewPlatform(t).Sign(req, options...)
			return req
		}
	}
	webhook := func() *http.Request {
		return backendtest.NewPlatform(t).Webhook(backend.WebhookEventTypeWebhookTest, map[string]any{})
	}
	at := func(offset time.Duration) []backendtest.SignOption {
		return []backendtest.SignOption{backendtest.At(now.Add(offset))}
	}
	cases := []struct {
		name   string
		sign   []backendtest.SignOption
		mutate func(*http.Request)
		client []backend.Option
		code   backend.ErrorCode
		reason backend.SignatureRefusalReason
		status int
	}{
		{name: "valid", sign: []backendtest.SignOption{caller}},
		{name: "valid without a caller"},
		{name: "valid for a service", sign: []backendtest.SignOption{backendtest.Service("org_1", "svc_1", "key_1")}},
		{name: "valid 50 seconds later", sign: at(-50 * time.Second)},

		{name: "no signature", mutate: deleteHeader(wire.HeaderSignature), code: backend.ErrorCodeMissingSignature},
		{name: "no certificate", mutate: deleteHeader(wire.HeaderCertificate), code: malformed},
		{name: "no key ids", mutate: deleteHeader(wire.HeaderKeyIDs), code: malformed},
		{name: "no environment epoch", mutate: deleteHeader(wire.HeaderEnvironmentEpoch), code: malformed},
		{name: "no report URL", mutate: deleteHeader(wire.HeaderReportURL), code: malformed},
		{name: "no request id", mutate: deleteHeader(wire.HeaderRequestID), code: malformed},
		{name: "no timestamp", mutate: deleteHeader(wire.HeaderTimestamp), code: malformed},
		{name: "no business id", mutate: deleteHeader(wire.HeaderBusinessID), code: malformed},
		{name: "no backend id", mutate: deleteHeader(wire.HeaderBackendID), code: malformed},
		{name: "no body hash", mutate: deleteHeader(wire.HeaderBodyHash), code: malformed},
		{name: "no environment id", mutate: deleteHeader(wire.HeaderEnvironmentID), code: malformed},
		{name: "no policy version", mutate: deleteHeader(wire.HeaderPolicyVersion), code: malformed},
		{name: "timestamp not a number", mutate: setHeader(wire.HeaderTimestamp, "soon"), code: malformed},
		{name: "epoch in another notation", mutate: setHeader(wire.HeaderEnvironmentEpoch, "01"), code: malformed},
		{name: "key ids malformed", mutate: setHeader(wire.HeaderKeyIDs, "one,two"), code: malformed},

		{name: "certificate garbled", mutate: setHeader(wire.HeaderCertificate, "!!!"),
			code: badSignature, reason: backend.SignatureRefusalReasonCertificateInvalid},
		{name: "certificate forged", mutate: headerFrom(wire.HeaderCertificate, otherPlatform()),
			code: badSignature, reason: backend.SignatureRefusalReasonCertificateInvalid},
		{name: "certificate for webhooks", mutate: headerFrom(wire.HeaderCertificate, webhook),
			code: badSignature, reason: backend.SignatureRefusalReasonCertificateInvalid},
		{name: "unknown root", client: []backend.Option{backend.WithTrustedRoots(backend.PinnedPlatformRoots()...)},
			code: badSignature, reason: backend.SignatureRefusalReasonUnknownPlatformRoot},
		{name: "certificate expired", sign: at(-2 * time.Hour),
			code: expired, reason: backend.SignatureRefusalReasonCertificateExpired},
		{name: "certificate not valid yet", sign: at(10 * time.Minute),
			code: expired, reason: backend.SignatureRefusalReasonCertificateExpired},

		{name: "path changed", mutate: func(r *http.Request) { r.RequestURI = "/v1/other?a=1&b=2" }, code: badSignature},
		{name: "query changed", mutate: func(r *http.Request) { r.RequestURI = "/v1/widgets?a=2&b=2" }, code: badSignature},
		{name: "query reordered", mutate: func(r *http.Request) { r.RequestURI = "/v1/widgets?b=2&a=1" }, code: badSignature},
		{name: "method changed", mutate: func(r *http.Request) { r.Method = http.MethodPut }, code: badSignature},
		{name: "request id changed", mutate: setHeader(wire.HeaderRequestID, "req_other"), code: badSignature},
		{name: "timestamp changed", mutate: setHeader(wire.HeaderTimestamp, "1750000000"), code: badSignature},
		{name: "backend id changed", mutate: setHeader(wire.HeaderBackendID, "be_other"), code: badSignature},
		{name: "environment id changed", mutate: setHeader(wire.HeaderEnvironmentID, "env_other"), code: badSignature},
		{name: "environment epoch changed", mutate: setHeader(wire.HeaderEnvironmentEpoch, "2"), code: badSignature},
		{name: "route id changed", mutate: setHeader(wire.HeaderRouteID, "route_other"), code: badSignature},
		{name: "policy version changed", mutate: setHeader(wire.HeaderPolicyVersion, "pv_2"), code: badSignature},
		{name: "report URL changed", mutate: setHeader(wire.HeaderReportURL, "https://elsewhere.test/reports"), code: badSignature},
		{name: "report URL not https", mutate: setHeader(wire.HeaderReportURL, "http://elsewhere.test/reports"), code: badSignature},
		{name: "key ids changed", mutate: setHeader(wire.HeaderKeyIDs, wire.SecretKeyID("fsrt_test_other")), code: badSignature},
		{name: "caller swapped", sign: []backendtest.SignOption{caller},
			mutate: headerFrom(wire.HeaderContext, otherPlatform(backendtest.Member("org_2", "mem_2", "*"))), code: badSignature},
		{name: "caller removed", sign: []backendtest.SignOption{caller}, mutate: deleteHeader(wire.HeaderContext), code: badSignature},
		{name: "signature garbled", mutate: setHeader(wire.HeaderSignature, "!!!"), code: badSignature},
		{name: "signature from another key", mutate: headerFrom(wire.HeaderSignature, otherPlatform()), code: badSignature},

		{name: "signed 90 seconds ago", sign: at(-90 * time.Second), code: expired},
		{name: "signed 30 seconds ahead", sign: at(30 * time.Second), code: expired},
		{name: "body changed", sign: []backendtest.SignOption{backendtest.SignedBody([]byte(`{"n":2}`))}, code: backend.ErrorCodeBodyHashMismatch},
		{name: "signed for another secret key", sign: []backendtest.SignOption{backendtest.ForSecretKey("fsrt_test_other")},
			code: backend.ErrorCodeUnknownKeyID, reason: backend.SignatureRefusalReasonKeyNotAuthorized},

		{name: "another business", mutate: setHeader(wire.HeaderBusinessID, "biz_other"), code: backend.ErrorCodeRouteMismatch},
		{name: "another backend", sign: []backendtest.SignOption{backendtest.Backend("be_other")}, code: backend.ErrorCodeRouteMismatch},
		{name: "route not served", sign: []backendtest.SignOption{backendtest.Route("route_new")},
			code: backend.ErrorCodeRouteUnknown, status: http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			platform := backendtest.NewPlatform(t)
			req := newRequest("POST", "/v1/widgets?a=1&b=2", `{"n":1}`)
			platform.Sign(req, tc.sign...)
			if tc.mutate != nil {
				tc.mutate(req)
			}
			want := http.StatusNoContent
			if tc.code != "" {
				want = http.StatusUnauthorized
			}
			if tc.status != 0 {
				want = tc.status
			}
			status, refused := send(t, platform.Client(tc.client...), req)
			if status != want || refused != (refusal{Error: string(tc.code), Reason: string(tc.reason)}) {
				t.Errorf("got %d %+v, want %d %q (%q)", status, refused, want, tc.code, tc.reason)
			}
		})
	}
}

func TestAReplayedRequestIsRefused(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	fs := platform.Client()
	signed := newRequest("POST", "/v1/widgets", "")
	platform.Sign(signed)
	replay := newRequest("POST", "/v1/widgets", "")
	replay.Header = signed.Header.Clone()
	if status, refused := send(t, fs, signed); status != http.StatusNoContent {
		t.Fatalf("first use: %d %+v", status, refused)
	}
	if status, refused := send(t, fs, replay); status != http.StatusUnauthorized || refused.Error != string(backend.ErrorCodeReplayedNonce) {
		t.Errorf("replay: %d %+v", status, refused)
	}
}

func TestTheVerifiedRequestCarriesItsReportAddressAndEpoch(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	req := newRequest("GET", "/", "")
	platform.Sign(req, backendtest.Epoch(7))
	verified, err := platform.Client().VerifyHTTP(req, nil)
	if err != nil {
		t.Fatal(err)
	}
	if verified.EnvironmentEpoch != 7 || verified.ReportURL == "" || !strings.HasPrefix(verified.ReportURL, platform.URL) {
		t.Errorf("epoch %d, report URL %q", verified.EnvironmentEpoch, verified.ReportURL)
	}
}

func TestPinnedPlatformRootsCannotBeChanged(t *testing.T) {
	roots := backend.PinnedPlatformRoots()
	if len(roots) != 4 {
		t.Fatalf("pinned %d roots, want the current and next one of both environments", len(roots))
	}
	roots[0].PublicKey = "changed"
	if backend.PinnedPlatformRoots()[0].PublicKey == "changed" {
		t.Error("a caller can change the pinned roots")
	}
}

func TestMalformedTrustedRootsAreRefusedAtStartup(t *testing.T) {
	good := backendtest.NewPlatform(t).Root()
	for name, roots := range map[string][]backend.PlatformRoot{
		"none":              {},
		"no key id":         {{PublicKey: good.PublicKey}},
		"no public key":     {{KeyID: good.KeyID}},
		"padded public key": {{KeyID: good.KeyID, PublicKey: good.PublicKey + "="}},
		"one of two":        {good, {KeyID: "other", PublicKey: "short"}},
	} {
		_, err := backend.New(backend.WithSecretKey(backendtest.SecretKey), backend.WithTrustedRoots(roots...))
		if !isCode(err, backend.ErrorCodeInvalidConfiguration) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A refused request leaves one warning that says why, and none of what was
// sent.
func TestRefusedRequestsAreLogged(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	var logs bytes.Buffer
	fs := platform.Client(backend.WithLogger(slog.New(slog.NewTextHandler(&logs, nil))))
	req := newRequest("POST", "/v1/widgets?token=private-query", "private-body")
	platform.Sign(req, caller, backendtest.ForSecretKey("fsrt_test_private"), backendtest.RequestID("req_private"))
	if status, _ := send(t, fs, req); status != http.StatusUnauthorized {
		t.Fatalf("status = %d", status)
	}
	got := logs.String()
	for _, want := range []string{"level=WARN", "code=unknown_key_id", "reason=key_not_authorized", backend.SecretKeyEnv} {
		if !strings.Contains(got, want) {
			t.Errorf("the log has no %q: %s", want, got)
		}
	}
	if strings.Count(got, "\n") != 1 {
		t.Errorf("want one line, got: %s", got)
	}
	for _, name := range []string{wire.HeaderSignature, wire.HeaderCertificate, wire.HeaderKeyIDs, wire.HeaderContext} {
		if value := req.Header.Get(name); value == "" || strings.Contains(got, value) {
			t.Errorf("the log shows %s (%q): %s", name, value, got)
		}
	}
	if strings.Contains(got, "private") || strings.Contains(got, backendtest.SecretKey) {
		t.Errorf("the log shows what was sent or the secret key: %s", got)
	}

	// An error of the handler's own is not a refused request.
	logs.Reset()
	good := newRequest("GET", "/", "")
	platform.Sign(good)
	recorder := httptest.NewRecorder()
	fs.Middleware(fs.Handler(func(*backend.Context, http.ResponseWriter, *http.Request) error { return nil })).ServeHTTP(recorder, good)
	if recorder.Code != http.StatusUnauthorized || logs.Len() != 0 {
		t.Errorf("a request without a caller: %d, logged %q", recorder.Code, logs.String())
	}
}

// A logger that panics must not change the answer.
type panickingHandler struct{ slog.Handler }

func (panickingHandler) Enabled(context.Context, slog.Level) bool  { return true }
func (panickingHandler) Handle(context.Context, slog.Record) error { panic("bug in the logger") }

func TestAPanickingLoggerDoesNotChangeTheAnswer(t *testing.T) {
	fs := backendtest.NewPlatform(t).Client(backend.WithLogger(slog.New(panickingHandler{slog.DiscardHandler})))
	if status, refused := send(t, fs, newRequest("GET", "/", "")); status != http.StatusUnauthorized || refused.Error != string(backend.ErrorCodeMissingSignature) {
		t.Errorf("got %d %+v", status, refused)
	}
}

// Usage reported once the response has started goes to the address the
// gateway signed into that request, not to the configured one.
func TestLateUsageGoesToTheSignedAddress(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	var mu sync.Mutex
	var delivered []string
	transport := roundTripper(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != wire.BootstrapPath {
			mu.Lock()
			delivered = append(delivered, r.URL.String())
			mu.Unlock()
		}
		return platform.HTTPClient().Transport.RoundTrip(r)
	})
	fs := platform.Client(backend.WithHTTPClient(&http.Client{Transport: transport}))
	req := newRequest("POST", "/", "")
	platform.Sign(req, caller)
	signed := req.Header.Get(wire.HeaderReportURL)
	var seen string
	fs.Handler(func(c *backend.Context, w http.ResponseWriter, r *http.Request) error {
		seen = c.ReportURL
		w.WriteHeader(http.StatusOK)
		_, err := c.Report(r.Context(), backend.Usage{Meter: "jobs", Values: map[string]int64{"jobs": 1}})
		if err != nil {
			t.Error(err)
		}
		return err
	}).ServeHTTP(httptest.NewRecorder(), req)
	if seen != signed || len(delivered) != 1 || delivered[0] != signed {
		t.Errorf("signed %q, the context has %q, delivered to %v", signed, seen, delivered)
	}
	if len(platform.Reports()) != 1 {
		t.Errorf("reports = %v", platform.Reports())
	}
}

// Usage that could not be delivered leaves one warning that names the request
// it belongs to.
func TestUndeliveredUsageIsLoggedWithItsRequest(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	platform.FailNextReports(100)
	lines := make(lineWriter, 8)
	fs := platform.Client(backend.WithLogger(slog.New(slog.NewTextHandler(lines, nil))))
	req := newRequest("POST", "/", "")
	platform.Sign(req, caller, backendtest.RequestID("req_lost"))
	fs.Handler(func(c *backend.Context, w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(http.StatusOK)
		return c.MeterStream().Add(backend.Usage{Meter: "jobs", Values: map[string]int64{"jobs": 1}})
	}).ServeHTTP(httptest.NewRecorder(), req)
	if err := fs.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Shutdown does not wait for the logger, so wait for the line itself.
	var got string
	select {
	case got = <-lines:
	case <-time.After(5 * time.Second):
		t.Fatal("nothing was logged")
	}
	if !strings.Contains(got, "level=WARN") ||
		!strings.Contains(got, "request_id=req_lost") || !strings.Contains(got, "route_id="+backendtest.RouteID) {
		t.Errorf("logged %q, want one warning naming the request and route", got)
	}
	select {
	case second := <-lines:
		t.Errorf("logged a second line: %q", second)
	case <-time.After(50 * time.Millisecond):
	}
}

// lineWriter passes on each log line.
type lineWriter chan string

func (w lineWriter) Write(line []byte) (int, error) {
	w <- string(line)
	return len(line), nil
}
