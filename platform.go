package backend

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/farther-shore/backend-go/internal/wire"
)

// Calls this SDK makes to the Farther Shore API: reading its configuration
// and the gateway's public keys, and delivering usage reported after a
// response has been sent. Request verification itself makes no network call
// once these are cached.

const (
	bootstrapDeadline  = 10 * time.Second
	jwksDeadline       = 5 * time.Second
	postStreamDeadline = 10 * time.Second
	healthDeadline     = 5 * time.Second

	// Four 10-second attempts and three Retry-After waits capped at 10 seconds.
	postStreamDeliveryTimeout = 4*postStreamDeadline + 3*10*time.Second

	maxResponseBytes = 1 << 20

	bootstrapMinRefresh = 30 * time.Second
	bootstrapMaxStale   = 300 * time.Second

	jwksCacheTTL      = 5 * time.Minute
	jwksHardStale     = 15 * time.Minute
	jwksNegativeCache = 30 * time.Second
	jwksMaxNegative   = 1000
)

// EnvironmentLabel names one of the business's environments.
type EnvironmentLabel struct {
	// ID is nil for production.
	ID   *string `json:"id"`
	Slug string  `json:"slug"`
	Name string  `json:"name"`
	// Kind says whether the environment is production or a preview.
	Kind   EnvironmentKind `json:"kind"`
	Branch *string         `json:"branch"`
}

// Environment is the environment a verified request was made in.
type Environment struct {
	EnvironmentLabel
	IsProduction bool
}

type environmentAccepts struct {
	Production bool
	// AllNonProduction is true when the key serves every non-production
	// environment; otherwise NonProduction lists the ones it serves.
	AllNonProduction bool
	NonProduction    []string
}

func (a *environmentAccepts) UnmarshalJSON(data []byte) error {
	var accepts struct {
		Production    bool            `json:"production"`
		NonProduction json.RawMessage `json:"nonProduction"`
	}
	if err := json.Unmarshal(data, &accepts); err != nil {
		return err
	}
	a.Production = accepts.Production
	var all string
	if json.Unmarshal(accepts.NonProduction, &all) == nil {
		if all != wire.ScopeAll {
			return fmt.Errorf("unknown nonProduction value %q", all)
		}
		a.AllNonProduction = true
		return nil
	}
	return json.Unmarshal(accepts.NonProduction, &a.NonProduction)
}

type meteringConfig struct {
	Enabled            bool     `json:"enabled"`
	Endpoint           string   `json:"endpoint"`
	Credential         string   `json:"credential"`
	AllowedMeters      []string `json:"allowedMeters"`
	PerEventMax        float64  `json:"perEventMax"`
	PostStreamRouteIDs []string `json:"postStreamRouteIds"`
	// hasPostStreamRouteIDs records whether the platform said which routes
	// declare post-stream billing at all.
	hasPostStreamRouteIDs bool
}

