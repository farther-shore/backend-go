package backend_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	backend "github.com/farther-shore/backend-go"
	"github.com/farther-shore/backend-go/backendtest"
	"github.com/farther-shore/backend-go/internal/wire"
)

func isCode(err error, code backend.ErrorCode) bool {
	var refused *backend.Error
	return errors.As(err, &refused) && refused.Code == code
}

// bootstrapSpy sits between a client and its platform. It keeps the last
// configuration request, and can change or delay the answers.
type bootstrapSpy struct {
	platform *backendtest.Platform
	asked    map[string]any
	change   func(configuration map[string]any)
	gate     chan struct{}
	started  chan struct{}
	loads    atomic.Int32
	offline  bool
}

func (s *bootstrapSpy) client(options ...backend.Option) *backend.Client {
	return s.platform.Client(append([]backend.Option{backend.WithHTTPClient(&http.Client{Transport: s})}, options...)...)
}

func (s *bootstrapSpy) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path != wire.BootstrapPath {
		return s.platform.HTTPClient().Transport.RoundTrip(r)
	}
	s.loads.Add(1)
	if s.offline {
		return nil, errors.New("the platform is down")
	}
	sent, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	r.Body = io.NopCloser(bytes.NewReader(sent))
	s.asked = nil
	if err := json.Unmarshal(sent, &s.asked); err != nil {
		return nil, err
	}
	if s.gate != nil {
		s.started <- struct{}{}
		select {
		case <-s.gate:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	}
	res, err := s.platform.HTTPClient().Transport.RoundTrip(r)
	if err != nil || s.change == nil {
		return res, err
	}
	defer res.Body.Close()
	var configuration map[string]any
	if err := json.NewDecoder(res.Body).Decode(&configuration); err != nil {
		return nil, err
	}
	s.change(configuration)
	changed, err := json.Marshal(configuration)
	if err != nil {
		return nil, err
	}
	res.Body, res.ContentLength = io.NopCloser(bytes.NewReader(changed)), int64(len(changed))
	res.Header.Del("Content-Length")
	return res, nil
}

func TestTheTargetIsSentWithTheConfigurationRequest(t *testing.T) {
	preview := backendtest.WithPreviewBranch("env_1", "pr-41", "feature/checkout")
	for name, tc := range map[string]struct {
		options []backend.Option
		want    any
	}{
		"no target":           {nil, nil},
		"an environment only": {[]backend.Option{backend.WithEnvironment(backend.Production())}, nil},
		"production": {[]backend.Option{backend.WithBackend("backend"), backend.WithEnvironment(backend.Production())},
			map[string]any{"backend": "backend", "environment": "production"}},
		"a preview": {[]backend.Option{backend.WithEnvironment(backend.Preview("pr-41")), backend.WithBackend(backendtest.BackendID)},
			map[string]any{"backend": backendtest.BackendID, "environment": "pr-41"}},
	} {
		spy := &bootstrapSpy{platform: backendtest.NewPlatform(t, preview)}
		if err := spy.client(tc.options...).Ready(context.Background()); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got, _ := json.Marshal(spy.asked[wire.FieldTarget])
		want, _ := json.Marshal(tc.want)
		if !bytes.Equal(got, want) {
			t.Errorf("%s: sent target %s, want %s", name, got, want)
		}
	}
}

func TestATargetThatDoesNotExistFailsAtStartup(t *testing.T) {
	platform := backendtest.NewPlatform(t)
	for name, options := range map[string][]backend.Option{
		"backend":     {backend.WithBackend("other"), backend.WithEnvironment(backend.Production())},
		"environment": {backend.WithBackend(backendtest.BackendID), backend.WithEnvironment(backend.Preview("pr-1"))},
	} {
		if err := platform.Client(options...).Ready(context.Background()); err == nil {
			t.Errorf("%s: Ready accepted a target that does not exist", name)
		}
	}
}

