package backend_test

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	backend "github.com/farther-shore/backend-go"
	"github.com/farther-shore/backend-go/backendtest"
	"github.com/farther-shore/backend-go/internal/wire"
)

var caller = backendtest.Member("org_1", "mem_1", "widgets:read")

// verify sends one signed request through the middleware and returns the
// refusal code ("" when the handler ran) and the status.
func verify(t *testing.T, fs *backend.Client, req *http.Request) (code string, status int) {
	t.Helper()
	recorder := httptest.NewRecorder()
	fs.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})).ServeHTTP(recorder, req)
	if recorder.Code == http.StatusNoContent {
		return "", recorder.Code
	}
	body := recorder.Body.String()
	start := strings.Index(body, `"error":"`)
	if start < 0 {
		t.Fatalf("refusal has no error code: %d %s", recorder.Code, body)
	}
	rest := body[start+len(`"error":"`):]
	return rest[:strings.Index(rest, `"`)], recorder.Code
}

func newRequest(method, target, body string) *http.Request {
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	return httptest.NewRequest(method, target, reader)
}

func TestVerificationRefusals(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name   string
		sign   []backendtest.SignOption
		mutate func(*http.Request)
		code   string
		status int
	}{
		{name: "valid", sign: []backendtest.SignOption{caller}},
		{name: "valid without a caller"},
		{name: "path changed", mutate: func(r *http.Request) { r.RequestURI = "/v1/other?a=1" }, code: string(backend.ErrorCodeBadSignature), status: 401},
		{name: "query changed", mutate: func(r *http.Request) { r.RequestURI = "/v1/widgets?a=2" }, code: string(backend.ErrorCodeBadSignature), status: 401},
		{name: "query reordered", mutate: func(r *http.Request) { r.RequestURI = "/v1/widgets?b=2&a=1" }, code: string(backend.ErrorCodeBadSignature), status: 401},
		{name: "method changed", mutate: func(r *http.Request) { r.Method = http.MethodPut }, code: string(backend.ErrorCodeBadSignature), status: 401},
		{name: "request id changed", mutate: func(r *http.Request) { r.Header.Set(wire.HeaderRequestID, "req_other") }, code: string(backend.ErrorCodeBadSignature), status: 401},
		{name: "caller swapped", sign: []backendtest.SignOption{caller}, mutate: func(r *http.Request) {
			other := newRequest("GET", "/", "")
			backendtest.NewPlatform(t).Sign(other, backendtest.Member("org_2", "mem_2", "*"))
			r.Header.Set(wire.HeaderContext, other.Header.Get(wire.HeaderContext))
		}, code: string(backend.ErrorCodeBadSignature), status: 401},
		{name: "caller removed", sign: []backendtest.SignOption{caller}, mutate: func(r *http.Request) { r.Header.Del(wire.HeaderContext) }, code: string(backend.ErrorCodeBadSignature), status: 401},
		{name: "signature garbled", mutate: func(r *http.Request) { r.Header.Set(wire.HeaderSignature, "!!!") }, code: string(backend.ErrorCodeMalformedSignature), status: 401},
		{name: "signature from another key", mutate: func(r *http.Request) {
			other := newRequest("POST", "/v1/widgets?a=1&b=2", `{"n":1}`)
			backendtest.NewPlatform(t).Sign(other, backendtest.RequestID(r.Header.Get(wire.HeaderRequestID)))
			r.Header.Set(wire.HeaderSignature, other.Header.Get(wire.HeaderSignature))
		}, code: string(backend.ErrorCodeBadSignature), status: 401},
		{name: "unknown key id", mutate: func(r *http.Request) { r.Header.Set(wire.HeaderKeyID, "other-key") }, code: string(backend.ErrorCodeUnknownKeyID), status: 401},
		{name: "environment header missing", mutate: func(r *http.Request) { r.Header.Del(wire.HeaderEnvironmentID) }, code: string(backend.ErrorCodeMalformedSignature), status: 401},
		{name: "timestamp not a number", mutate: func(r *http.Request) { r.Header.Set(wire.HeaderTimestamp, "soon") }, code: string(backend.ErrorCodeMalformedSignature), status: 401},
		{name: "signed six minutes ago", sign: []backendtest.SignOption{backendtest.At(now.Add(-6 * time.Minute))}, code: string(backend.ErrorCodeExpiredSignature), status: 401},
		{name: "signed six minutes ahead", sign: []backendtest.SignOption{backendtest.At(now.Add(6 * time.Minute))}, code: string(backend.ErrorCodeExpiredSignature), status: 401},
		{name: "just past the window", sign: []backendtest.SignOption{backendtest.At(now.Add(-303 * time.Second))}, code: string(backend.ErrorCodeClockSkew), status: 401},
		{name: "inside the window", sign: []backendtest.SignOption{backendtest.At(now.Add(-290 * time.Second))}},
		{name: "another business", mutate: func(r *http.Request) { r.Header.Set(wire.HeaderBusinessID, "biz_other") }, code: string(backend.ErrorCodeRouteMismatch), status: 401},
		{name: "another backend", sign: []backendtest.SignOption{backendtest.Backend("be_other")}, code: string(backend.ErrorCodeRouteMismatch), status: 401},
		{name: "backend id changed after signing", mutate: func(r *http.Request) { r.Header.Set(wire.HeaderBackendID, "be_other") }, code: string(backend.ErrorCodeBadSignature), status: 401},
		{name: "route not served", sign: []backendtest.SignOption{backendtest.Route("route_new")}, code: string(backend.ErrorCodeRouteUnknown), status: 403},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			platform := backendtest.NewPlatform(t)
			req := newRequest("POST", "/v1/widgets?a=1&b=2", `{"n":1}`)
			platform.Sign(req, tc.sign...)
			if tc.mutate != nil {
				tc.mutate(req)
			}
			code, status := verify(t, platform.Client(), req)
			if code != tc.code || (tc.code != "" && status != tc.status) {
				t.Errorf("got %q (%d), want %q (%d)", code, status, tc.code, tc.status)
			}
		})
	}
}

