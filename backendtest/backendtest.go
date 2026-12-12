// Package backendtest helps test a backend that uses the Farther Shore SDK.
//
// A [Platform] stands in for Farther Shore: it serves the configuration and
// keys the SDK loads, signs requests the way the gateway does, and records
// the usage the backend reports.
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
	"bytes"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	backend "github.com/farther-shore/backend-go"
	"github.com/farther-shore/backend-go/internal/wire"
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

	keyID = "backendtest-key"

	policyVersion = "pv_1"

	// Codes the fake platform answers with. They are the platform's own, not
	// codes this SDK answers requests with.
	platformCodeSignatureMismatch    = "signature_mismatch"
	platformCodeUnavailable          = "unavailable"
	platformCodeInvalidMeteringEvent = "invalid_metering_event"

	// keyKindTest is the kind of the secret key the fake platform accepts.
	keyKindTest = "test"
	// transportDirect says the gateway calls the backend directly.
	transportDirect = "direct"
)

// Platform is a stand-in for Farther Shore, for tests.
type Platform struct {
	// URL is the base URL of the fake API.
	URL string

	inMemory bool
	server   *httptest.Server
	key      wire.JWK

	webhookSecret          string
	previews               []string
	previewLabels          map[string][2]string
	productionOnly         bool
	productionOnlyWebhooks bool

	mu         sync.Mutex
	backendIDs []string
	routeIDs   []string
	bootstraps int
	reports    []Report
	fail       int
	delay      time.Duration
	reported   map[string]string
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
// branch looks: an id, a slug and the branch's name, each different. Use it
// to test code that picks a database by slug or by branch.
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

// ProductionOnlyWebhooks makes the webhook signing secret one that covers
// production only, so a webhook for a preview environment is refused even
// though the secret key serves that environment.
func ProductionOnlyWebhooks() PlatformOption {
	return func(p *Platform) { p.productionOnlyWebhooks = true }
}

// NewPlatform creates a fake platform. By default it listens on a test server
// that is shut down when the test ends; InMemory uses an HTTP transport instead.
func NewPlatform(t testing.TB, options ...PlatformOption) *Platform {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("backendtest: generate key: %v", err)
	}
	p := &Platform{key: wire.JWK{
		Kty: "OKP", Crv: "Ed25519", Kid: keyID,
		X: base64.RawURLEncoding.EncodeToString(public),
		D: base64.RawURLEncoding.EncodeToString(private.Seed()),
	}}
	var secret [32]byte
	_, _ = rand.Read(secret[:])
	p.webhookSecret = wire.WebhookSecretPrefix + base64.StdEncoding.EncodeToString(secret[:])
	for _, option := range options {
		option(p)
	}
	if p.inMemory {
		p.URL = "https://platform.test"
		return p
	}
	p.server = httptest.NewServer(http.HandlerFunc(p.serve))
	p.URL = p.server.URL
	t.Cleanup(p.server.Close)
	return p
}

// Client returns an SDK client that talks to this platform. Options are
// applied after the platform's own, so they can override them.
func (p *Platform) Client(options ...backend.Option) *backend.Client {
	if p.inMemory {
		options = append([]backend.Option{backend.WithHTTPClient(&http.Client{Transport: platformTransport{p}})}, options...)
	}
	client, err := backend.New(append([]backend.Option{
		backend.WithSecretKey(SecretKey),
		backend.WithAPIURL(p.URL),
		backend.WithLogger(slog.New(slog.DiscardHandler)),
	}, options...)...)
	if err != nil {
		panic("backendtest: " + err.Error())
	}
	return client
}

// Reports returns the usage delivered after responses had started, oldest
// first.
func (p *Platform) Reports() []Report {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]Report(nil), p.reports...)
}

// DelayReports makes every usage delivery take at least d to be answered.
func (p *Platform) DelayReports(d time.Duration) {
	p.mu.Lock()
	p.delay = d
	p.mu.Unlock()
}

