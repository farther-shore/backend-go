package backendfiber_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	backend "github.com/farther-shore/backend-go"
	"github.com/farther-shore/backend-go/backendtest"
	backendfiber "github.com/farther-shore/backend-go/fiber"
	"github.com/farther-shore/backend-go/internal/conformance"
	"github.com/farther-shore/backend-go/internal/wire"
	"github.com/gofiber/fiber/v3"
)

func serve(t *testing.T, app *fiber.App) conformance.App {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = app.Listener(listener, fiber.ListenConfig{DisableStartupMessage: true})
	}()
	return conformance.App{
		URL: "http://" + listener.Addr().String(),
		Close: func() {
			_ = app.ShutdownWithTimeout(5 * time.Second)
			<-done
		},
	}
}

func TestConformance(t *testing.T) {
	conformance.Run(t, func(fs *backend.Client, ran func()) conformance.App {
		app := fiber.New(fiber.Config{BodyLimit: 16 * 1024 * 1024})
		app.Use(backendfiber.Middleware(fs))
		probe := func(c fiber.Ctx) error {
			ran()
			return c.Next()
		}

		app.Post("/v1/echo", backendfiber.Require(), probe, func(c fiber.Ctx) error {
			var body any
			if err := c.Bind().JSON(&body); err != nil {
				return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": string(backend.ErrorCodeInvalidJSON)})
			}
			fsc := backendfiber.FromContext(c)
			if _, err := fsc.Report(c.Context(), conformance.Call); err != nil {
				return err
			}
			var names []string
			for name := range c.Request().Header.All() {
				names = append(names, string(name))
			}
			sort.Strings(names)
			return c.JSON(fiber.Map{
				"body": body, "org": fsc.Principal.OrgID,
				"platformHeaders": conformance.PlatformHeaders(names),
				"query":           string(c.Request().URI().QueryString()),
			})
		})
		app.Post("/v1/admin", backendfiber.Require(backend.WithPermission("admin:write")), probe, func(c fiber.Ctx) error {
			return c.JSON(fiber.Map{"ok": true})
		})
		app.Post("/v1/upload", backendfiber.Require(), probe, func(c fiber.Ctx) error {
			return c.JSON(fiber.Map{"bytes": len(c.BodyRaw())})
		})
		app.Get("/v1/stream", backendfiber.Require(), probe, func(c fiber.Ctx) error {
			meter := backendfiber.FromContext(c).MeterStream()
			return backendfiber.SendStreamWriter(c, func(w *bufio.Writer) {
				for _, chunk := range []string{"a", "b", "c"} {
					_ = meter.Add(conformance.Tokens(2))
					_, _ = w.WriteString(chunk)
					if w.Flush() != nil {
						return
					}
				}
			})
		})
		app.Get("/v1/stream-forever", backendfiber.Require(), probe, func(c fiber.Ctx) error {
			meter := backendfiber.FromContext(c).MeterStream()
			return backendfiber.SendStreamWriter(c, func(w *bufio.Writer) {
				_ = meter.Add(conformance.Tokens(5))
				// A Fiber stream learns the caller has gone only by writing.
				for {
					_, _ = w.WriteString("x")
					if w.Flush() != nil {
						return
					}
					time.Sleep(5 * time.Millisecond)
				}
			})
		})
		return serve(t, app)
	})
}

func TestTypedErrorsFromHandlersBecomeRefusals(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, err error) error {
		return c.Status(fiber.StatusTeapot).SendString("app error handler: " + err.Error())
	}})
	app.Use(backendfiber.Middleware(platform.Client()))
	app.Get("/v1/billing", func(c fiber.Ctx) error {
		return backend.RequirePermission(backendfiber.FromContext(c), "billing:read")
	})
	app.Get("/v1/broken", func(c fiber.Ctx) error { return io.ErrUnexpectedEOF })

	send := func(path string) (int, string) {
		req, _ := http.NewRequest("GET", "http://example.test"+path, nil)
		platform.Sign(req, backendtest.Member("org_1", "mem_1", "widgets:read"))
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(body)
	}
	if status, body := send("/v1/billing"); status != 403 || !strings.Contains(body, `"permission_denied"`) {
		t.Errorf("permission error: %d %s", status, body)
	}
	if status, body := send("/v1/broken"); status != fiber.StatusTeapot || !strings.Contains(body, "app error handler") {
		t.Errorf("the app's own error handler was bypassed: %d %s", status, body)
	}
}

