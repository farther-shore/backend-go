package backendgin_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	backend "github.com/farther-shore/backend-go"
	"github.com/farther-shore/backend-go/backendtest"
	backendgin "github.com/farther-shore/backend-go/gin"
	"github.com/farther-shore/backend-go/internal/conformance"
	"github.com/farther-shore/backend-go/internal/wire"
	"github.com/gin-gonic/gin"
)

func TestConformance(t *testing.T) {
	gin.SetMode(gin.TestMode)
	conformance.Run(t, func(fs *backend.Client, ran func()) conformance.App {
		router := gin.New()
		router.Use(backendgin.Middleware(fs))
		probe := func(c *gin.Context) { ran() }

		router.POST("/v1/echo", backendgin.Require(), probe, func(c *gin.Context) {
			var body any
			if err := c.ShouldBindJSON(&body); err != nil {
				c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": string(backend.ErrorCodeInvalidJSON)})
				return
			}
			fsc := backendgin.FromContext(c)
			if _, err := fsc.Report(c.Request.Context(), conformance.Call); err != nil {
				backendgin.Abort(c, err)
				return
			}
			names := make([]string, 0, len(c.Request.Header))
			for name := range c.Request.Header {
				names = append(names, name)
			}
			c.JSON(http.StatusOK, gin.H{
				"body": body, "org": fsc.Principal.OrgID,
				"platformHeaders": conformance.PlatformHeaders(names), "query": c.Request.URL.RawQuery,
			})
		})
		router.POST("/v1/admin", backendgin.Require(backend.WithPermission("admin:write")), probe, func(c *gin.Context) {
			c.JSON(http.StatusOK, gin.H{"ok": true})
		})
		router.POST("/v1/upload", backendgin.Require(), probe, func(c *gin.Context) {
			n, _ := io.Copy(io.Discard, c.Request.Body)
			c.JSON(http.StatusOK, gin.H{"bytes": n})
		})
		router.GET("/v1/stream", backendgin.Require(), probe, func(c *gin.Context) {
			meter := backendgin.FromContext(c).MeterStream()
			for _, chunk := range []string{"a", "b", "c"} {
				if err := meter.Add(conformance.Tokens(2)); err != nil {
					backendgin.Abort(c, err)
					return
				}
				_, _ = c.Writer.WriteString(chunk)
				c.Writer.Flush()
			}
			_, _ = meter.End(c.Request.Context())
		})
		router.GET("/v1/stream-forever", backendgin.Require(), probe, func(c *gin.Context) {
			_ = backendgin.FromContext(c).MeterStream().Add(conformance.Tokens(5))
			_, _ = c.Writer.WriteString("x")
			c.Writer.Flush()
			<-c.Request.Context().Done()
		})
		server := httptest.NewServer(router)
		return conformance.App{URL: server.URL, Close: server.Close}
	})
}