// AddBackend binds another backend to the secret key, the way a new preview
// deployment bound to the same origin is. A client that is already running
// learns of it from its next configuration refresh. Sign a request for it
// with [Backend].
func (p *Platform) AddBackend(id string) {
	p.mu.Lock()
	p.backendIDs = append(p.backendIDs, id)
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

// FailNextReports makes the next n usage deliveries fail with HTTP 503.
func (p *Platform) FailNextReports(n int) {
	p.mu.Lock()
	p.fail = n
	p.mu.Unlock()
}

func (p *Platform) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get(wire.HeaderAuthorization) != wire.BearerPrefix+SecretKey && r.URL.Path != wire.JWKSPath {
		writeJSON(w, http.StatusUnauthorized, platformError(string(backend.ErrorCodeInvalidToken), "unknown secret key"))
		return
	}
	switch r.URL.Path {
	case wire.BootstrapPath:
		p.mu.Lock()
		p.bootstraps++
		p.mu.Unlock()
		writeJSON(w, http.StatusOK, p.bootstrap())
	case wire.JWKSPath:
		public := p.key
		public.D = ""
		writeJSON(w, http.StatusOK, map[string]any{"keys": []wire.JWK{public}})
	case wire.MeteringEventsPath:
		p.receiveReport(w, r)
	case wire.WebhookSecretsPath:
		scope, ids := wire.ScopeAll, []any{nil}
		if p.productionOnlyWebhooks {
			scope = string(backend.EnvironmentKindProduction)
		} else {
			for _, id := range p.previews {
				ids = append(ids, id)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"secrets":             []map[string]any{{"secret": p.webhookSecret, "scope": scope, "environmentIds": ids}},
			"refreshAfterSeconds": 300,
		})
	case wire.HealthPath:
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		http.NotFound(w, r)
	}
}

func platformError(code, message string) map[string]any {
	return map[string]any{wire.FieldError: map[string]string{"code": code, wire.FieldMessage: message}}
}

func (p *Platform) environmentLabel(id string) map[string]any {
	if id == "" {
		production := string(backend.EnvironmentKindProduction)
		return map[string]any{
			wire.LabelID: nil, wire.LabelSlug: production, wire.LabelName: production,
			wire.LabelKind: production, wire.LabelBranch: nil,
		}
	}
	slug, branch := id, id
	if label, known := p.previewLabels[id]; known {
		slug, branch = label[0], label[1]
	}
	return map[string]any{
		wire.LabelID: id, wire.LabelSlug: slug, wire.LabelName: slug,
		wire.LabelKind: string(backend.EnvironmentKindPreview), wire.LabelBranch: branch,
	}
}

func (p *Platform) bootstrap() map[string]any {
	environments := []map[string]any{p.environmentLabel("")}
	for _, id := range p.previews {
		environments = append(environments, p.environmentLabel(id))
	}
	// The key's accepted environments are keyed by kind: production, and
	// every other one.
	production := string(backend.EnvironmentKindProduction)
	scope, accepts := wire.ScopeAll, map[string]any{production: true, "nonProduction": wire.ScopeAll}
	if p.productionOnly {
		scope = production
		accepts = map[string]any{production: true, "nonProduction": []string{}}
	}
	p.mu.Lock()
	backendIDs := append([]string{BackendID}, p.backendIDs...)
	routes := []map[string]string{{"id": RouteID, "method": http.MethodPost, "path": "/", "backendId": BackendID}}
	for _, id := range p.routeIDs {
		routes = append(routes, map[string]string{"id": id, "method": http.MethodPost, "path": "/", "backendId": BackendID})
	}
	p.mu.Unlock()
	return map[string]any{
		"business":     map[string]string{"id": BusinessID, "slug": "test"},
		"backend":      map[string]string{"id": BackendID, "slug": "backend", "name": "Backend"},
		"backendIds":   backendIDs,
		"environments": environments,
		"environment":  map[string]any{"id": nil, "kind": keyKindTest, "scope": scope, "accepts": accepts},
		"verification": map[string]any{
			"required": true, "jwksUrl": p.URL + wire.JWKSPath,
			"clockSkewSeconds": wire.ClockSkewSeconds, "replayWindowSeconds": wire.ReplayWindowSeconds,
		},
		"metering": map[string]any{
			"enabled": true, "endpoint": wire.MeteringEventsPath, "credential": SecretKey,
			"allowedMeters": []string{}, "allowedRoutes": []string{}, "perEventMax": 0,
		},
		"transport":           map[string]any{"mode": transportDirect, "runner": nil},
		"routes":              routes,
		"policyVersion":       policyVersion,
		"lock":                map[string]any{"surfaceHash": "sha256:test", "lockVersion": 1},
		"refreshAfterSeconds": 3600,
	}
}

