package backend_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	backend "github.com/farther-shore/backend-go"
	"github.com/farther-shore/backend-go/backendtest"
)

var (
	jobUsage    = backend.Usage{Meter: "jobs", Values: map[string]int64{"jobs": 1}}
	streamUsage = backend.Usage{Meter: "tokens", Values: map[string]int64{"output": 7}}
)

// usageAfter runs one signed request through handler and returns the usage on
// the response headers and the reports the platform received afterwards.
func usageAfter(t *testing.T, handler func(fs *backend.Client) http.Handler) (headers bool, reports int, status int) {
	t.Helper()
	platform := backendtest.NewPlatform(t)
	fs := platform.Client()
	req := newRequest("GET", "/v1/widgets", "")
	platform.Sign(req, caller)
	recorder := httptest.NewRecorder()
	func() {
		defer func() { _ = recover() }()
		handler(fs).ServeHTTP(recorder, req)
	}()
	if err := fs.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, headers = backendtest.HeaderUsage(recorder.Header())
	return headers, len(platform.Reports()), recorder.Code
}

// A handler that panics gave the caller no result, so the usage it had
// reported is not billed: not on the response, and not afterwards.
func TestAPanicDropsTheUsageReportedBeforeIt(t *testing.T) {
	headers, reports, _ := usageAfter(t, func(fs *backend.Client) http.Handler {
		return fs.Middleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			verified := backend.FromContext(r.Context())
			if _, err := verified.Report(r.Context(), jobUsage); err != nil {
				t.Error(err)
			}
			if err := verified.MeterStream().Add(streamUsage); err != nil {
				t.Error(err)
			}
			panic("bug in the handler")
		}))
	})
	if headers || reports != 0 {
		t.Errorf("usage on the response = %v, reports afterwards = %d; want none", headers, reports)
	}
}

func TestAPanicStillReachesTheServer(t *testing.T) {
	for _, value := range []any{"bug in the handler", http.ErrAbortHandler} {
		platform := backendtest.NewPlatform(t)
		req := newRequest("GET", "/v1/widgets", "")
		platform.Sign(req, caller)
		var seen any
		func() {
			defer func() { seen = recover() }()
			platform.Client().Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				panic(value)
			})).ServeHTTP(httptest.NewRecorder(), req)
		}()
		if seen != value {
			t.Errorf("recovered %v, want %v", seen, value)
		}
	}
}

// An error that is answered as a 500 is a failure too.
func TestAnErrorAnsweredAs500DropsTheUsage(t *testing.T) {
	headers, reports, status := usageAfter(t, func(fs *backend.Client) http.Handler {
		return fs.Handler(func(c *backend.Context, _ http.ResponseWriter, r *http.Request) error {
			if _, err := c.Report(r.Context(), jobUsage); err != nil {
				return err
			}
			if err := c.MeterStream().Add(streamUsage); err != nil {
				return err
			}
			return errors.New("the database is down")
		})
	})
	if status != http.StatusInternalServerError || headers || reports != 0 {
		t.Errorf("status %d, usage on the response = %v, reports afterwards = %d; want 500 and none", status, headers, reports)
	}
}

// A refusal is an answer: the work done before it is still billed.
func TestARefusalKeepsTheUsage(t *testing.T) {
	headers, _, status := usageAfter(t, func(fs *backend.Client) http.Handler {
		return fs.Handler(func(c *backend.Context, _ http.ResponseWriter, r *http.Request) error {
			if _, err := c.Report(r.Context(), jobUsage); err != nil {
				return err
			}
			return backend.RequirePermission(c, "billing:read")
		})
	})
	if status != http.StatusForbidden || !headers {
		t.Errorf("status %d, usage on the response = %v; want 403 with usage", status, headers)
	}
}

// So is a status the app chose and wrote itself.
func TestAnAnswerTheAppChoseKeepsTheUsage(t *testing.T) {
	headers, _, status := usageAfter(t, func(fs *backend.Client) http.Handler {
		return fs.Handler(func(c *backend.Context, w http.ResponseWriter, r *http.Request) error {
			if _, err := c.Report(r.Context(), jobUsage); err != nil {
				return err
			}
			w.WriteHeader(http.StatusNotFound)
			return nil
		})
	})
	if status != http.StatusNotFound || !headers {
		t.Errorf("status %d, usage on the response = %v; want 404 with usage", status, headers)
	}
}

// Once the response has started the caller received that output, so a panic
// after it drops nothing.
func TestAPanicAfterTheResponseStartedKeepsTheStreamUsage(t *testing.T) {
	_, reports, _ := usageAfter(t, func(fs *backend.Client) http.Handler {
		return fs.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			verified := backend.FromContext(r.Context())
			w.WriteHeader(http.StatusOK)
			if err := verified.MeterStream().Add(streamUsage); err != nil {
				t.Error(err)
			}
			panic("bug in the handler")
		}))
	})
	if reports != 1 {
		t.Errorf("reports afterwards = %d, want the stream's one", reports)
	}
}
