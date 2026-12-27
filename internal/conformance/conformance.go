// Package conformance runs the adapter cases shared by every Farther Shore
// backend SDK against one framework adapter.
package conformance

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	backend "github.com/farther-shore/backend-go"
	"github.com/farther-shore/backend-go/backendtest"
)

//go:embed adapter-conformance.json
var suiteJSON []byte

const contentTypeHeader = "Content-Type"

// App is the reference app, started with the adapter under test. The JSON
// file describes its five routes.
type App struct {
	// URL is the app's base URL.
	URL string
	// Close stops the app and waits for running handlers to return.
	Close func()
	// ParsesBody is true when the adapter decodes the request body before the
	// handler runs, so a malformed body never reaches it.
	ParsesBody bool
}

// Usage values the reference app reports.
var (
	Call   = backend.Usage{Meter: "calls", Values: map[string]int64{"calls": 1}}
	Tokens = func(n int64) backend.Usage {
		return backend.Usage{Meter: "tokens", Values: map[string]int64{"output_tokens": n}}
	}
)

type suite struct {
	Caller struct {
		Org         string   `json:"org"`
		Subject     string   `json:"subject"`
		Permissions []string `json:"permissions"`
	} `json:"caller"`
	Cases []struct {
		ID      string `json:"id"`
		Request struct {
			Method                    string  `json:"method"`
			Path                      string  `json:"path"`
			Query                     string  `json:"query"`
			ContentType               string  `json:"contentType"`
			Body                      *string `json:"body"`
			BodyBytes                 int     `json:"bodyBytes"`
			SignedBody                *string `json:"signedBody"`
			Signing                   string  `json:"signing"`
			SendTwice                 bool    `json:"sendTwice"`
			DisconnectAfterFirstChunk bool    `json:"disconnectAfterFirstChunk"`
		} `json:"request"`
		Expect struct {
			Status            int                         `json:"status"`
			JSON              json.RawMessage             `json:"json"`
			Text              *string                     `json:"text"`
			HandlerRuns       *bool                       `json:"handlerRuns"`
			UsageReportedOnce map[string]map[string]int64 `json:"usageReportedOnce"`
			UsageLane         string                      `json:"usageLane"`
		} `json:"expect"`
	} `json:"cases"`
}

