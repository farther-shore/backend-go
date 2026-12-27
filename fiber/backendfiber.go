// Package backendfiber connects the Farther Shore backend SDK to Fiber v3.
//
//	fs, err := backend.New() // reads the secret key from FS_SECRET_KEY
//	if err != nil {
//		log.Fatal(err)
//	}
//	app := fiber.New()
//	app.Use(backendfiber.Middleware(fs))
//
//	app.Post("/v1/widgets", backendfiber.Require(backend.WithPermission("widgets:write")), func(c fiber.Ctx) error {
//		fsc := backendfiber.FromContext(c)
//		return c.JSON(fiber.Map{"org": fsc.Principal.OrgID})
//	})
//
// Fiber limits a request body to 4 MiB unless the app's BodyLimit says
// otherwise, and answers a larger body itself. The platform allows up to
// 10 MiB.
package backendfiber

import (
	"bufio"
	"errors"
	"fmt"
	"strings"

	backend "github.com/farther-shore/backend-go"
	"github.com/gofiber/fiber/v3"
)

type localsKey struct{}

// Middleware verifies every request before it reaches a handler. A request
// that fails is answered with the error's status and the JSON body
// {"error": "<code>"}, and logged as a warning.
//
// For a request that passes, read the verified [backend.Context] with
// [FromContext]; the inbound x-fs-* headers are removed. A [*backend.Error]
// returned by a later handler, such as the error from
// [backend.RequirePermission], is answered the same way. Other errors go to
// the app's own error handler.
//
// Send a metered streaming response with [SendStreamWriter]. A stream sent
// with c.SendStreamWriter instead has its meter ended when the handler
// returns, before the writer has run, so usage added inside it is refused.
//
// Mounting it twice is harmless: a request that is already verified passes
// straight through.
func Middleware(fs *backend.Client) fiber.Handler {
	return func(c fiber.Ctx) error {
		if FromContext(c) != nil {
			return c.Next()
		}
		request := c.Request()
		path := string(request.URI().PathOriginal())
		header := func(name string) (string, bool) {
			values := request.Header.PeekAll(name)
			if len(values) == 0 {
				return "", false
			}
			return string(values[0]), true
		}
		if fs.PublicPath(path) == backend.WebhookPath {
			response := fs.HandleWebhook(c.Context(), backend.WebhookRequest{
				Method: c.Method(), Header: header, Body: c.BodyRaw(),
			})
			for name, value := range response.Header {
				c.Set(name, value)
			}
			return c.Status(response.Status).JSON(response.Body)
		}

		input := backend.Request{
			Method:   c.Method(),
			Path:     path,
			RawQuery: string(request.URI().QueryString()),
			Header:   header,
			Response: responseHeaders{c},
		}
		// Fiber has usually buffered the body already; the signature is still
		// proven before the SDK touches it.
		if err := fs.CheckSignature(c.Context(), &input); err != nil {
			answered := refuse(c, err)
			fs.LogRefusal(err)
			return answered
		}
		if backend.BodyHashExempt(c.Get(fiber.HeaderContentType)) {
			input.BodyExempt = true
		} else {
			input.Body = c.BodyRaw()
			// With StreamRequestBody, Fiber finds a body over its BodyLimit
			// only now, answers 413 itself and returns its error text as the
			// body. Keep the 413, in the SDK's shape.
			if c.Response().StatusCode() == fiber.StatusRequestEntityTooLarge {
				err := &backend.Error{Code: backend.ErrorCodeBodyTooLarge, Status: fiber.StatusRequestEntityTooLarge, Message: "request body exceeds the app's BodyLimit"}
				answered := refuse(c, err)
				fs.LogRefusal(err)
				return answered
			}
			// With StreamRequestBody, a middleware that read the stream first
			// leaves fewer bytes than the request declared. Verifying what is
			// left would accept a body added to a request signed as having none.
			if missing := request.Header.ContentLength() - len(input.Body); missing > 0 {
				err := &backend.Error{
					Code:   backend.ErrorCodeRawBodyUnavailable,
					Status: fiber.StatusBadRequest,
					Message: fmt.Sprintf(
						"request body is %d bytes short of its declared length; read it only after the SDK has verified it",
						missing,
					),
				}
				answered := refuse(c, err)
				fs.LogRefusal(err)
				return answered
			}
		}
		verified, err := fs.VerifyRequest(c.Context(), input)
		if err != nil {
			answered := refuse(c, err)
			fs.LogRefusal(err)
			return answered
		}

		var platformHeaders []string
		for name := range request.Header.All() {
			if backend.IsPlatformHeader(string(name)) {
				platformHeaders = append(platformHeaders, string(name))
			}
		}
		for _, name := range platformHeaders {
			request.Header.Del(name)
		}
		c.Locals(localsKey{}, verified)
		c.SetContext(backend.NewContext(c.Context(), verified))

		// Deferred so it also runs when a handler panics. Fiber reuses its
		// context for the next request, so the SDK must stop using it here.
		failed := true
		defer func() {
			// A stream sent with SendStreamWriter finishes its own meter when
			// the writer returns. Every other response, including a body
			// stream sent another way, is finished here while its headers can
			// still carry the usage.
			if c.Locals(streamKey{}) != nil {
				return
			}
			// A panic, or an error the app's handler answers as a 5xx, is no
			// result: the usage attached to the response is taken back.
			if failed {
				verified.Abandon()
				return
			}
			verified.Finish()
		}()
		err = c.Next()
		var refused *backend.Error
		if errors.As(err, &refused) {
			err = refuse(c, err)
			failed = false
			return err
		}
		failed = failure(err)
		return err
	}
}