func (m *meteringConfig) UnmarshalJSON(data []byte) error {
	type plain meteringConfig
	if err := json.Unmarshal(data, (*plain)(m)); err != nil {
		return err
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(data, &probe); err != nil {
		return err
	}
	raw, present := probe["postStreamRouteIds"]
	m.hasPostStreamRouteIDs = present && string(raw) != "null"
	return nil
}

type bootstrapResponse struct {
	Environments []EnvironmentLabel `json:"environments"`
	Business     struct {
		ID   string `json:"id"`
		Slug string `json:"slug"`
	} `json:"business"`
	Backend struct {
		ID string `json:"id"`
	} `json:"backend"`
	BackendIDs  []string `json:"backendIds"`
	Environment struct {
		Scope   string              `json:"scope"`
		Accepts *environmentAccepts `json:"accepts"`
	} `json:"environment"`
	Verification struct {
		JWKSURL             string `json:"jwksUrl"`
		ClockSkewSeconds    int64  `json:"clockSkewSeconds"`
		ReplayWindowSeconds int64  `json:"replayWindowSeconds"`
	} `json:"verification"`
	Metering meteringConfig `json:"metering"`
	Routes   []struct {
		ID string `json:"id"`
	} `json:"routes"`
	Lock *struct {
		SurfaceHash string `json:"surfaceHash"`
		LockVersion *int64 `json:"lockVersion"`
	} `json:"lock"`
	PolicyVersion       string  `json:"policyVersion"`
	RefreshAfterSeconds float64 `json:"refreshAfterSeconds"`

	backendSet map[string]bool
	routeSet   map[string]bool
}

// accepts returns the environments this key may serve. The platform sends it
// with every bootstrap. Without it the SDK fails closed: only a key whose
// scope is explicitly "all" accepts every environment; any other accepts
// none.
func (b *bootstrapResponse) accepts() environmentAccepts {
	if b.Environment.Accepts != nil {
		return *b.Environment.Accepts
	}
	if b.Environment.Scope == wire.ScopeAll {
		return environmentAccepts{Production: true, AllNonProduction: true}
	}
	return environmentAccepts{}
}

func (b *bootstrapResponse) routeIDs() map[string]bool {
	ids := make(map[string]bool, len(b.Routes))
	for _, route := range b.Routes {
		ids[route.ID] = true
	}
	return ids
}

func (b *bootstrapResponse) validate() error {
	found := false
	for _, id := range b.BackendIDs {
		if id == "" {
			return errors.New("bootstrap response must include backendIds containing backend.id")
		}
		found = found || id == b.Backend.ID
	}
	if len(b.BackendIDs) == 0 || !found {
		return errors.New("bootstrap response must include backendIds containing backend.id")
	}
	if b.Lock == nil || b.Lock.SurfaceHash == "" || b.Lock.LockVersion == nil || *b.Lock.LockVersion < 0 {
		return errors.New("bootstrap response must include the route-surface lock")
	}
	if b.Environments == nil {
		return errors.New("bootstrap response must include valid environments")
	}
	seen := make(map[string]bool, len(b.Environments))
	for _, label := range b.Environments {
		key := string(EnvironmentKindProduction)
		if label.ID != nil {
			if *label.ID == "" {
				return errors.New("bootstrap response must include valid environments")
			}
			key = "id:" + *label.ID
		}
		if label.Slug == "" || label.Name == "" ||
			(label.Kind != EnvironmentKindProduction && label.Kind != EnvironmentKindPreview) ||
			(label.Kind == EnvironmentKindProduction) != (label.ID == nil) || seen[key] {
			return errors.New("bootstrap response must include valid environments")
		}
		seen[key] = true
	}
	return nil
}

// flight shares one in-progress call between concurrent callers.
type flight[T any] struct {
	mu      sync.Mutex
	current *flightCall[T]
}

type flightCall[T any] struct {
	done  chan struct{}
	value T
	err   error
}

func (f *flight[T]) do(fn func() (T, error)) (T, error) {
	f.mu.Lock()
	if call := f.current; call != nil {
		f.mu.Unlock()
		<-call.done
		return call.value, call.err
	}
	call := &flightCall[T]{done: make(chan struct{})}
	f.current = call
	f.mu.Unlock()

	call.value, call.err = fn()
	f.mu.Lock()
	f.current = nil
	f.mu.Unlock()
	close(call.done)
	return call.value, call.err
}

type platformError struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func readBounded(body io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, maxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxResponseBytes {
		return nil, fmt.Errorf("response body exceeded %d bytes", maxResponseBytes)
	}
	return data, nil
}

// --- configuration (bootstrap) ---------------------------------------------

type bootstrapClient struct {
	secretKey string
	endpoint  string
	request   []byte
	http      *http.Client
	now       func() time.Time

	// current is replaced whole on every refresh, so reading it on each
	// request takes no lock.
	current  atomic.Pointer[bootstrapSnapshot]
	inflight flight[*bootstrapResponse]
}

type bootstrapSnapshot struct {
	config       *bootstrapResponse
	fetchedAt    time.Time
	refreshAfter time.Duration
}

func (c *bootstrapClient) get() (*bootstrapResponse, error) {
	if snapshot := c.current.Load(); snapshot != nil && c.now().Sub(snapshot.fetchedAt) < snapshot.refreshAfter {
		return snapshot.config, nil
	}
	return c.refresh()
}

// refresh forces one fetch, shared by concurrent callers. It is deliberately
// not tied to any one request's context: a caller that disconnects must not
// fail the refresh for everyone waiting on it.
func (c *bootstrapClient) refresh() (*bootstrapResponse, error) {
	return c.inflight.do(c.fetch)
}

func (c *bootstrapClient) ageSeconds() (float64, bool) {
	snapshot := c.current.Load()
	if snapshot == nil {
		return 0, false
	}
	return max(0, c.now().Sub(snapshot.fetchedAt).Seconds()), true
}

func (c *bootstrapClient) cachedUnlessHardStale(reason string) (*bootstrapResponse, error) {
	if snapshot := c.current.Load(); snapshot != nil && c.now().Sub(snapshot.fetchedAt) < bootstrapMaxStale {
		return snapshot.config, nil
	}
	return nil, newError(ErrorCodeJWKSUnavailable,
		"bootstrap refresh failed with stale cached authorization metadata: %s", reason)
}

func (c *bootstrapClient) hasCache() bool { return c.current.Load() != nil }

func (c *bootstrapClient) fetch() (*bootstrapResponse, error) {
	ctx, cancel := context.WithTimeout(context.Background(), bootstrapDeadline)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(c.request))
	if err != nil {
		return nil, newError(ErrorCodeJWKSUnavailable, "bootstrap request failed: %w", err)
	}
	req.Header.Set(wire.HeaderAuthorization, wire.BearerPrefix+c.secretKey)
	req.Header.Set(wire.HeaderContentType, wire.ContentTypeJSON)
	req.Header.Set(wire.HeaderAccept, wire.ContentTypeJSON)

	res, err := c.http.Do(req)
	if err != nil {
		if c.hasCache() {
			return c.cachedUnlessHardStale(err.Error())
		}
		return nil, newError(ErrorCodeJWKSUnavailable, "bootstrap request failed: %w", err)
	}
	defer res.Body.Close()
	data, readErr := readBounded(res.Body)

	if res.StatusCode < 200 || res.StatusCode > 299 {
		code, detail := ErrorCode(""), "no error body"
		if readErr == nil {
			code, detail = platformErrorDetail(data)
		}
		if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
			return nil, newError(ErrorCodeInvalidToken,
				"%s was rejected by the platform (HTTP %d): %s", SecretKeyEnv, res.StatusCode, detail)
		}
		if c.hasCache() {
			return c.cachedUnlessHardStale(fmt.Sprintf("HTTP %d: %s", res.StatusCode, detail))
		}
		if code == "" {
			code = ErrorCodeJWKSUnavailable
		}
		return nil, newError(code, "bootstrap returned HTTP %d: %s", res.StatusCode, detail)
	}
	if readErr != nil {
		return nil, newError(ErrorCodeJWKSUnavailable, "bootstrap response could not be read: %w", readErr)
	}
	var body bootstrapResponse
	if err := json.Unmarshal(data, &body); err != nil {
		return nil, newError(ErrorCodeJWKSUnavailable, "bootstrap response is not valid JSON: %w", err)
	}
	if err := body.validate(); err != nil {
		return nil, newError(ErrorCodeJWKSUnavailable, "%w", err)
	}
	body.routeSet = body.routeIDs()
	body.backendSet = make(map[string]bool, len(body.BackendIDs))
	for _, id := range body.BackendIDs {
		body.backendSet[id] = true
	}
	if body.Verification.ClockSkewSeconds <= 0 {
		body.Verification.ClockSkewSeconds = wire.ClockSkewSeconds
	}
	if body.Verification.ReplayWindowSeconds <= 0 {
		body.Verification.ReplayWindowSeconds = wire.ReplayWindowSeconds
	}
	refresh := time.Duration(body.RefreshAfterSeconds * float64(time.Second))
	if refresh < bootstrapMinRefresh {
		refresh = bootstrapMinRefresh
	}
	c.current.Store(&bootstrapSnapshot{config: &body, fetchedAt: c.now(), refreshAfter: refresh})
	return &body, nil
}

