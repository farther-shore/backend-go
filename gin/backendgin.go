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
	backend "github.com/farther-shore/backend-go"
	"github.com/gin-gonic/gin"
)

// contextKey is an unexported type, so the verified request cannot collide
// with another middleware's value in Gin's Keys.
type contextKey struct{}

// Middleware verifies every request before it reaches a handler. A request
// that fails is aborted with the error's status and the JSON body
// {"error": "<code>"}.
//
// For a request that passes, read the verified [backend.Context] with
// [FromContext]. The inbound x-fs-* headers are removed, and the body is left
// readable for binding. Register it with router.Use so it also covers
// requests that match no route.
func Middleware(fs *backend.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		if path, _ := backend.Target(c.Request); path == backend.WebhookPath {
			fs.ServeWebhook(c.Writer, c.Request)
			c.Abort()
			return
		}
		verified, err := fs.VerifyHTTP(c.Request, responseHeaders{c.Writer})
		if err != nil {
			Abort(c, err)
			return
		}
		c.Set(contextKey{}, verified)
		c.Request = c.Request.WithContext(backend.NewContext(c.Request.Context(), verified))
		// Deferred so it also runs when a handler panics. After it, the SDK no
		// longer touches Gin's writer.
		defer verified.Finish()
		c.Next()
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
