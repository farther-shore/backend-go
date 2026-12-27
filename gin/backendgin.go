// Package backendgin connects the Farther Shore backend SDK to Gin.
//
//	fs, err := backend.New() // reads the secret key from FS_SECRET_KEY
//	if err != nil {
//		log.Fatal(err)
//	}
//	router := gin.New()
//	router.Use(backendgin.Middleware(fs))
//
//	router.POST("/v1/widgets", backendgin.Require(backend.WithPermission("widgets:write")), func(c *gin.Context) {
//		fsc := backendgin.FromContext(c)
//		c.JSON(http.StatusOK, gin.H{"org": fsc.Principal.OrgID})
//	})
package backendgin

import (
	"strings"

	backend "github.com/farther-shore/backend-go"
	"github.com/gin-gonic/gin"
)

// contextKey is an unexported type, so the verified request cannot collide
// with another middleware's value in Gin's Keys.
type contextKey struct{}

// Middleware verifies every request before it reaches a handler. A request
// that fails is aborted with the error's status and the JSON body
// {"error": "<code>"}, and logged as a warning.
//
// For a request that passes, read the verified [backend.Context] with
// [FromContext]. The inbound x-fs-* headers are removed, and the body is left
// readable for binding. Register it with router.Use so it also covers
// requests that match no route.
//
// Mounting it twice is harmless: a request that is already verified, here or
// by [backend.Client.Middleware] around the engine, passes straight through.
//
// Gin answers a trailing-slash or fixed-path redirect before any middleware
// runs, so an unsigned request for such a path gets the redirect instead of
// a 401. No handler runs. Set the engine's RedirectTrailingSlash and
// RedirectFixedPath to false to have every request verified first.
func Middleware(fs *backend.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		if FromContext(c) != nil {
			c.Next()
			return
		}
		// Verified by the net/http middleware around the engine, which also
		// owns the response: only make the context reachable from Gin.
		if verified := backend.FromContext(c.Request.Context()); verified != nil {
			c.Set(contextKey{}, verified)
			c.Next()
			return
		}
		if path, _ := backend.Target(c.Request); fs.PublicPath(path) == backend.WebhookPath {
			fs.ServeWebhook(c.Writer, c.Request)
			c.Abort()
			return
		}
		verified, err := fs.VerifyHTTP(c.Request, responseHeaders{c.Writer})
		if err != nil {
			Abort(c, err)
			fs.LogRefusal(err)
			return
		}
		c.Set(contextKey{}, verified)
		c.Request = c.Request.WithContext(backend.NewContext(c.Request.Context(), verified))
		// Deferred so it also runs when a handler panics, which drops the
		// usage: the caller got no result. After it, the SDK no longer
		// touches Gin's writer.
		returned := false
		defer func() {
			if returned {
				verified.Finish()
				return
			}
			verified.Abandon()
		}()
		c.Next()
		returned = true
	}
}

// FromContext returns the verified request [Middleware] attached, or nil
// when there is none. The same value is available from
// backend.FromContext(c.Request.Context()).
func FromContext(c *gin.Context) *backend.Context {
	if value, ok := c.Get(contextKey{}); ok {
		verified, _ := value.(*backend.Context)
		return verified
	}
	return nil
}

// Require returns a handler that lets a request through only when it carries
// a caller, and when given [backend.WithPermission], only when the caller
// holds that permission. Put it in front of a route's handler; inside that
// handler the context's Principal is never nil.
func Require(options ...backend.RequireOption) gin.HandlerFunc {
	return func(c *gin.Context) {
		if _, err := backend.RequirePrincipal(FromContext(c), options...); err != nil {
			Abort(c, err)
		}
	}
}

// Abort stops the request and writes err as a JSON error response, the way
// [backend.WriteError] does. Use it for an error from a helper such as
// [backend.RequirePermission] or from [backend.Context.Report].
func Abort(c *gin.Context, err error) {
	status, body := backend.ErrorResponse(err)
	if c.Writer.Written() {
		c.Abort()
		return
	}
	c.AbortWithStatusJSON(status, body)
}

// Routes returns the routes registered on engine, for
// [backend.Client.ReadyWithRoutes]. Call it once every route is registered,
// and leave out any the gateway does not call, such as a health check.
func Routes(engine *gin.Engine) []backend.Route {
	registered := engine.Routes()
	routes := make([]backend.Route, len(registered))
	for i, route := range registered {
		path := route.Path
		// Gin's named wildcard matches the rest of the path.
		if start := strings.LastIndex(path, "/*"); start >= 0 {
			path = path[:start] + "/**"
		}
		routes[i] = backend.Route{Method: route.Method, Path: path}
	}
	return routes
}

// responseHeaders lets usage ride the response until Gin has written its
// head. The SDK stops using it when the handler returns, because Gin reuses
// the writer for the next request.
type responseHeaders struct{ writer gin.ResponseWriter }

func (h responseHeaders) Open() bool { return !h.writer.Written() }

func (h responseHeaders) Set(headers map[string]string) bool {
	if h.writer.Written() {
		return false
	}
	for name, value := range headers {
		h.writer.Header().Set(name, value)
	}
	return true
}

func (h responseHeaders) Unset(names ...string) bool {
	if h.writer.Written() {
		return false
	}
	for _, name := range names {
		h.writer.Header().Del(name)
	}
	return true
}