func TestPathIsVerifiedAsSent(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	app := fiber.New()
	app.Use(backendfiber.Middleware(platform.Client()))
	app.Get("/v1/files/*", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusNoContent) })

	req, _ := http.NewRequest("GET", "http://example.test/v1/files/a%2Fb?x=%20y", nil)
	platform.Sign(req)
	res, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != fiber.StatusNoContent {
		body, _ := io.ReadAll(res.Body)
		t.Errorf("an encoded path was refused: %d %s", res.StatusCode, body)
	}
}

func TestWebhooksAreHandled(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	handled := ""
	fs := platform.Client(backend.WithWebhookHandler(backend.WebhookEventTypePaymentFailed,
		func(_ context.Context, event *backend.WebhookEvent) error {
			handled = event.ID
			return nil
		}))
	app := fiber.New()
	app.Use(backendfiber.Middleware(fs))

	res, err := app.Test(platform.Webhook(backend.WebhookEventTypePaymentFailed, map[string]any{"invoiceId": "in_1"}, backendtest.WebhookID("evt_fiber")))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != fiber.StatusOK || handled != "evt_fiber" || !strings.Contains(string(body), `"handled"`) {
		t.Errorf("got %d %s, handled %q", res.StatusCode, body, handled)
	}

	unsigned, _ := http.NewRequest("POST", "http://example.test"+backend.WebhookPath, strings.NewReader(`{}`))
	res, err = app.Test(unsigned)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != fiber.StatusBadRequest {
		t.Errorf("an unsigned delivery got %d, want 400", res.StatusCode)
	}
}

// Fiber reuses its context for the next request. After a handler returns or
// panics, the SDK must not write usage through it again.
func TestLateReportNeverLandsOnAnotherRequestsResponse(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, _ error) error {
		return c.SendStatus(fiber.StatusInternalServerError)
	}})
	app.Use(func(c fiber.Ctx) (err error) {
		defer func() {
			if recover() != nil {
				err = c.SendStatus(fiber.StatusInternalServerError)
			}
		}()
		return c.Next()
	})
	app.Use(backendfiber.Middleware(platform.Client()))
	var returned, panicked *backend.Context
	app.Get("/v1/returns", func(c fiber.Ctx) error {
		returned = backendfiber.FromContext(c)
		return c.SendStatus(fiber.StatusNoContent)
	})
	app.Get("/v1/panics", func(c fiber.Ctx) error {
		panicked = backendfiber.FromContext(c)
		panic("boom")
	})
	app.Get("/v1/later", func(c fiber.Ctx) error {
		for _, earlier := range []*backend.Context{returned, panicked} {
			result, err := earlier.Report(context.Background(), backend.Usage{Meter: "jobs", Values: map[string]int64{"jobs": 1}})
			if err != nil || result.Transport != backend.TransportPostStream {
				t.Errorf("late report: %+v, %v", result, err)
			}
		}
		return c.SendStatus(fiber.StatusNoContent)
	})
	send := func(path, org string) *http.Response {
		req, _ := http.NewRequest("GET", "http://example.test"+path, nil)
		platform.Sign(req, backendtest.Member(org, "mem_1"))
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	send("/v1/returns", "org_1")
	if res := send("/v1/panics", "org_1"); res.StatusCode != fiber.StatusInternalServerError {
		t.Fatalf("panic request: %d", res.StatusCode)
	}
	later := send("/v1/later", "org_2")
	for name := range later.Header {
		if strings.HasPrefix(strings.ToLower(name), wire.HeaderMetering) {
			t.Errorf("another request's usage and secret key were written onto this response (%s)", name)
		}
	}
	if reports := platform.Reports(); len(reports) != 2 {
		t.Errorf("reports = %v", reports)
	}
}