func TestPathIsVerifiedAsSentNotAsDecoded(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	fs := platform.Client()

	req := newRequest("GET", "/v1/files/a%2Fb", "")
	platform.Sign(req)
	if code, _ := verify(t, fs, req); code != "" {
		t.Fatalf("an encoded path was refused: %s", code)
	}

	// The same route, sent with the slash decoded, is a different request.
	signed := newRequest("GET", "/v1/files/a%2Fb", "")
	platform.Sign(signed)
	decoded := newRequest("GET", "/v1/files/a/b", "")
	decoded.Header = signed.Header.Clone()
	if code, _ := verify(t, fs, decoded); code != string(backend.ErrorCodeBadSignature) {
		t.Errorf("a decoded path verified against the encoded path's signature: %q", code)
	}
}

func TestUnsignedRequestBodyIsNotRead(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	body := &countingReader{Reader: strings.NewReader(strings.Repeat("x", 1<<20))}
	req := httptest.NewRequest("POST", "/v1/widgets", body)
	if code, _ := verify(t, platform.Client(), req); code != string(backend.ErrorCodeMissingSignature) {
		t.Fatalf("code = %q", code)
	}
	if body.read != 0 {
		t.Errorf("read %d bytes of an unsigned request", body.read)
	}
}

type countingReader struct {
	io.Reader
	read int
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.read += n
	return n, err
}

func TestReadBodyStopsAtTheCeiling(t *testing.T) {
	isTooLarge := func(err error) bool {
		var refused *backend.Error
		return errors.As(err, &refused) && refused.Code == backend.ErrorCodeBodyTooLarge && refused.Status == 413
	}

	declared := &countingReader{Reader: strings.NewReader("small")}
	if _, err := backend.ReadBody(declared, backend.MaxBodyBytes+1); !isTooLarge(err) {
		t.Errorf("declared oversize: err = %v", err)
	}
	if declared.read != 0 {
		t.Errorf("read %d bytes of a body declared too large", declared.read)
	}

	endless := &countingReader{Reader: neverEnding('x')}
	if _, err := backend.ReadBody(endless, -1); !isTooLarge(err) {
		t.Errorf("undeclared oversize: err = %v", err)
	}
	if endless.read > backend.MaxBodyBytes+64*1024 {
		t.Errorf("buffered %d bytes of an oversized body", endless.read)
	}

	exact := strings.Repeat("x", backend.MaxBodyBytes)
	data, err := backend.ReadBody(strings.NewReader(exact), int64(len(exact)))
	if err != nil || len(data) != backend.MaxBodyBytes {
		t.Errorf("a body exactly at the ceiling: %d bytes, err %v", len(data), err)
	}
}

type neverEnding byte

func (b neverEnding) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(b)
	}
	return len(p), nil
}

func TestBodyIsStillReadableAfterVerification(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	req := newRequest("POST", "/v1/widgets", `{"n":1}`)
	platform.Sign(req, caller)
	recorder := httptest.NewRecorder()
	platform.Client().Handler(func(_ *backend.Context, w http.ResponseWriter, r *http.Request) error {
		body, _ := io.ReadAll(r.Body)
		_, _ = w.Write(body)
		return nil
	}).ServeHTTP(recorder, req)
	if recorder.Body.String() != `{"n":1}` {
		t.Errorf("handler read %q", recorder.Body.String())
	}
}

func TestUsageGoesOutOnOneChannelOnly(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	fs := platform.Client()
	req := newRequest("POST", "/v1/widgets", "")
	platform.Sign(req, caller)
	recorder := httptest.NewRecorder()
	var late error
	fs.Handler(func(c *backend.Context, w http.ResponseWriter, r *http.Request) error {
		first := backend.Usage{Meter: "calls", Values: map[string]int64{"calls": 1}}
		if result, err := c.Report(r.Context(), first); err != nil || result.Transport != backend.TransportResponseHeaders {
			t.Errorf("first report: %+v, %v", result, err)
		}
		second := backend.Usage{Meter: "rows", Values: map[string]int64{"rows": 10}}
		if result, err := c.Report(r.Context(), second); err != nil || result.Transport != backend.TransportResponseHeaders {
			t.Errorf("second report before the response: %+v, %v", result, err)
		}
		w.WriteHeader(http.StatusOK)
		_, late = c.Report(r.Context(), backend.Usage{Meter: "calls", Values: map[string]int64{"calls": 1}})
		return nil
	}).ServeHTTP(recorder, req)

	var reportErr *backend.ReportError
	if !errors.As(late, &reportErr) {
		t.Fatalf("a report after an in-header report must fail, got %v", late)
	}
	usage, ok := backendtest.HeaderUsage(recorder.Header())
	if !ok || usage["calls"]["calls"] != 1 || usage["rows"]["rows"] != 10 {
		t.Errorf("header usage = %v, %v", usage, ok)
	}
	if err := fs.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if reports := platform.Reports(); len(reports) != 0 {
		t.Errorf("usage was also delivered after the response: %v", reports)
	}
}

