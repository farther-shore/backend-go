package backend

import (
	"bytes"
	"context"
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

// Calls this SDK makes to the Farther Shore API: reading its configuration,
// and delivering usage reported after a response has been sent. Request
// verification itself makes no network call once the configuration is cached.

const (
	// bootstrapDeadline bounds a load with no usable configuration to fall back
	// on, and one forced by an unknown route or environment.
	bootstrapDeadline = 10 * time.Second
	// refreshDeadline bounds a refresh for a request that the cached
	// configuration can serve: one that is due, or that a newer policy version
	// asks for.
	refreshDeadline = 2 * time.Second
	// refreshPause is how long the cached configuration is served before the
	// next attempt, once a due refresh has failed.
	refreshPause = 30 * time.Second

	postStreamDeadline = 10 * time.Second
	// runtimeReportDeadline bounds a report about this process: its health or
	// its routes.
	runtimeReportDeadline = 5 * time.Second

	// Four 10-second attempts and three Retry-After waits capped at 10 seconds.
	postStreamDeliveryTimeout = 4*postStreamDeadline + 3*10*time.Second

	maxResponseBytes = 1 << 20

	bootstrapMinRefresh = 30 * time.Second
	// bootstrapMaxStale is how long past its due refresh a configuration may be
	// used while refreshing keeps failing.
	bootstrapMaxStale = 300 * time.Second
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
	// sent records that the configuration has a metering part.
	sent bool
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
	m.sent = probe != nil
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
		// ID is the key's one environment, when it has one.
		ID *string `json:"id"`
		// Epoch is that environment's version, when the platform sends it.
		Epoch   *int64              `json:"epoch"`
		Scope   string              `json:"scope"`
		Accepts *environmentAccepts `json:"accepts"`
	} `json:"environment"`
	Metering meteringConfig  `json:"metering"`
	Routes   []declaredRoute `json:"routes"`
	Lock     *struct {
		SurfaceHash string `json:"surfaceHash"`
		LockVersion *int64 `json:"lockVersion"`
	} `json:"lock"`
	PolicyVersion       string  `json:"policyVersion"`
	RefreshAfterSeconds float64 `json:"refreshAfterSeconds"`

	routeSet map[string]bool
}

