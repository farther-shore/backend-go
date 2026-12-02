package backendfiber_test

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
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