func TestUsageAfterTheResponseIsDeliveredOnceAndRetried(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	platform.FailNextReports(2)
	fs := platform.Client()
	req := newRequest("POST", "/v1/widgets", "")
	platform.Sign(req, caller)
	recorder := httptest.NewRecorder()
	fs.Handler(func(c *backend.Context, w http.ResponseWriter, r *http.Request) error {
		w.WriteHeader(http.StatusOK)
		result, err := c.Report(r.Context(),
			backend.Usage{Meter: "tokens", Values: map[string]int64{"input": 3, "output": 4}},
			backend.Usage{UnitsConsumed: map[string]string{"credits": "1.5"}},
			backend.Usage{UnitsConsumed: map[string]string{"credits": "0.75"}},
		)
		if err != nil || result.Transport != backend.TransportPostStream {
			t.Errorf("report: %+v, %v", result, err)
		}
		if _, err := c.Report(r.Context(), backend.Usage{Meter: "tokens", Values: map[string]int64{"input": 1}}); err == nil {
			t.Error("a second delivery for one request was accepted")
		}
		return nil
	}).ServeHTTP(recorder, req)

	reports := platform.Reports()
	if len(reports) != 1 {
		t.Fatalf("reports = %v", reports)
	}
	got := reports[0]
	if got.Usage["tokens"]["input"] != 3 || got.Usage["tokens"]["output"] != 4 || got.UnitsConsumed["credits"] != "2.25" {
		t.Errorf("report = %+v", got)
	}
	if got.SubscriptionID != "sub_test" || got.RequestID != req.Header.Get(wire.HeaderRequestID) && got.RequestID == "" {
		t.Errorf("report identity = %+v", got)
	}
	if _, ok := backendtest.HeaderUsage(recorder.Header()); ok {
		t.Error("usage is also on the response headers")
	}
}

func TestMalformedUsageIsRefused(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	req := newRequest("POST", "/v1/widgets", "")
	platform.Sign(req, caller)
	platform.Client().Handler(func(c *backend.Context, _ http.ResponseWriter, r *http.Request) error {
		values := map[string]int64{"n": 1}
		for name, usage := range map[string][]backend.Usage{
			"none":               {},
			"empty":              {{}},
			"uppercase meter":    {{Meter: "Calls", Values: values}},
			"no values":          {{Meter: "calls"}},
			"negative value":     {{Meter: "calls", Values: map[string]int64{"n": -1}}},
			"bad measure key":    {{Meter: "calls", Values: map[string]int64{"N": 1}}},
			"bad dimension":      {{Meter: "calls", Values: values, Dims: map[string]string{"model": "a b"}}},
			"mixed dims":         {{Meter: "a", Values: values, Dims: map[string]string{"m": "x"}}, {Meter: "b", Values: values}},
			"units as a float":   {{UnitsConsumed: map[string]string{"credits": "1e3"}}},
			"units too precise":  {{UnitsConsumed: map[string]string{"credits": "0.0000000001"}}},
			"units negative":     {{UnitsConsumed: map[string]string{"credits": "-1"}}},
			"units reserved key": {{UnitsConsumed: map[string]string{"__proto__": "1"}}},
			"units empty":        {{UnitsConsumed: map[string]string{}}},
		} {
			var usageErr *backend.UsageError
			if _, err := c.Report(r.Context(), usage...); !errors.As(err, &usageErr) || usageErr.Code == "" {
				t.Errorf("%s: err = %v", name, err)
			}
		}
		return nil
	}).ServeHTTP(httptest.NewRecorder(), req)
}

func TestStreamMeter(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	fs := platform.Client()
	req := newRequest("GET", "/v1/stream", "")
	platform.Sign(req, caller)
	fs.Handler(func(c *backend.Context, w http.ResponseWriter, r *http.Request) error {
		meter := c.MeterStream()
		if c.MeterStream() != meter {
			t.Error("a request has more than one stream meter")
		}
		w.WriteHeader(http.StatusOK)
		dims := map[string]string{"model": "fast"}
		for range 3 {
			if err := meter.Add(backend.Usage{Meter: "tokens", Values: map[string]int64{"output": 2}, Dims: dims}); err != nil {
				t.Error(err)
			}
		}
		if err := meter.Add(backend.Usage{Meter: "tokens", Values: map[string]int64{"output": 2}}); err == nil {
			t.Error("different dims were accepted on one request")
		}
		if err := meter.Add(backend.Usage{Meter: "tokens", Values: map[string]int64{"output": -2}}); err == nil {
			t.Error("a negative value was accepted")
		}
		return nil
	}).ServeHTTP(httptest.NewRecorder(), req)

	if err := fs.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	reports := platform.Reports()
	if len(reports) != 1 || reports[0].Usage["tokens"]["output"] != 6 {
		t.Fatalf("reports = %v", reports)
	}
}

func TestARefusedStreamMeterAddChangesNothing(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	fs := platform.Client()
	req := newRequest("GET", "/v1/stream", "")
	platform.Sign(req, caller)
	fs.Handler(func(c *backend.Context, w http.ResponseWriter, r *http.Request) error {
		meter := c.MeterStream()
		w.WriteHeader(http.StatusOK)
		first := backend.Usage{Meter: "tokens", Values: map[string]int64{"output": 1}, UnitsConsumed: map[string]string{"credits": "999999999"}}
		if err := meter.Add(first); err != nil {
			t.Error(err)
		}
		// The unit total would pass the 9-digit limit, so the whole Add is refused.
		second := backend.Usage{Meter: "tokens", Values: map[string]int64{"output": 5}, UnitsConsumed: map[string]string{"credits": "1"}}
		var refused *backend.UsageError
		if err := meter.Add(second); !errors.As(err, &refused) || refused.Code != backend.ErrorCodeInvalidUnitsConsumed {
			t.Errorf("err = %v, want invalid_units_consumed", err)
		}
		return nil
	}).ServeHTTP(httptest.NewRecorder(), req)

	if err := fs.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	reports := platform.Reports()
	if len(reports) != 1 || reports[0].Usage["tokens"]["output"] != 1 || reports[0].UnitsConsumed["credits"] != "999999999" {
		t.Fatalf("reports = %+v", reports)
	}
}

