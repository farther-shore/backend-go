package backend

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"

	"github.com/farther-shore/backend-go/internal/wire"
)

// Middleware verifies every request before it reaches next. A request that
// fails is answered with the error's status and the JSON body
// {"error": "<code>"}, and logged as a warning; next is not called.
//
// For a request that passes, the middleware attaches the verified [Context]
// (read it with [FromContext]), removes the inbound x-fs-* headers so the
// context is the only source of identity, and leaves the body readable as
// usual. A body whose content type is exempt from hashing is not read at all.
//
// Mount it once, outside any route that the gateway calls:
//
//	mux := http.NewServeMux()
//	mux.HandleFunc("POST /v1/widgets", createWidget)
//	http.ListenAndServe(":8080", fs.Middleware(mux))
func (c *Client) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if FromContext(r.Context()) != nil {
			next.ServeHTTP(w, r)
			return
		}
		if path, _ := Target(r); c.PublicPath(path) == WebhookPath {
			c.ServeWebhook(w, r)
			return
		}
		writer := newResponseWriter(w)
		verified, err := c.VerifyHTTP(r, writer)
		if err != nil {
			WriteError(w, err)
			c.LogRefusal(err)
			return
		}
		// Deferred so it also runs when the handler panics, which drops the
		// usage: the caller got no result. After it, usage can no longer be
		// attached to this response.
		returned := false
		defer func() { //nolint:contextcheck // delivery outlives the request on purpose
			if returned {
				verified.Finish()
				return
			}
			verified.Abandon()
		}()
		next.ServeHTTP(writer.public(), r.WithContext(NewContext(r.Context(), verified)))
		returned = true
	})
}

// HandlerFunc is an HTTP handler that receives the verified caller and may
// return an error. See [Client.Handler].
type HandlerFunc func(fsc *Context, w http.ResponseWriter, r *http.Request) error

// Handler wraps a handler so it runs only for a verified request that
// carries a caller. fsc.Principal is never nil inside it. Pass
// [WithPermission] to also require a permission.
//
// An error the handler returns is written with [WriteError], so returning
// the error from [RequirePermission] or [RequireMember] answers the request
// correctly. Return nil once you have written a response yourself.
//
// Handler verifies the request itself when [Client.Middleware] is not
// already mounted around it.
func (c *Client) Handler(handler HandlerFunc, options ...RequireOption) http.Handler {
	return c.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		verified, err := RequirePrincipal(FromContext(r.Context()), options...)
		if err == nil {
			err = handler(verified, w, r)
		}
		if err != nil {
			// An error that is answered as a 500 is a failure, not a result.
			if unhandled(err) {
				FromContext(r.Context()).Abandon() //nolint:contextcheck // as in Middleware: delivery outlives the request on purpose
			}
			WriteError(w, err)
		}
	}))
}