func (p *Platform) receiveReport(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	refuse := func(status int, code string) {
		writeJSON(w, status, map[string]any{wire.FieldError: map[string]string{"code": code}})
	}
	p.mu.Lock()
	delay := p.delay
	p.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
	}
	if r.Header.Get(wire.HeaderMeteringSignature) != wire.HMAC(body, SecretKey) {
		refuse(http.StatusUnauthorized, platformCodeSignatureMismatch)
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail > 0 {
		p.fail--
		refuse(http.StatusServiceUnavailable, platformCodeUnavailable)
		return
	}
	// The platform's schema is strict: an unknown field is refused.
	var event struct {
		RequestID           string            `json:"requestId"`
		SubscriptionID      string            `json:"subscriptionId"`
		Nonce               string            `json:"nonce"`
		Meters              map[string]int64  `json:"meters"`
		UnitsConsumed       map[string]string `json:"unitsConsumed"`
		MeasurementsVersion int               `json:"measurementsVersion"`
		Measurements        []struct {
			Meter  string            `json:"meter"`
			Values map[string]int64  `json:"values"`
			Dims   map[string]string `json:"dims"`
		} `json:"measurements"`
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&event); err != nil || event.RequestID == "" || event.SubscriptionID == "" ||
		event.Nonce == "" || event.Meters == nil || len(event.Measurements) > 50 {
		refuse(http.StatusBadRequest, platformCodeInvalidMeteringEvent)
		return
	}
	// One delivery per served request. The same delivery sent again, as a
	// retry does, is accepted without being recorded twice.
	if previous, seen := p.reported[event.RequestID]; seen {
		if previous != string(body) {
			refuse(http.StatusConflict, platformCodeInvalidMeteringEvent)
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]bool{wire.FieldOK: true})
		return
	}
	if p.reported == nil {
		p.reported = map[string]string{}
	}
	p.reported[event.RequestID] = string(body)
	report := Report{RequestID: event.RequestID, SubscriptionID: event.SubscriptionID,
		Usage: map[string]map[string]int64{}, UnitsConsumed: event.UnitsConsumed}
	for _, m := range event.Measurements {
		report.Usage[m.Meter] = m.Values
	}
	p.reports = append(p.reports, report)
	writeJSON(w, http.StatusAccepted, map[string]bool{wire.FieldOK: true})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set(wire.HeaderContentType, wire.ContentTypeJSON)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// SignOption changes how [Platform.Sign] signs a request.
type SignOption func(*signing)

type signing struct {
	claims      map[string]any
	signedBody  []byte
	hasBody     bool
	requestID   string
	backendID   string
	routeID     string
	environment string
	at          time.Time
}

// Member signs the request as a member of a customer organization, holding
// the given permissions.
func Member(orgID, memberID string, permissions ...string) SignOption {
	return func(s *signing) {
		s.claims = callerClaims(orgID, memberID, backend.SubjectKindMember, permissions)
	}
}

// Service signs the request as a service account of a customer organization,
// holding the given permissions.
func Service(orgID, serviceAccountID, keyID string, permissions ...string) SignOption {
	return func(s *signing) {
		s.claims = callerClaims(orgID, serviceAccountID, backend.SubjectKindService, permissions)
		s.claims[wire.ClaimClientID] = keyID
	}
}

// SignedBody signs these bytes instead of the request's body, to model a
// body changed after it was signed.
func SignedBody(body []byte) SignOption {
	return func(s *signing) { s.signedBody, s.hasBody = body, true }
}

// RequestID sets the request id. The default is unique per call.
func RequestID(id string) SignOption { return func(s *signing) { s.requestID = id } }

// Backend signs the request for a backend other than [BackendID]. Bind it to
// the key with [Platform.AddBackend] for the request to be accepted.
func Backend(id string) SignOption { return func(s *signing) { s.backendID = id } }

// Route signs the request for a route other than [RouteID].
func Route(id string) SignOption { return func(s *signing) { s.routeID = id } }

// Environment signs the request for a preview environment instead of
// production. Add the environment to the platform with [WithPreview].
func Environment(id string) SignOption { return func(s *signing) { s.environment = id } }