func TestStreamMeterEndedBeforeTheResponseUsesHeaders(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	fs := platform.Client()
	req := newRequest("GET", "/v1/stream", "")
	platform.Sign(req, caller)
	recorder := httptest.NewRecorder()
	fs.Handler(func(c *backend.Context, _ http.ResponseWriter, _ *http.Request) error {
		return c.MeterStream().Add(backend.Usage{Meter: "tokens", Values: map[string]int64{"output": 7}})
	}).ServeHTTP(recorder, req)

	usage, ok := backendtest.HeaderUsage(recorder.Header())
	if !ok || usage["tokens"]["output"] != 7 {
		t.Errorf("header usage = %v, %v", usage, ok)
	}
	_ = fs.Shutdown(context.Background())
	if reports := platform.Reports(); len(reports) != 0 {
		t.Errorf("usage was also delivered after the response: %v", reports)
	}
}

func TestRequireHelpers(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	code := func(err error) backend.ErrorCode {
		var refused *backend.Error
		if errors.As(err, &refused) {
			return refused.Code
		}
		return ""
	}
	if _, err := backend.RequirePrincipal(nil); code(err) != backend.ErrorCodeContextUnverified {
		t.Errorf("nil context: %v", err)
	}
	check := func(option backendtest.SignOption, fn func(*backend.Context)) {
		t.Helper()
		req := newRequest("GET", "/", "")
		platform.Sign(req, option)
		ran := false
		platform.Client().Handler(func(c *backend.Context, _ http.ResponseWriter, _ *http.Request) error {
			ran = true
			fn(c)
			return nil
		}).ServeHTTP(httptest.NewRecorder(), req)
		if !ran {
			t.Error("handler did not run")
		}
	}
	check(backendtest.Member("org_1", "mem_1", "widgets:*"), func(c *backend.Context) {
		if member, err := backend.RequireMember(c); err != nil || member.MemberID != "mem_1" || member.Via != backend.MemberViaSession {
			t.Errorf("RequireMember = %+v, %v", member, err)
		}
		if _, err := backend.RequireService(c); code(err) != backend.ErrorCodeServiceSubjectRequired {
			t.Errorf("RequireService on a member: %v", err)
		}
		if err := backend.RequirePermission(c, "widgets:write"); err != nil {
			t.Errorf("widgets:* does not grant widgets:write: %v", err)
		}
		if err := backend.RequirePermission(c, "billing:read"); code(err) != backend.ErrorCodePermissionDenied {
			t.Errorf("billing:read: %v", err)
		}
		denied := backend.RequirePermission(c, "billing:read")
		if !errors.Is(denied, &backend.Error{Code: backend.ErrorCodePermissionDenied}) ||
			errors.Is(denied, &backend.Error{Code: backend.ErrorCodePrincipalRequired}) {
			t.Errorf("errors.Is does not match a permission_denied error by its code: %v", denied)
		}
		if kind, ok := c.CredentialKind(); !ok || kind != backend.CredentialKindPortalSession || c.Principal.OrgID != "org_1" {
			t.Errorf("principal = %+v", c.Principal)
		}
		if !c.Environment.IsProduction {
			t.Error("environment is not production")
		}
	})
	check(backendtest.Service("org_1", "svc_1", "key_1"), func(c *backend.Context) {
		service, err := backend.RequireService(c)
		if err != nil || service.ServiceAccountID != "svc_1" || service.KeyID != "key_1" {
			t.Errorf("RequireService = %+v, %v", service, err)
		}
		if _, err := backend.RequireMember(c); code(err) != backend.ErrorCodeMemberSubjectRequired {
			t.Errorf("RequireMember on a service account: %v", err)
		}
		if kind, ok := c.CredentialKind(); !ok || kind != backend.CredentialKindAPIKey {
			t.Errorf("CredentialKind = %q, %v", kind, ok)
		}
	})
}

func TestNewRequiresAValidSecretKey(t *testing.T) {
	t.Setenv(backend.SecretKeyEnv, "")
	for key, want := range map[string]backend.ErrorCode{
		"":              backend.ErrorCodeMissingToken,
		"sk_live_wrong": backend.ErrorCodeInvalidToken,
	} {
		_, err := backend.New(backend.WithSecretKey(key))
		var refused *backend.Error
		if !errors.As(err, &refused) || refused.Code != want {
			t.Errorf("New with key %q: %v, want %s", key, err, want)
		}
	}
	t.Setenv(backend.SecretKeyEnv, "fsrt_test_from_env")
	if _, err := backend.New(); err != nil {
		t.Errorf("New did not read the environment: %v", err)
	}
	// An explicitly empty key (an unset config value, say) is refused; it is
	// never replaced by whatever key the environment happens to hold.
	_, err := backend.New(backend.WithSecretKey(""))
	var refused *backend.Error
	if !errors.As(err, &refused) || refused.Code != backend.ErrorCodeMissingToken {
		t.Errorf("New(WithSecretKey(\"\")) with a key in the environment: %v, want %s", err, backend.ErrorCodeMissingToken)
	}
}

func TestReadyFailsFastOnARejectedKey(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	if err := platform.Client().Ready(context.Background()); err != nil {
		t.Errorf("Ready with a good key: %v", err)
	}
	err := platform.Client(backend.WithSecretKey("fsrt_test_unknown")).Ready(context.Background())
	var refused *backend.Error
	if !errors.As(err, &refused) || refused.Code != backend.ErrorCodeInvalidToken {
		t.Errorf("Ready with an unknown key: %v", err)
	}
}