// A client bound to one deployment serves that backend, environment and
// environment version, and nothing else its secret key could serve.
func TestAClientServesExactlyItsTarget(t *testing.T) {
	const otherEpoch = backendtest.EnvironmentEpoch + 1
	production := []backend.Option{backend.WithBackend("backend"), backend.WithEnvironment(backend.Production())}
	preview := []backend.Option{backend.WithBackend("backend"), backend.WithEnvironment(backend.Preview("env_1"))}
	in := backendtest.Environment
	for name, tc := range map[string]struct {
		target []backend.Option
		sign   []backendtest.SignOption
		code   backend.ErrorCode
	}{
		"production":                    {production, nil, ""},
		"production, a preview request": {production, []backendtest.SignOption{in("env_1")}, backend.ErrorCodeEnvironmentMismatch},
		"production, an older version":  {production, []backendtest.SignOption{backendtest.Epoch(otherEpoch)}, backend.ErrorCodeEnvironmentMismatch},
		"production, another backend":   {production, []backendtest.SignOption{backendtest.Backend("be_other")}, backend.ErrorCodeRouteMismatch},
		"preview":                       {preview, []backendtest.SignOption{in("env_1")}, ""},
		"preview, production request":   {preview, nil, backend.ErrorCodeEnvironmentMismatch},
		"preview, another preview":      {preview, []backendtest.SignOption{in("env_2")}, backend.ErrorCodeEnvironmentMismatch},
		"preview, an older version":     {preview, []backendtest.SignOption{in("env_1"), backendtest.Epoch(otherEpoch)}, backend.ErrorCodeEnvironmentMismatch},
		"no target, any version":        {nil, []backendtest.SignOption{backendtest.Epoch(otherEpoch)}, ""},
	} {
		platform := backendtest.NewPlatform(t, backendtest.WithPreview("env_1"), backendtest.WithPreview("env_2"))
		fs := platform.Client(tc.target...)
		req := newRequest("POST", "/", "")
		platform.Sign(req, tc.sign...)
		if _, refused := send(t, fs, req); refused.Error != string(tc.code) {
			t.Errorf("%s: got %q, want %q", name, refused.Error, tc.code)
		}
		// Which deployment a process serves never changes, so asking again
		// cannot help.
		if got := platform.Bootstraps(); got != 1 {
			t.Errorf("%s: loaded the configuration %d times, want once", name, got)
		}
	}
}

// A real preview's slug is random, so it is never the name a builder knows.
func TestAPreviewIsSelectedByItsNameSlugOrID(t *testing.T) {
	for _, bound := range []bool{false, true} {
		for _, name := range []string{"pr-42", "7f3k9x-pr-42-acme", "env_1"} {
			platform := backendtest.NewPlatform(t,
				backendtest.WithPreviewBranch("env_1", "7f3k9x-pr-42-acme", "pr-42"),
				backendtest.WithPreviewBranch("env_2", "2b8d1c-pr-43-acme", "pr-43"))
			options := []backend.Option{backend.WithEnvironment(backend.Preview(name))}
			if bound {
				options = append(options, backend.WithBackend(backendtest.BackendID))
			}
			fs := platform.Client(options...)
			if err := fs.Ready(context.Background()); err != nil {
				t.Fatalf("%s, bound %v: %v", name, bound, err)
			}
			if code := sendSigned(t, platform, fs, backendtest.Environment("env_1")); code != "" {
				t.Errorf("%s, bound %v: refused with %s", name, bound, code)
			}
			for _, other := range []string{"", "env_2"} {
				if code := sendSigned(t, platform, fs, backendtest.Environment(other)); code != string(backend.ErrorCodeEnvironmentMismatch) {
					t.Errorf("%s, bound %v: environment %q answered %q", name, bound, other, code)
				}
			}
		}
	}
}

// The platform also knows a preview by its pull request, which no label
// carries. A bound client is pinned to the id it answered.
func TestABoundClientTrustsTheEnvironmentThePlatformResolved(t *testing.T) {
	spy := &bootstrapSpy{platform: backendtest.NewPlatform(t, backendtest.WithPreviewBranch("env_1", "7f3k9x-search-acme", "pr-42"))}
	spy.change = func(configuration map[string]any) {
		for _, label := range configuration["environments"].([]any) {
			label.(map[string]any)["name"] = "search"
		}
	}
	fs := spy.client(backend.WithBackend(backendtest.BackendID), backend.WithEnvironment(backend.Preview("pr-42")))
	if code := sendSigned(t, spy.platform, fs, backendtest.Environment("env_1")); code != "" {
		t.Errorf("refused with %s", code)
	}
	if code := sendSigned(t, spy.platform, fs); code != string(backend.ErrorCodeEnvironmentMismatch) {
		t.Errorf("production answered %q", code)
	}
}

func TestAConfigurationOutlivesItsDueRefreshByFiveMinutes(t *testing.T) {
	const hour = 3600
	spy := &bootstrapSpy{platform: backendtest.NewPlatform(t)}
	spy.change = func(configuration map[string]any) { configuration["refreshAfterSeconds"] = hour }
	fs := spy.client()
	now := time.Now()
	backend.SetClock(fs, func() time.Time { return now })
	send := func() string { return sendSigned(t, spy.platform, fs, backendtest.At(now)) }
	if code := send(); code != "" {
		t.Fatalf("refused with %s", code)
	}
	spy.offline = true
	now = now.Add((hour + 299) * time.Second)
	if code := send(); code != "" {
		t.Errorf("with the platform down just after the refresh was due: %s", code)
	}
	now = now.Add(2 * time.Second)
	if code := send(); code != string(backend.ErrorCodeJWKSUnavailable) {
		t.Errorf("five minutes after the refresh was due: %q", code)
	}
}

