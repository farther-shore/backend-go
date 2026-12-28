// Package backendtest helps test a backend that uses the Farther Shore SDK.
//
// A [Platform] stands in for Farther Shore: it serves the configuration the
// SDK loads, signs requests and webhooks the way Farther Shore does, and
// records the usage the backend reports and the events it tracks. Each platform signs under a root key
// of its own, which only the clients it creates trust.
//
//	func TestCreateWidget(t *testing.T) {
//		platform := backendtest.NewPlatform(t)
//		server := httptest.NewServer(newRouter(platform.Client()))
//		defer server.Close()
//
//		req, _ := http.NewRequest("POST", server.URL+"/v1/widgets", strings.NewReader(`{"name":"a"}`))
//		platform.Sign(req, backendtest.Member("org_1", "mem_1", "widgets:write"))
//		res, err := http.DefaultClient.Do(req)
//		// ...
//	}
package backendtest

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	backend "github.com/farther-shore/backend-go"
)

const (
	// SecretKey is the secret key a [Platform] accepts.
	SecretKey = "fsrt_test_backendtest"
	// BusinessID is the business a [Platform] serves.
	BusinessID = "biz_test"
	// BackendID is the backend a [Platform] signs requests for.
	BackendID = "be_test"
	// RouteID is the route a [Platform] signs requests for by default.
	RouteID = "route_test"
	// EnvironmentEpoch is the version every environment of a [Platform] has.
	EnvironmentEpoch = 1

	backendSlug = "backend"
	// reportPath is where a [Platform] takes usage reported after a response
	// has started. It signs this address into every request.
	reportPath = "/_fs/usage/reports"

	policyVersion = "pv_1"

	// Codes the fake platform answers with. They are the platform's own, not
	// codes this SDK answers requests with.
	platformCodeSignatureMismatch    = "signature_mismatch"
	platformCodeUnavailable          = "unavailable"
	platformCodeInvalidMeteringEvent = "invalid_metering_event"
	platformCodeReportInvalid        = "report_invalid"
	platformCodeInvalidTarget        = "ENVIRONMENT_NOT_FOUND"

	// keyKindTest is the kind of the secret key the fake platform accepts.
	keyKindTest = "test"
	// transportDirect says the gateway calls the backend directly.
	transportDirect = "direct"
)

// Platform is a stand-in for Farther Shore, for tests.
type Platform struct {
	// URL is the base URL of the fake API. It is an https address with a
	// certificate of its own: reach it with [Platform.HTTPClient].
	URL string

	t        testing.TB
	inMemory bool
	http     *http.Client
	keys     signingKeys

	previews       []string
	previewLabels  map[string][2]string
	productionOnly bool

	mu         sync.Mutex
	routeIDs   []string
	bootstraps int
	reports    []Report
	fail       int
	delay      time.Duration
	reported   map[string]string
	tracked    []TrackedEvent
	trackedIDs map[string]bool
}

// Report is usage the backend delivered after a response had started.
type Report struct {
	RequestID      string
	SubscriptionID string
	// Usage is keyed by meter, then by measure.
	Usage         map[string]map[string]int64
	UnitsConsumed map[string]string
}

// PlatformOption changes what a [Platform] serves.
type PlatformOption func(*Platform)

// WithPreview adds a preview environment to the business, alongside
// production. Sign a request for it with [Environment].
func WithPreview(id string) PlatformOption {
	return WithPreviewBranch(id, id, id)
}

// WithPreviewBranch adds a preview environment the way one created for a git
// branch looks: an id, a slug and the branch's name, each different. The
// environment is named after its branch. Use it to test code that picks a
// database by slug or by branch.
func WithPreviewBranch(id, slug, branch string) PlatformOption {
	return func(p *Platform) {
		p.previews = append(p.previews, id)
		if p.previewLabels == nil {
			p.previewLabels = map[string][2]string{}
		}
		p.previewLabels[id] = [2]string{slug, branch}
	}
}

// ProductionOnly makes [SecretKey] a key that serves production only, so
// requests and webhooks for a preview environment are refused.
func ProductionOnly() PlatformOption { return func(p *Platform) { p.productionOnly = true } }

// NewPlatform creates a fake platform. By default it listens on a test server
// that is shut down when the test ends; [InMemory] uses an HTTP transport
// instead.
func NewPlatform(t testing.TB, options ...PlatformOption) *Platform {
	t.Helper()
	p := &Platform{t: t, keys: newSigningKeys(t)}
	for _, option := range options {
		option(p)
	}
	if p.inMemory {
		p.URL = "https://platform.test"
		p.http = &http.Client{Transport: platformTransport{p}}
		return p
	}
	server := httptest.NewTLSServer(http.HandlerFunc(p.serve))
	t.Cleanup(server.Close)
	p.URL, p.http = server.URL, server.Client()
	return p
}

// Client returns an SDK client that talks to this platform and trusts its
// signatures. Options are applied after the platform's own, so they can
// override them. The test fails when an option is not valid.
func (p *Platform) Client(options ...backend.Option) *backend.Client {
	p.t.Helper()
	client, err := backend.New(append([]backend.Option{
		backend.WithSecretKey(SecretKey),
		backend.WithAPIURL(p.URL),
		backend.WithHTTPClient(p.http),
		backend.WithTrustedRoots(p.Root()),
		backend.WithLogger(slog.New(slog.DiscardHandler)),
	}, options...)...)
	if err != nil {
		p.t.Fatalf("backendtest: %v", err)
	}
	return client
}

// Root returns the root key this platform signs under, for a client or a
// [backend.VerifyWebhook] call the test makes itself.
func (p *Platform) Root() backend.PlatformRoot {
	return backend.PlatformRoot{KeyID: rootKeyID, PublicKey: p.keys.rootPublic}
}

// HTTPClient returns an HTTP client that reaches this platform, for a test
// that wraps its transport and passes it to [backend.WithHTTPClient].
func (p *Platform) HTTPClient() *http.Client { return p.http }

// Reports returns the usage delivered after responses had started, oldest
// first.
func (p *Platform) Reports() []Report {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]Report(nil), p.reports...)
}

// DelayReports makes every delivery of usage, or of tracked events, take at
// least d to be answered.
func (p *Platform) DelayReports(d time.Duration) {
	p.mu.Lock()
	p.delay = d
	p.mu.Unlock()
}

// AddPreview adds a preview environment to the business while clients are
// running, as deploying a new branch does. A client that serves every
// environment learns of it from its next configuration refresh. Sign a
// request for it with [Environment].
func (p *Platform) AddPreview(id string) {
	p.mu.Lock()
	p.previews = append(p.previews, id)
	p.mu.Unlock()
}

// AddRoute releases another route, served by [BackendID]. A client that is
// already running learns of it from its next configuration refresh. Sign a
// request for it with [Route].
func (p *Platform) AddRoute(id string) {
	p.mu.Lock()
	p.routeIDs = append(p.routeIDs, id)
	p.mu.Unlock()
}

// Bootstraps returns how many times clients have loaded their configuration
// from this platform.
func (p *Platform) Bootstraps() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.bootstraps
}

// FailNextReports makes the next n deliveries of usage, or of tracked events,
// fail with HTTP 503.
func (p *Platform) FailNextReports(n int) {
	p.mu.Lock()
	p.fail = n
	p.mu.Unlock()
}