func TestWebSocketUpgradeStillWorksThroughTheMiddleware(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	server := httptest.NewServer(platform.Client().Handler(func(_ *backend.Context, w http.ResponseWriter, _ *http.Request) error {
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			t.Error("the response writer lost http.Hijacker")
			return nil
		}
		conn, rw, err := hijacker.Hijack()
		if err != nil {
			return err
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\nhello")
		return rw.Flush()
	}))
	defer server.Close()

	req, _ := http.NewRequest("GET", server.URL+"/ws", nil)
	platform.Sign(req, caller)
	conn, err := net.Dial("tcp", strings.TrimPrefix(server.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := req.Write(conn); err != nil {
		t.Fatal(err)
	}
	res, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil || res.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade: %v, %v", res, err)
	}
}

func TestMemoryNonceStore(t *testing.T) {
	store := backend.NewMemoryNonceStore()
	ctx := context.Background()
	if seen, _ := store.CheckAndRemember(ctx, "a"); seen {
		t.Error("a new id was reported as seen")
	}
	if seen, _ := store.CheckAndRemember(ctx, "a"); !seen {
		t.Error("a repeated id was not reported as seen")
	}
	if seen, _ := store.CheckAndRemember(ctx, "b"); seen || store.Len() != 2 {
		t.Errorf("second id: seen=%v len=%d", seen, store.Len())
	}
}

type failingNonceStore struct{}

func (failingNonceStore) CheckAndRemember(context.Context, string) (bool, error) {
	return false, errors.New("store offline")
}

func TestAnUnavailableNonceStoreRefusesRequests(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	req := newRequest("GET", "/", "")
	platform.Sign(req)
	fs := platform.Client(backend.WithNonceStore(failingNonceStore{}))
	if code, _ := verify(t, fs, req); code != string(backend.ErrorCodeReplayedNonce) {
		t.Errorf("code = %q", code)
	}
}

func TestEnvironments(t *testing.T) {
	preview := backendtest.WithPreview("env_preview")
	cases := []struct {
		name     string
		platform []backendtest.PlatformOption
		sign     []backendtest.SignOption
		code     string
	}{
		{name: "production"},
		{name: "a preview environment", platform: []backendtest.PlatformOption{preview},
			sign: []backendtest.SignOption{backendtest.Environment("env_preview")}},
		{name: "a preview environment with a caller", platform: []backendtest.PlatformOption{preview},
			sign: []backendtest.SignOption{caller, backendtest.Environment("env_preview")}},
		{name: "an environment the business does not have",
			sign: []backendtest.SignOption{backendtest.Environment("env_gone")}, code: string(backend.ErrorCodeEnvironmentUnknown)},
		{name: "a preview environment on a production-only key",
			platform: []backendtest.PlatformOption{preview, backendtest.ProductionOnly()},
			sign:     []backendtest.SignOption{backendtest.Environment("env_preview")}, code: string(backend.ErrorCodeEnvironmentMismatch)},
		{name: "production on a production-only key", platform: []backendtest.PlatformOption{backendtest.ProductionOnly()}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			platform := backendtest.NewPlatform(t, tc.platform...)
			req := newRequest("GET", "/v1/widgets", "")
			platform.Sign(req, tc.sign...)
			var seen *backend.Context
			recorder := httptest.NewRecorder()
			platform.Client().Middleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				seen = backend.FromContext(r.Context())
			})).ServeHTTP(recorder, req)

			if tc.code != "" {
				if recorder.Code != 401 || !strings.Contains(recorder.Body.String(), `"`+tc.code+`"`) {
					t.Errorf("got %d %s, want 401 %s", recorder.Code, recorder.Body, tc.code)
				}
				return
			}
			if seen == nil {
				t.Fatalf("refused: %d %s", recorder.Code, recorder.Body)
			}
			wantPreview := len(tc.sign) > 0 && tc.name != "production on a production-only key"
			if seen.Environment.IsProduction == wantPreview {
				t.Errorf("environment = %+v", seen.Environment)
			}
			if wantPreview && (seen.Environment.ID == nil || *seen.Environment.ID != "env_preview" || seen.Environment.Kind != backend.EnvironmentKindPreview) {
				t.Errorf("environment = %+v", seen.Environment)
			}
		})
	}
}

// loggingWriter is the kind of wrapper a logging middleware puts around the
// response: it offers the writer underneath through Unwrap and nothing else.
type loggingWriter struct{ http.ResponseWriter }