func TestVerifiedContextIsReachableBothWays(t *testing.T) {
	gin.SetMode(gin.TestMode)
	platform := backendtest.NewPlatform(t)
	router := gin.New()
	router.Use(backendgin.Middleware(platform.Client()))
	router.GET("/v1/me", func(c *gin.Context) {
		fromGin := backendgin.FromContext(c)
		if fromGin == nil || fromGin != backend.FromContext(c.Request.Context()) {
			t.Error("the gin context and the request context disagree")
		}
		if err := backend.RequirePermission(fromGin, "billing:read"); err != nil {
			backendgin.Abort(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	})

	req := httptest.NewRequest("GET", "/v1/me", nil)
	platform.Sign(req, backendtest.Member("org_1", "mem_1", "widgets:read"))
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusForbidden || !strings.Contains(recorder.Body.String(), `"permission_denied"`) {
		t.Errorf("got %d %s", recorder.Code, recorder.Body)
	}
}

func TestUnmatchedRouteIsStillVerified(t *testing.T) {
	gin.SetMode(gin.TestMode)
	platform := backendtest.NewPlatform(t)
	router := gin.New()
	router.Use(backendgin.Middleware(platform.Client()))

	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest("GET", "/nope", nil))
	if recorder.Code != http.StatusUnauthorized {
		t.Errorf("an unsigned request for an unknown route got %d, want 401", recorder.Code)
	}
}

func TestWebhooksAreHandled(t *testing.T) {
	gin.SetMode(gin.TestMode)
	platform := backendtest.NewPlatform(t)
	handled := ""
	fs := platform.Client(backend.WithWebhookHandler(backend.WebhookEventTypePaymentFailed,
		func(_ context.Context, event *backend.WebhookEvent) error {
			handled = event.ID
			return nil
		}))
	router := gin.New()
	router.Use(backendgin.Middleware(fs))

	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, platform.Webhook(backend.WebhookEventTypePaymentFailed, map[string]any{"invoiceId": "in_1"}, backendtest.WebhookID("evt_gin")))
	if recorder.Code != http.StatusOK || handled != "evt_gin" || !strings.Contains(recorder.Body.String(), `"handled"`) {
		t.Errorf("got %d %s, handled %q", recorder.Code, recorder.Body, handled)
	}

	unsigned := httptest.NewRecorder()
	router.ServeHTTP(unsigned, httptest.NewRequest("POST", backend.WebhookPath, strings.NewReader(`{}`)))
	if unsigned.Code != http.StatusBadRequest {
		t.Errorf("an unsigned delivery got %d, want 400", unsigned.Code)
	}
}

// Gin reuses its response writer for the next request. Usage reported after a
// handler has returned must go to the platform, never onto whichever response
// that writer now belongs to.
func TestLateReportNeverLandsOnAnotherRequestsResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	platform := backendtest.NewPlatform(t)
	router := gin.New()
	router.Use(backendgin.Middleware(platform.Client()))
	var first *backend.Context
	reported := make(chan struct{})
	router.GET("/v1/first", func(c *gin.Context) {
		first = backendgin.FromContext(c)
		c.Status(http.StatusNoContent)
	})
	router.GET("/v1/second", func(c *gin.Context) {
		// While this request is in flight, the first request reports late.
		result, err := first.Report(context.Background(), backend.Usage{Meter: "jobs", Values: map[string]int64{"jobs": 1}})
		if err != nil || result.Transport != backend.TransportPostStream {
			t.Errorf("late report: %+v, %v", result, err)
		}
		close(reported)
		c.Status(http.StatusNoContent)
	})
	send := func(path string, options ...backendtest.SignOption) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		platform.Sign(req, options...)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, req)
		return recorder
	}
	send("/v1/first", backendtest.Member("org_1", "mem_1"))
	second := send("/v1/second", backendtest.Member("org_2", "mem_2"))
	<-reported

	for name := range second.Header() {
		if strings.HasPrefix(strings.ToLower(name), wire.HeaderMetering) {
			t.Errorf("another request's usage and secret key were written onto this response (%s)", name)
		}
	}
	if reports := platform.Reports(); len(reports) != 1 || reports[0].Usage["jobs"]["jobs"] != 1 {
		t.Errorf("reports = %v", reports)
	}
}

func TestPanickingHandlerStillClosesTheResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	platform := backendtest.NewPlatform(t)
	router := gin.New()
	router.Use(gin.CustomRecovery(func(c *gin.Context, _ any) { c.AbortWithStatus(http.StatusInternalServerError) }))
	router.Use(backendgin.Middleware(platform.Client()))
	var first *backend.Context
	router.GET("/v1/panic", func(c *gin.Context) {
		first = backendgin.FromContext(c)
		_ = first.MeterStream().Add(backend.Usage{Meter: "tokens", Values: map[string]int64{"n": 3}})
		panic("boom")
	})
	router.GET("/v1/after", func(c *gin.Context) {
		_, _ = first.Report(context.Background(), backend.Usage{Meter: "jobs", Values: map[string]int64{"jobs": 1}})
		c.Status(http.StatusNoContent)
	})
	send := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		platform.Sign(req, backendtest.Member("org_1", "mem_1"))
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, req)
		return recorder
	}
	if res := send("/v1/panic"); res.Code != http.StatusInternalServerError {
		t.Fatalf("panic request: %d", res.Code)
	}
	after := send("/v1/after")
	for name := range after.Header() {
		if strings.HasPrefix(strings.ToLower(name), wire.HeaderMetering) {
			t.Errorf("usage from the panicked request was written onto a later response (%s)", name)
		}
	}
}