// Run runs every case. start builds the reference app around fs and calls
// ran each time one of its route handlers runs.
func Run(t *testing.T, start func(fs *backend.Client, ran func()) App) {
	var s suite
	if err := json.Unmarshal(suiteJSON, &s); err != nil {
		t.Fatal(err)
	}
	if len(s.Cases) == 0 {
		t.Fatal("no conformance cases")
	}
	for _, tc := range s.Cases {
		t.Run(tc.ID, func(t *testing.T) {
			platform := backendtest.NewPlatform(t)
			fs := platform.Client()
			var handlerRuns atomic.Int32
			app := start(fs, func() { handlerRuns.Add(1) })
			closed := false
			closeApp := func() {
				if !closed {
					closed = true
					app.Close()
				}
			}
			defer closeApp()

			var body []byte
			switch {
			case tc.Request.BodyBytes > 0:
				body = bytes.Repeat([]byte("a"), tc.Request.BodyBytes)
			case tc.Request.Body != nil:
				body = []byte(*tc.Request.Body)
			}
			target := app.URL + tc.Request.Path
			if tc.Request.Query != "" {
				target += "?" + tc.Request.Query
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			build := func() *http.Request {
				var reader io.Reader
				if body != nil {
					reader = bytes.NewReader(body)
				}
				req, err := http.NewRequestWithContext(ctx, tc.Request.Method, target, reader)
				if err != nil {
					t.Fatal(err)
				}
				if tc.Request.ContentType != "" {
					req.Header.Set(contentTypeHeader, tc.Request.ContentType)
				}
				return req
			}
			req := build()
			var options []backendtest.SignOption
			member := backendtest.Member(s.Caller.Org, s.Caller.Subject, s.Caller.Permissions...)
			switch tc.Request.Signing {
			case "valid", "valid-stream-marker":
				options = append(options, member)
			case "valid-other-key":
				options = append(options, member, backendtest.ForSecretKey(backendtest.SecretKey+"_other"))
			case "bad-signature":
				options = append(options, member, backendtest.SentAs("another-request"))
			case "valid-no-caller", "none":
			default:
				t.Fatalf("this suite does not know the signing %q", tc.Request.Signing)
			}
			if tc.Request.SignedBody != nil {
				options = append(options, backendtest.SignedBody([]byte(*tc.Request.SignedBody)))
			}
			if tc.Request.Signing != "none" {
				platform.Sign(req, options...)
			}
			client := &http.Client{Transport: &http.Transport{}}
			defer client.CloseIdleConnections()

			if tc.Request.SendTwice {
				first, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				_, _ = io.Copy(io.Discard, first.Body)
				first.Body.Close()
				if first.StatusCode != http.StatusOK {
					t.Fatalf("first send: status %d, want 200", first.StatusCode)
				}
				replay := build()
				replay.Header = req.Header.Clone()
				req = replay
			}
			runsBefore := handlerRuns.Load()

			res, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if res.StatusCode != tc.Expect.Status {
				t.Fatalf("status = %d, want %d", res.StatusCode, tc.Expect.Status)
			}

			var responseBody []byte
			if tc.Request.DisconnectAfterFirstChunk {
				if _, err := io.ReadFull(res.Body, make([]byte, 1)); err != nil {
					t.Fatalf("read first chunk: %v", err)
				}
				cancel()
				res.Body.Close()
				client.CloseIdleConnections()
			} else {
				responseBody, _ = io.ReadAll(res.Body)
			}

			if tc.Expect.JSON != nil {
				var got, want any
				if err := json.Unmarshal(responseBody, &got); err != nil {
					t.Fatalf("response is not JSON: %q", responseBody)
				}
				_ = json.Unmarshal(tc.Expect.JSON, &want)
				if !reflect.DeepEqual(got, want) {
					t.Errorf("body = %s, want %s", responseBody, tc.Expect.JSON)
				}
			}
			if tc.Expect.Text != nil && string(responseBody) != *tc.Expect.Text {
				t.Errorf("body = %q, want %q", responseBody, *tc.Expect.Text)
			}
			refusedBeforeHandler := tc.Expect.HandlerRuns != nil && !*tc.Expect.HandlerRuns &&
				(tc.ID != "malformed-json" || app.ParsesBody)
			if refusedBeforeHandler {
				if ran := handlerRuns.Load() - runsBefore; ran != 0 {
					t.Errorf("the handler ran %d time(s) for a refused request", ran)
				}
			}

			closeApp()
			shutdown, cancelShutdown := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancelShutdown()
			if err := fs.Shutdown(shutdown); err != nil {
				t.Fatalf("Shutdown: %v", err)
			}
			inHeaders, hasHeaders := backendtest.HeaderUsage(res.Header)
			reports := platform.Reports()
			switch {
			case tc.Expect.UsageReportedOnce == nil:
				if hasHeaders || len(reports) != 0 {
					t.Errorf("unexpected usage: headers=%v reports=%v", inHeaders, reports)
				}
			case hasHeaders && len(reports) == 0:
				if !reflect.DeepEqual(inHeaders, tc.Expect.UsageReportedOnce) {
					t.Errorf("header usage = %v, want %v", inHeaders, tc.Expect.UsageReportedOnce)
				}
			case !hasHeaders && len(reports) == 1:
				if tc.Expect.UsageLane == "response-headers" {
					t.Error("usage was delivered after the response; want it on the response headers")
				}
				if !reflect.DeepEqual(reports[0].Usage, tc.Expect.UsageReportedOnce) {
					t.Errorf("reported usage = %v, want %v", reports[0].Usage, tc.Expect.UsageReportedOnce)
				}
			default:
				t.Errorf("usage must be reported exactly once: headers=%v (%v) reports=%v", inHeaders, hasHeaders, reports)
			}
		})
	}
}

// PlatformHeaders returns the names in names that belong to the platform,
// as the echo route reports them.
func PlatformHeaders(names []string) []string {
	found := []string{}
	for _, name := range names {
		if backend.IsPlatformHeader(name) {
			found = append(found, name)
		}
	}
	return found
}