func TestWebhooksForAnotherEnvironmentThanTheTargetAreRefused(t *testing.T) {
	platform := backendtest.NewPlatform(t, backendtest.WithPreview("env_1"))
	handled := 0
	fs := platform.Client(backend.WithBackend("backend"), backend.WithEnvironment(backend.Preview("env_1")),
		backend.WithWebhookHandler(backend.WebhookEventTypeCustomerCreated,
			func(context.Context, *backend.WebhookEvent) error { handled++; return nil }))
	data := map[string]any{"customerId": "cus_1", "createdAt": "2026-11-30T00:00:00Z"}
	if status, body := deliver(t, fs, platform.Webhook(backend.WebhookEventTypeCustomerCreated, data, backendtest.WebhookEnvironment("env_1"))); status != 200 {
		t.Errorf("its own environment: %d %v", status, body)
	}
	status, body := deliver(t, fs, platform.Webhook(backend.WebhookEventTypeCustomerCreated, data))
	if status != 401 || body["error"] != string(backend.ErrorCodeEnvironmentMismatch) {
		t.Errorf("production: %d %v", status, body)
	}
	if handled != 1 || platform.Bootstraps() != 1 {
		t.Errorf("handled %d, loaded the configuration %d times", handled, platform.Bootstraps())
	}
}

// A refresh may bring new routes. One that would move the client to another
// deployment is refused and never stored, and the client serves nothing until
// a load names its own deployment again.
func TestARefreshCannotChangeWhatAClientServes(t *testing.T) {
	set := func(object, field string, value any) func(map[string]any) {
		return func(configuration map[string]any) {
			configuration[object].(map[string]any)[field] = value
		}
	}
	for name, change := range map[string]func(map[string]any){
		"business": set("business", "id", "biz_other"),
		"backend": func(configuration map[string]any) {
			set("backend", "id", "be_other")(configuration)
			configuration["backendIds"] = []string{"be_other"}
		},
		"environment": set("environment", "id", "env_1"),
		"epoch":       set("environment", "epoch", backendtest.EnvironmentEpoch+1),
		"no epoch":    func(configuration map[string]any) { delete(configuration["environment"].(map[string]any), "epoch") },
	} {
		t.Run(name, func(t *testing.T) {
			spy := &bootstrapSpy{platform: backendtest.NewPlatform(t)}
			fs := spy.client(backend.WithBackend("backend"), backend.WithEnvironment(backend.Production()))
			now := time.Now()
			backend.SetClock(fs, func() time.Time { return now })
			request := func(options ...backendtest.SignOption) refusal {
				req := newRequest("POST", "/", "")
				spy.platform.Sign(req, append(options, backendtest.At(now))...)
				_, refused := send(t, fs, req)
				return refused
			}
			if refused := request(); refused.Error != "" {
				t.Fatalf("before the change: %+v", refused)
			}

			// A new route makes the client refresh early. The changed answer is
			// a decision: it stops known routes too.
			spy.change = change
			spy.platform.AddRoute("route_new")
			if refused := request(backendtest.Route("route_new")); refused.Error != string(backend.ErrorCodeEnvironmentMismatch) {
				t.Errorf("the new route after the change: %+v", refused)
			}
			if refused := request(); refused.Error != string(backend.ErrorCodeEnvironmentMismatch) {
				t.Errorf("a known route after the change: %+v", refused)
			}

			// Once the configuration is due, the change is an error.
			now = now.Add(2 * time.Hour)
			if err := fs.Ready(context.Background()); !isCode(err, backend.ErrorCodeEnvironmentMismatch) {
				t.Errorf("Ready = %v, want %s", err, backend.ErrorCodeEnvironmentMismatch)
			}
			spy.change = nil
			if refused := request(); refused.Error != "" {
				t.Errorf("after the change was undone: %+v", refused)
			}
		})
	}
}