func TestRefusedRequestsAreLoggedOnce(t *testing.T) {
	gin.SetMode(gin.TestMode)
	platform := backendtest.NewPlatform(t)
	var logs bytes.Buffer
	router := gin.New()
	router.Use(backendgin.Middleware(platform.Client(backend.WithLogger(slog.New(slog.NewTextHandler(&logs, nil))))))
	router.GET("/v1/me", backendgin.Require(), func(c *gin.Context) { c.Status(http.StatusNoContent) })

	stale := httptest.NewRequest("GET", "/v1/me", nil)
	platform.Sign(stale, backendtest.ForSecretKey("fsrt_test_other"))
	router.ServeHTTP(httptest.NewRecorder(), stale)
	if got := logs.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "reason=key_not_authorized") {
		t.Errorf("logged %q, want one warning with the reason", got)
	}

	logs.Reset()
	noCaller := httptest.NewRequest("GET", "/v1/me", nil)
	platform.Sign(noCaller)
	router.ServeHTTP(httptest.NewRecorder(), noCaller)
	if logs.Len() != 0 {
		t.Errorf("a verified request without a caller was logged: %q", logs.String())
	}
}

func TestRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(*gin.Context) {})
	handler := func(*gin.Context) {}
	router.POST("/v1/widgets", handler)
	router.GET("/v1/widgets/:id", handler)
	router.GET("/v1/files/*path", handler)
	got := map[backend.Route]bool{}
	for _, route := range backendgin.Routes(router) {
		got[route] = true
	}
	want := map[backend.Route]bool{
		{Method: "POST", Path: "/v1/widgets"}: true, {Method: "GET", Path: "/v1/widgets/:id"}: true, {Method: "GET", Path: "/v1/files/**"}: true,
	}
	if !maps.Equal(got, want) {
		t.Errorf("Routes = %v, want %v", got, want)
	}
}

func TestABackendServedUnderABasePath(t *testing.T) {
	gin.SetMode(gin.TestMode)
	platform := backendtest.NewPlatform(t)
	router := gin.New()
	router.Use(backendgin.Middleware(platform.Client(backend.WithBasePath("/api"))))
	router.POST("/api/v1/widgets", func(c *gin.Context) { c.Status(http.StatusOK) })

	request, _ := http.NewRequest("POST", "http://example.test/v1/widgets", http.NoBody)
	platform.Sign(request)
	webhook := platform.Webhook(backend.WebhookEventTypePaymentFailed, map[string]any{"invoiceId": "in_1"})
	for _, arrived := range []*http.Request{request, webhook} {
		arrived.URL.Path = "/api" + arrived.URL.Path
		arrived.RequestURI = ""
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, arrived)
		if recorder.Code != http.StatusOK {
			t.Errorf("%s got %d %s", arrived.URL.Path, recorder.Code, recorder.Body)
		}
	}
}