func (w loggingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func TestWebSocketUpgradeWorksBehindAnotherMiddleware(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	inner := platform.Client().Handler(func(_ *backend.Context, w http.ResponseWriter, _ *http.Request) error {
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			t.Error("the response writer lost http.Hijacker behind another middleware")
			return nil
		}
		conn, rw, err := hijacker.Hijack()
		if err != nil {
			return err
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\n")
		return rw.Flush()
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inner.ServeHTTP(loggingWriter{w}, r)
	}))
	defer server.Close()

	req, _ := http.NewRequest("GET", server.URL+"/ws", nil)
	platform.Sign(req, caller)
	conn, err := net.Dial("tcp", strings.TrimPrefix(server.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := req.Write(conn); err != nil {
		t.Fatal(err)
	}
	res, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil || res.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade: %v, %v", res, err)
	}
}

func TestIsReady(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	fs := platform.Client()
	if fs.IsReady() {
		t.Error("ready before any configuration was loaded")
	}
	if err := fs.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !fs.IsReady() {
		t.Error("not ready after Ready succeeded")
	}
	rejected := platform.Client(backend.WithSecretKey("fsrt_test_unknown"))
	_ = rejected.Ready(context.Background())
	if rejected.IsReady() {
		t.Error("ready with a rejected secret key")
	}
}

// Many requests at once, on every core, including replays of the same
// request: each distinct request is accepted exactly once.
func TestConcurrentRequestsAreEachAcceptedOnce(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	fs := platform.Client()
	const distinct, copies = 200, 8
	var accepted, replayed atomic.Int64
	var wg sync.WaitGroup
	for i := range distinct {
		signed := newRequest("POST", "/v1/widgets", `{"n":1}`)
		platform.Sign(signed, caller, backendtest.RequestID("req_concurrent_"+strconv.Itoa(i)))
		for range copies {
			wg.Add(1)
			go func() {
				defer wg.Done()
				req := newRequest("POST", "/v1/widgets", `{"n":1}`)
				req.Header = signed.Header.Clone()
				switch code, _ := verify(t, fs, req); code {
				case "":
					accepted.Add(1)
				case string(backend.ErrorCodeReplayedNonce):
					replayed.Add(1)
				default:
					t.Errorf("unexpected refusal %q", code)
				}
			}()
		}
	}
	wg.Wait()
	if accepted.Load() != distinct || replayed.Load() != distinct*(copies-1) {
		t.Errorf("accepted %d and refused %d as replays; want %d and %d",
			accepted.Load(), replayed.Load(), distinct, distinct*(copies-1))
	}
}

func TestUnsignedRequestsNeverReachThePlatform(t *testing.T) {
	var calls atomic.Int64
	unreachable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer unreachable.Close()
	fs, err := backend.New(backend.WithSecretKey("fsrt_test_x"), backend.WithAPIURL(unreachable.URL),
		backend.WithLogger(discard))
	if err != nil {
		t.Fatal(err)
	}
	for range 50 {
		if code, status := verify(t, fs, newRequest("POST", "/v1/widgets", `{}`)); code != string(backend.ErrorCodeMissingSignature) || status != 401 {
			t.Fatalf("got %q (%d)", code, status)
		}
	}
	if calls.Load() != 0 {
		t.Errorf("unsigned requests caused %d calls to the platform", calls.Load())
	}
}

// A handler may hand its context to a goroutine that reports later. That
// report must reach the platform, and must never be written onto a response.
func TestReportAfterTheHandlerReturnedIsDeliveredNotLost(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	fs := platform.Client()
	req := newRequest("POST", "/v1/widgets", "")
	platform.Sign(req, caller)
	var late *backend.Context
	recorder := httptest.NewRecorder()
	// The handler writes nothing, so net/http sends an implicit 200.
	fs.Handler(func(c *backend.Context, _ http.ResponseWriter, _ *http.Request) error {
		late = c
		return nil
	}).ServeHTTP(recorder, req)

	result, err := late.Report(context.Background(), backend.Usage{Meter: "jobs", Values: map[string]int64{"jobs": 1}})
	if err != nil || result.Transport != backend.TransportPostStream {
		t.Fatalf("late report: %+v, %v", result, err)
	}
	if _, ok := backendtest.HeaderUsage(recorder.Header()); ok {
		t.Error("the late report was written onto a response that had already been sent")
	}
	if reports := platform.Reports(); len(reports) != 1 || reports[0].Usage["jobs"]["jobs"] != 1 {
		t.Errorf("reports = %v", reports)
	}
}

func TestReportAfterSwitchingProtocolsIsNotAttachedToTheResponse(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	req := newRequest("GET", "/v1/ws", "")
	platform.Sign(req, caller)
	platform.Client().Handler(func(c *backend.Context, w http.ResponseWriter, r *http.Request) error {
		w.WriteHeader(http.StatusSwitchingProtocols)
		result, err := c.Report(r.Context(), backend.Usage{Meter: "jobs", Values: map[string]int64{"jobs": 1}})
		if err != nil || result.Transport != backend.TransportPostStream {
			t.Errorf("report after 101: %+v, %v", result, err)
		}
		return nil
	}).ServeHTTP(httptest.NewRecorder(), req)
	if len(platform.Reports()) != 1 {
		t.Errorf("reports = %v", platform.Reports())
	}
}

func TestLateDeliveryWaitStopsAtTheCallersDeadline(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	platform.DelayReports(5 * time.Second)
	fs := platform.Client()
	req := newRequest("POST", "/v1/widgets", "")
	platform.Sign(req, caller)
	fs.Handler(func(c *backend.Context, w http.ResponseWriter, r *http.Request) error {
		w.WriteHeader(http.StatusOK)
		ctx, cancel := context.WithTimeout(r.Context(), 150*time.Millisecond)
		defer cancel()
		started := time.Now()
		_, err := c.Report(ctx, backend.Usage{Meter: "jobs", Values: map[string]int64{"jobs": 1}})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("want the caller's deadline error, got %v", err)
		}
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Errorf("the delivery ran %v past a 150ms deadline", elapsed)
		}
		return nil
	}).ServeHTTP(httptest.NewRecorder(), req)
}

func TestLateDeliverySurvivesTheCallerDisconnecting(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	fs := platform.Client()
	req := newRequest("POST", "/v1/widgets", "")
	platform.Sign(req, caller)
	fs.Handler(func(c *backend.Context, w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(http.StatusOK)
		gone, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := c.Report(gone, backend.Usage{Meter: "jobs", Values: map[string]int64{"jobs": 1}})
		if err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
		return nil
	}).ServeHTTP(httptest.NewRecorder(), req)
	if err := fs.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(platform.Reports()) != 1 {
		t.Errorf("usage was dropped because the caller's context was cancelled: %v", platform.Reports())
	}
}

func TestShutdownWaitsForUsageReportedFromAGoroutine(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	platform.DelayReports(300 * time.Millisecond)
	fs := platform.Client()
	req := newRequest("POST", "/v1/widgets", "")
	platform.Sign(req, caller)
	started := make(chan struct{})
	fs.Handler(func(c *backend.Context, w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(http.StatusOK)
		go func() {
			close(started)
			_, _ = c.Report(context.Background(), backend.Usage{Meter: "jobs", Values: map[string]int64{"jobs": 1}})
		}()
		return nil
	}).ServeHTTP(httptest.NewRecorder(), req)
	<-started
	time.Sleep(50 * time.Millisecond)

	if err := fs.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(platform.Reports()) != 1 {
		t.Errorf("Shutdown returned before the delivery finished: %v", platform.Reports())
	}

	expired, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	platform.DelayReports(2 * time.Second)
	other := newRequest("POST", "/v1/widgets", "")
	platform.Sign(other, caller)
	fs.Handler(func(c *backend.Context, w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(http.StatusOK)
		c.MeterStream().Add(backend.Usage{Meter: "jobs", Values: map[string]int64{"jobs": 1}})
		return nil
	}).ServeHTTP(httptest.NewRecorder(), other)
	if err := fs.Shutdown(expired); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Shutdown with an expired context: %v", err)
	}
}