// WriteError writes err as a JSON error response. An [*Error] is written
// with its status and code, a malformed-body error from [DecodeJSON] as 400
// invalid_json, and anything else, including an [*Error] whose code is never
// an HTTP answer, as 500 internal_error without exposing its message.
//
// It writes nothing when the response has already started.
func WriteError(w http.ResponseWriter, err error) {
	status, body := errorResponse(err)
	if tracked, ok := w.(interface{ headersOpen() bool }); ok && !tracked.headersOpen() {
		return
	}
	data, _ := json.Marshal(body)
	w.Header().Set(wire.HeaderContentType, wire.ContentTypeJSONUTF8)
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

// ErrorResponse returns the HTTP status and JSON body that [WriteError]
// writes for err. Framework adapters use it to answer in the framework's own
// way.
func ErrorResponse(err error) (status int, body map[string]string) {
	return errorResponse(err)
}

// unhandled reports whether err is answered as 500 internal_error: neither a
// refusal the SDK wrote nor a malformed body.
func unhandled(err error) bool {
	var refused *Error
	if errors.As(err, &refused) && refused.Status != 0 {
		return false
	}
	_, body := errorResponse(err)
	return body[wire.FieldError] == string(ErrorCodeInternalError)
}

func errorResponse(err error) (int, map[string]string) {
	var refused *Error
	if errors.As(err, &refused) && refused.Status != 0 {
		body := make(map[string]string, len(refused.Details)+1)
		for key, value := range refused.Details {
			body[key] = value
		}
		body[wire.FieldError] = string(refused.Code)
		return refused.Status, body
	}
	var syntax *json.SyntaxError
	var mismatch *json.UnmarshalTypeError
	if errors.As(err, &syntax) || errors.As(err, &mismatch) || errors.Is(err, io.ErrUnexpectedEOF) {
		return codeResponse(ErrorCodeInvalidJSON)
	}
	return codeResponse(ErrorCodeInternalError)
}

func codeResponse(code ErrorCode) (int, map[string]string) {
	status, _ := StatusForCode(code)
	return status, map[string]string{wire.FieldError: string(code)}
}

// DecodeJSON decodes the request body into v. Return its error from a
// [HandlerFunc] and a malformed body is answered with 400 invalid_json.
func DecodeJSON(r *http.Request, v any) error {
	return json.NewDecoder(r.Body).Decode(v)
}

// Target returns the path and query of a request exactly as they were sent,
// which is the form the gateway signs. [http.Request.URL] holds a decoded
// path, and a router may have rewritten it.
func Target(r *http.Request) (path, rawQuery string) {
	target := r.RequestURI
	if !strings.HasPrefix(target, "/") {
		return r.URL.EscapedPath(), r.URL.RawQuery
	}
	path, rawQuery, _ = strings.Cut(target, "?")
	return path, rawQuery
}

// VerifyHTTP verifies a net/http request. It reads the body the way
// [Client.Middleware] does, leaves it readable, and removes the inbound
// x-fs-* headers once the request has verified. response may be nil.
//
// It exists for adapters to frameworks built on net/http. Use
// [Client.Middleware] or [Client.Handler] in an application.
func (c *Client) VerifyHTTP(r *http.Request, response ResponseHeaders) (*Context, error) {
	path, rawQuery := Target(r)
	request := Request{
		Method:   r.Method,
		Path:     path,
		RawQuery: rawQuery,
		Header: func(name string) (string, bool) {
			values := r.Header.Values(name)
			if len(values) == 0 {
				return "", false
			}
			return values[0], true
		},
		Response: response,
	}
	// A request whose headers do not carry a valid signature is refused
	// before any of its body is read.
	if err := c.CheckSignature(r.Context(), &request); err != nil {
		return nil, err
	}
	if BodyHashExempt(r.Header.Get(wire.HeaderContentType)) {
		request.BodyExempt = true
	} else {
		body, err := ReadBody(r.Body, r.ContentLength)
		if err != nil {
			return nil, err
		}
		request.Body = body
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	verified, err := c.VerifyRequest(r.Context(), request)
	if err != nil {
		return nil, err
	}
	for name := range r.Header {
		if IsPlatformHeader(name) {
			delete(r.Header, name)
		}
	}
	return verified, nil
}

// IsPlatformHeader reports whether a header belongs to the platform, which
// is every header whose name starts with x-fs-, in any case. The middleware
// removes these from a request once it has verified, so the verified
// [Context] is the only source of identity; an adapter does the same.
func IsPlatformHeader(name string) bool {
	return strings.HasPrefix(strings.ToLower(name), wire.HeaderPrefix)
}

// ReadBody reads a request body for verification, stopping at
// [MaxBodyBytes]. A larger body returns a body_too_large [*Error] without
// being buffered, and so does a body an [http.MaxBytesReader] placed in front
// of the SDK cut short. Pass the declared content length, or -1 when unknown.
func ReadBody(body io.Reader, contentLength int64) ([]byte, error) {
	tooLarge := newError(ErrorCodeBodyTooLarge, "request body exceeds the %d-byte limit", MaxBodyBytes)
	if contentLength > MaxBodyBytes {
		return nil, tooLarge
	}
	if body == nil || body == http.NoBody {
		// A declared length with nothing behind it is a body something read
		// and replaced before the SDK ran.
		if contentLength > 0 {
			return nil, newError(ErrorCodeRawBodyUnavailable,
				"request body is %d bytes short of its declared length; read it only after the SDK has verified it", contentLength)
		}
		return nil, nil
	}
	data, err := io.ReadAll(io.LimitReader(body, MaxBodyBytes+1))
	if err != nil {
		// A limit the host set below the platform's is still a body that is
		// too large, not one that was tampered with.
		var limited *http.MaxBytesError
		if errors.As(err, &limited) {
			return nil, newError(ErrorCodeBodyTooLarge, "request body exceeds the host's %d-byte limit: %w", limited.Limit, err)
		}
		return nil, newError(ErrorCodeBodyHashMismatch, "request body could not be read: %w", err)
	}
	if len(data) > MaxBodyBytes {
		return nil, tooLarge
	}
	// Fewer bytes than were declared, with no read error, is a body that
	// something read before the SDK did. Verifying what is left would accept
	// a body added to a request that was signed as having none.
	if int64(len(data)) < contentLength {
		return nil, newError(ErrorCodeRawBodyUnavailable,
			"request body is %d bytes short of its declared length; read it only after the SDK has verified it", contentLength-int64(len(data)))
	}
	return data, nil
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	data, _ := json.Marshal(body)
	w.Header().Set(wire.HeaderContentType, wire.ContentTypeJSONUTF8)
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

// responseWriter records when the response starts, so usage can be attached
// to the headers until then.
type responseWriter struct {
	http.ResponseWriter
	mu      sync.Mutex
	started bool
}

func newResponseWriter(w http.ResponseWriter) *responseWriter {
	return &responseWriter{ResponseWriter: w}
}

// public returns the writer to hand to the next handler. It offers
// http.Hijacker only when the underlying writer does, because WebSocket
// libraries test for it with a type assertion.
func (w *responseWriter) public() http.ResponseWriter {
	if canHijack(w.ResponseWriter) {
		return hijackableWriter{w}
	}
	return w
}

// canHijack looks through writers other middleware wrapped, which expose the
// one underneath with Unwrap.
func canHijack(w http.ResponseWriter) bool {
	for {
		if _, ok := w.(http.Hijacker); ok {
			return true
		}
		unwrapper, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return false
		}
		w = unwrapper.Unwrap()
	}
}

func (w *responseWriter) start() {
	w.mu.Lock()
	w.started = true
	w.mu.Unlock()
}

func (w *responseWriter) headersOpen() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return !w.started
}

func (w *responseWriter) Open() bool { return w.headersOpen() }

func (w *responseWriter) Set(headers map[string]string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.started {
		return false
	}
	for name, value := range headers {
		w.ResponseWriter.Header().Set(name, value)
	}
	return true
}

func (w *responseWriter) Unset(names ...string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.started {
		return false
	}
	for _, name := range names {
		w.ResponseWriter.Header().Del(name)
	}
	return true
}

func (w *responseWriter) WriteHeader(status int) {
	// 1xx responses leave the headers open, except 101, which is final.
	if status >= 200 || status == http.StatusSwitchingProtocols {
		w.start()
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *responseWriter) Write(data []byte) (int, error) {
	w.start()
	return w.ResponseWriter.Write(data)
}

func (w *responseWriter) Flush() {
	w.start()
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

// ReadFrom keeps the fast copy the server offers (sendfile for a file) when a
// handler serves with io.Copy or http.ServeContent.
func (w *responseWriter) ReadFrom(source io.Reader) (int64, error) {
	w.start()
	return io.Copy(w.ResponseWriter, source)
}

func (w *responseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

type hijackableWriter struct{ *responseWriter }

func (w hijackableWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.start()
	return http.NewResponseController(w.ResponseWriter).Hijack()
}