// Giving up on a configuration load ends the wait at once, and only for the
// caller that gave up.
func TestACancelledCallerDoesNotStopTheSharedLoad(t *testing.T) {
	spy := &bootstrapSpy{platform: backendtest.NewPlatform(t), gate: make(chan struct{}), started: make(chan struct{}, 1)}
	fs := spy.client()
	ctx, cancel := context.WithCancel(context.Background())
	gaveUp, waited := make(chan error, 1), make(chan error, 1)
	go func() { gaveUp <- fs.Ready(ctx) }()
	<-spy.started
	go func() { waited <- fs.Ready(context.Background()) }()

	cancel()
	select {
	case err := <-gaveUp:
		if !errors.Is(err, context.Canceled) || !isCode(err, backend.ErrorCodeJWKSUnavailable) {
			t.Errorf("the caller that gave up got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Ready did not return when its context was cancelled")
	}
	close(spy.gate)
	select {
	case err := <-waited:
		if err != nil {
			t.Errorf("the caller that waited got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the load did not finish")
	}
	if got := spy.loads.Load(); got != 1 {
		t.Errorf("loaded the configuration %d times, want one shared load", got)
	}

	cancelled, stop := context.WithCancel(context.Background())
	stop()
	if err := spy.platform.Client().Ready(cancelled); !errors.Is(err, context.Canceled) {
		t.Errorf("Ready with a cancelled context = %v", err)
	}
}

// An environment created while the client runs is learned from one refresh,
// which only a verified request can cause.
func TestEnvironmentAddedAfterStartupIsAcceptedAfterOneRefresh(t *testing.T) {
	platform, fs := warmPlatform(t)
	platform.AddPreview("env_new")
	if code := sendSigned(t, platform, fs, backendtest.Environment("env_new")); code != "" {
		t.Fatalf("the new environment was refused: %s", code)
	}
	if got := platform.Bootstraps(); got != 2 {
		t.Errorf("bootstraps = %d, want 2 (one refresh)", got)
	}
}

func TestUnverifiedRequestsNeverRefresh(t *testing.T) {
	platform, fs := warmPlatform(t)
	platform.AddPreview("env_new")
	req := newRequest("POST", "/", "")
	platform.Sign(req, backendtest.Environment("env_new"), backendtest.Route("route_new"))
	req.Header.Set(wire.HeaderRequestID, "req_tampered")
	if code, _ := verify(t, fs, req); code != string(backend.ErrorCodeBadSignature) {
		t.Fatalf("code = %q", code)
	}
	if code := sendSigned(t, platform, fs, backendtest.Backend("be_other")); code != string(backend.ErrorCodeRouteMismatch) {
		t.Fatalf("another backend: code = %q", code)
	}
	if got := platform.Bootstraps(); got != 1 {
		t.Errorf("bootstraps = %d, want 1: a request that is not for this backend refreshed", got)
	}
}

func TestUnknownEnvironmentRefreshesAreRateLimited(t *testing.T) {
	platform, fs := warmPlatform(t)
	for range 20 {
		if code := sendSigned(t, platform, fs, backendtest.Environment("env_flood")); code != string(backend.ErrorCodeEnvironmentUnknown) {
			t.Fatalf("code = %q", code)
		}
	}
	if got := platform.Bootstraps(); got != 2 {
		t.Errorf("bootstraps = %d, want 2 (one refresh)", got)
	}
}

func TestUnknownEnvironmentAndRouteShareOneRefresh(t *testing.T) {
	platform, fs := warmPlatform(t)
	platform.AddPreview("env_new")
	code := sendSigned(t, platform, fs, backendtest.Environment("env_new"), backendtest.Route("route_new"))
	if code != string(backend.ErrorCodeRouteUnknown) {
		t.Fatalf("code = %q", code)
	}
	if got := platform.Bootstraps(); got != 2 {
		t.Errorf("bootstraps = %d, want 2 (one shared refresh)", got)
	}
}

// A later check reads the refresh this request already made, even when its
// own rate-limit slot is spent: the environment's refresh found the route too.
func TestLaterCheckReusesTheRequestsRefreshWhenItsSlotIsSpent(t *testing.T) {
	platform, fs := warmPlatform(t)
	if code := sendSigned(t, platform, fs, backendtest.Route("route_new")); code != string(backend.ErrorCodeRouteUnknown) {
		t.Fatalf("early code = %q", code)
	}
	platform.AddPreview("env_new")
	platform.AddRoute("route_new")
	if code := sendSigned(t, platform, fs, backendtest.Environment("env_new"), backendtest.Route("route_new")); code != "" {
		t.Fatalf("code = %q, want the request accepted", code)
	}
	if got := platform.Bootstraps(); got != 3 {
		t.Errorf("bootstraps = %d, want 3", got)
	}
}

// warmPlatform returns a platform and a client that has loaded its
// configuration once.
func warmPlatform(t *testing.T) (*backendtest.Platform, *backend.Client) {
	t.Helper()
	platform := backendtest.NewPlatform(t)
	fs := platform.Client()
	if code := sendSigned(t, platform, fs); code != "" {
		t.Fatalf("warm-up request refused: %s", code)
	}
	return platform, fs
}

func sendSigned(t *testing.T, platform *backendtest.Platform, fs *backend.Client, options ...backendtest.SignOption) string {
	t.Helper()
	req := newRequest("POST", "/", "")
	platform.Sign(req, options...)
	code, _ := verify(t, fs, req)
	return code
}