// Fiber runs a stream writer on another goroutine as soon as it is set, while
// the handler is still returning. A report from the writer must not touch the
// response headers from there.
func TestStreamWriterNeverWritesResponseHeaders(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	app := fiber.New()
	app.Use(backendfiber.Middleware(platform.Client()))
	transports := make(chan backend.Transport, 1)
	app.Get("/v1/stream", func(c fiber.Ctx) error {
		verified := backendfiber.FromContext(c)
		err := backendfiber.SendStreamWriter(c, func(w *bufio.Writer) {
			result, _ := verified.Report(context.Background(), backend.Usage{Meter: "jobs", Values: map[string]int64{"jobs": 1}})
			transports <- result.Transport
			_, _ = w.WriteString("done")
		})
		// Headers are still being set while the writer may already run.
		for i := range 200 {
			c.Set("X-Trace", strings.Repeat("x", i%7))
		}
		return err
	})
	req, _ := http.NewRequest("GET", "http://example.test/v1/stream", nil)
	platform.Sign(req, backendtest.Member("org_1", "mem_1"))
	res, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(res.Body)
	if transport := <-transports; transport != backend.TransportPostStream {
		t.Errorf("a report inside the stream writer travelled as %q", transport)
	}
	for name := range res.Header {
		if strings.HasPrefix(strings.ToLower(name), wire.HeaderMetering) {
			t.Errorf("the stream writer wrote %s onto the response", name)
		}
	}
}

// A body stream sent without SendStreamWriter has nothing to end its meter
// later, so the middleware reports it while the headers can still carry it.
func TestMeterIsReportedForStreamsSentAnotherWay(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	app := fiber.New()
	app.Use(backendfiber.Middleware(platform.Client()))
	app.Get("/v1/file", func(c fiber.Ctx) error {
		if err := backendfiber.FromContext(c).MeterStream().Add(backend.Usage{Meter: "jobs", Values: map[string]int64{"jobs": 3}}); err != nil {
			return err
		}
		return c.SendStream(strings.NewReader("contents"))
	})
	req, _ := http.NewRequest("GET", "http://example.test/v1/file", nil)
	platform.Sign(req, backendtest.Member("org_1", "mem_1"))
	res, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	usage, ok := backendtest.HeaderUsage(res.Header)
	if !ok || usage["jobs"]["jobs"] != 3 {
		t.Errorf("usage on the response = %v, %v; the meter was dropped", usage, ok)
	}
}

func TestRefusedRequestsAreLoggedOnce(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	var logs bytes.Buffer
	app := fiber.New()
	app.Use(backendfiber.Middleware(platform.Client(backend.WithLogger(slog.New(slog.NewTextHandler(&logs, nil))))))
	app.Get("/v1/me", backendfiber.Require(), func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusNoContent) })
	send := func(options ...backendtest.SignOption) {
		req, _ := http.NewRequest("GET", "http://example.test/v1/me", nil)
		platform.Sign(req, options...)
		if _, err := app.Test(req); err != nil {
			t.Fatal(err)
		}
	}

	send(backendtest.ForSecretKey("fsrt_test_other"))
	if got := logs.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "reason=key_not_authorized") {
		t.Errorf("logged %q, want one warning with the reason", got)
	}
	logs.Reset()
	send()
	if logs.Len() != 0 {
		t.Errorf("a verified request without a caller was logged: %q", logs.String())
	}
}