// At sets when the request is signed. The default is now.
func At(t time.Time) SignOption { return func(s *signing) { s.at = t } }

func callerClaims(orgID, subject string, kind backend.SubjectKind, permissions []string) map[string]any {
	if permissions == nil {
		permissions = []string{}
	}
	return map[string]any{
		wire.ClaimVersion: wire.ClaimFormatVersion, wire.ClaimSub: subject, wire.ClaimOrg: orgID,
		wire.ClaimBusinessID: BusinessID, wire.ClaimCompiledPlanID: "plan_test",
		wire.ClaimSubscriptionID: "sub_test", wire.ClaimSubscriberID: orgID,
		wire.ClaimEnvironmentID: nil, wire.ClaimSubjectKey: string(kind) + ":" + subject,
		wire.ClaimSubjectKind: string(kind), wire.ClaimPermissions: permissions,
	}
}

// Sign adds the headers the gateway adds, so the request passes
// verification. With no [Member] or [Service] option the request carries no
// caller. Sign reads and restores the request body.
func (p *Platform) Sign(r *http.Request, options ...SignOption) {
	s := signing{backendID: BackendID, routeID: RouteID, at: time.Now()}
	for _, option := range options {
		option(&s)
	}
	if s.requestID == "" {
		var b [12]byte
		_, _ = rand.Read(b[:])
		s.requestID = "req_" + hex.EncodeToString(b[:])
	}
	body := s.signedBody
	if !s.hasBody && r.Body != nil && r.Body != http.NoBody {
		body, _ = io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
	}
	bodyHash := wire.HashBody(body)
	switch {
	case wire.BodyHashExempt(r.Header.Get(wire.HeaderContentType)), len(body) > wire.MaxBodyBytes:
		bodyHash = wire.StreamingBodyHash
	case len(body) == 0:
		bodyHash = wire.EmptyBodySHA256
	}
	contextHeader := ""
	if s.claims != nil && s.environment != "" {
		s.claims[wire.ClaimEnvironmentID] = s.environment
	}
	if s.claims != nil {
		contextHeader, _ = wire.EncodeContext(s.claims)
		r.Header.Set(wire.HeaderContext, contextHeader)
	}
	path, rawQuery, _ := strings.Cut(r.URL.RequestURI(), "?")
	signature, err := wire.Sign(wire.CanonicalString(wire.SigningInput{
		Method: r.Method, Path: path, Query: rawQuery, BodyHash: bodyHash,
		RequestID: s.requestID, Timestamp: s.at.Unix(), BusinessID: BusinessID,
		BackendID: s.backendID, RouteID: s.routeID, PolicyVersion: policyVersion,
		ContextHash:   wire.HashBody([]byte(contextHeader)),
		EnvironmentID: s.environment,
	}), p.key)
	if err != nil {
		panic("backendtest: " + err.Error())
	}
	for name, value := range map[string]string{
		wire.HeaderSignature: signature, wire.HeaderKeyID: keyID,
		wire.HeaderRequestID: s.requestID, wire.HeaderTimestamp: fmt.Sprint(s.at.Unix()),
		wire.HeaderBusinessID: BusinessID, wire.HeaderBackendID: s.backendID,
		wire.HeaderRouteID: s.routeID, wire.HeaderPolicyVersion: policyVersion,
		wire.HeaderBodyHash: bodyHash,
	} {
		r.Header.Set(name, value)
	}
	// Production is signed as an empty environment id, and the header must
	// still be present.
	r.Header[http.CanonicalHeaderKey(wire.HeaderEnvironmentID)] = []string{s.environment}
}

// HeaderUsage returns the usage a response carries in its headers, keyed by
// meter then measure, as the gateway would read it. ok is false when the
// response carries none or its signature does not match.
func HeaderUsage(header http.Header) (usage map[string]map[string]int64, ok bool) {
	payload := header.Get(wire.HeaderMetering)
	if payload == "" || header.Get(wire.HeaderMeteringToken) != SecretKey ||
		header.Get(wire.HeaderMeteringSignature) != wire.HMAC([]byte(payload), SecretKey) {
		return nil, false
	}
	var decoded struct {
		Measurements []struct {
			Meter  string           `json:"meter"`
			Values map[string]int64 `json:"values"`
		} `json:"measurements"`
	}
	if json.Unmarshal([]byte(payload), &decoded) != nil {
		return nil, false
	}
	usage = map[string]map[string]int64{}
	for _, m := range decoded.Measurements {
		usage[m.Meter] = m.Values
	}
	return usage, true
}