// Mounting the middleware on the engine and again on a group, or wrapping the
// engine with the net/http middleware as well, verifies the request once.
func TestMountingTwiceVerifiesOnce(t *testing.T) {
	gin.SetMode(gin.TestMode)
	platform := backendtest.NewPlatform(t)
	fs := platform.Client()
	router := gin.New()
	router.Use(backendgin.Middleware(fs))
	group := router.Group("/v1", backendgin.Middleware(fs))
	group.GET("/me", backendgin.Require(), func(c *gin.Context) {
		if backendgin.FromContext(c) != backend.FromContext(c.Request.Context()) {
			t.Error("the gin context and the request context disagree")
		}
		c.Status(http.StatusNoContent)
	})

	for name, handler := range map[string]http.Handler{"engine and group": router, "net/http around the engine": fs.Middleware(router)} {
		req := httptest.NewRequest("GET", "/v1/me", nil)
		platform.Sign(req, backendtest.Member("org_1", "mem_1"))
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		if recorder.Code != http.StatusNoContent {
			t.Errorf("%s: got %d %s, want 204", name, recorder.Code, recorder.Body)
		}
	}

	unsigned := httptest.NewRecorder()
	fs.Middleware(router).ServeHTTP(unsigned, httptest.NewRequest("GET", "/v1/me", nil))
	if unsigned.Code != http.StatusUnauthorized {
		t.Errorf("an unsigned request got %d, want 401", unsigned.Code)
	}
}

// Gin answers a trailing-slash redirect before any middleware runs. With the
// redirects off, as the documentation recommends, the request is verified
// first like any other.
func TestUnsignedRequestsAreRefusedBeforeARedirect(t *testing.T) {
	gin.SetMode(gin.TestMode)
	platform := backendtest.NewPlatform(t)
	router := gin.New()
	router.RedirectTrailingSlash = false
	router.RedirectFixedPath = false
	router.Use(backendgin.Middleware(platform.Client()))
	router.GET("/v1/widgets", func(c *gin.Context) { c.Status(http.StatusNoContent) })

	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest("GET", "/v1/widgets/", nil))
	if recorder.Code != http.StatusUnauthorized {
		t.Errorf("an unsigned request for a path Gin would redirect got %d, want 401", recorder.Code)
	}
}

// A handler that panics gave the caller no result, so the usage it had
// reported is not billed. Recovery is mounted first, so it answers after the
// SDK has taken the usage back.
func TestAPanicDropsTheUsageReportedBeforeIt(t *testing.T) {
	gin.SetMode(gin.TestMode)
	platform := backendtest.NewPlatform(t)
	fs := platform.Client()
	router := gin.New()
	router.Use(gin.CustomRecovery(func(c *gin.Context, _ any) { c.AbortWithStatus(http.StatusInternalServerError) }))
	router.Use(backendgin.Middleware(fs))
	router.GET("/v1/panic", func(c *gin.Context) {
		verified := backendgin.FromContext(c)
		if _, err := verified.Report(c.Request.Context(), backend.Usage{Meter: "jobs", Values: map[string]int64{"jobs": 1}}); err != nil {
			t.Error(err)
		}
		if err := verified.MeterStream().Add(backend.Usage{Meter: "tokens", Values: map[string]int64{"n": 3}}); err != nil {
			t.Error(err)
		}
		panic("boom")
	})
	req := httptest.NewRequest("GET", "/v1/panic", nil)
	platform.Sign(req, backendtest.Member("org_1", "mem_1"))
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)
	if err := fs.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, onResponse := backendtest.HeaderUsage(recorder.Header())
	if recorder.Code != http.StatusInternalServerError || onResponse || len(platform.Reports()) != 0 {
		t.Errorf("status %d, usage on the response = %v, reports afterwards = %d; want 500 and none", recorder.Code, onResponse, len(platform.Reports()))
	}
}