func TestRoutes(t *testing.T) {
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error { return c.Next() })
	handler := func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusNoContent) }
	app.Post("/v1/widgets", handler)
	app.Get("/v1/widgets/:id<int>", handler)
	app.Get("/v1/reports/:year?", handler)
	app.Get("/v1/files/*", handler)
	app.Head("/v1/probe", handler)
	want := map[backend.Route]bool{
		{Method: "POST", Path: "/v1/widgets"}: true, {Method: "GET", Path: "/v1/widgets/:id"}: true,
		{Method: "GET", Path: "/v1/reports/:year"}: true, {Method: "GET", Path: "/v1/files/**"}: true,
		{Method: "HEAD", Path: "/v1/probe"}: true,
	}
	check := func(when string) {
		t.Helper()
		got := map[backend.Route]bool{}
		for _, route := range backendfiber.Routes(app) {
			got[route] = true
		}
		if !maps.Equal(got, want) {
			t.Errorf("%s: Routes = %v, want %v", when, got, want)
		}
	}
	check("before serving")
	// Fiber registers its own HEAD routes when it starts.
	req, _ := http.NewRequest("GET", "http://example.test/v1/files/a", nil)
	if _, err := app.Test(req); err != nil {
		t.Fatal(err)
	}
	check("while serving")
}

func TestABackendServedUnderABasePath(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	app := fiber.New()
	app.Use(backendfiber.Middleware(platform.Client(backend.WithBasePath("/api"))))
	app.Post("/api/v1/widgets", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })

	request, _ := http.NewRequest("POST", "http://example.test/v1/widgets", http.NoBody)
	platform.Sign(request)
	webhook := platform.Webhook(backend.WebhookEventTypePaymentFailed, map[string]any{"invoiceId": "in_1"})
	for _, arrived := range []*http.Request{request, webhook} {
		arrived.URL.Path = "/api" + arrived.URL.Path
		arrived.RequestURI = ""
		res, err := app.Test(arrived)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != fiber.StatusOK {
			t.Errorf("%s got %d", arrived.URL.Path, res.StatusCode)
		}
	}
}

// Mounting the middleware on the app and again on a group verifies the
// request once: the second pass finds it verified and lets it through.
func TestMountingTwiceVerifiesOnce(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	fs := platform.Client()
	app := fiber.New()
	app.Use(backendfiber.Middleware(fs))
	group := app.Group("/v1", backendfiber.Middleware(fs))
	group.Get("/me", backendfiber.Require(), func(c fiber.Ctx) error {
		usage := backend.Usage{Meter: "jobs", Values: map[string]int64{"jobs": 1}}
		if _, err := backendfiber.FromContext(c).Report(c.Context(), usage); err != nil {
			return err
		}
		return c.SendStatus(fiber.StatusNoContent)
	})

	req, _ := http.NewRequest("GET", "http://example.test/v1/me", nil)
	platform.Sign(req, backendtest.Member("org_1", "mem_1"))
	res, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != fiber.StatusNoContent {
		body, _ := io.ReadAll(res.Body)
		t.Fatalf("got %d %s, want 204", res.StatusCode, body)
	}
	if usage, ok := backendtest.HeaderUsage(res.Header); !ok || usage["jobs"]["jobs"] != 1 {
		t.Errorf("usage on the response = %v, %v", usage, ok)
	}

	unsigned, _ := http.NewRequest("GET", "http://example.test/v1/me", nil)
	res, err = app.Test(unsigned)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != fiber.StatusUnauthorized {
		t.Errorf("an unsigned request got %d, want 401", res.StatusCode)
	}
}

// With StreamRequestBody, Fiber meets its BodyLimit only when the body is
// read. The answer stays 413, in the SDK's shape, not a signature refusal.
func TestAStreamedBodyOverTheAppsLimitIsAnswered413(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	app := fiber.New(fiber.Config{StreamRequestBody: true, BodyLimit: 1024})
	app.Use(backendfiber.Middleware(platform.Client()))
	app.Post("/v1/upload", func(c fiber.Ctx) error {
		t.Error("the handler ran for a body over the limit")
		return nil
	})
	conn := serve(t, app)
	defer conn.Close()

	req, _ := http.NewRequest("POST", conn.URL+"/v1/upload", struct{ io.Reader }{bytes.NewReader(bytes.Repeat([]byte("x"), 64*1024))})
	req.Header.Set("Content-Type", "application/json")
	platform.Sign(req, backendtest.Member("org_1", "mem_1"), backendtest.SignedBody(bytes.Repeat([]byte("x"), 64*1024)))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusRequestEntityTooLarge || !strings.Contains(string(body), `"`+string(backend.ErrorCodeBodyTooLarge)+`"`) {
		t.Errorf("got %d %s, want 413 body_too_large", res.StatusCode, body)
	}
}