var knownRuntimeCodes = map[ErrorCode]bool{
	ErrorCodeMissingSignature: true, ErrorCodeMalformedSignature: true, ErrorCodeUnknownKeyID: true,
	ErrorCodeJWKSUnavailable: true, ErrorCodeBadSignature: true, ErrorCodeBodyHashMismatch: true,
	ErrorCodeRouteMismatch: true, ErrorCodeClockSkew: true, ErrorCodeExpiredSignature: true,
	ErrorCodeReplayedNonce: true, ErrorCodeBodyTooLarge: true, ErrorCodeEnvironmentMismatch: true,
	ErrorCodeEnvironmentUnknown: true, ErrorCodeMissingToken: true, ErrorCodeInvalidToken: true,
	ErrorCodeContextUnverified: true, ErrorCodeMemberSubjectRequired: true,
	ErrorCodeServiceSubjectRequired: true, ErrorCodeSurfaceNotAllowed: true,
}

// --- the gateway's public keys (JWKS) --------------------------------------

type jwksClient struct {
	url  string
	http *http.Client
	now  func() time.Time

	// fresh is the key set while it is within its cache lifetime. It is
	// replaced whole on every refresh, so the usual lookup takes no lock.
	fresh atomic.Pointer[keySnapshot]

	mu        sync.Mutex
	keys      map[string]ed25519.PublicKey
	fetchedAt time.Time
	fetched   bool
	negative  map[string]time.Time
	negOrder  []string
	inflight  flight[struct{}]
}

type keySnapshot struct {
	keys      map[string]ed25519.PublicKey
	fetchedAt time.Time
}

