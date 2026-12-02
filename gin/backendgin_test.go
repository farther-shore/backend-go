package backendgin_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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