// With StreamRequestBody, a middleware that reads the stream before the SDK
// leaves nothing behind it. Verifying nothing in its place would accept a
// body added to a request that was signed as having none.
func TestAStreamedBodyReadBeforeTheMiddlewareIsRefused(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	app := fiber.New(fiber.Config{StreamRequestBody: true})
	app.Use(func(c fiber.Ctx) error {
		if stream := c.Request().BodyStream(); stream != nil {
			_, _ = io.Copy(io.Discard, stream)
		}
		return c.Next()
	})
	app.Use(backendfiber.Middleware(platform.Client()))
	app.Post("/v1/widgets", func(c fiber.Ctx) error {
		t.Error("the handler ran for a body that was never verified")
		return nil
	})
	conn := serve(t, app)
	defer conn.Close()

	added := bytes.Repeat([]byte("x"), 64*1024)
	req, _ := http.NewRequest("POST", conn.URL+"/v1/widgets", bytes.NewReader(added))
	req.Header.Set("Content-Type", "application/json")
	platform.Sign(req, backendtest.Member("org_1", "mem_1"), backendtest.SignedBody(nil))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), `"`+string(backend.ErrorCodeRawBodyUnavailable)+`"`) {
		t.Errorf("got %d %s, want 400 raw_body_unavailable", res.StatusCode, body)
	}
}

// usageAfter sends one signed request to a route that reports usage and then
// ends the way outcome says.
func usageAfter(t *testing.T, outcome func(c fiber.Ctx) error) (status int, onResponse bool, reports int) {
	t.Helper()
	platform := backendtest.NewPlatform(t)
	fs := platform.Client()
	app := fiber.New()
	app.Use(backendfiber.Middleware(fs))
	app.Get("/v1/widgets", func(c fiber.Ctx) error {
		verified := backendfiber.FromContext(c)
		if _, err := verified.Report(c.Context(), backend.Usage{Meter: "jobs", Values: map[string]int64{"jobs": 1}}); err != nil {
			t.Error(err)
		}
		if err := verified.MeterStream().Add(backend.Usage{Meter: "tokens", Values: map[string]int64{"n": 3}}); err != nil {
			t.Error(err)
		}
		return outcome(c)
	})
	req, _ := http.NewRequest("GET", "http://example.test/v1/widgets", nil)
	platform.Sign(req, backendtest.Member("org_1", "mem_1", "widgets:read"))
	res, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	if err := fs.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, onResponse = backendtest.HeaderUsage(res.Header)
	return res.StatusCode, onResponse, len(platform.Reports())
}

// An error the app's handler answers as a 500 gave the caller no result, so
// the usage reported before it is not billed.
func TestAnErrorAnsweredAs500DropsTheUsage(t *testing.T) {
	status, onResponse, reports := usageAfter(t, func(fiber.Ctx) error { return io.ErrUnexpectedEOF })
	if status != fiber.StatusInternalServerError || onResponse || reports != 0 {
		t.Errorf("status %d, usage on the response = %v, reports afterwards = %d; want 500 and none", status, onResponse, reports)
	}
}