func TestEndingAStreamMeterDoesNotBlockIt(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	platform.DelayReports(time.Second)
	fs := platform.Client()
	req := newRequest("GET", "/v1/stream", "")
	platform.Sign(req, caller)
	fs.Handler(func(c *backend.Context, w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(http.StatusOK)
		meter := c.MeterStream()
		_ = meter.Add(backend.Usage{Meter: "tokens", Values: map[string]int64{"n": 1}})
		go meter.End(context.Background())
		deadline := time.Now().Add(500 * time.Millisecond)
		for !meter.Ended() {
			if time.Now().After(deadline) {
				t.Error("Ended did not report true while the delivery was in flight")
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		started := time.Now()
		if err := meter.Add(backend.Usage{Meter: "tokens", Values: map[string]int64{"n": 1}}); err == nil {
			t.Error("Add after End was accepted")
		}
		if time.Since(started) > 300*time.Millisecond {
			t.Error("Add waited for the delivery to finish")
		}
		// A second End waits for, and returns, the first one's result.
		if result, err := meter.End(context.Background()); err != nil || result.Transport != backend.TransportPostStream {
			t.Errorf("second End: %+v, %v", result, err)
		}
		return nil
	}).ServeHTTP(httptest.NewRecorder(), req)
	if reports := platform.Reports(); len(reports) != 1 || reports[0].Usage["tokens"]["n"] != 1 {
		t.Errorf("reports = %v", reports)
	}
}

func TestRequestsThatCannotVerifyAreRefusedWithoutReadingTheirBody(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	for name, tc := range map[string]struct {
		mutate func(*http.Request)
		code   string
	}{
		"a required header is missing":  {func(r *http.Request) { r.Header.Del(wire.HeaderKeyID) }, string(backend.ErrorCodeMalformedSignature)},
		"the timestamp is stale":        {func(r *http.Request) { r.Header.Set(wire.HeaderTimestamp, "1000000000") }, string(backend.ErrorCodeExpiredSignature)},
		"the timestamp is not a number": {func(r *http.Request) { r.Header.Set(wire.HeaderTimestamp, "soon") }, string(backend.ErrorCodeMalformedSignature)},
	} {
		signed := newRequest("POST", "/v1/widgets", "x")
		platform.Sign(signed)
		body := &countingReader{Reader: strings.NewReader(strings.Repeat("x", 1<<20))}
		req := httptest.NewRequest("POST", "/v1/widgets", body)
		req.Header = signed.Header.Clone()
		tc.mutate(req)
		if code, _ := verify(t, platform.Client(), req); code != tc.code {
			t.Errorf("%s: got %q, want %q", name, code, tc.code)
		}
		if body.read != 0 {
			t.Errorf("%s: read %d bytes of the body", name, body.read)
		}
	}
}

func TestUnsignedWebhooksNeverReachThePlatform(t *testing.T) {
	var calls atomic.Int64
	counting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer counting.Close()
	fs, err := backend.New(backend.WithSecretKey("fsrt_test_x"), backend.WithAPIURL(counting.URL),
		backend.WithLogger(discard))
	if err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	fs.Middleware(http.NotFoundHandler()).ServeHTTP(recorder,
		httptest.NewRequest("POST", backend.WebhookPath, strings.NewReader(`{}`)))
	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), string(backend.WebhookVerificationReasonMissingHeaders)) {
		t.Errorf("got %d %s", recorder.Code, recorder.Body)
	}
	if calls.Load() != 0 {
		t.Errorf("an unsigned webhook caused %d calls to the platform", calls.Load())
	}

	// Headers that are present but cannot be valid are refused as cheaply.
	for timestamp, want := range map[string]string{"1": string(backend.WebhookVerificationReasonTimestampOutOfTolerance), "soon": string(backend.WebhookVerificationReasonInvalidTimestamp)} {
		stale := httptest.NewRequest("POST", backend.WebhookPath, strings.NewReader(`{}`))
		stale.Header.Set(wire.HeaderWebhookID, "evt_1")
		stale.Header.Set(wire.HeaderWebhookTimestamp, timestamp)
		stale.Header.Set(wire.HeaderWebhookSignature, "v1,AAAA")
		recorder = httptest.NewRecorder()
		fs.Middleware(http.NotFoundHandler()).ServeHTTP(recorder, stale)
		if recorder.Code != http.StatusUnauthorized || !strings.Contains(recorder.Body.String(), want) {
			t.Errorf("timestamp %q: got %d %s", timestamp, recorder.Code, recorder.Body)
		}
	}
	if calls.Load() != 0 {
		t.Errorf("a webhook with an impossible timestamp caused %d calls to the platform", calls.Load())
	}
}