func newJWKSClient(url string, client *http.Client, now func() time.Time) *jwksClient {
	return &jwksClient{url: url, http: client, now: now, negative: map[string]time.Time{}}
}

func (c *jwksClient) age() time.Duration { return c.now().Sub(c.fetchedAt) }

// getKey returns the public key with the given id. A warm cache is used for
// five minutes. After that it is refreshed; if the refresh fails, the cached
// keys keep working until they are fifteen minutes old, and then every
// request is refused rather than trusting keys that may have been revoked.
func (c *jwksClient) getKey(kid string) (ed25519.PublicKey, error) {
	if snapshot := c.fresh.Load(); snapshot != nil && c.now().Sub(snapshot.fetchedAt) < jwksCacheTTL {
		if key, ok := snapshot.keys[kid]; ok {
			return key, nil
		}
	}

	c.mu.Lock()
	cached, ok := c.keys[kid]
	if ok && c.fetched && c.age() < jwksCacheTTL {
		c.mu.Unlock()
		return cached, nil
	}
	if missedAt, missed := c.negative[kid]; missed && c.now().Sub(missedAt) < jwksNegativeCache {
		defer c.mu.Unlock()
		if ok {
			if c.age() >= jwksHardStale {
				return nil, c.hardStaleError("cannot be refreshed")
			}
			return cached, nil
		}
		return nil, newError(ErrorCodeUnknownKeyID, "signing key '%s' is not present in the JWKS", kid)
	}
	c.mu.Unlock()

	if _, err := c.inflight.do(func() (struct{}, error) { return struct{}{}, c.fetch() }); err != nil {
		return nil, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if key, ok := c.keys[kid]; ok {
		delete(c.negative, kid)
		return key, nil
	}
	if _, known := c.negative[kid]; !known {
		for len(c.negOrder) >= jwksMaxNegative {
			delete(c.negative, c.negOrder[0])
			c.negOrder = c.negOrder[1:]
		}
		c.negOrder = append(c.negOrder, kid)
	}
	c.negative[kid] = c.now()
	return nil, newError(ErrorCodeUnknownKeyID, "signing key '%s' is not present in the JWKS", kid)
}

func (c *jwksClient) hardStaleError(reason string) *Error {
	return newError(ErrorCodeJWKSUnavailable,
		"the gateway's key set is %ds old, past the %ds limit, and %s",
		int(c.age().Seconds()), int(jwksHardStale.Seconds()), reason)
}

func (c *jwksClient) fetch() error {
	keys, err := c.download()
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		if !c.fetched {
			return newError(ErrorCodeJWKSUnavailable, "the gateway's keys are unavailable on a cold cache: %w", err)
		}
		if c.age() >= jwksHardStale {
			return c.hardStaleError(fmt.Sprintf("the refresh failed: %v", err))
		}
		return nil // soft-stale: keep serving the cached keys.
	}
	c.keys, c.fetchedAt, c.fetched = keys, c.now(), true
	c.negative, c.negOrder = map[string]time.Time{}, nil
	c.fresh.Store(&keySnapshot{keys: keys, fetchedAt: c.fetchedAt})
	return nil
}

func (c *jwksClient) download() (map[string]ed25519.PublicKey, error) {
	ctx, cancel := context.WithTimeout(context.Background(), jwksDeadline)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set(wire.HeaderAccept, wire.ContentTypeJSON)
	res, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return nil, fmt.Errorf("key endpoint returned HTTP %d", res.StatusCode)
	}
	data, err := readBounded(res.Body)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Keys []wire.JWK `json:"keys"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	keys := make(map[string]ed25519.PublicKey, len(doc.Keys))
	for _, key := range doc.Keys {
		if key.Kid == "" {
			continue
		}
		// A key that cannot be parsed stays listed with no value, so a request
		// signed with it is refused as malformed, not as an unknown key.
		keys[key.Kid], _ = key.PublicKey()
	}
	return keys, nil
}

// platformErrorDetail reads the platform's error body. code is set only when
// it is one of the codes this SDK knows.
func platformErrorDetail(data []byte) (code ErrorCode, detail string) {
	var body platformError
	if json.Unmarshal(data, &body) != nil {
		return "", "no error body"
	}
	message := strings.TrimSpace(body.Error.Message)
	switch {
	case body.Error.Code != "" && knownRuntimeCodes[ErrorCode(body.Error.Code)]:
		if message == "" {
			message = body.Error.Code
		}
		return ErrorCode(body.Error.Code), message
	case body.Error.Code != "":
		if message == "" {
			message = "request failed"
		}
		return "", fmt.Sprintf("%s (platform code: %s)", message, body.Error.Code)
	case message != "":
		return "", message
	}
	return "", "no error body"
}