// WebhookOption changes the webhook [Platform.Webhook] builds.
type WebhookOption func(*webhook)

type webhook struct {
	id          string
	businessID  string
	environment string
	at          time.Time
	secret      string
	change      func(map[string]any)
}

// WebhookID sets the event id. The default is unique per call. Deliver two
// webhooks with the same id to model a redelivery.
func WebhookID(id string) WebhookOption { return func(w *webhook) { w.id = id } }

// WebhookBusiness sends the event for a business other than [BusinessID].
func WebhookBusiness(id string) WebhookOption { return func(w *webhook) { w.businessID = id } }

// WebhookEnvironment sends the event for a preview environment instead of
// production.
func WebhookEnvironment(id string) WebhookOption { return func(w *webhook) { w.environment = id } }

// WebhookAt sets when the delivery is signed. The default is now.
func WebhookAt(t time.Time) WebhookOption { return func(w *webhook) { w.at = t } }

// WebhookSecret signs the delivery with a secret other than the platform's,
// to model a delivery that is not from Farther Shore.
func WebhookSecret(secret string) WebhookOption { return func(w *webhook) { w.secret = secret } }

// WebhookEnvelope changes the event's envelope before it is signed, to model
// an event the platform would not send today: for example one that still
// carries an environment's old slug, or one for an environment since deleted.
func WebhookEnvelope(change func(envelope map[string]any)) WebhookOption {
	return func(w *webhook) { w.change = change }
}

// Webhook returns a signed webhook delivery for the backend, as Farther Shore
// would send it: a POST to [backend.WebhookPath] carrying an event of the
// given type, such as [backend.WebhookEventTypeSubscriptionCanceled], with
// data as its payload. Serve it with the backend's handler.
func (p *Platform) Webhook(eventType backend.WebhookEventType, data any, options ...WebhookOption) *http.Request {
	w := webhook{businessID: BusinessID, at: time.Now(), secret: p.webhookSecret}
	for _, option := range options {
		option(&w)
	}
	if w.id == "" {
		var b [12]byte
		_, _ = rand.Read(b[:])
		w.id = "evt_" + hex.EncodeToString(b[:])
	}
	label := p.environmentLabel(w.environment)
	envelope := map[string]any{
		"id": w.id, "type": string(eventType), "createdAt": w.at.UTC().Format(time.RFC3339),
		"businessId": w.businessID, "environmentId": label[wire.LabelID], "environment": label,
		"data": data,
	}
	if w.change != nil {
		w.change(envelope)
	}
	body, err := json.Marshal(envelope)
	if err != nil {
		panic("backendtest: " + err.Error())
	}
	req := httptest.NewRequest(http.MethodPost, backend.WebhookPath, bytes.NewReader(body))
	req.Header.Set(wire.HeaderContentType, wire.ContentTypeJSON)
	SignWebhook(req, w.secret, w.id, w.at, body)
	req.Header.Set(wire.HeaderWebhookEvent, string(eventType))
	return req
}

// SignWebhook sets the signature headers of a webhook delivery over body.
func SignWebhook(r *http.Request, secret, id string, at time.Time, body []byte) {
	key := []byte(secret)
	for _, prefix := range []string{wire.WebhookSecretPrefix, wire.StandardWebhookSecretPrefix} {
		if encoded, ok := strings.CutPrefix(secret, prefix); ok {
			key, _ = base64.StdEncoding.DecodeString(encoded)
		}
	}
	timestamp := strconv.FormatInt(at.Unix(), 10)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + timestamp + "."))
	mac.Write(body)
	r.Header.Set(wire.HeaderWebhookID, id)
	r.Header.Set(wire.HeaderWebhookTimestamp, timestamp)
	r.Header.Set(wire.HeaderWebhookSignature, wire.WebhookSignatureVersion+wire.WebhookSignatureSeparator+
		base64.StdEncoding.EncodeToString(mac.Sum(nil)))
}

// WebhookSecret returns the signing secret the platform signs webhooks with.
func (p *Platform) WebhookSecret() string { return p.webhookSecret }