// The platform accepts the same delivery twice and records it once, which is
// what makes a retry after a lost answer safe.
func TestRetriedDeliveryIsRecordedOnce(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	var first atomic.Bool
	var attempts, complaints atomic.Int64
	transport := roundTripper(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "metering") {
			attempts.Add(1)
		}
		res, err := http.DefaultTransport.RoundTrip(r)
		// Lose the answer to the first delivery, after the platform took it.
		if err == nil && strings.Contains(r.URL.Path, "metering") && first.CompareAndSwap(false, true) {
			_ = res.Body.Close()
			return nil, errors.New("connection reset")
		}
		return res, err
	})
	fs := platform.Client(backend.WithHTTPClient(&http.Client{Transport: transport}),
		backend.WithLogger(slog.New(countingHandler{&complaints})))
	handler := fs.Handler(func(c *backend.Context, w http.ResponseWriter, r *http.Request) error {
		w.WriteHeader(http.StatusOK)
		_, err := c.Report(r.Context(), backend.Usage{Meter: "jobs", Values: map[string]int64{"jobs": 1}})
		return err
	})
	req := httptest.NewRequest("POST", "/v1/widgets", strings.NewReader(`{}`))
	platform.Sign(req, backendtest.Member("org_1", "mem_1"))
	fs.Middleware(handler).ServeHTTP(httptest.NewRecorder(), req)
	if err := fs.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if attempts.Load() < 2 || complaints.Load() != 0 {
		t.Fatalf("attempts = %d, failures logged = %d; want a retry that succeeds", attempts.Load(), complaints.Load())
	}
	if reports := platform.Reports(); len(reports) != 1 {
		t.Errorf("recorded %d reports for one delivery sent twice", len(reports))
	}
}

// discard is a logger that drops every record.
var discard = slog.New(slog.DiscardHandler)

// countingHandler counts the records logged through it.
type countingHandler struct{ count *atomic.Int64 }

func (h countingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h countingHandler) Handle(context.Context, slog.Record) error {
	h.count.Add(1)
	return nil
}

func (h countingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h countingHandler) WithGroup(string) slog.Handler { return h }

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A key's backend ids can grow while the process runs (a new preview
// deployment bound to the same origin). The gateway signs requests for the new
// id at once, so an unknown id triggers one rate-limited refresh, and only
// after the signature has verified.
func TestBackendAddedAfterStartupIsAcceptedAfterOneRefresh(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	fs := platform.Client()
	warm := newRequest("POST", "/", "")
	platform.Sign(warm)
	if code, _ := verify(t, fs, warm); code != "" {
		t.Fatalf("warm-up request refused: %s", code)
	}
	if got := platform.Bootstraps(); got != 1 {
		t.Fatalf("bootstraps after warm-up = %d, want 1", got)
	}

	platform.AddBackend("be_preview")
	req := newRequest("POST", "/", "")
	platform.Sign(req, backendtest.Backend("be_preview"))
	if code, status := verify(t, fs, req); code != "" {
		t.Fatalf("new backend refused: %s (%d)", code, status)
	}
	if got := platform.Bootstraps(); got != 2 {
		t.Fatalf("bootstraps = %d, want 2 (one refresh)", got)
	}
}

func TestUnknownBackendWithABadSignatureNeverRefreshes(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	fs := platform.Client()
	warm := newRequest("POST", "/", "")
	platform.Sign(warm)
	verify(t, fs, warm)
	platform.AddBackend("be_preview")
	before := platform.Bootstraps()

	req := newRequest("POST", "/", "")
	platform.Sign(req, backendtest.Backend("be_preview"))
	req.Header.Set("x-fs-request-id", "req_tampered")
	if code, _ := verify(t, fs, req); code != "bad_signature" {
		t.Fatalf("code = %q, want bad_signature", code)
	}
	if got := platform.Bootstraps(); got != before {
		t.Fatalf("bootstraps = %d, want %d: an unverified request refreshed", got, before)
	}
}

func TestUnknownBackendRefreshesAreRateLimited(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	fs := platform.Client()
	warm := newRequest("POST", "/", "")
	platform.Sign(warm)
	verify(t, fs, warm)
	before := platform.Bootstraps()

	for i := 0; i < 20; i++ {
		req := newRequest("POST", "/", "")
		platform.Sign(req, backendtest.Backend("be_flood"))
		if code, _ := verify(t, fs, req); code != "route_mismatch" {
			t.Fatalf("request %d: code = %q, want route_mismatch", i, code)
		}
	}
	if got := platform.Bootstraps() - before; got != 1 {
		t.Fatalf("refreshes = %d, want 1", got)
	}
}

func TestUnknownBackendAndRouteShareOneRefresh(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	fs := platform.Client()
	warm := newRequest("POST", "/", "")
	platform.Sign(warm)
	verify(t, fs, warm)
	before := platform.Bootstraps()

	platform.AddBackend("be_preview")
	req := newRequest("POST", "/", "")
	platform.Sign(req, backendtest.Backend("be_preview"), backendtest.Route("route_new"))
	if code, _ := verify(t, fs, req); code != "route_unknown" {
		t.Fatalf("code = %q, want route_unknown", code)
	}
	if got := platform.Bootstraps() - before; got != 1 {
		t.Fatalf("refreshes = %d, want 1 shared refresh", got)
	}
}

// A later gate reads the refresh this request already made, even when its own
// rate-limit slot is spent: the backend gate's refresh found the new route too.
func TestLaterGateReusesTheRequestsRefreshWhenItsSlotIsSpent(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	fs := platform.Client()
	early := newRequest("POST", "/", "")
	platform.Sign(early, backendtest.Route("route_new"))
	if code, _ := verify(t, fs, early); code != "route_unknown" {
		t.Fatalf("early code = %q, want route_unknown", code)
	}
	before := platform.Bootstraps()

	platform.AddBackend("be_preview")
	platform.AddRoute("route_new")
	req := newRequest("POST", "/", "")
	platform.Sign(req, backendtest.Backend("be_preview"), backendtest.Route("route_new"))
	if code, _ := verify(t, fs, req); code != "" {
		t.Fatalf("code = %q, want the request accepted", code)
	}
	if got := platform.Bootstraps() - before; got != 1 {
		t.Fatalf("refreshes = %d, want 1", got)
	}
}
