package backend_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	backend "github.com/farther-shore/backend-go"
	"github.com/farther-shore/backend-go/backendtest"
)

// The README's examples are written here first, so the compiler checks them.

// The quick start: a complete server.
func Example() {
	fs, err := backend.New() // reads the secret key from FS_SECRET_KEY
	if err != nil {
		log.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("POST /v1/widgets", fs.Handler(createWidget, backend.WithPermission("widgets:write")))
	server := &http.Server{Addr: ":3000", Handler: fs.Middleware(mux), ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(server.ListenAndServe())
}

func createWidget(fsc *backend.Context, w http.ResponseWriter, r *http.Request) error {
	usage := backend.Usage{Meter: "widgets", Values: map[string]int64{"created": 1}}
	if _, err := fsc.Report(r.Context(), usage); err != nil {
		return err
	}
	return json.NewEncoder(w).Encode(map[string]string{"org": fsc.Principal.OrgID})
}

func ExampleFromContext() {
	handler := func(w http.ResponseWriter, r *http.Request) {
		fsc, err := backend.RequirePrincipal(backend.FromContext(r.Context()))
		if err != nil {
			backend.WriteError(w, err) // 401 {"error":"principal_required"}
			return
		}
		fmt.Fprintf(w, "hello, %s", fsc.Principal.OrgID)
	}
	_ = handler
}

func ExampleRequirePermission() {
	export := func(fsc *backend.Context, w http.ResponseWriter, _ *http.Request) error {
		if err := backend.RequirePermission(fsc, "reports:export"); err != nil {
			return err // 403 {"error":"permission_denied"}
		}
		canDelete := backend.HasPermission(fsc, "reports:delete")
		kind, _ := fsc.CredentialKind()
		return json.NewEncoder(w).Encode(map[string]any{
			"canDelete": canDelete,
			"signedIn":  kind == backend.CredentialKindPortalSession,
		})
	}
	_ = export
}

func ExampleContext_Report() {
	complete := func(fsc *backend.Context, _ http.ResponseWriter, r *http.Request) error {
		result, err := fsc.Report(r.Context(), backend.Usage{
			Meter:  "model_usage",
			Values: map[string]int64{"input_tokens": 1200, "output_tokens": 350},
			Dims:   map[string]string{"model": "fast"},
		})
		if err != nil {
			return err
		}
		if result.Transport == backend.TransportPostStream {
			slog.InfoContext(r.Context(), "usage delivered after the response started")
		}
		return nil
	}
	_ = complete
}

func ExampleContext_MeterStream() {
	stream := func(fsc *backend.Context, w http.ResponseWriter, _ *http.Request) error {
		meter := fsc.MeterStream()
		for _, token := range []string{"Hello", ", ", "world"} {
			err := meter.Add(backend.Usage{Meter: "model_usage", Values: map[string]int64{"output_tokens": 1}})
			if err != nil {
				return err
			}
			fmt.Fprint(w, token)
			_ = http.NewResponseController(w).Flush()
		}
		// Returning is enough: the middleware reports what was added.
		return nil
	}
	_ = stream
}

// On a host that stops the process once the response is sent (a function
// platform, or a container billed per request), end the meter before the
// handler returns. End waits for the delivery; the detached context keeps it
// going when the caller has already disconnected.
func ExampleStreamMeter_End() {
	stream := func(fsc *backend.Context, w http.ResponseWriter, r *http.Request) error {
		meter := fsc.MeterStream()
		for _, token := range []string{"Hello", ", ", "world"} {
			err := meter.Add(backend.Usage{Meter: "model_usage", Values: map[string]int64{"output_tokens": 1}})
			if err != nil {
				return err
			}
			fmt.Fprint(w, token)
			_ = http.NewResponseController(w).Flush()
		}
		_, err := meter.End(context.WithoutCancel(r.Context()))
		return err
	}
	_ = stream
}

func ExampleUsage_unitsConsumed() {
	charge := func(fsc *backend.Context, _ http.ResponseWriter, r *http.Request) error {
		_, err := fsc.Report(r.Context(), backend.Usage{UnitsConsumed: map[string]string{"credits": "7.5"}})
		return err
	}
	_ = charge
}

func ExampleWithWebhookHandler() {
	revokeAccess := func(context.Context, string) error { return nil }
	fs, err := backend.New(
		backend.WithWebhookHandler(backend.WebhookEventTypeSubscriptionCanceled,
			func(ctx context.Context, event *backend.WebhookEvent) error {
				var data backend.SubscriptionData
				if err := event.Decode(&data); err != nil {
					return err
				}
				return revokeAccess(ctx, data.SubscriptionID)
			}),
	)
	if err != nil {
		log.Fatal(err)
	}
	_ = fs
}

func ExampleError() {
	handle := func(err error) {
		if errors.Is(err, &backend.Error{Code: backend.ErrorCodePermissionDenied}) {
			fmt.Println("the caller lacks a permission")
			return
		}
		var refused *backend.Error
		if errors.As(err, &refused) {
			fmt.Println(refused.Code, refused.Status)
		}
	}
	handle(backend.RequirePermission(nil, "reports:export"))
	_, err := backend.RequirePrincipal(nil)
	handle(err)
	// Output:
	// the caller lacks a permission
	// context_unverified 401
}

func ExampleWithLogger() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	fs, err := backend.New(backend.WithLogger(logger))
	if err != nil {
		log.Fatal(err)
	}
	_ = fs
}

// Binding a process to one deployment.
func ExampleWithBackend() {
	fs, err := backend.New(
		backend.WithBackend("api"), // the backend's slug or id
		backend.WithEnvironment(backend.Production()),
	)
	if err != nil {
		log.Fatal(err)
	}
	_ = fs
}

func ExampleWithEnvironment() {
	// One preview only. Without the option, the client serves every
	// environment its secret key serves.
	fs, err := backend.New(backend.WithEnvironment(backend.Preview("pr-41")))
	if err != nil {
		log.Fatal(err)
	}
	_ = fs
}

func ExampleClient_ReadyWithRoutes() {
	start := func(ctx context.Context, fs *backend.Client) error {
		report, err := fs.ReadyWithRoutes(ctx,
			backend.Route{Method: http.MethodPost, Path: "/v1/widgets"},
			backend.Route{Method: http.MethodGet, Path: "/v1/widgets/{id}"},
		)
		if err != nil {
			return err // the configuration did not load
		}
		if !report.InSync {
			slog.Warn("this process does not serve exactly the declared routes")
		}
		return nil
	}
	_ = start
}

// sandbox is work that goes on after the request that started it.
type sandbox struct {
	ID, SubscriberID, ReportURL string
}

func (*sandbox) Stop() {}

func ExampleClient_ReportBackgroundUsage() {
	start := func(fsc *backend.Context, sandbox *sandbox) {
		sandbox.SubscriberID = fsc.SignedContext.SubscriberID
		sandbox.ReportURL = fsc.ReportURL
	}
	report := func(ctx context.Context, client *backend.Client, sandbox *sandbox) error {
		minute := time.Now().Truncate(time.Minute)
		result, err := client.ReportBackgroundUsage(ctx, backend.BackgroundUsage{
			Source:       "sandbox_compute",
			SubscriberID: sandbox.SubscriberID,
			ReportURL:    sandbox.ReportURL,
			EventID:      sandbox.ID + ":" + minute.Format(time.RFC3339),
			OccurredAt:   minute,
			Usage:        backend.Usage{UnitsConsumed: map[string]string{"compute_ms": "60000"}},
		})
		if err != nil {
			return err // not confirmed
		}
		if result.Stop {
			sandbox.Stop()
		}
		return nil
	}
	_, _ = start, report
}

// Tracking inside a request: the event is recorded for the caller's customer.
// The SDK sends it in the background, and the response never waits for it.
func ExampleContext_Track() {
	export := func(fsc *backend.Context, w http.ResponseWriter, _ *http.Request) error {
		fsc.Track("report.exported", map[string]any{"format": "pdf", "pages": 12})
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	_ = export
}

// A step that can run twice names the event: the same name and key for the
// same customer records it once. It passes the time it happened too, so a
// retry on a later day is not counted again on that day.
func ExampleWithDedupeKey() {
	finish := func(fsc *backend.Context, exportID string, finishedAt time.Time) {
		fsc.Track("export.finished", map[string]any{"rows": 1200},
			backend.WithEventTime(finishedAt), backend.WithDedupeKey(exportID))
	}
	_ = finish
}

type exportJob struct {
	ID, SubscriberID, ReportURL string
	FinishedAt                  time.Time
}

// Tracking with no request: a job keeps the customer and the report address
// of the request that started it.
func ExampleClient_Track() {
	start := func(fsc *backend.Context, job *exportJob) {
		job.SubscriberID = fsc.SignedContext.SubscriberID
		job.ReportURL = fsc.ReportURL
	}
	finish := func(ctx context.Context, client *backend.Client, job *exportJob) {
		client.Track(ctx, backend.AnalyticsEvent{
			SubscriberID: job.SubscriberID,
			ReportURL:    job.ReportURL,
			Name:         "export.finished",
			Properties:   map[string]any{"format": "csv", "rows": 1200},
			At:           job.FinishedAt,
			DedupeKey:    job.ID, // a retried job records the event once
		})
	}
	_, _ = start, finish
}

// On a host that freezes your code once it has answered, defer a flush as the
// handler's first step, so a handler that fails still delivers what it
// tracked: Flush waits for the events and usage being sent when it is called,
// and not for the response itself.
func ExampleClient_Flush() {
	export := func(fs *backend.Client) backend.HandlerFunc {
		return func(fsc *backend.Context, w http.ResponseWriter, r *http.Request) error {
			defer func() {
				ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
				defer cancel()
				if err := fs.Flush(ctx); err != nil {
					log.Printf("usage or events still being delivered: %v", err)
				}
			}()
			fsc.Track("report.exported", map[string]any{"format": "pdf"})
			w.WriteHeader(http.StatusNoContent)
			return nil
		}
	}
	_ = export
}

func ExampleVerifyWebhook() {
	verify := func(secretKey string, r *http.Request, body []byte) error {
		verified, err := backend.VerifyWebhook(secretKey, backend.WebhookRequest{
			Header: func(name string) (string, bool) { return r.Header.Get(name), r.Header.Get(name) != "" },
			Body:   body, // the raw bytes, before any parsing
		})
		if err != nil {
			return err // a *backend.WebhookVerificationError
		}
		fmt.Println(verified.Type, verified.BusinessID)
		return nil
	}
	_ = verify
}

func ExampleWithRejectedWebhookHandler() {
	fs, err := backend.New(backend.WithRejectedWebhookHandler(
		func(ctx context.Context, rejection backend.WebhookRejection) {
			slog.WarnContext(ctx, "webhook refused", "verification", rejection.Verification,
				"code", rejection.Code, "detail", rejection.Detail)
		}))
	if err != nil {
		log.Fatal(err)
	}
	_ = fs
}

// sharedNonces is a NonceStore backed by storage every replica shares.
// setIfAbsent stands in for that storage's atomic set-if-absent.
type sharedNonces struct {
	setIfAbsent func(ctx context.Context, key string, ttl time.Duration) (bool, error)
}

func (s sharedNonces) CheckAndRemember(ctx context.Context, id string) (bool, error) {
	stored, err := s.setIfAbsent(ctx, "fs:nonce:"+id, backend.NonceRetention)
	return !stored, err
}

func ExampleWithNonceStore() {
	var store sharedNonces // set setIfAbsent to your store's atomic set-if-absent
	fs, err := backend.New(backend.WithNonceStore(store))
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(fs.ReplayProtection())
}

// TestCreateWidget is the README's testing example, run as a test.
func TestCreateWidget(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	fs := platform.Client()
	mux := http.NewServeMux()
	mux.Handle("POST /v1/widgets", fs.Handler(createWidget, backend.WithPermission("widgets:write")))
	router := fs.Middleware(mux)

	req := httptest.NewRequest(http.MethodPost, "/v1/widgets", strings.NewReader(`{"name":"a"}`))
	platform.Sign(req, backendtest.Member("org_1", "mem_1", "widgets:write"))
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
	usage, _ := backendtest.HeaderUsage(recorder.Header())
	if usage["widgets"]["created"] != 1 {
		t.Errorf("usage = %v", usage)
	}
}

func ExamplePermissionSatisfies() {
	granted := []string{"widgets:*", "reports:read"}
	fmt.Println(backend.PermissionSatisfies("widgets:write", granted))
	fmt.Println(backend.PermissionSatisfies("reports:export", granted))
	// Output:
	// true
	// false
}