// declaredRoute is a route the business declares for this backend.
type declaredRoute struct {
	ID     string `json:"id"`
	Method string `json:"method"`
	Path   string `json:"path"`
	// Pending means the platform waits for this backend to say it serves the
	// route.
	Pending bool `json:"pending"`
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
	if b.Business.ID == "" || b.Environment.Scope == "" || !b.Metering.sent || b.Routes == nil {
		return errors.New("bootstrap response must include business, environment, metering and routes")
	}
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

// flight shares one in-progress load between concurrent callers.
type flight[T any] struct {
	mu      sync.Mutex
	current *flightCall[T]
}

type flightCall[T any] struct {
	done chan struct{}
	// short is what the caller that started the load said of it.
	short bool
	value T
	err   error
}

// do joins the load in progress, or starts one, and waits for it until ctx
// ends: the error is ctx's, and the load's own is in the call. The load is
// nobody's in particular: it runs on its own, so a caller that gives up neither
// stops it nor fails it for the others. short marks a load with less time than
// a later caller may be owed.
func (f *flight[T]) do(ctx context.Context, short bool, load func() (T, error)) (*flightCall[T], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	call := f.current
	if call == nil {
		call = &flightCall[T]{done: make(chan struct{}), short: short}
		f.current = call
		go f.run(call, load)
	}
	f.mu.Unlock()
	select {
	case <-call.done:
		return call, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (f *flight[T]) run(call *flightCall[T], load func() (T, error)) {
	call.value, call.err = load()
	f.mu.Lock()
	f.current = nil
	f.mu.Unlock()
	close(call.done)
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
	// hasTarget records that request asks for one exact deployment.
	hasTarget bool
	// dueDeadline is [refreshDeadline], but for tests.
	dueDeadline time.Duration

	// current is replaced whole on every refresh, so reading it on each
	// request takes no lock.
	current  atomic.Pointer[bootstrapSnapshot]
	inflight flight[*bootstrapSnapshot]
	// failedAt is when a due refresh last failed. It only saves calls: a
	// process without it asks the platform again.
	failedAt atomic.Pointer[time.Time]
	// refused records that the platform rejected the key or answered for
	// another deployment since the last load that succeeded. Until one does,
	// nothing is served, however fresh the cached configuration is.
	refused atomic.Bool
}

type bootstrapSnapshot struct {
	config *bootstrapResponse
	// identity is the one the first load fixed; every snapshot carries it.
	identity     deploymentIdentity
	fetchedAt    time.Time
	refreshAfter time.Duration
}

// get returns the configuration, loading it when there is none or it is due
// for a refresh. A request does not pay for the platform's outage: while the
// cached configuration is usable, a due refresh is short and rarely repeated.
func (c *bootstrapClient) get(ctx context.Context) (*bootstrapSnapshot, error) {
	cached := c.current.Load()
	if !c.usable(cached) {
		return c.refresh(ctx)
	}
	if c.age(cached) < cached.refreshAfter {
		return cached, nil
	}
	if failed := c.failedAt.Load(); failed != nil && c.now().Sub(*failed) < refreshPause {
		return cached, nil
	}
	return c.refreshDue(ctx)
}

// refresh forces one load with the long deadline, shared by concurrent callers.
// One that joined a short load which failed is still owed its own.
func (c *bootstrapClient) refresh(ctx context.Context) (*bootstrapSnapshot, error) {
	for {
		//nolint:contextcheck // the load is shared, so no one caller's context may end it
		call, stopped := c.inflight.do(ctx, false, func() (*bootstrapSnapshot, error) { return c.fetch(bootstrapDeadline) })
		if stopped != nil {
			return c.settle(nil, stoppedLoading(stopped))
		}
		if call.short && isLoadFailure(call.err) {
			continue
		}
		return c.settle(call.value, call.err)
	}
}

// refreshBriefly loads the configuration for a request that can be served
// either way, so it waits no longer than the short deadline.
func (c *bootstrapClient) refreshBriefly(ctx context.Context) (*bootstrapSnapshot, error) {
	snapshot, err := c.loadBriefly(ctx, func(error) {})
	return c.settle(snapshot, err)
}

// refreshDue is refreshBriefly for a refresh that is due, and starts the pause
// when it fails.
func (c *bootstrapClient) refreshDue(ctx context.Context) (*bootstrapSnapshot, error) {
	pauseIfFailed := func(err error) {
		if isLoadFailure(err) {
			now := c.now()
			c.failedAt.Store(&now)
		}
	}
	// Recorded by the load as well, since every caller may give up before it ends.
	snapshot, err := c.loadBriefly(ctx, pauseIfFailed)
	// A caller that gave up says nothing about the platform.
	if ctx.Err() == nil {
		pauseIfFailed(err)
	}
	return c.settle(snapshot, err)
}

// loadBriefly runs a short load, or joins the one in progress. ended is told how
// a load it started went.
func (c *bootstrapClient) loadBriefly(ctx context.Context, ended func(error)) (*bootstrapSnapshot, error) {
	// The wait has the deadline too: the load it joins may be a long one.
	wait, cancel := context.WithTimeout(ctx, c.dueDeadline)
	defer cancel()
	call, stopped := c.inflight.do(wait, true, func() (*bootstrapSnapshot, error) { //nolint:contextcheck // as in refresh
		snapshot, err := c.fetch(c.dueDeadline)
		ended(err)
		return snapshot, err
	})
	if stopped != nil {
		return nil, stoppedLoading(stopped)
	}
	return call.value, call.err
}

// loadFailure is a load that got no usable answer. Any other error of a load is
// a decision of the platform's, which no cached configuration replaces.
type loadFailure struct{ cause *Error }

func (f *loadFailure) Error() string { return f.cause.Error() }

func isLoadFailure(err error) bool {
	var failure *loadFailure
	return errors.As(err, &failure)
}

func loadFailed(code ErrorCode, format string, args ...any) error {
	return &loadFailure{cause: newError(code, format, args...)}
}

func stoppedLoading(cause error) error {
	return loadFailed(ErrorCodeJWKSUnavailable, "stopped waiting for the client's configuration: %w", cause)
}

// settle turns how a load ended into what its caller gets: after a failure, the
// cached configuration while it is usable.
func (c *bootstrapClient) settle(loaded *bootstrapSnapshot, err error) (*bootstrapSnapshot, error) {
	var failure *loadFailure
	if !errors.As(err, &failure) {
		return loaded, err
	}
	cached := c.current.Load()
	switch {
	case c.usable(cached):
		return cached, nil
	case cached == nil:
		return nil, failure.cause
	default:
		stale := newError(ErrorCodeJWKSUnavailable,
			"bootstrap refresh failed with stale cached authorization metadata: %s", failure.cause.Message)
		stale.cause = failure.cause.cause
		return nil, stale
	}
}

func (c *bootstrapClient) age(snapshot *bootstrapSnapshot) time.Duration {
	return c.now().Sub(snapshot.fetchedAt)
}

func (c *bootstrapClient) ageSeconds() (float64, bool) {
	snapshot := c.current.Load()
	if snapshot == nil {
		return 0, false
	}
	return max(0, c.age(snapshot).Seconds()), true
}

// usable reports whether a configuration may be served: until 300 seconds after
// its refresh was due, and never while a decision of the platform's stands.
func (c *bootstrapClient) usable(snapshot *bootstrapSnapshot) bool {
	return snapshot != nil && !c.refused.Load() && c.age(snapshot) < snapshot.refreshAfter+bootstrapMaxStale
}

func (c *bootstrapClient) hasCache() bool { return c.current.Load() != nil }

// fetch asks the platform once. Its error is a [loadFailure], or a decision.
func (c *bootstrapClient) fetch(deadline time.Duration) (snapshot *bootstrapSnapshot, err error) {
	defer func() {
		// The builder's own HTTP client runs in here. A panic in it must not
		// end the process.
		if recovered := recover(); recovered != nil {
			snapshot, err = nil, loadFailed(ErrorCodeJWKSUnavailable, "the configuration load panicked: %v", recovered)
		}
	}()
	// The load is shared, so no one caller's context may end it.
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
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
		return nil, loadFailed(ErrorCodeJWKSUnavailable, "bootstrap request failed: %w", err)
	}
	defer res.Body.Close()
	data, readErr := readBounded(res.Body)

	if res.StatusCode < 200 || res.StatusCode > 299 {
		code, detail := ErrorCode(""), "no error body"
		if readErr == nil {
			code, detail = platformErrorDetail(data)
		}
		if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
			c.refused.Store(true)
			return nil, newError(ErrorCodeInvalidToken,
				"%s was rejected by the platform (HTTP %d): %s", SecretKeyEnv, res.StatusCode, detail)
		}
		if code == "" {
			code = ErrorCodeJWKSUnavailable
		}
		return nil, loadFailed(code, "bootstrap returned HTTP %d: %s", res.StatusCode, detail)
	}
	if readErr != nil {
		return nil, loadFailed(ErrorCodeJWKSUnavailable, "bootstrap response could not be read: %w", readErr)
	}
	var body bootstrapResponse
	if err := json.Unmarshal(data, &body); err != nil {
		return nil, loadFailed(ErrorCodeJWKSUnavailable, "bootstrap response is not valid JSON: %w", err)
	}
	if err := body.validate(); err != nil {
		return nil, loadFailed(ErrorCodeJWKSUnavailable, "%w", err)
	}
	body.routeSet = body.routeIDs()
	identity := identityOf(&body, c.hasTarget)
	if previous := c.current.Load(); previous != nil {
		// Checked before the new configuration is stored, so one that would
		// move this client leaves the good one in place.
		if !previous.identity.keptBy(identity) {
			c.refused.Store(true)
			return nil, newError(ErrorCodeEnvironmentMismatch,
				"a configuration refresh would change the business, backend, environment or environment version this client serves")
		}
		identity = previous.identity
	}
	refresh := time.Duration(body.RefreshAfterSeconds * float64(time.Second))
	if refresh < bootstrapMinRefresh {
		refresh = bootstrapMinRefresh
	}
	loaded := &bootstrapSnapshot{config: &body, identity: identity, fetchedAt: c.now(), refreshAfter: refresh}
	c.current.Store(loaded)
	c.refused.Store(false)
	return loaded, nil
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
