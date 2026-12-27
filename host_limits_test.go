package backend_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	backend "github.com/farther-shore/backend-go"
	"github.com/farther-shore/backend-go/backendtest"
)

// A host may cap bodies below the platform's ceiling with
// http.MaxBytesReader. A body over that cap is too large, not tampered with.
func TestABodyOverTheHostsOwnLimitIsAnswered413(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	req := newRequest("POST", "/v1/widgets", `{"name":"a body longer than the host allows"}`)
	platform.Sign(req, caller)
	limited := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 8)
		platform.Client().Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Error("the handler ran for a body the host cut short")
		})).ServeHTTP(w, r)
	})
	recorder := httptest.NewRecorder()
	limited.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusRequestEntityTooLarge || !strings.Contains(recorder.Body.String(), `"`+string(backend.ErrorCodeBodyTooLarge)+`"`) {
		t.Errorf("got %d %s, want 413 body_too_large", recorder.Code, recorder.Body)
	}
}

// Signed as having no body. A body was added on the way, and a handler mounted
// in front read it, leaving nothing to verify. Hashing the nothing that is
// left would accept the request.
func TestABodyReadBeforeTheMiddlewareIsRefused(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	req := newRequest("POST", "/v1/widgets", "")
	platform.Sign(req, caller)
	added := `{"admin":true}`
	req.Body = io.NopCloser(strings.NewReader(added))
	req.ContentLength = int64(len(added))
	parsedFirst := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			t.Fatal(err)
		}
		platform.Client().Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Error("the handler ran for a body the SDK never saw")
		})).ServeHTTP(w, r)
	})
	recorder := httptest.NewRecorder()
	parsedFirst.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), `"`+string(backend.ErrorCodeRawBodyUnavailable)+`"`) {
		t.Errorf("got %d %s, want 400 raw_body_unavailable", recorder.Code, recorder.Body)
	}
}

type readFromRecorder struct {
	*httptest.ResponseRecorder
	readFrom int
}

func (r *readFromRecorder) ReadFrom(source io.Reader) (int64, error) {
	r.readFrom++
	return io.Copy(r.ResponseRecorder, source)
}

// io.Copy and http.ServeContent hand the whole source to a writer that
// offers io.ReaderFrom, which is how the server uses sendfile.
func TestTheResponseWriterKeepsTheServersFastCopy(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	req := newRequest("GET", "/v1/file", "")
	platform.Sign(req, caller)
	recorder := &readFromRecorder{ResponseRecorder: httptest.NewRecorder()}
	platform.Client().Handler(func(fsc *backend.Context, w http.ResponseWriter, r *http.Request) error {
		// Wrapped so io.Copy cannot use the source's own WriteTo instead.
		if _, err := io.Copy(w, struct{ io.Reader }{strings.NewReader("contents")}); err != nil {
			return err
		}
		result, err := fsc.Report(r.Context(), backend.Usage{Meter: "jobs", Values: map[string]int64{"jobs": 1}})
		if err == nil && result.Transport != backend.TransportPostStream {
			t.Errorf("usage after the copy went by %q: the copy did not mark the response started", result.Transport)
		}
		return err
	}).ServeHTTP(recorder, req)
	if recorder.readFrom != 1 || recorder.Body.String() != "contents" {
		t.Errorf("ReadFrom calls = %d, body = %q", recorder.readFrom, recorder.Body)
	}
}

// On a host that freezes the process once the response is sent, nothing may
// be left to a background goroutine. Ending the meter in the handler delivers
// the usage before the handler returns.
func TestEndingTheMeterInTheHandlerDeliversBeforeItReturns(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	req := newRequest("GET", "/v1/stream", "")
	platform.Sign(req, caller)
	platform.Client().Handler(func(fsc *backend.Context, w http.ResponseWriter, r *http.Request) error {
		meter := fsc.MeterStream()
		w.WriteHeader(http.StatusOK)
		if err := meter.Add(backend.Usage{Meter: "tokens", Values: map[string]int64{"output": 4}}); err != nil {
			return err
		}
		if _, err := meter.End(context.WithoutCancel(r.Context())); err != nil {
			return err
		}
		if reports := platform.Reports(); len(reports) != 1 || reports[0].Usage["tokens"]["output"] != 4 {
			t.Errorf("reports when End returned = %v; the delivery was left running", reports)
		}
		return nil
	}).ServeHTTP(httptest.NewRecorder(), req)
}

// Flush waits for a delivery in flight and leaves the client usable, unlike
// Shutdown, which a function host could call only once per process.
func TestFlushWaitsForDeliveriesAndLeavesTheClientOpen(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	platform.DelayReports(200 * time.Millisecond)
	fs := platform.Client()
	for want := 1; want <= 2; want++ {
		req := newRequest("POST", "/v1/widgets", "")
		platform.Sign(req, caller)
		fs.Handler(func(c *backend.Context, w http.ResponseWriter, _ *http.Request) error {
			w.WriteHeader(http.StatusOK)
			return c.MeterStream().Add(backend.Usage{Meter: "jobs", Values: map[string]int64{"jobs": 1}})
		}).ServeHTTP(httptest.NewRecorder(), req)
		if err := fs.Flush(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := len(platform.Reports()); got != want {
			t.Fatalf("Flush returned with %d of %d deliveries finished", got, want)
		}
	}

	platform.DelayReports(2 * time.Second)
	req := newRequest("POST", "/v1/widgets", "")
	platform.Sign(req, caller)
	fs.Handler(func(c *backend.Context, w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(http.StatusOK)
		return c.MeterStream().Add(backend.Usage{Meter: "jobs", Values: map[string]int64{"jobs": 1}})
	}).ServeHTTP(httptest.NewRecorder(), req)
	expired, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	if err := fs.Flush(expired); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Flush with an expired context: %v", err)
	}
}

// The signature is proven from the headers before a body is read: a wrongly
// signed request never has its body touched.
func TestABadSignatureIsRefusedBeforeTheBodyIsRead(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	req := newRequest("POST", "/v1/widgets", `{"q":1}`)
	platform.Sign(req, caller, backendtest.SentAs("another-request"))
	body := &countingBody{Reader: strings.NewReader(`{"q":1}`)}
	req.Body = body
	recorder := httptest.NewRecorder()
	platform.Client().Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the handler ran for a request with a bad signature")
	})).ServeHTTP(recorder, req)
	if recorder.Code != http.StatusUnauthorized || !strings.Contains(recorder.Body.String(), `"`+string(backend.ErrorCodeBadSignature)+`"`) {
		t.Errorf("got %d %s, want 401 bad_signature", recorder.Code, recorder.Body)
	}
	if body.reads != 0 {
		t.Errorf("the body was read %d times before the signature was refused", body.reads)
	}
}

type countingBody struct {
	io.Reader
	reads int
}

func (b *countingBody) Read(p []byte) (int, error) { b.reads++; return b.Reader.Read(p) }
func (b *countingBody) Close() error               { return nil }