// FromContext returns the verified request [Middleware] attached, or nil
// when there is none. Read it before starting a stream: Fiber's context is
// not valid inside a stream writer.
func FromContext(c fiber.Ctx) *backend.Context {
	verified, _ := c.Locals(localsKey{}).(*backend.Context)
	return verified
}

// Require returns a handler that lets a request through only when it carries
// a caller, and when given [backend.WithPermission], only when the caller
// holds that permission. Put it in front of a route's handler; inside that
// handler the context's Principal is never nil.
func Require(options ...backend.RequireOption) fiber.Handler {
	return func(c fiber.Ctx) error {
		if _, err := backend.RequirePrincipal(FromContext(c), options...); err != nil {
			return err
		}
		return c.Next()
	}
}

// SendStreamWriter sends a streamed response, like [fiber.Ctx.SendStreamWriter],
// and reports the stream meter's usage when the writer returns. Return from
// the writer when a write or flush fails: that is how a stream learns the
// caller has disconnected, and the usage added so far is still reported.
func SendStreamWriter(c fiber.Ctx, write func(w *bufio.Writer)) error {
	verified := FromContext(c)
	if verified == nil {
		return c.SendStreamWriter(write)
	}
	// Fiber runs the writer on another goroutine straight away, while this
	// handler is still returning. From here on usage is delivered directly, so
	// the writer never touches the response headers.
	c.Locals(streamKey{}, true)
	verified.ResponseStarted()
	return c.SendStreamWriter(func(w *bufio.Writer) {
		defer verified.Finish()
		write(w)
	})
}

// Routes returns the routes registered on app, for
// [backend.Client.ReadyWithRoutes]. Call it once every route is registered,
// and leave out any the gateway does not call, such as a health check.
//
// Fiber adds a HEAD route for each GET route by itself; those are left out.
func Routes(app *fiber.App) []backend.Route {
	registered := app.GetRoutes(true) // without middleware
	gets := map[string]bool{}
	for _, route := range registered {
		if route.Method == fiber.MethodGet {
			gets[route.Path] = true
		}
	}
	routes := make([]backend.Route, 0, len(registered))
	for _, route := range registered {
		if route.Method == fiber.MethodHead && gets[route.Path] {
			continue
		}
		segments := strings.Split(route.Path, "/")
		for i, segment := range segments {
			segments[i] = routeSegment(segment)
		}
		routes = append(routes, backend.Route{Method: route.Method, Path: strings.Join(segments, "/")})
	}
	return routes
}

// routeSegment writes one segment of a Fiber path the way [backend.Route]
// does: a constraint and an optional mark are dropped, and a wildcard matches
// the rest of the path.
func routeSegment(segment string) string {
	if segment == "*" || segment == "+" {
		return "**"
	}
	if !strings.HasPrefix(segment, ":") {
		return segment
	}
	name, _, _ := strings.Cut(segment, "<")
	return strings.TrimSuffix(name, "?")
}

type streamKey struct{}

// failure reports whether an error a handler returned is answered as a 5xx.
// An error the app raised with a lower status, such as fiber.ErrNotFound, is
// an answer the app chose.
func failure(err error) bool {
	if err == nil {
		return false
	}
	var chosen *fiber.Error
	if errors.As(err, &chosen) {
		return chosen.Code >= fiber.StatusInternalServerError
	}
	return true
}

func refuse(c fiber.Ctx, err error) error {
	status, body := backend.ErrorResponse(err)
	return c.Status(status).JSON(body)
}

// responseHeaders lets usage ride the response while the handler chain is
// running, which is before Fiber writes the response head.
type responseHeaders struct{ c fiber.Ctx }

func (h responseHeaders) Open() bool { return true }

func (h responseHeaders) Set(headers map[string]string) bool {
	for name, value := range headers {
		h.c.Set(name, value)
	}
	return true
}

func (h responseHeaders) Unset(names ...string) bool {
	for _, name := range names {
		h.c.Response().Header.Del(name)
	}
	return true
}
