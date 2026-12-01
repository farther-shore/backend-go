package backend_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	backend "github.com/farther-shore/backend-go"
	"github.com/farther-shore/backend-go/internal/conformance"
)

func TestConformance(t *testing.T) {
	conformance.Run(t, func(fs *backend.Client, ran func()) conformance.App {
		mux := http.NewServeMux()
		handle := func(pattern string, handler backend.HandlerFunc, options ...backend.RequireOption) {
			mux.Handle(pattern, fs.Handler(func(c *backend.Context, w http.ResponseWriter, r *http.Request) error {
				ran()
				return handler(c, w, r)
			}, options...))
		}
		handle("POST /v1/echo", func(c *backend.Context, w http.ResponseWriter, r *http.Request) error {
			var body any
			if err := backend.DecodeJSON(r, &body); err != nil {
				return err
			}
			if _, err := c.Report(r.Context(), conformance.Call); err != nil {
				return err
			}
			names := make([]string, 0, len(r.Header))
			for name := range r.Header {
				names = append(names, name)
			}
			return json.NewEncoder(w).Encode(map[string]any{
				"body": body, "org": c.Principal.OrgID,
				"platformHeaders": conformance.PlatformHeaders(names), "query": r.URL.RawQuery,
			})
		})
		handle("POST /v1/admin", func(_ *backend.Context, w http.ResponseWriter, _ *http.Request) error {
			return json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		}, backend.WithPermission("admin:write"))
		handle("POST /v1/upload", func(_ *backend.Context, w http.ResponseWriter, r *http.Request) error {
			n, err := io.Copy(io.Discard, r.Body)
			if err != nil {
				return err
			}
			return json.NewEncoder(w).Encode(map[string]int64{"bytes": n})
		})
		handle("GET /v1/stream", func(c *backend.Context, w http.ResponseWriter, r *http.Request) error {
			meter := c.MeterStream()
			for _, chunk := range []string{"a", "b", "c"} {
				if err := meter.Add(conformance.Tokens(2)); err != nil {
					return err
				}
				_, _ = io.WriteString(w, chunk)
				_ = http.NewResponseController(w).Flush()
			}
			_, err := meter.End(r.Context())
			return err
		})
		handle("GET /v1/stream-forever", func(c *backend.Context, w http.ResponseWriter, r *http.Request) error {
			if err := c.MeterStream().Add(conformance.Tokens(5)); err != nil {
				return err
			}
			_, _ = io.WriteString(w, "x")
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done()
			return nil
		})
		server := httptest.NewServer(fs.Middleware(mux))
		return conformance.App{URL: server.URL, Close: server.Close}
	})
}