// A refusal, and a status the app chose, are answers: the usage stays.
func TestAnAnswerKeepsTheUsage(t *testing.T) {
	outcomes := map[int]func(c fiber.Ctx) error{
		fiber.StatusForbidden: func(c fiber.Ctx) error {
			return backend.RequirePermission(backendfiber.FromContext(c), "billing:read")
		},
		fiber.StatusNotFound: func(fiber.Ctx) error { return fiber.ErrNotFound },
		fiber.StatusConflict: func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusConflict) },
	}
	for want, outcome := range outcomes {
		status, onResponse, _ := usageAfter(t, outcome)
		if status != want || !onResponse {
			t.Errorf("status %d, usage on the response = %v; want %d with usage", status, onResponse, want)
		}
	}
}

// An event goes on a call of its own, at once, whatever becomes of the
// response: nothing is kept for the response to carry.
func TestATrackedEventGoesOnItsOwnCallThroughFiber(t *testing.T) {
	platform := backendtest.NewPlatform(t, backendtest.InMemory())
	var logs bytes.Buffer
	calls := &eventCalls{next: platform.HTTPClient().Transport}
	fs := platform.Client(backend.WithHTTPClient(&http.Client{Transport: calls}),
		backend.WithLogger(slog.New(slog.NewTextHandler(&logs, nil))))
	usage := backend.Usage{Meter: "jobs", Values: map[string]int64{"jobs": 1}}
	// tracked is a handler's work: an event, its usage, and an event more.
	tracked := func(c fiber.Ctx) {
		verified := backendfiber.FromContext(c)
		verified.Track("import.started", nil)
		if _, err := verified.Report(c.Context(), usage); err != nil {
			t.Error(err)
		}
		verified.Track("import.finished", map[string]any{"rows": 1200})
	}
	app := fiber.New()
	app.Use(backendfiber.Middleware(fs))
	app.Post("/v1/billed", func(c fiber.Ctx) error {
		tracked(c)
		return c.SendStatus(fiber.StatusNoContent)
	})
	// The handler has written its answer when it tracks.
	app.Post("/v1/started", func(c fiber.Ctx) error {
		verified := backendfiber.FromContext(c)
		if _, err := verified.Report(c.Context(), usage); err != nil {
			t.Error(err)
		}
		if err := c.SendString("ok"); err != nil {
			return err
		}
		verified.Track("import.started", nil)
		verified.Track("import.finished", nil)
		return nil
	})
	app.Post("/v1/failed", func(c fiber.Ctx) error {
		tracked(c)
		return io.ErrUnexpectedEOF
	})
	// Flush does not wait for the response, so a handler can call it: when
	// it returns, the platform has the event.
	app.Post("/v1/flushed", func(c fiber.Ctx) error {
		recorded := len(platform.Tracked())
		backendfiber.FromContext(c).Track("report.viewed", nil)
		if err := fs.Flush(c.Context()); err != nil || len(platform.Tracked()) != recorded+1 {
			t.Errorf("Flush inside the handler returned %v with %d events recorded", err, len(platform.Tracked())-recorded)
		}
		return c.SendStatus(fiber.StatusNoContent)
	})
	serve := func(path string) http.Header {
		req, _ := http.NewRequest("POST", "http://example.test"+path, nil)
		platform.Sign(req, backendtest.Member("org_1", "mem_1"))
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		if err := fs.Flush(context.Background()); err != nil {
			t.Fatal(err)
		}
		return res.Header
	}

	for _, route := range []struct {
		path   string
		events int
		billed bool
	}{
		{"/v1/billed", 2, true},
		{"/v1/started", 2, true},
		{"/v1/failed", 2, false},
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

// Fiber lends the strings of c.Query and c.Params until the handler returns,
// then reuses their bytes for the next request on the connection. An event is
// sent after that, so it must carry the text of its own request.
func TestAnEventKeepsItsOwnRequestsTextThroughFiber(t *testing.T) {
	platform := backendtest.NewPlatform(t, backendtest.InMemory())
	fs := platform.Client()
	app := fiber.New()
	app.Use(backendfiber.Middleware(fs))
	const requests, eventsEach = 100, 20
	app.Get("/v1/search/:kind", func(c fiber.Ctx) error {
		verified := backendfiber.FromContext(c)
		for range eventsEach {
			verified.Track("search.ran", map[string]any{"q": c.Query("q"), "kind": c.Params("kind")})
		}
		return c.SendStatus(fiber.StatusNoContent)
	})
	server := serve(t, app)
	defer server.Close()
	for i := range requests {
		// Every request's text has one length, so reused bytes read as another's.
		text := fmt.Sprintf("%04d", i)
		req, _ := http.NewRequest(http.MethodGet, server.URL+"/v1/search/kind"+text+"?q=query"+text, nil)
		platform.Sign(req, backendtest.Member("org_1", "mem_1"), backendtest.RequestID("req_"+text))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
		if res.StatusCode != fiber.StatusNoContent {
			t.Fatalf("status %d", res.StatusCode)
		}
	}
	if err := fs.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	events := platform.Tracked()
	if len(events) != requests*eventsEach {
		t.Fatalf("%d events recorded, want %d", len(events), requests*eventsEach)
	}
	mixed := 0
	for _, event := range events {
		text := strings.TrimPrefix(event.RequestID, "req_")
		if event.Properties["q"] != "query"+text || event.Properties["kind"] != "kind"+text {
			mixed++
		}
	}
	if mixed != 0 {
		t.Errorf("%d of %d events carry the text of another request", mixed, len(events))
	}
}

// The same holds for a stream meter, which is reported once the stream has
// been written: after the handler returned.
func TestStreamUsageKeepsItsOwnRequestsTextThroughFiber(t *testing.T) {
	platform := backendtest.NewPlatform(t, backendtest.InMemory())
	reports := &usageBodies{next: platform.HTTPClient().Transport}
	fs := platform.Client(backend.WithHTTPClient(&http.Client{Transport: reports}))
	app := fiber.New()
	app.Use(backendfiber.Middleware(fs))
	app.Get("/v1/complete", func(c fiber.Ctx) error {
		meter := backendfiber.FromContext(c).MeterStream()
		if err := meter.Add(backend.Usage{
			Meter: "jobs", Values: map[string]int64{"jobs": 1}, Properties: map[string]any{"model": c.Query("model")},
		}); err != nil {
			return err
		}
		return backendfiber.SendStreamWriter(c, func(w *bufio.Writer) { _, _ = w.WriteString("done") })
	})
	server := serve(t, app)
	defer server.Close()
	const requests = 1000
	for i := range requests {
		text := fmt.Sprintf("%04d", i)
		req, _ := http.NewRequest(http.MethodGet, server.URL+"/v1/complete?model=model"+text, nil)
		platform.Sign(req, backendtest.Member("org_1", "mem_1"), backendtest.RequestID("req_"+text))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
	}
	if err := fs.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	sent := reports.all()
	if len(sent) != requests {
		t.Fatalf("%d usage reports, want %d", len(sent), requests)
	}
	mixed := 0
	for _, body := range sent {
		var report struct {
			RequestID    string `json:"requestId"`
			Measurements []struct {
				Properties map[string]string `json:"properties"`
			} `json:"measurements"`
		}
		if err := json.Unmarshal(body, &report); err != nil || len(report.Measurements) != 1 {
			t.Fatalf("report %s: %v", body, err)
		}
		if report.Measurements[0].Properties["model"] != "model"+strings.TrimPrefix(report.RequestID, "req_") {
			mixed++
		}
	}
	if mixed != 0 {
		t.Errorf("%d of %d usage reports carry the text of another request", mixed, len(sent))
	}
}

// usageBodies keeps the body of each usage report sent to the platform.
type usageBodies struct {
	next   http.RoundTripper
	mu     sync.Mutex
	bodies [][]byte
}

func (u *usageBodies) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		if bytes.Contains(body, []byte(`"measurements"`)) {
			u.mu.Lock()
			u.bodies = append(u.bodies, body)
			u.mu.Unlock()
		}
	}
	return u.next.RoundTrip(r)
}

func (u *usageBodies) all() [][]byte {
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.Clone(u.bodies)
}