// An event goes on a call of its own, at once, whatever becomes of the
// response: nothing is kept for the response to carry.
func TestATrackedEventGoesOnItsOwnCallThroughGin(t *testing.T) {
	gin.SetMode(gin.TestMode)
	platform := backendtest.NewPlatform(t, backendtest.InMemory())
	var logs bytes.Buffer
	calls := &eventCalls{next: platform.HTTPClient().Transport}
	fs := platform.Client(backend.WithHTTPClient(&http.Client{Transport: calls}),
		backend.WithLogger(slog.New(slog.NewTextHandler(&logs, nil))))
	usage := backend.Usage{Meter: "jobs", Values: map[string]int64{"jobs": 1}}
	// tracked is a handler's work: an event, its usage, and an event more.
	tracked := func(c *gin.Context) {
		verified := backendgin.FromContext(c)
		verified.Track("import.started", nil)
		if _, err := verified.Report(c.Request.Context(), usage); err != nil {
			t.Error(err)
		}
		verified.Track("import.finished", map[string]any{"rows": 1200})
	}
	hangUp := func() {}
	router := gin.New()
	router.Use(gin.CustomRecovery(func(c *gin.Context, _ any) { c.AbortWithStatus(http.StatusInternalServerError) }))
	router.Use(backendgin.Middleware(fs))
	router.POST("/v1/billed", func(c *gin.Context) {
		tracked(c)
		c.Status(http.StatusNoContent)
	})
	router.POST("/v1/started", func(c *gin.Context) {
		verified := backendgin.FromContext(c)
		if _, err := verified.Report(c.Request.Context(), usage); err != nil {
			t.Error(err)
		}
		c.String(http.StatusOK, "ok")
		verified.Track("import.started", nil)
		verified.Track("import.finished", nil)
	})
	router.POST("/v1/failed", func(c *gin.Context) {
		tracked(c)
		panic("boom")
	})
	// The caller hangs up before the handler answers.
	router.POST("/v1/gone", func(c *gin.Context) {
		hangUp()
		if c.Request.Context().Err() == nil {
			t.Error("the request's context is still live")
		}
		tracked(c)
		c.Status(http.StatusNoContent)
	})
	// Flush does not wait for the response, so a handler can call it: when
	// it returns, the platform has the event.
	router.POST("/v1/flushed", func(c *gin.Context) {
		recorded := len(platform.Tracked())
		backendgin.FromContext(c).Track("report.viewed", nil)
		if err := fs.Flush(c.Request.Context()); err != nil || len(platform.Tracked()) != recorded+1 {
			t.Errorf("Flush inside the handler returned %v with %d events recorded", err, len(platform.Tracked())-recorded)
		}
		c.Status(http.StatusNoContent)
	})
	serve := func(path string) http.Header {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		hangUp = cancel
		req := httptest.NewRequest("POST", path, nil).WithContext(ctx)
		platform.Sign(req, backendtest.Member("org_1", "mem_1"))
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, req)
		if err := fs.Flush(context.Background()); err != nil {
			t.Fatal(err)
		}
		return recorder.Header()
	}

	for _, route := range []struct {
		path   string
		events int
		billed bool
	}{
		{"/v1/billed", 2, true},
		{"/v1/started", 2, true},
		{"/v1/failed", 2, false},
		{"/v1/gone", 2, true},
		{"/v1/flushed", 1, false},
	} {
		recorded, sent := len(platform.Tracked()), calls.count.Load()
		header := serve(route.path)
		// One Track is one call of its own, whatever became of the response.
		after := platform.Tracked()
		if len(after)-recorded != route.events || calls.count.Load()-sent != int64(route.events) {
			t.Errorf("%s: %d events recorded on %d calls, want %d on as many", route.path, len(after)-recorded, calls.count.Load()-sent, route.events)
		}
		for _, event := range after[recorded:] {
			if event.SubscriberID != "org_1" || event.RequestID == "" {
				t.Errorf("%s: event does not name its customer and request: %+v", route.path, event)
			}
		}
		// Usage is billed as before, and its header never carries an event.
		if _, billed := backendtest.HeaderUsage(header); billed != route.billed || strings.Contains(header.Get(wire.HeaderMetering), "events") {
			t.Errorf("%s: usage on the response = %v, want %v, in the header %q", route.path, billed, route.billed, header.Get(wire.HeaderMetering))
		}
	}
	if logs.Len() != 0 {
		t.Errorf("logged %q", logs.String())
	}
}

// eventCalls counts the calls that carry events to the platform. The platform
// lists an event once however often it is sent, so only the calls show that
// none was sent twice.
type eventCalls struct {
	next  http.RoundTripper
	count atomic.Int64
}

func (c *eventCalls) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		if bytes.Contains(body, []byte(`"events"`)) {
			c.count.Add(1)
		}
	}
	return c.next.RoundTrip(r)
}
